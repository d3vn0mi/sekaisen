// Package simulate runs a pipeline against the real engine on a virtual
// clock and an in-memory store, with a harness and host functions that
// answer as a script says, and reports the run's transition log, its final
// status, the virtual time it took and the edges it covered. The procedure
// is the conformance suite's "Running a case".
package simulate

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/store"
)

// Start is where the virtual clock starts.
var Start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// Actor is who the simulator's own transitions (the start, gate answers, a
// cancel) name.
const Actor = "simulator"

const defaultMaxSteps = 1000

// Options configure a simulation.
type Options struct {
	// MaxSteps is the most ticks before the simulation gives up; 1000 when
	// zero.
	MaxSteps int
	// Decide answers each decision the script has no entry for; nil, or
	// false from it, keeps the default (the first outcome with minimal
	// fields, success, a fact that holds). An error ends the simulation:
	// Simulate returns it unchanged. It may be called from a goroutine
	// other than Simulate's caller, but never from two at once. It must not
	// block: inside a check, an action or a fact it runs under the engine's
	// call timeout, on real time, and a call that outlives it times out.
	Decide func(d Decision) (Answer, bool, error)

	// wrapStore, when set, wraps the simulation's store, so a test sees
	// every transaction.
	wrapStore func(store.Store) store.Store
}

// The kinds of Decision.
const (
	DecisionTurn   = "turn"   // an agent turn started
	DecisionGate   = "gate"   // an operator gate opened
	DecisionPoll   = "poll"   // a polling gate polled for the first time in an opening
	DecisionCheck  = "check"  // a check called
	DecisionAction = "action" // an action called
)

// Decision is a choice the script leaves open, offered to Options.Decide.
type Decision struct {
	Kind       string
	Stage      string
	StageRunID string
	// RetryIndex is 0 for the first attempt of a visit, plus one per retry.
	RetryIndex int
	// TurnsUsed is the turns dispatched on this attempt so far.
	TurnsUsed int
	// Guard is what the run's guards read now, each read in a transaction
	// of its own. A store error in a read makes the reads after it find
	// nothing, and Simulate returns it once the decision is answered.
	Guard guard.Context
	// Stop ends the simulation once this decision is answered: the loop
	// ends before its next tick with the problem stopped.
	Stop func()
}

// The kinds of Answer that are not visits.
const (
	AnswerCheck  = "check"
	AnswerAction = "action"
	AnswerPoll   = "poll"
)

// Answer is how a decision goes: a visit for a turn or a gate, else a
// check's outcome, whether an action succeeds, whether a polled fact
// holds.
type Answer struct {
	// Kind is KindOutcome or KindEnding for a turn, KindResolve or
	// KindEnding ("timeout") for a gate, else AnswerCheck, AnswerAction or
	// AnswerPoll.
	Kind string
	// Visit is the visit for the visit kinds; its Kind is taken from Kind.
	Visit Visit
	// Outcome is a check's outcome.
	Outcome string
	// OK is whether an action succeeds.
	OK bool
	// Holds is whether the fact holds, for every poll of this opening.
	Holds bool
}

// live are the states of a stage run that is not over.
var live = []store.StageRunState{store.StateSubmitted, store.StateWorking, store.StateInputRequired}

// unbounded lists every row of a listing.
const unbounded = math.MaxInt

// Simulate runs script against the real engine: an in-memory store, a
// virtual clock and a harness whose turns answer as the script says. Time
// only moves when nothing is left to do now, straight to the next moment
// something is due, so a simulation never sleeps and two runs of one
// simulation give the same result.
//
// A definition with problems is an error, as is a default visit whose
// fields cannot be made minimal, an error of Options.Decide (returned as
// it is) or an answer of the wrong kind; any other error is the engine's
// or the store's.
func Simulate(ctx context.Context, l *format.Loaded, s *Script, o Options) (*Result, error) {
	r, _, err := simulate(ctx, l, s, o)
	return r, err
}

// simulate is Simulate, also handing back the simulation, so tests can
// read its store and harness.
func simulate(ctx context.Context, l *format.Loaded, s *Script, o Options) (*Result, *simulation, error) {
	switch {
	case l == nil || l.Def == nil:
		return nil, nil, errors.New("simulate: no definition")
	case s == nil:
		return nil, nil, errors.New("simulate: no script")
	case o.MaxSteps < 0:
		return nil, nil, fmt.Errorf("simulate: Options.MaxSteps must not be negative (%d)", o.MaxSteps)
	case len(l.Problems) > 0:
		return nil, nil, fmt.Errorf("definition %s has problems: %s", l.Def.ID, strings.Join(l.Problems, "; "))
	}
	maxSteps := o.MaxSteps
	if maxSteps == 0 {
		maxSteps = defaultMaxSteps
	}
	sim, err := newSimulation(l, s, o)
	if err != nil {
		return nil, nil, err
	}
	r, err := sim.run(ctx, maxSteps)
	return r, sim, err
}

// run plays the simulation on a ctx of its own, which an error met inside
// a host function ends: the engine then abandons the call, records
// nothing, and the error is what run returns.
func (s *simulation) run(ctx context.Context, maxSteps int) (*Result, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	s.ctx, s.cancel = ctx, cancel
	r, err := s.play(ctx, maxSteps)
	if failed := s.failure(); failed != nil {
		return nil, failed
	}
	return r, err
}

func (s *simulation) play(ctx context.Context, maxSteps int) (*Result, error) {
	runID, err := s.engine.StartRun(ctx, s.def.ID, s.script.Inputs, engine.StartOptions{Actor: Actor})
	if err != nil {
		return nil, err
	}
	s.runID = runID
	for steps := 0; ; steps++ {
		done, err := s.finished(ctx)
		if err != nil {
			return nil, err
		}
		if done {
			break
		}
		if s.stopped.Load() {
			s.problems = append(s.problems, "stopped: a decision ended the simulation")
			break
		}
		if steps >= maxSteps {
			s.problems = append(s.problems, fmt.Sprintf("max_steps: the run did not end within %d ticks", maxSteps))
			break
		}
		moved, err := s.step(ctx)
		if err != nil {
			return nil, err
		}
		if moved {
			continue
		}
		next, ok, err := s.nextWake(ctx)
		if err != nil {
			return nil, err
		}
		if !ok {
			s.problems = append(s.problems, "stalled: nothing is due and the run has not ended")
			break
		}
		s.clock.Set(next)
	}
	for _, p := range s.pending {
		waiting, err := s.stillWaiting(ctx, p)
		if err != nil {
			return nil, err
		}
		if !waiting {
			s.drop(p)
		}
	}
	if s.cancelAt != nil {
		ended, err := s.ended(ctx)
		if err != nil {
			return nil, err
		}
		if ended {
			s.notes = append(s.notes, "overtaken: cancel was due after the run had ended")
		}
	}
	return s.result(ctx)
}

// step cancels when due, ticks once, takes the new turns and gates and
// plays every entry due. It reports whether it wrote a transition or
// played an entry, so the next step runs at the same time.
func (s *simulation) step(ctx context.Context) (bool, error) {
	before, err := s.lastTransition(ctx)
	if err != nil {
		return false, err
	}
	// A cancel due now comes before the tick and any answer due now.
	if s.cancelAt != nil && !s.clock.Now().Before(*s.cancelAt) {
		s.cancelAt = nil
		ended, err := s.ended(ctx)
		if err != nil {
			return false, err
		}
		if !ended {
			if err := s.engine.Cancel(ctx, s.runID, Actor); err != nil {
				return false, err
			}
		}
	}
	if err := s.engine.Tick(ctx); err != nil {
		return false, err
	}
	if err := s.take(ctx); err != nil {
		return false, err
	}
	played, err := s.playDue(ctx)
	if err != nil || played {
		return played, err
	}
	after, err := s.lastTransition(ctx)
	return after != before, err
}

// pending is a scripted answer waiting for its time: a turn's entry
// (adapterRunID set) or a gate's. answering marks the answer to an asks
// entry's question, which the turn waits on.
type pending struct {
	dueAt        time.Time
	stageRunID   string
	stage        string
	adapterRunID string
	token        string
	visit        visit
	answering    bool
}

func (p pending) gate() bool { return p.adapterRunID == "" }

// take gives each turn started and each operator gate opened since the
// last step its next entry.
func (s *simulation) take(ctx context.Context) error {
	now := s.clock.Now()
	var rows []store.StageRun
	if err := s.read(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		rows, err = tx.ListStageRuns(ctx, store.StageRunFilter{RunID: s.runID, States: live, Limit: unbounded})
		return err
	}); err != nil {
		return err
	}
	turns := s.harness.newTurns()
	for _, turn := range turns[min(s.turnsTaken, len(turns)):] {
		i := slices.IndexFunc(rows, func(r store.StageRun) bool { return r.AdapterRunID == turn.runID })
		if i < 0 {
			continue
		}
		token, ok := brief.TokenFromMessage(turn.message)
		if !ok {
			return errors.New("a turn's message carries no token")
		}
		if err := s.nextEntry(ctx, rows[i], turn.runID, token, now); err != nil {
			return err
		}
	}
	s.turnsTaken = len(turns)
	for _, row := range rows {
		// A turn waiting on a person is input_required too, and is no gate.
		if row.State != store.StateInputRequired || row.AdapterRunID != "" || s.gatesTaken[row.ID] {
			continue
		}
		s.gatesTaken[row.ID] = true
		v, err := s.visitOf(ctx, row)
		if err != nil {
			return err
		}
		// A gate scripted to time out is never answered.
		if v.Kind != KindResolve {
			continue
		}
		s.pending = append(s.pending, pending{dueAt: now.Add(v.After), stageRunID: row.ID, stage: row.Stage, visit: v})
	}
	return nil
}

// nextEntry gives the turn adapterRunID of the stage run row its next
// entry, due at now plus the entry's after. A turn scripted to time out
// is left running until its deadline.
func (s *simulation) nextEntry(ctx context.Context, row store.StageRun, adapterRunID, token string, now time.Time) error {
	v, err := s.visitOf(ctx, row)
	if err != nil {
		return err
	}
	if v.Kind == KindEnding && v.Ending == "timeout" {
		return nil
	}
	s.pending = append(s.pending, pending{
		dueAt: now.Add(v.After), stageRunID: row.ID, stage: row.Stage,
		adapterRunID: adapterRunID, token: token, visit: v,
	})
	return nil
}

// playDue plays every scripted answer that is due, earliest first (ties in
// the order they were taken). One whose stage run the run has moved past
// is dropped with a note. It reports whether any was played.
func (s *simulation) playDue(ctx context.Context) (bool, error) {
	now := s.clock.Now()
	var due, later []pending
	for _, p := range s.pending {
		if p.dueAt.After(now) {
			later = append(later, p)
		} else {
			due = append(due, p)
		}
	}
	slices.SortStableFunc(due, func(a, b pending) int { return a.dueAt.Compare(b.dueAt) })
	s.pending = later
	played := false
	for _, p := range due {
		waiting, err := s.stillWaiting(ctx, p)
		if err != nil {
			return false, err
		}
		if !waiting {
			s.drop(p)
			continue
		}
		played = true
		switch {
		case p.gate():
			err = s.engine.ResolveGate(ctx, engine.GateAnswer{StageRunID: p.stageRunID, Outcome: p.visit.Outcome, By: Actor})
		case p.answering:
			err = s.answerQuestion(ctx, p)
		default:
			err = s.answer(ctx, p)
		}
		if err != nil {
			return false, err
		}
	}
	return played, nil
}

// drop notes a scripted answer the run moved past before it was due.
func (s *simulation) drop(p pending) {
	var what string
	switch v := p.visit; {
	case p.answering:
		what = "answer " + v.Answer.Text
	case v.Kind == KindAsks:
		what = "asks"
	case v.Kind == KindResolve:
		what = "resolve " + v.Outcome
	case v.Kind == KindOutcome:
		what = "outcome " + v.Outcome
	case v.Kind == KindProgress:
		what = "progress"
	default:
		what = "ending " + v.Ending
	}
	s.notes = append(s.notes, "overtaken: "+p.stage+": "+what+" was due after the stage run had moved on")
}

// stillWaiting reports whether the stage run a scripted answer is for
// still waits for it.
func (s *simulation) stillWaiting(ctx context.Context, p pending) (bool, error) {
	var sr store.StageRun
	var ok bool
	err := s.read(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		sr, ok, err = tx.StageRun(ctx, p.stageRunID)
		return err
	})
	switch {
	case err != nil || !ok:
		return false, err
	case p.gate():
		return sr.State == store.StateInputRequired, nil
	case p.answering:
		return sr.State == store.StateInputRequired && sr.AdapterRunID == p.adapterRunID, nil
	}
	return sr.State == store.StateWorking && sr.AdapterRunID == p.adapterRunID, nil
}
