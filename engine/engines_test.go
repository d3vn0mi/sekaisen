package engine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// Two engines on one store, as several engine processes share one
// database: each must leave the other's work standing.

// Engine B ticks while engine A's StartTurn is in flight, with a clock
// ahead of A's by more than a lease, so A's lease has lapsed by B's clock:
// both dispatch the same stage run under the same turn key and the harness
// hands both the same turn. B records it first; A's record finds it
// already recorded and leaves it: the turn is not aborted and no retry or
// turn is spent.
func TestDispatchTwoEngines(t *testing.T) {
	// ahead is B's clock, a lease and a minute ahead of A's.
	ahead := func(o *Options) { o.Clock = NewManualClock(t0.Add(leaseCalls*DefaultCallTimeout + time.Minute)) }
	r := newRig(t, agentSrc(""), nil)
	b := r.engine(t, r.h, ahead)
	var once atomic.Bool
	r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
		if once.CompareAndSwap(false, true) {
			if err := b.Tick(context.Background()); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	id := r.start(t, "draft", map[string]any{"topic": "x"})
	r.tick(t)
	if got := r.h.Aborted(); len(got) > 0 {
		t.Errorf("the live turn was aborted: %v (events %v)", got, r.events(t, id))
	}
	if got, want := r.events(t, id), []string{"run_created", "stage_submitted", "turn_started"}; !reflect.DeepEqual(got, want) {
		t.Errorf("events %v, want %v", got, want)
	}
	rows := r.rows(t, id)
	if len(rows) != 1 {
		t.Fatalf("rows: %+v", rows)
	}
	if sr := rows[0]; sr.State != store.StateWorking || sr.AdapterRunID != "fr_1" || sr.TurnsUsed != 1 ||
		sr.DispatchSeq != 1 || sr.AbortRunID != "" {
		t.Errorf("row: %+v", sr)
	}
	if calls := r.h.Calls(); len(calls) != 2 || calls[0].IdempotencyKey != calls[1].IdempotencyKey {
		t.Errorf("calls: %+v", calls)
	}
	if errs := r.errs.got(); len(errs) != 0 {
		t.Errorf("reported: %q", errs)
	}

	// The agent completed the turn B recorded before A's record: the turn
	// is not counted twice.
	r = newRig(t, agentSrc(""), nil)
	b = r.engine(t, r.h, ahead)
	once.Store(false)
	r.h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
		if once.CompareAndSwap(false, true) {
			if err := b.Tick(context.Background()); err != nil {
				t.Error(err)
			}
			runID, _, _ := strings.Cut(p.IdempotencyKey, ":")
			sr := r.rows(t, runID)[0]
			edit(t, r.st, sr.ID, func(sr *store.StageRun) { sr.State, sr.Outcome = store.StateCompleted, "drafted" })
		}
		return nil
	})
	id = r.start(t, "draft", map[string]any{"topic": "x"})
	r.tick(t)
	if sr := r.rows(t, id)[0]; sr.State != store.StateCompleted || sr.TurnsUsed != 1 || sr.AbortRunID != "" || len(r.h.Aborted()) > 0 {
		t.Errorf("completed row: %+v, aborted %v", sr, r.h.Aborted())
	}

	// The turn B recorded ended and was continued: the row is submitted
	// again for its next turn, and A's record does not take the ended turn.
	r = newRig(t, agentSrc(""), nil)
	b = r.engine(t, r.h, ahead)
	once.Store(false)
	r.h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
		if once.CompareAndSwap(false, true) {
			if err := b.Tick(context.Background()); err != nil {
				t.Error(err)
			}
			runID, _, _ := strings.Cut(p.IdempotencyKey, ":")
			sr := r.rows(t, runID)[0]
			edit(t, r.st, sr.ID, func(sr *store.StageRun) { sr.State, sr.DispatchedAt = store.StateSubmitted, time.Time{} })
		}
		return nil
	})
	id = r.start(t, "draft", map[string]any{"topic": "x"})
	r.tick(t)
	if sr := r.rows(t, id)[0]; sr.State != store.StateSubmitted || sr.TurnsUsed != 1 || sr.AbortRunID != "" || len(r.h.Aborted()) > 0 {
		t.Errorf("continued row: %+v, aborted %v", sr, r.h.Aborted())
	}
}

// faultRig is a rig whose store is a faultStore over a new memstore.
func faultRig(t *testing.T, src string, setup func(reg *host.Registry), opts ...func(o *Options)) (*rig, *faultStore) {
	t.Helper()
	f := &faultStore{Store: memstore.New()}
	r := newRig(t, src, setup, append([]func(o *Options){func(o *Options) { o.Store = f }}, opts...)...)
	r.st = f
	return r, f
}

// A body that decided from a run it read before another transaction
// committed a change to it (a completion that moved the run on) loses:
// the run's write compares against the version the body read, not only
// its status, so a cancel cannot write back the stage it first saw.
func TestStaleRunConflicts(t *testing.T) {
	r, f := faultRig(t, cancellableSrc("draft", "undo"), undoing(func(context.Context, host.StageCtx, string) error { return nil }))
	id := r.start(t, "flow", map[string]any{"topic": "x"})
	stale := r.run(t, id)
	mustComplete(t, r.e, id, "drafted", "", "publish")
	run, srs, ts := snapshot(t, r.st, id)

	f.set(func(f *faultStore) { f.staleRuns = map[string]store.Run{id: stale} })
	err := r.e.commit(context.Background(), func(c *txc) error {
		_, err := c.cancelRun(id, "op", "")
		return err
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("cancel on a stale run: %v", err)
	}
	if run2, srs2, ts2 := snapshot(t, r.st, id); !reflect.DeepEqual(run2, run) || !reflect.DeepEqual(srs2, srs) || !reflect.DeepEqual(ts2, ts) {
		t.Errorf("a write survived: run %+v", run2)
	}
}

// The other bodies that write the run on what they read of it: resolving
// a gate (which sets the run's status) and rejecting a stage run (which
// fails the run) lose the same way on a run read before another write.
func TestStaleRunConflictsEverywhere(t *testing.T) {
	older := func(run store.Run) store.Run { run.Version--; return run }

	r, f := faultRig(t, cancellableSrc("draft", "undo"), undoing(func(context.Context, host.StageCtx, string) error { return nil }))
	id := r.start(t, "flow", map[string]any{"topic": "x"})
	mustComplete(t, r.e, id, "drafted", "", "publish")
	r.tick(t)
	gate := r.live(t, id)
	before, _, ts := snapshot(t, r.st, id)
	f.set(func(f *faultStore) { f.staleRuns = map[string]store.Run{id: older(before)} })
	err := r.e.commit(context.Background(), func(c *txc) error {
		return c.resolveGate(GateAnswer{StageRunID: gate.ID, Outcome: "approve", By: "op"})
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Errorf("resolving on a stale run: %v", err)
	}
	if run, _, ts2 := snapshot(t, r.st, id); !reflect.DeepEqual(run, before) || len(ts2) != len(ts) {
		t.Errorf("a write survived: run %+v", run)
	}

	r, f = faultRig(t, flowSrc("c", checkReady), nil)
	id = r.start(t, "flow", nil)
	before = r.run(t, id)
	f.set(func(f *faultStore) { f.staleRuns = map[string]store.Run{id: older(before)} })
	r.tick(t)
	if errs := r.errs.got(); len(errs) != 0 {
		t.Errorf("a race lost in a tick was reported: %q", errs)
	}
	if run, srs, _ := snapshot(t, r.st, id); !reflect.DeepEqual(run, before) || srs[0].State != store.StateSubmitted {
		t.Errorf("a rejection on a stale run wrote: run %+v, stage run %+v", run, srs[0])
	}
	r.tick(t)
	if errs := r.errs.got(); len(errs) != 0 {
		t.Errorf("the next tick reported: %q", errs)
	}
	if run := r.run(t, id); run.Status != store.RunFailed {
		t.Errorf("the next tick read again: run %+v", run)
	}
}

// StartRun, Cancel and ResolveGate run their body again when it loses a
// compare-and-set to another transaction, up to three times more, then
// return the conflict.
func TestAPIRetriesConflicts(t *testing.T) {
	r, f := faultRig(t, cancellableSrc("draft", "undo"), undoing(func(context.Context, host.StageCtx, string) error { return nil }))
	lose := func(n int) { f.set(func(f *faultStore) { f.loseRuns = n }) }
	left := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.loseRuns
	}

	lose(5)
	if _, err := r.e.StartRun(context.Background(), "flow", map[string]any{"topic": "x"}, StartOptions{}); !errors.Is(err, store.ErrConflict) || left() != 1 {
		t.Errorf("StartRun past the retries: %v, %d losses left", err, left())
	}
	lose(3)
	id, err := r.e.StartRun(context.Background(), "flow", map[string]any{"topic": "x"}, StartOptions{})
	if err != nil || left() != 0 || r.run(t, id).CurrentStage != "draft" {
		t.Fatalf("StartRun within the retries: %v", err)
	}
	if evs := r.events(t, id); !reflect.DeepEqual(evs, []string{"run_created", "stage_submitted"}) {
		t.Errorf("events %v", evs)
	}

	mustComplete(t, r.e, id, "drafted", "", "publish")
	r.tick(t)
	gate := r.live(t, id)
	lose(5)
	if err := r.e.ResolveGate(context.Background(), GateAnswer{StageRunID: gate.ID, Outcome: "approve", By: "op"}); !errors.Is(err, store.ErrConflict) || left() != 1 {
		t.Errorf("ResolveGate past the retries: %v, %d losses left", err, left())
	}
	lose(3)
	if err := r.e.ResolveGate(context.Background(), GateAnswer{StageRunID: gate.ID, Outcome: "approve", By: "op"}); err != nil || left() != 0 {
		t.Errorf("ResolveGate within the retries: %v", err)
	}
	if run := r.run(t, id); run.Status != store.RunCompleted {
		t.Errorf("run %+v", run)
	}

	id = r.start(t, "flow", map[string]any{"topic": "y"})
	lose(5)
	if err := r.e.Cancel(context.Background(), id, "op"); !errors.Is(err, store.ErrConflict) || left() != 1 {
		t.Errorf("Cancel past the retries: %v, %d losses left", err, left())
	}
	lose(3)
	if err := r.e.Cancel(context.Background(), id, "op"); err != nil || left() != 0 {
		t.Errorf("Cancel within the retries: %v", err)
	}
	if run := r.run(t, id); run.Status != store.RunCanceled {
		t.Errorf("run %+v", run)
	}
	// A refusal is never run again.
	lose(0)
	if err := r.e.Cancel(context.Background(), id, "op"); !errors.Is(err, ErrRunEnded) {
		t.Errorf("Cancel of an ended run: %v", err)
	}
}

// schedulerFunc is a Scheduler from a function.
type schedulerFunc func(in AdmitInput) []Verdict

func (f schedulerFunc) Admit(in AdmitInput) []Verdict { return f(in) }

// A lost compare-and-set on one row of a tick's batched writes skips that
// row only: the rest of the pass still runs.
func TestBatchConflictSkipsTheRow(t *testing.T) {
	// The marks of the turns read when more are in flight than one pass
	// reads.
	r, f := faultRig(t, agentSrc(""), nil, admitAll)
	var first string
	for i := range tickBatch + 1 {
		id := r.start(t, "draft", map[string]any{"topic": "x"})
		r.dispatched(t, id, "fr_x")
		if i == 0 {
			first = r.live(t, id).ID
		}
	}
	waiting := r.start(t, "draft", map[string]any{"topic": "x"})
	f.set(func(f *faultStore) { f.loseStageRunID = first })
	if err := r.e.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if calls := r.h.Calls(); len(calls) != 1 || calls[0].IdempotencyKey != waiting+":draft:1" {
		t.Errorf("calls: %+v", calls)
	}
	if sr := readStageRun(t, r.st, first); !sr.ObservedAt.IsZero() {
		t.Errorf("the lost mark was written: %+v", sr)
	}

	// The waits a pass records before it dispatches what it admitted.
	var refused string
	r, f = faultRig(t, agentSrc(""), nil, func(o *Options) {
		o.Scheduler = schedulerFunc(func(in AdmitInput) []Verdict {
			out := make([]Verdict, len(in.Candidates))
			for i, c := range in.Candidates {
				out[i] = Verdict{StageRunID: c.StageRun.ID, Admit: c.StageRun.ID != refused, Reason: "not yet"}
			}
			return out
		})
	})
	a := r.start(t, "draft", map[string]any{"topic": "a"})
	b := r.start(t, "draft", map[string]any{"topic": "b"})
	refused = r.live(t, a).ID
	f.set(func(f *faultStore) { f.loseStageRunID = refused })
	r.tick(t)
	if calls := r.h.Calls(); len(calls) != 1 || calls[0].IdempotencyKey != b+":draft:1" {
		t.Errorf("calls: %+v", calls)
	}
	if errs := r.errs.got(); len(errs) != 0 {
		t.Errorf("reported: %q", errs)
	}
	r.tick(t)
	if sr := r.live(t, a); sr.WaitReason != "not yet" {
		t.Errorf("the next tick records the wait: %+v", sr)
	}
}

// A tick that read a poll gate open, then lost the race to a Cancel that
// resolved it, writes neither the reminder nor the gate back: its body
// compares the stage run it read, so the Cancel's resolution stands.
func TestGateWritesNeedTheStageRun(t *testing.T) {
	r, f := faultRig(t, heldSrc("poll: { fact: demo.ready, every: 1h }, timeout: 1h, "+goOutcome), func(reg *host.Registry) {
		_ = reg.RegisterFact("demo.ready", func(context.Context, host.StageCtx) (bool, error) { return false, nil })
	})
	id := r.start(t, "held", nil)
	r.tick(t)
	r.advance(t, time.Hour)
	sr := r.live(t, id)
	staleRun, staleGate := r.run(t, id), r.gate(t, sr.ID)
	cancel(t, r.e, id, "op")
	_, _, ts := snapshot(t, r.st, id)

	f.set(func(f *faultStore) {
		f.staleRuns = map[string]store.Run{id: staleRun}
		f.staleStageRuns = map[string]store.StageRun{sr.ID: sr}
		f.staleGates = map[string]store.Gate{sr.ID: staleGate}
	})
	err := r.e.commit(context.Background(), func(c *txc) error {
		_, err := c.stepStage(r.e.registered, sr)
		return err
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Errorf("a reminder and a poll on a stale gate: %v", err)
	}
	if g := r.gate(t, sr.ID); g.ResolvedBy != "canceled:op" {
		t.Errorf("the gate was written back: %+v", g)
	}
	if _, _, ts2 := snapshot(t, r.st, id); len(ts2) != len(ts) {
		t.Errorf("a transition was written: %v", r.events(t, id))
	}
}

// Two engines whose ticks overlap both call one action stage, under the
// same idempotency key, as the format promises a host that dedupes on
// it. The stage moves once; the result that comes second is dropped.
func TestActionTwoEngines(t *testing.T) {
	var keys []string
	var b *Engine
	r := newRig(t, flowSrc("a", "  a: { type: action, action: demo.notify, next: done }\n"), func(reg *host.Registry) {
		_ = reg.RegisterAction("demo.notify", func(_ context.Context, _ host.StageCtx, key string) error {
			keys = append(keys, key)
			if len(keys) == 1 {
				if err := b.Tick(context.Background()); err != nil {
					t.Error(err)
				}
			}
			return nil
		})
	})
	b = r.engine(t, r.h)
	id := r.start(t, "flow", nil)
	r.tick(t)
	if len(keys) != 2 || keys[0] != keys[1] || keys[0] != id+":a:1" {
		t.Errorf("keys %q", keys)
	}
	if got, want := r.events(t, id), []string{"run_created", "stage_submitted", "stage_completed", "run_ended", "host_result_dropped"}; !reflect.DeepEqual(got, want) {
		t.Errorf("events %v, want %v", got, want)
	}
	if got := r.find(t, id, "host_result_dropped"); got != `completed>completed engine  {"action":"demo.notify","reason":"the stage run is now completed"}` {
		t.Errorf("dropped: %s", got)
	}
	if run := r.run(t, id); run.Status != store.RunCompleted || len(r.rows(t, id)) != 1 {
		t.Errorf("run %+v", run)
	}
}
