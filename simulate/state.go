package simulate

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

// nextWake is the next moment after now when anything is due: an entry, a
// live stage run's wake time, deadline (unless a pause holds it) or abort
// backoff, a gate's reminder or poll, a pause's end, the cancel.
func (s *simulation) nextWake(ctx context.Context) (time.Time, bool, error) {
	now := s.clock.Now()
	kept := s.pending[:0]
	for _, p := range s.pending {
		waiting, err := s.stillWaiting(ctx, p)
		if err != nil {
			return time.Time{}, false, err
		}
		if waiting {
			kept = append(kept, p)
		} else {
			s.drop(p)
		}
	}
	s.pending = kept
	var times []time.Time
	for _, p := range s.pending {
		times = append(times, p.dueAt)
	}
	err := s.read(ctx, func(ctx context.Context, tx store.Tx) error {
		rows, err := tx.ListStageRuns(ctx, store.StageRunFilter{States: live, Limit: unbounded})
		if err != nil {
			return err
		}
		for _, row := range rows {
			times = append(times, row.WakeAt, row.AbortNextAt)
			// A pause holding the row stops its deadline; the pause's end
			// is a wake.
			if row.HeldSince.IsZero() {
				times = append(times, row.DeadlineAt)
			}
			gate, ok, err := tx.Gate(ctx, row.ID)
			if err != nil {
				return err
			}
			if ok {
				times = append(times, gate.RemindAt, gate.PollAt)
			}
		}
		limits, err := tx.Limits(ctx, now)
		for _, l := range limits {
			times = append(times, l.PausedUntil)
		}
		return err
	})
	if err != nil {
		return time.Time{}, false, err
	}
	if s.cancelAt != nil {
		times = append(times, *s.cancelAt)
	}
	var next time.Time
	for _, t := range times {
		if t.After(now) && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	return next, !next.IsZero(), nil
}

// read runs fn in a transaction of its own.
func (s *simulation) read(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return s.store.InTx(ctx, fn)
}

func (s *simulation) ended(ctx context.Context) (bool, error) {
	var run store.Run
	var ok bool
	err := s.read(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		run, ok, err = tx.Run(ctx, s.runID)
		return err
	})
	return ok && slices.Contains([]store.RunStatus{store.RunCompleted, store.RunFailed, store.RunCanceled}, run.Status), err
}

// finished reports whether the run has ended and nothing of it is left to
// run (a cancel action runs after its run has ended).
func (s *simulation) finished(ctx context.Context) (bool, error) {
	ended, err := s.ended(ctx)
	if err != nil || !ended {
		return false, err
	}
	var liveRow bool
	err = s.read(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		_, liveRow, err = tx.LiveStageRun(ctx, s.runID)
		return err
	})
	return !liveRow, err
}

// lastTransition is the id of the run's newest transition; 0 when none.
func (s *simulation) lastTransition(ctx context.Context) (int64, error) {
	var id int64
	err := s.read(ctx, func(ctx context.Context, tx store.Tx) error {
		ts, err := tx.Transitions(ctx, s.runID, 1)
		if len(ts) > 0 {
			id = ts[0].ID
		}
		return err
	})
	return id, err
}

func (s *simulation) result(ctx context.Context) (*Result, error) {
	r := &Result{Log: []LogLine{}, Problems: slices.Clone(s.problems), Notes: slices.Clone(s.notes)}
	err := s.read(ctx, func(ctx context.Context, tx store.Tx) error {
		run, ok, err := tx.Run(ctx, s.runID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("unknown run %s", s.runID)
		}
		ts, err := tx.Transitions(ctx, s.runID, 0)
		if err != nil {
			return err
		}
		stages := map[string]string{}
		for _, t := range ts {
			if t.StageRunID == "" {
				continue
			}
			if _, known := stages[t.StageRunID]; !known {
				sr, _, err := tx.StageRun(ctx, t.StageRunID)
				if err != nil {
					return err
				}
				stages[t.StageRunID] = sr.Stage
			}
		}
		stageOf := func(t store.Transition) string { return stages[t.StageRunID] }
		r.Status = run.Status
		for i, t := range ts {
			r.Log = append(r.Log, logLine(i+1, t, stageOf(t)))
			r.ReachedEnd = r.ReachedEnd || t.Event == "run_ended"
		}
		r.Coverage = CoverageOf(s.def, ts, stageOf)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if r.Problems == nil {
		r.Problems = []string{}
	}
	if r.Notes == nil {
		r.Notes = []string{}
	}
	r.Elapsed = s.clock.Now().Sub(Start)
	return r, nil
}
