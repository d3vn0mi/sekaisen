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
// fields cannot be made minimal; any other error is the engine's.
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
	sim, err := newSimulation(l, s)
	if err != nil {
		return nil, nil, err
	}
	r, err := sim.run(ctx, maxSteps)
	return r, sim, err
}

func (s *simulation) run(ctx context.Context, maxSteps int) (*Result, error) {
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
// (adapterRunID set) or a gate's.
type pending struct {
	dueAt        time.Time
	stageRunID   string
	stage        string
	adapterRunID string
	token        string
	visit        visit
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
		row := rows[i]
		v, err := s.visitOf(ctx, row.Stage)
		if err != nil {
			return err
		}
		// A turn scripted to time out is left running until its deadline.
		if v.Kind == KindEnding && v.Ending == "timeout" {
			continue
		}
		token, ok := brief.TokenFromMessage(turn.message)
		if !ok {
			return errors.New("a turn's message carries no token")
		}
		s.pending = append(s.pending, pending{
			dueAt: now.Add(v.After), stageRunID: row.ID, stage: row.Stage,
			adapterRunID: turn.runID, token: token, visit: v,
		})
	}
	s.turnsTaken = len(turns)
	for _, row := range rows {
		if row.State != store.StateInputRequired || s.gatesTaken[row.ID] {
			continue
		}
		s.gatesTaken[row.ID] = true
		v, err := s.visitOf(ctx, row.Stage)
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
		if p.gate() {
			err = s.engine.ResolveGate(ctx, engine.GateAnswer{StageRunID: p.stageRunID, Outcome: p.visit.Outcome, By: Actor})
		} else {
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
	switch v := p.visit; v.Kind {
	case KindResolve:
		what = "resolve " + v.Outcome
	case KindOutcome:
		what = "outcome " + v.Outcome
	case KindProgress:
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
	}
	return sr.State == store.StateWorking && sr.AdapterRunID == p.adapterRunID, nil
}
