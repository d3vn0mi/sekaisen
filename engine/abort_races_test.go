package engine

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// pendingAborts is a rig on a faultStore with two canceled runs whose
// turns fr_1 and fr_2 wait in the store to be aborted, fr_1 due a second
// before fr_2. It returns the runs and their stage runs.
func pendingAborts(t *testing.T) (*rig, *faultStore, []string, []string) {
	t.Helper()
	f := &faultStore{Store: memstore.New()}
	r := newRig(t, cancellableSrc("draft", "undo"), undoing(nil), func(o *Options) { o.Store = f })
	r.st = f
	var runs, srs []string
	for i, adapterRunID := range []string{"fr_1", "fr_2"} {
		id := r.start(t, "flow", nil)
		r.dispatched(t, id, adapterRunID)
		srs = append(srs, r.live(t, id).ID)
		runs = append(runs, id)
		if i > 0 {
			r.advance(t, time.Second)
		}
		cancel(t, r.engine(t, blind()), id, "operator:a")
	}
	return r, f, runs, srs
}

// settled counts the run's abort_settled transitions.
func settled(t *testing.T, r *rig, runID string) int {
	t.Helper()
	_, _, ts := snapshot(t, r.st, runID)
	n := 0
	for _, tr := range ts {
		if tr.Event == "abort_settled" {
			n++
		}
	}
	return n
}

// An abort whose settle loses its compare-and-set, as it does when another
// engine settled the same abort first or wrote its stage run in between,
// is read again on a later pass. The pass goes on to the aborts after it,
// nothing is reported, and neither Reconcile, Tick nor Run stops on it.
func TestAbortSettleLostRace(t *testing.T) {
	t.Run("Reconcile", func(t *testing.T) {
		r, f, runs, srs := pendingAborts(t)
		f.set(func(f *faultStore) { f.loseStageRunID = srs[0] })
		h := fakeharness.New()
		e := r.restarted(t, h)
		if err := e.Reconcile(context.Background()); err != nil {
			t.Fatalf("Reconcile stopped on a lost race: %v", err)
		}
		if errs := r.errs.got(); len(errs) != 0 {
			t.Errorf("reported: %q", errs)
		}
		if got := h.Aborted(); !reflect.DeepEqual(got, []string{"fr_1", "fr_2"}) {
			t.Errorf("aborted %v", got)
		}
		if a, b := r.rows(t, runs[0])[0], r.rows(t, runs[1])[0]; a.AbortRunID != "fr_1" || b.AbortRunID != "" {
			t.Errorf("after the pass: fr_1 %q, fr_2 %q", a.AbortRunID, b.AbortRunID)
		}
		tick(t, e)
		if row := r.rows(t, runs[0])[0]; row.AbortRunID != "" || settled(t, r, runs[0]) != 1 || settled(t, r, runs[1]) != 1 {
			t.Errorf("the next pass: row %+v, settled %d and %d", row, settled(t, r, runs[0]), settled(t, r, runs[1]))
		}
		if errs := r.errs.got(); len(errs) != 0 {
			t.Errorf("reported: %q", errs)
		}
	})

	t.Run("Tick", func(t *testing.T) {
		r, f, runs, srs := pendingAborts(t)
		h := fakeharness.New()
		e := r.restarted(t, h)
		reconcile(t, e)
		// Reconciliation settled both; ask them again from a tick, fr_1 first.
		now := instant(r.clock.Now())
		edit(t, r.st, srs[0], func(sr *store.StageRun) { requestAbort(sr, "fr_1", now.Add(-time.Second)) })
		edit(t, r.st, srs[1], func(sr *store.StageRun) { requestAbort(sr, "fr_2", now) })
		f.set(func(f *faultStore) { f.loseStageRunID = srs[0] })
		if err := e.Tick(context.Background()); err != nil {
			t.Fatalf("Tick returned a lost race: %v", err)
		}
		if errs := r.errs.got(); len(errs) != 0 {
			t.Errorf("reported: %q", errs)
		}
		if a, b := r.rows(t, runs[0])[0], r.rows(t, runs[1])[0]; a.AbortRunID != "fr_1" || b.AbortRunID != "" {
			t.Errorf("after the pass: fr_1 %q, fr_2 %q", a.AbortRunID, b.AbortRunID)
		}
	})

	t.Run("Run", func(t *testing.T) {
		r, f, runs, srs := pendingAborts(t)
		f.set(func(f *faultStore) { f.loseStageRunID = srs[0] })
		h := fakeharness.New()
		e := r.restarted(t, h, func(o *Options) { o.TickInterval = 5 * time.Millisecond })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ran := make(chan error, 1)
		go func() { ran <- e.Run(ctx) }()
		deadline := time.Now().Add(10 * time.Second)
		for r.rows(t, runs[0])[0].AbortRunID != "" || r.rows(t, runs[1])[0].AbortRunID != "" {
			select {
			case err := <-ran:
				t.Fatalf("Run stopped on a lost race: %v", err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("the aborts were never settled: aborted %v", h.Aborted())
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		if err := <-ran; err != nil {
			t.Errorf("Run = %v", err)
		}
		if errs := r.errs.got(); len(errs) != 0 {
			t.Errorf("reported: %q", errs)
		}
		if a, b := settled(t, r, runs[0]), settled(t, r, runs[1]); a != 1 || b != 1 {
			t.Errorf("settled %d and %d times", a, b)
		}
	})

	t.Run("a store error is reported and the pass goes on", func(t *testing.T) {
		r, f, runs, srs := pendingAborts(t)
		f.set(func(f *faultStore) { f.failStageRunID, f.failStageRun = srs[0], errors.New("store down") })
		h := fakeharness.New()
		e := r.restarted(t, h)
		if err := e.Reconcile(context.Background()); err != nil {
			t.Fatalf("Reconcile stopped on one abort's store error: %v", err)
		}
		if n := reports(r, "store down"); n != 1 {
			t.Errorf("reported: %q", r.errs.got())
		}
		if a, b := r.rows(t, runs[0])[0], r.rows(t, runs[1])[0]; a.AbortRunID != "fr_1" || b.AbortRunID != "" {
			t.Errorf("after the pass: fr_1 %q, fr_2 %q", a.AbortRunID, b.AbortRunID)
		}
		tick(t, e)
		if row := r.rows(t, runs[0])[0]; row.AbortRunID != "" {
			t.Errorf("the next pass: %+v", row)
		}
	})
}
