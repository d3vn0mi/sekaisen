package engine

import (
	"fmt"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
	"github.com/d3vn0mi/sekaisen/store"
)

// runc is one run being advanced inside one transaction: the transaction,
// the definition version the run is pinned to, and the run as this body
// last read or wrote it. Every write of the run goes through runc, so run
// stays the row the store holds.
type runc struct {
	*txc
	pin *pinned
	run store.Run
}

// runOf is a context on run, which was read in c, with the definition
// version it is pinned to.
func (c *txc) runOf(run store.Run) (*runc, error) {
	pin, err := c.pinned(run)
	if err != nil {
		return nil, err
	}
	return &runc{txc: c, pin: pin, run: run}, nil
}

// changeRun reads the run again, applies patch to the stored row and writes
// it by compare-and-set. A run whose status is not the one rc saw changed
// meanwhile, which is store.ErrConflict.
func (rc *runc) changeRun(patch func(r *store.Run)) error {
	cur, ok, err := rc.tx.Run(rc.ctx, rc.run.ID)
	if err != nil {
		return err
	}
	if !ok || cur.Status != rc.run.Status {
		return fmt.Errorf("run %s changed state during the transaction: %w", rc.run.ID, store.ErrConflict)
	}
	patch(&cur)
	if err := rc.updateRun(&cur); err != nil {
		return err
	}
	rc.run = cur
	return nil
}

// nextOf is where outcome of stage leads, whatever the stage type, and
// whether it leads anywhere.
func nextOf(stage format.Stage, outcome string) (format.Next, bool) {
	var next format.Next
	switch s := stage.(type) {
	case *format.AgentStage:
		o, ok := s.Outcomes.Get(outcome)
		if !ok {
			return format.Next{}, false
		}
		next = o.Next
	case *format.GateStage:
		o, ok := s.Outcomes.Get(outcome)
		if !ok {
			return format.Next{}, false
		}
		next = o.Next
	case *format.CheckStage:
		to, ok := s.Outcomes.Get(outcome)
		if !ok {
			return format.Next{}, false
		}
		next.Stage = to
	case *format.ActionStage:
		next.Stage = s.Next
	case *format.WaitStage:
		next.Stage = s.Next
	default: // an end stage, or none
		return format.Next{}, false
	}
	return next, next.Stage != "" || len(next.Branches) > 0
}

// choice is the stage a next leads to, or why none can be chosen.
type choice struct {
	to string
	// branch is the index of the branch taken; -1 for a plain next.
	branch int
	// failed is set when no stage can be chosen: problem says why, and edge
	// names the branch whose guard could not be evaluated, if one.
	failed  bool
	problem string
	edge    string
}

// advance records done, the transition that ended from, with the stage
// chosen by outcome added to its detail (and, for a branch list, the index
// of the branch taken, so the edge followed can be read back from the log),
// then enters that stage or ends the run. It returns the stage entered, or
// "" when the run failed without reaching one: a guard that cannot be
// evaluated fails the run, it is not an error. The error is the store's.
func (rc *runc) advance(from store.StageRun, outcome string, done store.Transition, detail *format.Object) (string, error) {
	var ch choice
	stage, _ := rc.pin.def.Stages.Get(from.Stage)
	next, ok := nextOf(stage, outcome)
	if ok {
		var err error
		if ch, err = rc.choose(from.Stage, outcome, next); err != nil {
			return "", err
		}
	} else {
		ch = choice{failed: true, problem: fmt.Sprintf("stage %s has no next for outcome %s", from.Stage, outcome)}
	}

	d := format.NewObject()
	if detail != nil {
		for k, v := range detail.All() {
			d.Set(k, v)
		}
	}
	if ch.failed {
		d.Set("next", nil)
	} else {
		d.Set("next", ch.to)
		if ch.branch >= 0 {
			d.Set("branch", float64(ch.branch))
		}
	}
	done.RunID = rc.run.ID
	if err := rc.appendTransition(done, d); err != nil {
		return "", err
	}

	if ch.failed {
		why := format.NewObject()
		if ch.edge != "" {
			why.Set("branchEdge", ch.edge)
		}
		why.Set("error", ch.problem)
		return "", rc.failRun("guard_error", engineActor, why)
	}
	return ch.to, rc.enter(ch.to, engineActor)
}

// choose is the first branch of next whose guard holds. A guard that does
// not parse or cannot be evaluated is a failed choice naming its branch;
// the error is the store's, met while the guard read the run.
func (rc *runc) choose(stage, outcome string, next format.Next) (choice, error) {
	if len(next.Branches) == 0 {
		return choice{to: next.Stage, branch: -1}, nil
	}
	gc := &guardCtx{rc: rc}
	for i, b := range next.Branches {
		if b.If == nil {
			return choice{to: b.To, branch: i}, nil
		}
		holds, err := rc.holds(gc, *b.If)
		if gc.err != nil {
			return choice{}, gc.err
		}
		if err != nil {
			return choice{failed: true, problem: err.Error(), edge: fmt.Sprintf("%s.%s[%d]", stage, outcome, i)}, nil
		}
		if holds {
			return choice{to: b.To, branch: i}, nil
		}
	}
	return choice{failed: true, problem: fmt.Sprintf("no branch of %s.%s matched", stage, outcome)}, nil
}

// holds evaluates the guard src, parsed once per pinned version.
func (rc *runc) holds(gc *guardCtx, src string) (bool, error) {
	n, err := rc.pin.guard(src)
	if err != nil {
		return false, err
	}
	return guard.Eval(n, gc)
}

// guardCtx is the run a guard reads, through the transaction. The guard
// language reads without errors, so the first error of the store, or of a
// stored value that is not JSON, is kept in err and the reads after it
// find nothing; the caller returns it instead of the guard's result.
type guardCtx struct {
	rc  *runc
	err error

	inputs     any
	inputsRead bool
}

func (g *guardCtx) fail(err error) bool {
	if err != nil && g.err == nil {
		g.err = err
	}
	return g.err != nil
}

func (g *guardCtx) Count(stage, outcome string) int {
	if g.err != nil {
		return 0
	}
	n, err := g.rc.tx.CountOutcome(g.rc.ctx, g.rc.run.ID, stage, outcome)
	if g.fail(err) {
		return 0
	}
	return n
}

func (g *guardCtx) Attempts(stage string) int {
	if g.err != nil {
		return 0
	}
	n, err := g.rc.tx.CountAttempts(g.rc.ctx, g.rc.run.ID, stage)
	if g.fail(err) {
		return 0
	}
	return n
}

func (g *guardCtx) Field(stage, path string) (any, bool) {
	if g.err != nil {
		return nil, false
	}
	sr, ok, err := g.rc.tx.LatestCompleted(g.rc.ctx, g.rc.run.ID, stage)
	if g.fail(err) || !ok {
		return nil, false
	}
	v, err := decodeValue(sr.Fields, "the fields of stage run "+sr.ID)
	if g.fail(err) {
		return nil, false
	}
	return descend(v, path)
}

func (g *guardCtx) Input(path string) (any, bool) {
	if g.err != nil {
		return nil, false
	}
	if !g.inputsRead {
		v, err := decodeValue(g.rc.run.Inputs, "the inputs of run "+g.rc.run.ID)
		if g.fail(err) {
			return nil, false
		}
		g.inputs, g.inputsRead = v, true
	}
	return descend(g.inputs, path)
}

// decodeValue reads a stored JSON value; absent (nil) reads as nil.
func decodeValue(b []byte, what string) (any, error) {
	if b == nil {
		return nil, nil
	}
	v, err := format.DecodeJSON(b)
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read: %w", what, err)
	}
	return v, nil
}

// descend is the value at a dotted path of object keys below v, and whether
// there is one. Arrays are not walked: guards, placeholders and host
// functions read fields by name, never by index.
func descend(v any, path string) (any, bool) {
	for k := range strings.SplitSeq(path, ".") {
		o, ok := v.(*format.Object)
		if !ok || o == nil {
			return nil, false
		}
		if v, ok = o.Get(k); !ok {
			return nil, false
		}
	}
	return v, true
}

// enter creates the stage's submitted stage run, or ends the run on an end
// stage. A stage the definition lacks fails the run (unknown_stage).
func (rc *runc) enter(stageID, actor string) error {
	stage, ok := rc.pin.def.Stages.Get(stageID)
	if !ok {
		return rc.failRun("unknown_stage", actor, object("stage", stageID))
	}
	if end, ok := stage.(*format.EndStage); ok {
		return rc.endRun(stageID, store.RunStatus(end.Status), actor)
	}
	visits, err := rc.tx.MaxVisit(rc.ctx, rc.run.ID, stageID)
	if err != nil {
		return err
	}
	_, err = rc.submit(stageID, visits+1, 0, actor)
	return err
}

// newAttempt is the next attempt of stageID as a new submitted row: a new
// visit with retry index 0, or a retry within visit.
func (rc *runc) newAttempt(stageID string, visit, retryIndex int) (store.StageRun, error) {
	attempts, err := rc.tx.MaxAttempt(rc.ctx, rc.run.ID, stageID)
	if err != nil {
		return store.StageRun{}, err
	}
	sr := store.StageRun{
		ID:         rc.newID("s"),
		RunID:      rc.run.ID,
		Stage:      stageID,
		Attempt:    attempts + 1,
		Visit:      visit,
		RetryIndex: retryIndex,
		State:      store.StateSubmitted,
		CreatedAt:  rc.now,
	}
	// The tick runs every other stage type itself, starting now.
	stage, _ := rc.pin.def.Stages.Get(stageID)
	if _, agent := stage.(*format.AgentStage); !agent {
		sr.WakeAt = rc.now
	}
	return sr, nil
}

// submit inserts the next attempt of stageID (see newAttempt) and makes it
// the run's current stage.
func (rc *runc) submit(stageID string, visit, retryIndex int, actor string) (store.StageRun, error) {
	sr, err := rc.newAttempt(stageID, visit, retryIndex)
	if err != nil {
		return store.StageRun{}, err
	}
	if sr, err = rc.insertStageRun(sr, store.InsertOptions{}); err != nil {
		return store.StageRun{}, err
	}
	if err := rc.appendTransition(store.Transition{
		RunID: rc.run.ID, StageRunID: sr.ID, To: string(store.StateSubmitted), Event: "stage_submitted", Actor: actor,
	}, nil); err != nil {
		return store.StageRun{}, err
	}
	err = rc.changeRun(func(r *store.Run) {
		r.CurrentStage = stageID
		r.UpdatedAt = rc.now
	})
	return sr, err
}

// endRun ends the run with status in stageID, as entering an end stage
// does (run_ended).
func (rc *runc) endRun(stageID string, status store.RunStatus, actor string) error {
	return rc.endRunWith(stageID, status, actor, "run_ended", object("stage", stageID))
}

// endRunWith ends the run with status in stageID, logged as event with
// detail.
func (rc *runc) endRunWith(stageID string, status store.RunStatus, actor, event string, detail any) error {
	from := rc.run.Status
	if err := rc.changeRun(func(r *store.Run) {
		r.Status = status
		r.CurrentStage = stageID
		r.UpdatedAt = rc.now
		r.EndedAt = rc.now
	}); err != nil {
		return err
	}
	if err := rc.appendTransition(store.Transition{
		RunID: rc.run.ID, From: string(from), To: string(status), Event: event, Actor: actor,
	}, detail); err != nil {
		return err
	}
	rc.emit(RunEnded{RunID: rc.run.ID, Status: status, Stage: stageID})
	return nil
}

// failRun ends the run failed where it stands, with event saying why.
func (rc *runc) failRun(event, actor string, detail *format.Object) error {
	cur, ok, err := rc.tx.Run(rc.ctx, rc.run.ID)
	if err != nil {
		return err
	}
	if !ok {
		cur = rc.run
	}
	return rc.endRunWith(cur.CurrentStage, store.RunFailed, actor, event, detail)
}

// withRunStatus sets the run's status while it waits on its live stage
// (working, or input_required on an operator gate). rc.run is the run as it
// then is, so later writes compare against the new status.
func (rc *runc) withRunStatus(status store.RunStatus) error {
	cur, ok, err := rc.tx.Run(rc.ctx, rc.run.ID)
	if err != nil {
		return err
	}
	if ok {
		rc.run = cur
	}
	if rc.run.Status == status {
		return nil
	}
	return rc.changeRun(func(r *store.Run) {
		r.Status = status
		r.UpdatedAt = rc.now
	})
}

// object is a JSON object with the keys and values of kv, in that order.
func object(kv ...any) *format.Object {
	o := format.NewObject()
	for i := 0; i+1 < len(kv); i += 2 {
		o.Set(kv[i].(string), kv[i+1])
	}
	return o
}
