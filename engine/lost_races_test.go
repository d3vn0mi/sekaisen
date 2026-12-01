package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/store"
)

// errStoreDown is a store error that is not a lost race.
var errStoreDown = errors.New("store down")

// errLostRace is a compare-and-set lost to another engine, as a store
// returns it.
var errLostRace = fmt.Errorf("%w: another engine wrote first", store.ErrConflict)

// noReports fails the test when the engine reported anything.
func noReports(t *testing.T, r *rig) {
	t.Helper()
	if errs := r.errs.got(); len(errs) != 0 {
		t.Errorf("a race lost in a tick was reported: %q", errs)
	}
}

// reportedOnce fails the test unless the store error was reported once.
func reportedOnce(t *testing.T, r *rig) {
	t.Helper()
	if n := reports(r, errStoreDown.Error()); n != 1 {
		t.Errorf("the store error was reported %d times: %q", n, r.errs.got())
	}
}

// A submitted agent stage run whose deadline passed times out in the agent
// pass. A timeout that loses its compare-and-set is read again on the next
// tick, not reported; one that meets a store error is reported.
func TestExpiredDispatchLostRace(t *testing.T) {
	expired := func(t *testing.T) (*rig, *faultStore, string, string) {
		t.Helper()
		r, f := faultRig(t, agentSrc(""), nil)
		id := r.start(t, "draft", map[string]any{"topic": "x"})
		srID := r.live(t, id).ID
		edit(t, r.st, srID, func(sr *store.StageRun) { sr.DeadlineAt = instant(r.clock.Now()) })
		return r, f, id, srID
	}
	timedOut := func(t *testing.T, r *rig, id string) bool {
		t.Helper()
		for _, ev := range r.events(t, id) {
			if ev == "timeout" {
				return true
			}
		}
		return false
	}

	t.Run("a lost race", func(t *testing.T) {
		r, f, id, srID := expired(t)
		f.set(func(f *faultStore) { f.loseStageRunID = srID })
		r.tick(t)
		noReports(t, r)
		if timedOut(t, r, id) {
			t.Fatalf("the lost timeout was written: %v", r.events(t, id))
		}
		r.tick(t)
		noReports(t, r)
		if !timedOut(t, r, id) {
			t.Errorf("the next tick did not time it out: %v", r.events(t, id))
		}
		if calls := r.h.Calls(); len(calls) != 0 {
			t.Errorf("an expired stage run was dispatched: %+v", calls)
		}
	})

	t.Run("a store error", func(t *testing.T) {
		r, f, id, srID := expired(t)
		f.set(func(f *faultStore) { f.failStageRunID, f.failStageRun = srID, errStoreDown })
		r.tick(t)
		reportedOnce(t, r)
		if timedOut(t, r, id) {
			t.Fatalf("the failed timeout was written: %v", r.events(t, id))
		}
	})
}

// An admitted stage run whose dispatch loses its compare-and-set is
// dispatched on the next tick, once, and nothing is reported; one whose
// dispatch meets a store error is reported.
func TestAdmittedDispatchLostRace(t *testing.T) {
	t.Run("a lost race", func(t *testing.T) {
		r, f := faultRig(t, agentSrc(""), nil)
		id := r.start(t, "draft", map[string]any{"topic": "x"})
		srID := r.live(t, id).ID
		f.set(func(f *faultStore) { f.loseStageRunID = srID })
		r.tick(t)
		noReports(t, r)
		if sr := r.live(t, id); sr.State != store.StateSubmitted {
			t.Fatalf("the lost dispatch was written: %+v", sr)
		}
		r.tick(t)
		noReports(t, r)
		if calls := r.h.Calls(); len(calls) != 1 || calls[0].IdempotencyKey != id+":draft:1" {
			t.Errorf("calls: %+v", calls)
		}
		if sr := r.live(t, id); sr.State != store.StateWorking {
			t.Errorf("the next tick did not dispatch it: %+v", sr)
		}
	})

	t.Run("a store error", func(t *testing.T) {
		r, f := faultRig(t, agentSrc(""), nil)
		id := r.start(t, "draft", map[string]any{"topic": "x"})
		srID := r.live(t, id).ID
		f.set(func(f *faultStore) { f.failStageRunID, f.failStageRun = srID, errStoreDown })
		r.tick(t)
		reportedOnce(t, r)
		if sr := r.live(t, id); sr.State != store.StateSubmitted {
			t.Errorf("the failed dispatch was written: %+v", sr)
		}
	})
}

// A turn the harness reports ended is recorded by the first pass. A record
// that loses its compare-and-set is read again on the next tick, not
// reported; one that meets a store error is reported.
func TestObservedTurnLostRace(t *testing.T) {
	ended := func(t *testing.T) (*rig, *faultStore, string, string) {
		t.Helper()
		r, f := faultRig(t, agentSrc(""), nil)
		id := r.start(t, "draft", map[string]any{"topic": "x"})
		r.dispatched(t, id, "fr_1")
		r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
		return r, f, id, r.live(t, id).ID
	}

	t.Run("a lost race", func(t *testing.T) {
		r, f, id, srID := ended(t)
		f.set(func(f *faultStore) { f.loseStageRunID = srID })
		r.tick(t)
		noReports(t, r)
		if sr := readStageRun(t, r.st, srID); sr.State != store.StateWorking {
			t.Fatalf("the lost record was written: %+v", sr)
		}
		r.tick(t)
		noReports(t, r)
		if sr := readStageRun(t, r.st, srID); sr.State == store.StateWorking || sr.Ending != store.EndingNoResult {
			t.Errorf("the next tick did not record the end: %+v; log %v", sr, r.events(t, id))
		}
	})

	t.Run("a store error", func(t *testing.T) {
		r, f, _, srID := ended(t)
		f.set(func(f *faultStore) { f.failStageRunID, f.failStageRun = srID, errStoreDown })
		r.tick(t)
		reportedOnce(t, r)
		if sr := readStageRun(t, r.st, srID); sr.State != store.StateWorking {
			t.Errorf("the failed record was written: %+v", sr)
		}
	})
}

// The agent pass whose own read of the work loses a race leaves the work
// to the next tick, and Tick goes on to the aborts; a store error there is
// reported.
func TestAgentPassLostRace(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		report func(t *testing.T, r *rig)
	}{
		{"a lost race", errLostRace, noReports},
		{"a store error", errStoreDown, reportedOnce},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, f := faultRig(t, agentSrc(""), nil)
			id := r.start(t, "draft", map[string]any{"topic": "x"})
			f.set(func(f *faultStore) { f.dispatchableErr = c.err })
			r.tick(t)
			c.report(t, r)
			if calls := r.h.Calls(); len(calls) != 0 || f.listFailures != 1 {
				t.Fatalf("calls %+v, %d listings failed", calls, f.listFailures)
			}
			f.set(func(f *faultStore) { f.dispatchableErr = nil })
			r.tick(t)
			if calls := r.h.Calls(); len(calls) != 1 || calls[0].IdempotencyKey != id+":draft:1" {
				t.Errorf("the next tick: calls %+v", calls)
			}
		})
	}
}

// A tick that Run runs and that returns a lost race is not reported, and
// Run ticks on; one that returns a store error is reported, every time.
func TestRunTickLostRace(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want func(failed, reported int) bool
	}{
		{"a lost race", errLostRace, func(_, reported int) bool { return reported == 0 }},
		{"a store error", errStoreDown, func(failed, reported int) bool { return reported >= 2 && reported <= failed }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, f := faultRig(t, agentSrc(""), nil, func(o *Options) { o.TickInterval = 5 * time.Millisecond })
			// Reconciliation lists no turns in flight, so only the ticks fail.
			f.set(func(f *faultStore) { f.inFlightErr = c.err })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ran := make(chan error, 1)
			go func() { ran <- r.e.Run(ctx) }()
			failed := func() int {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.listFailures
			}
			deadline := time.Now().Add(10 * time.Second)
			for failed() < 3 {
				select {
				case err := <-ran:
					t.Fatalf("Run stopped: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatalf("Run ticked %d times", failed())
				}
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
			if err := <-ran; err != nil {
				t.Errorf("Run = %v", err)
			}
			reported := reports(r, c.err.Error())
			if n, all := failed(), len(r.errs.got()); !c.want(n, reported) || all != reported {
				t.Errorf("%d ticks failed, %d reported: %q", n, reported, r.errs.got())
			}
		})
	}
}

// A stage the tick runs itself whose write meets a store error is
// reported, and the next tick runs it again; a lost race there is held by
// TestStaleRunConflictsEverywhere.
func TestStagePassStoreError(t *testing.T) {
	r, f := faultRig(t, flowSrc("c", checkReady), nil)
	id := r.start(t, "flow", nil)
	srID := r.live(t, id).ID
	f.set(func(f *faultStore) { f.failStageRunID, f.failStageRun = srID, errStoreDown })
	r.tick(t)
	reportedOnce(t, r)
	if run := r.run(t, id); run.Status != store.RunWorking {
		t.Fatalf("the failed write ended the run: %+v", run)
	}
	r.tick(t)
	if run := r.run(t, id); run.Status != store.RunFailed {
		t.Errorf("the next tick did not run the stage: %+v", run)
	}
}
