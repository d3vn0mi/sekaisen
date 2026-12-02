package engine

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// faultLoopRig is a loopRig whose store is a faultStore over a new
// memstore.
func faultLoopRig(t *testing.T) (*rig, *faultStore) {
	t.Helper()
	f := &faultStore{Store: memstore.New()}
	r := loopRig(t, func(o *Options) { o.Store = f })
	r.st = f
	return r, f
}

// A start-up turn stays reconciliation's until the commit that records
// what became of it lands: a commit that loses a compare-and-set to
// another engine, or meets a store error, leaves it for the next pass,
// which records it under engine:reconcile as reconciliation would have.
func TestReconcileCommitFails(t *testing.T) {
	for _, c := range []struct {
		name   string
		fault  func(f *faultStore, id string)
		report string
	}{
		{"a lost compare-and-set", func(f *faultStore, id string) { f.loseStageRunID = id }, "changed during the transaction"},
		{"a store error", func(f *faultStore, id string) { f.failStageRunID, f.failStageRun = id, errors.New("store down") }, "store down"},
	} {
		t.Run(c.name+" leaves a lost turn to the next pass", func(t *testing.T) {
			r, f := faultLoopRig(t)
			id, _ := r.started(t)
			before := len(r.events(t, id))
			srID := r.rows(t, id)[0].ID
			f.set(func(f *faultStore) { c.fault(f, srID) })
			h := fakeharness.New()
			e := r.restarted(t, h)
			r.pastLag(t)
			reconcile(t, e)
			if n := reports(r, c.report); n != 1 {
				t.Errorf("reported: %q", r.errs.got())
			}
			if row := r.rows(t, id)[0]; row.State != store.StateWorking {
				t.Fatalf("row: %+v", row)
			}
			tick(t, e)
			rows := r.rows(t, id)
			if lost := rows[0]; lost.State != store.StateFailed || lost.Ending != store.EndingLost {
				t.Errorf("first attempt: %+v", lost)
			}
			if got := byActor(t, r, id, before); len(got) < 2 || !reflect.DeepEqual(got[:2], []string{"lost " + reconciled, "stage_submitted " + reconciled}) {
				t.Errorf("written: %q", got)
			}
			if run := r.run(t, id); run.Status != store.RunWorking {
				t.Errorf("run: %+v", run)
			}
			if calls := h.Calls(); len(calls) != 1 || calls[0].IdempotencyKey != id+":draft:2" {
				t.Errorf("calls: %+v", calls)
			}
		})
	}

	t.Run("an ended turn whose record loses is recorded under engine:reconcile", func(t *testing.T) {
		r, f := faultLoopRig(t)
		id, _ := r.started(t)
		before := len(r.events(t, id))
		srID := r.rows(t, id)[0].ID
		f.set(func(f *faultStore) { f.loseStageRunID = srID })
		h := fakeharness.New()
		h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK, Runtime: &adapter.Runtime{Provider: "p1", Model: "m1"}})
		e := r.restarted(t, h)
		reconcile(t, e)
		if len(r.events(t, id)) != before {
			t.Fatalf("wrote: %q", byActor(t, r, id, before))
		}
		tick(t, e)
		if got := byActor(t, r, id, before); len(got) == 0 || got[0] != "no_result "+reconciled {
			t.Errorf("written: %q", got)
		}
	})

	t.Run("a grace that ends on a lost commit times out under engine:reconcile", func(t *testing.T) {
		r, f := faultLoopRig(t)
		id, _ := r.started(t)
		r.advance(t, 30*time.Minute)
		h, down := fakeharness.New(), true
		unreachable(h, &down)
		e := r.restarted(t, h, func(o *Options) { o.CallTimeout = time.Second })
		r.advance(t, 10*time.Second+time.Millisecond)
		srID := r.rows(t, id)[0].ID
		f.set(func(f *faultStore) { f.loseStageRunID = srID })
		reconcile(t, e)
		if row := r.rows(t, id)[0]; row.State != store.StateWorking {
			t.Fatalf("row: %+v", row)
		}
		tick(t, e)
		if got := r.find(t, id, "timeout"); len(got) < len("working>failed "+reconciled) || got[:len("working>failed "+reconciled)] != "working>failed "+reconciled {
			t.Errorf("timeout: %s", got)
		}
	})
}
