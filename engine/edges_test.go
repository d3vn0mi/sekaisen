package engine

import (
	"context"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store"
)

// write changes a row past the engine, as another writer would.
func write(t *testing.T, st store.Store, body func(ctx context.Context, tx store.Tx) error) {
	t.Helper()
	if err := st.InTx(context.Background(), body); err != nil {
		t.Fatal(err)
	}
}

// A host function's answer is dropped when its run ended, or its gate was
// resolved, while it ran; a gate resolved under its stage run stops waking
// it.
func TestHostResultDropped(t *testing.T) {
	var r *rig
	var runID string
	r = newRig(t, flowSrc("c", checkReady), func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.ready", func(context.Context, host.StageCtx) (string, error) {
			write(t, r.st, func(ctx context.Context, tx store.Tx) error {
				run, _, _ := tx.Run(ctx, runID)
				run.Status = store.RunFailed
				_, err := tx.UpdateRun(ctx, &run)
				return err
			})
			return "yes", nil
		})
	})
	runID = r.start(t, "flow", nil)
	r.tick(t)
	if got := r.find(t, runID, "host_result_dropped"); got != `submitted>submitted engine  {"check":"demo.ready","reason":"the run is failed"}` {
		t.Errorf("run ended: %s", got)
	}

	var p *rig
	p = newRig(t, heldSrc("poll: { fact: demo.ready, every: 1m }, timeout: 1h, "+goOutcome), func(reg *host.Registry) {
		_ = reg.RegisterFact("demo.ready", func(_ context.Context, sc host.StageCtx) (bool, error) {
			write(t, p.st, func(ctx context.Context, tx store.Tx) error {
				sr, _, _ := tx.LiveStageRun(ctx, sc.RunID)
				g, _, _ := tx.Gate(ctx, sr.ID)
				g.ResolvedBy = "elsewhere"
				return tx.PutGate(ctx, g)
			})
			return true, nil
		})
	})
	runID = p.start(t, "held", nil)
	p.tick(t)
	if got := p.find(t, runID, "host_result_dropped"); got != `working>working engine  {"fact":"demo.ready","reason":"the gate is no longer open"}` {
		t.Errorf("gate resolved: %s", got)
	}
	live := p.live(t, runID)
	if live.WakeAt.IsZero() {
		t.Fatal("the gate stopped waking before the tick saw it resolved")
	}
	p.tick(t)
	if live = p.live(t, runID); !live.WakeAt.IsZero() || live.State != store.StateWorking {
		t.Errorf("a resolved gate's row: %+v", live)
	}
}

// A poll gate's reminder is a transition only: nobody is told.
func TestPollGateReminder(t *testing.T) {
	r := newRig(t, heldSrc("poll: { fact: demo.ready, every: 1h }, timeout: 1h, on_timeout: { remind: 2h }, "+goOutcome),
		func(reg *host.Registry) {
			_ = reg.RegisterFact("demo.ready", func(context.Context, host.StageCtx) (bool, error) { return false, nil })
		})
	events := watchGates(r)
	id := r.start(t, "held", nil)
	r.tick(t)
	r.advance(t, time.Hour)
	r.tick(t)
	if got := r.find(t, id, "gate_reminder"); got != "working>working engine  {\"nextReminderAt\":"+msText(t0.Add(3*time.Hour))+"}" {
		t.Errorf("reminder: %s", got)
	}
	if got := events.rec.got(); len(got) != 0 {
		t.Errorf("events: %+v", got)
	}
	if g := r.gate(t, r.live(t, id).ID); !g.PollAt.Equal(t0.Add(2*time.Hour)) || !g.RemindAt.Equal(t0.Add(3*time.Hour)) {
		t.Errorf("gate: %+v", g)
	}
}

// A stage run the tick finds due but cannot run is rejected.
func TestStageTheTickDoesNotRun(t *testing.T) {
	r := newRig(t, cancellableSrc("draft", "undo"), nil)
	id := r.start(t, "flow", nil)
	write(t, r.st, func(ctx context.Context, tx store.Tx) error {
		sr, _, _ := tx.LiveStageRun(ctx, id)
		sr.WakeAt = t0
		_, err := tx.UpdateStageRun(ctx, &sr)
		return err
	})
	r.tick(t)
	if got := r.find(t, id, "stage_rejected"); got != `submitted>rejected engine  {"reason":"stage draft is not one the tick runs (agent)"}` {
		t.Errorf("rejected: %s", got)
	}
	if got := lastLog(t, r.st, id); got != `stage_rejected working>failed engine {"stage":"draft","reason":"stage draft is not one the tick runs (agent)"}` {
		t.Errorf("run: %s", got)
	}
}

// An action exhausted with nowhere to go fails the run.
func TestExhaustedWithoutFailedEnd(t *testing.T) {
	r := newRig(t, "format: 1\nid: flow\nversion: 1\nstart: a\nstages:\n"+
		"  a: { type: action, action: demo.notify, next: done }\n  done: { type: end, status: completed }\n",
		func(reg *host.Registry) {
			_ = reg.RegisterAction("demo.notify", func(context.Context, host.StageCtx, string) error { return context.Canceled })
		})
	id := r.start(t, "flow", nil)
	r.tick(t)
	if got := r.find(t, id, "turn_error"); got != `submitted>failed engine  {"action":"demo.notify","error":"context canceled","exhausted":true,"next":null}` {
		t.Errorf("turn_error: %s", got)
	}
	if got := lastLog(t, r.st, id); got != `exhausted_no_failed_end working>failed engine {"stage":"a"}` {
		t.Errorf("run: %s", got)
	}
}
