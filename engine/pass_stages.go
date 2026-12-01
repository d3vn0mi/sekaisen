package engine

import (
	"context"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/jstext"
	"github.com/d3vn0mi/sekaisen/internal/limits"
	"github.com/d3vn0mi/sekaisen/store"
)

// The stages the tick runs itself (check, action, wait, gate). A stage run
// is picked up once its wake time is due. A host function is called between
// two transactions: one prepares the call, the next records its result if
// the stage run is still where it was. None of this goes through agent
// dispatch or takes a lane.

// tickBatch is how many stage runs one pass of a tick reads.
const tickBatch = 100

// liveStates are the states of a stage run that has not ended.
var liveStates = []store.StageRunState{store.StateSubmitted, store.StateWorking, store.StateInputRequired}

// cancelKey is the idempotency key of the definition's cancel action on a
// run.
func cancelKey(runID string) string { return runID + ":cancel" }

// runStages runs the checks, actions, waits and gates whose wake time has
// come, earliest first, up to Concurrency at once. One stage run that fails
// is reported and does not hold up the others.
func (e *Engine) runStages(ctx context.Context) error {
	var due []store.StageRun
	err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		due, err = tx.ListStageRuns(ctx, store.StageRunFilter{
			States: liveStates, WakeBy: instant(e.clock.Now()), Limit: tickBatch,
		})
		return err
	})
	if err != nil {
		return err
	}
	// Each failure is reported here, so only an ended ctx comes back.
	return eachLimit(ctx, due, e.concurrency, func(sr store.StageRun) error {
		if err := e.runStage(ctx, sr); err != nil && ctx.Err() == nil {
			e.report(errorText(err), err)
		}
		return ctx.Err()
	})
}

// runStage is one due stage run: prepare in a transaction, call the host
// function, record what it returned in another.
func (e *Engine) runStage(ctx context.Context, seen store.StageRun) error {
	var hc *hostCall
	if err := e.commit(ctx, func(c *txc) error {
		var err error
		hc, err = c.stepStage(e.registered, seen)
		return err
	}); err != nil || hc == nil {
		return err
	}
	value, err := e.invoke(ctx, hc)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return e.commit(ctx, func(c *txc) error {
		if err != nil {
			return c.recordCallError(hc, err)
		}
		return c.recordCallResult(hc, value)
	})
}

// stepStage does what one due stage run needs without a host call, or
// returns the call to make; nil when there is nothing to call.
func (c *txc) stepStage(has lookup, seen store.StageRun) (*hostCall, error) {
	sr, ok, err := c.tx.StageRun(c.ctx, seen.ID)
	if err != nil || !ok || sr.Attempt != seen.Attempt || !isLive(sr.State) {
		return nil, err
	}
	if sr.WakeAt.IsZero() || sr.WakeAt.After(c.now) {
		return nil, nil
	}
	run, ok, err := c.tx.Run(c.ctx, sr.RunID)
	if err != nil || !ok {
		return nil, err
	}
	rc, err := c.runOf(run)
	if err != nil {
		return nil, err
	}
	stage, _ := rc.pin.def.Stages.Get(sr.Stage)
	if sr.IdempotencyKey == cancelKey(run.ID) {
		action, ok := stage.(*format.ActionStage)
		if !ok {
			return nil, rc.rejectStageRun(sr, "cancel stage "+sr.Stage+" is not an action")
		}
		return rc.prepare(has, sr, actionCall, action.Action, true)
	}
	if run.Status != store.RunWorking && run.Status != store.RunInputRequired {
		// The run ended under a live stage run (the engine never leaves one
		// so); end it rather than leave it live with nothing to wake it.
		from := sr.State
		sr.EndedAt = c.now
		sr.WaitReason = ""
		sr.WakeAt = time.Time{}
		if err := rc.move(&sr, store.StateCanceled); err != nil {
			return nil, err
		}
		return nil, rc.appendTransition(stageTransition(sr, from, store.StateCanceled, "orphaned_stage_run", engineActor),
			object("run", string(run.Status)))
	}
	switch s := stage.(type) {
	case *format.CheckStage:
		return rc.prepare(has, sr, checkCall, s.Check, false)
	case *format.ActionStage:
		return rc.prepare(has, sr, actionCall, s.Action, false)
	case *format.WaitStage:
		return nil, rc.stepWait(sr, s)
	case *format.GateStage:
		return rc.stepGate(has, sr, s)
	}
	kind := "missing"
	if stage != nil {
		kind = stage.Type()
	}
	return nil, rc.rejectStageRun(sr, "stage "+sr.Stage+" is not one the tick runs ("+kind+")")
}

func isLive(s store.StageRunState) bool {
	return s == store.StateSubmitted || s == store.StateWorking || s == store.StateInputRequired
}

// prepare is the call of the host function name for sr, or the stage run
// rejected when no such function is registered.
func (rc *runc) prepare(has lookup, sr store.StageRun, kind callKind, name string, cancel bool) (*hostCall, error) {
	if !has(kind, name) {
		return nil, rc.rejectStageRun(sr, string(kind)+" "+name+" is not registered")
	}
	sc, err := rc.stageCtx(sr)
	if err != nil {
		return nil, err
	}
	return &hostCall{kind: kind, name: name, row: sr, sc: sc, cancel: cancel}, nil
}

// stepWait runs a wait: on first sight its wake time is fixed (for after it
// was entered, or until rendered and read as an ISO 8601 instant) and the
// stage run moves to working; once that time comes it takes next.
func (rc *runc) stepWait(sr store.StageRun, stage *format.WaitStage) error {
	if sr.State == store.StateSubmitted {
		at, problem, err := rc.wakeTime(sr, stage)
		if err != nil {
			return err
		}
		if problem != nil {
			return rc.endAttempt(sr, attemptPolicy{}, "", "wait_invalid_until", problem)
		}
		sr.StartedAt = rc.now
		sr.WakeAt = at
		if err := rc.move(&sr, store.StateWorking); err != nil {
			return err
		}
		if err := rc.appendTransition(stageTransition(sr, store.StateSubmitted, store.StateWorking, "wait_started", engineActor),
			object("until", millis(at))); err != nil {
			return err
		}
		if at.After(rc.now) {
			return nil
		}
	}
	if sr.State != store.StateWorking {
		return nil
	}
	sr.EndedAt = rc.now
	sr.WakeAt = time.Time{}
	if err := rc.move(&sr, store.StateCompleted); err != nil {
		return err
	}
	_, err := rc.advance(sr, "next",
		stageTransition(sr, store.StateWorking, store.StateCompleted, "wait_elapsed", engineActor), nil)
	return err
}

// wakeTime is when a wait is over, or the detail of why it cannot be read.
func (rc *runc) wakeTime(sr store.StageRun, stage *format.WaitStage) (time.Time, *format.Object, error) {
	if stage.For != nil {
		return instant(sr.CreatedAt.Add(*stage.For)), nil, nil
	}
	if stage.Until == "" {
		return time.Time{}, object("error", "the wait has neither for nor until"), nil
	}
	data, err := rc.textData(nil)
	if err != nil {
		return time.Time{}, nil, err
	}
	text, err := brief.RenderText(stage.Until, data)
	if err != nil {
		return time.Time{}, nil, err
	}
	rendered := jstext.Trim(text)
	at, ok := limits.ParseInstant(rendered)
	if !ok {
		return time.Time{}, object(
			"error", "until is not an ISO 8601 date and time with a UTC offset",
			"until", stage.Until,
			"rendered", rendered,
		), nil
	}
	return instant(at), nil, nil
}

// recordCallResult records what a host call returned.
func (c *txc) recordCallResult(hc *hostCall, value any) error {
	rc, sr, err := c.current(hc)
	if err != nil || rc == nil {
		return err
	}
	switch hc.kind {
	case checkCall:
		outcome, _ := value.(string)
		stage, _ := rc.pin.def.Stages.Get(sr.Stage)
		check, ok := stage.(*format.CheckStage)
		if !ok {
			return nil
		}
		if _, declared := check.Outcomes.Get(outcome); !declared {
			names := make([]any, 0, check.Outcomes.Len())
			for _, k := range check.Outcomes.Keys() {
				names = append(names, k)
			}
			return rc.endAttempt(sr, attemptPolicy{}, "", "check_invalid_outcome",
				object("check", hc.name, "returned", outcome, "declared", names))
		}
		return rc.complete(sr, outcome, "check:"+hc.name)
	case actionCall:
		if hc.cancel {
			return rc.endCancelAction(sr, hc, store.StateCompleted, "", nil)
		}
		return rc.complete(sr, "next", "action:"+hc.name)
	}
	gate, stage, ok, err := c.gateOf(hc)
	if err != nil || !ok {
		return err
	}
	holds, _ := value.(bool)
	return rc.recordFact(sr, gate, stage, hc.name, holds)
}

// recordCallError records a host call that failed or ran past the call
// timeout.
func (c *txc) recordCallError(hc *hostCall, callErr error) error {
	rc, sr, err := c.current(hc)
	if err != nil || rc == nil {
		return err
	}
	if hc.kind == factCall {
		gate, stage, ok, err := c.gateOf(hc)
		if err != nil || !ok {
			return err
		}
		return rc.recordFactError(sr, gate, stage, hc.name, callErr)
	}
	detail := callErrorDetail(hc, callErr)
	if hc.cancel {
		return rc.endCancelAction(sr, hc, store.StateFailed, callEnding(callErr), detail)
	}
	stage, ok := rc.pin.def.Stages.Get(sr.Stage)
	if !ok {
		return nil
	}
	return rc.endAttempt(sr, policyOf(stage), callEnding(callErr), "", detail)
}

// complete completes a check or an action with outcome and takes its edge.
// An action has no outcomes: its one edge is next, and it records none.
func (rc *runc) complete(sr store.StageRun, outcome, actor string) error {
	from := sr.State
	recorded := outcome
	if outcome == "next" {
		recorded = ""
	}
	sr.Outcome = recorded
	if sr.StartedAt.IsZero() {
		sr.StartedAt = rc.now
	}
	sr.EndedAt = rc.now
	sr.WakeAt = time.Time{}
	if err := rc.move(&sr, store.StateCompleted); err != nil {
		return err
	}
	done := stageTransition(sr, from, store.StateCompleted, "stage_completed", actor)
	done.Outcome = recorded
	_, err := rc.advance(sr, outcome, done, nil)
	return err
}

// endCancelAction ends the cancel action, which ran once: it never retries
// and the run does not move on.
func (rc *runc) endCancelAction(sr store.StageRun, hc *hostCall, to store.StageRunState, ending store.Ending, detail *format.Object) error {
	from := sr.State
	if ending != "" {
		sr.Ending = ending
	}
	if sr.StartedAt.IsZero() {
		sr.StartedAt = rc.now
	}
	sr.EndedAt = rc.now
	sr.WakeAt = time.Time{}
	if err := rc.move(&sr, to); err != nil {
		return err
	}
	event := "cancel_action_completed"
	if to == store.StateFailed {
		event = "cancel_action_failed"
	}
	d := object("action", hc.name)
	if detail != nil {
		for k, v := range detail.All() {
			d.Set(k, v)
		}
	}
	return rc.appendTransition(stageTransition(sr, from, to, event, engineActor), d)
}

// gateOf is the open gate of a fact call, with its stage, or ok false when
// the gate is no longer open (the result is then dropped and logged).
func (c *txc) gateOf(hc *hostCall) (store.Gate, *format.GateStage, bool, error) {
	drop := func() (store.Gate, *format.GateStage, bool, error) {
		return store.Gate{}, nil, false, c.dropResult(hc, "the gate is no longer open")
	}
	sr, ok, err := c.tx.StageRun(c.ctx, hc.row.ID)
	if err != nil || !ok {
		return store.Gate{}, nil, false, err
	}
	run, ok, err := c.tx.Run(c.ctx, sr.RunID)
	if err != nil || !ok {
		return store.Gate{}, nil, false, err
	}
	pin, err := c.pinned(run)
	if err != nil {
		return store.Gate{}, nil, false, err
	}
	st, _ := pin.def.Stages.Get(sr.Stage)
	stage, isGate := st.(*format.GateStage)
	gate, found, err := c.tx.Gate(c.ctx, sr.ID)
	if err != nil {
		return store.Gate{}, nil, false, err
	}
	if !isGate || !found || gate.ResolvedBy != "" {
		return drop()
	}
	return gate, stage, true, nil
}
