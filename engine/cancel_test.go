package engine

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store"
)

// cancellableSrc is a one-agent pipeline whose on_cancel names onCancel,
// with the action stage undo running demo.undo.
func cancellableSrc(start, onCancel string) string {
	return `format: 1
id: flow
version: 1
start: ` + start + `
on_cancel: ` + onCancel + `
stages:
  draft: { type: agent, agent: drafter, brief: briefs/draft.md, outcomes: { drafted: { next: publish } } }
  publish: { type: gate, who: operator, timeout: 1h, outcomes: { approve: { next: done } } }
  undo: { type: action, action: demo.undo, next: failed, retry: { max: 3, on: [turn_error] } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
}

func undoing(fn host.ActionFunc) func(reg *host.Registry) {
	return func(reg *host.Registry) { _ = reg.RegisterAction("demo.undo", fn) }
}

func cancel(t *testing.T, e *Engine, runID, actor string) {
	t.Helper()
	if err := e.Cancel(context.Background(), runID, actor); err != nil {
		t.Fatal(err)
	}
}

func TestCancel(t *testing.T) {
	var keys []string
	r := newRig(t, cancellableSrc("draft", "undo"), undoing(func(_ context.Context, _ host.StageCtx, key string) error {
		keys = append(keys, key)
		return nil
	}))
	id := r.start(t, "flow", map[string]any{"topic": "x"})
	r.dispatched(t, id, "fr_1")
	draft := r.live(t, id)
	cancel(t, r.e, id, "api")
	if got := r.h.Aborted(); !reflect.DeepEqual(got, []string{"fr_1"}) {
		t.Errorf("aborted %v", got)
	}
	if row := readStageRun(t, r.st, draft.ID); row.State != store.StateCanceled || !row.DispatchedAt.IsZero() ||
		row.AbortRunID != "" || row.TokenHash != draft.TokenHash {
		t.Errorf("draft: %+v", row)
	}
	if got := r.find(t, id, "stage_canceled"); got != `working>canceled api  {"adapterRunId":"fr_1"}` {
		t.Errorf("stage: %s", got)
	}
	if got := r.find(t, id, "run_canceled"); got != `working>canceled api  {"stage":"draft"}` {
		t.Errorf("run: %s", got)
	}
	wantLog := []string{"run_created", "stage_submitted", "stage_canceled", "abort_requested", "run_canceled",
		"stage_submitted", "abort_settled"}
	if got := r.events(t, id); !reflect.DeepEqual(got, wantLog) {
		t.Errorf("log: %v", got)
	}
	if got := lastLog(t, r.st, id); got != `abort_settled canceled>canceled engine {"adapterRunId":"fr_1","aborted":true}` {
		t.Errorf("settled: %s", got)
	}
	r.tick(t)
	r.tick(t)
	if !reflect.DeepEqual(keys, []string{id + ":cancel"}) {
		t.Errorf("keys %v", keys)
	}
	undo := r.rows(t, id)[1]
	if undo.Stage != "undo" || undo.State != store.StateCompleted || undo.IdempotencyKey != id+":cancel" || !undo.WakeAt.IsZero() {
		t.Errorf("undo: %+v", undo)
	}
	if got := r.find(t, id, "stage_submitted"); got != ">submitted api  " {
		t.Errorf("start: %s", got)
	}
	_, _, ts := snapshot(t, r.st, id)
	if tr := ts[5]; tr.StageRunID != undo.ID || tr.Actor != "api" || string(tr.Detail) != `{"onCancel":true}` {
		t.Errorf("cancel action submitted: %+v", tr)
	}
	if got := r.find(t, id, "cancel_action_completed"); got != `submitted>completed engine  {"action":"demo.undo"}` {
		t.Errorf("completed: %s", got)
	}
	// The cancel action never moves the run on.
	if run := r.run(t, id); run.Status != store.RunCanceled || !run.EndedAt.Equal(t0) || run.CurrentStage != "draft" {
		t.Errorf("run: %+v", run)
	}
	err := r.e.Cancel(context.Background(), id, "api")
	if !errors.Is(err, ErrRunEnded) || err.Error() != "run "+id+" already ended (canceled)" {
		t.Errorf("twice: %v", err)
	}
	if len(keys) != 1 {
		t.Errorf("keys %v", keys)
	}
}

func TestCancelActionFails(t *testing.T) {
	calls := 0
	r := newRig(t, cancellableSrc("draft", "undo"), undoing(func(context.Context, host.StageCtx, string) error {
		calls++
		return errors.New("cannot close the PR")
	}))
	id := r.start(t, "flow", nil)
	cancel(t, r.e, id, "api")
	for range 3 {
		r.tick(t)
	}
	if calls != 1 {
		t.Errorf("%d calls", calls)
	}
	if undo := r.rows(t, id)[1]; undo.State != store.StateFailed || undo.Ending != store.EndingTurnError {
		t.Errorf("undo: %+v", undo)
	}
	if got := r.find(t, id, "cancel_action_failed"); got != `submitted>failed engine  {"action":"demo.undo","error":"cannot close the PR"}` {
		t.Errorf("failed: %s", got)
	}
	if got := r.find(t, id, "stage_canceled"); got != `submitted>canceled api  {}` {
		t.Errorf("canceled: %s", got)
	}
	if r.run(t, id).Status != store.RunCanceled {
		t.Errorf("run: %+v", r.run(t, id))
	}
}

func TestCancelAtGate(t *testing.T) {
	r := newRig(t, cancellableSrc("publish", "undo"), undoing(func(context.Context, host.StageCtx, string) error { return nil }))
	id := r.start(t, "flow", nil)
	r.tick(t)
	g := r.live(t, id)
	if r.run(t, id).Status != store.RunInputRequired {
		t.Fatalf("run: %+v", r.run(t, id))
	}
	cancel(t, r.e, id, "operator:a")
	if got := r.h.Aborted(); len(got) != 0 {
		t.Errorf("aborted %v", got)
	}
	if gate := r.gate(t, g.ID); gate.ResolvedBy != "canceled:operator:a" || !gate.ResolvedAt.Equal(t0) {
		t.Errorf("gate: %+v", gate)
	}
	if got := r.find(t, id, "run_canceled"); got != `input_required>canceled operator:a  {"stage":"publish"}` {
		t.Errorf("run: %s", got)
	}
	if err := resolve(r, g.ID, "approve", "api", nil); err == nil || err.Error() != "gate already resolved by canceled:operator:a" {
		t.Errorf("resolve: %v", err)
	}
}

// A host function's answer that comes after the run was canceled is dropped
// and logged.
func TestHostResultAfterCancel(t *testing.T) {
	var (
		r     *rig
		runID string
		told  int
	)
	r = newRig(t, `format: 1
id: flow
version: 1
start: c
stages:
  c: { type: check, check: demo.ready, outcomes: { yes: n } }
  n: { type: action, action: demo.notify, next: done }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`, func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.ready", func(ctx context.Context, _ host.StageCtx) (string, error) {
			return "yes", r.e.Cancel(ctx, runID, "api")
		})
		_ = reg.RegisterAction("demo.notify", func(context.Context, host.StageCtx, string) error {
			told++
			return nil
		})
	})
	runID = r.start(t, "flow", nil)
	r.tick(t)
	r.tick(t)
	if told != 0 || r.run(t, runID).Status != store.RunCanceled {
		t.Errorf("told %d, run %+v", told, r.run(t, runID))
	}
	if got := r.find(t, runID, "host_result_dropped"); got != `canceled>canceled engine  {"check":"demo.ready","reason":"the stage run is now canceled"}` {
		t.Errorf("dropped: %s", got)
	}
}

func TestCancelActionSkippedOrMissing(t *testing.T) {
	r := newRig(t, cancellableSrc("draft", "failed"), nil)
	id := r.start(t, "flow", nil)
	cancel(t, r.e, id, "api")
	if got := lastLog(t, r.st, id); got != `cancel_action_skipped canceled>canceled api {"stage":"failed","reason":"onCancel does not name an action"}` {
		t.Errorf("skipped: %s", got)
	}
	if rows := r.rows(t, id); len(rows) != 1 {
		t.Errorf("rows: %+v", rows)
	}

	// A cancel action whose function is gone is rejected and, the run having
	// ended, fails nothing more.
	m := newRig(t, cancellableSrc("draft", "undo"), nil)
	id = m.start(t, "flow", nil)
	cancel(t, m.e, id, "api")
	m.tick(t)
	if got := lastLog(t, m.st, id); got != `stage_rejected submitted>rejected engine {"reason":"action demo.undo is not registered"}` {
		t.Errorf("rejected: %s", got)
	}
	if m.run(t, id).Status != store.RunCanceled {
		t.Errorf("run: %+v", m.run(t, id))
	}
}

func TestCancelRefusals(t *testing.T) {
	r := newRig(t, cancellableSrc("draft", "undo"), nil)
	if err := r.e.Cancel(context.Background(), "nope", "api"); !errors.Is(err, ErrUnknownRun) || err.Error() != "unknown run nope" {
		t.Errorf("unknown: %v", err)
	}
	id := r.start(t, "flow", nil)
	if err := r.e.Cancel(context.Background(), id, ""); !errors.Is(err, ErrInvalid) || err.Error() != "cancel needs who canceled the run" {
		t.Errorf("no actor: %v", err)
	}
	// A completion-only engine cancels and leaves the abort to the tick.
	r.dispatched(t, id, "fr_1")
	cancel(t, testEngine(t, r.st), id, "api")
	if row := r.rows(t, id)[0]; row.State != store.StateCanceled || row.AbortRunID != "fr_1" {
		t.Errorf("row: %+v", row)
	}
	if got := r.h.Aborted(); len(got) != 0 {
		t.Errorf("aborted %v", got)
	}

	// Given a harness too, a completion-only engine never calls it: the
	// abort request stays in the store for a dispatching engine.
	var asked atomic.Int32
	r.h.OnCapabilities(func(context.Context) error { asked.Add(1); return nil })
	id = r.start(t, "flow", nil)
	r.dispatched(t, id, "fr_2")
	cancel(t, testEngine(t, r.st, func(o *Options) { o.Harness = r.h }), id, "api")
	if row := r.rows(t, id)[0]; row.State != store.StateCanceled || row.AbortRunID != "fr_2" {
		t.Errorf("row: %+v", row)
	}
	if got := r.h.Aborted(); len(got) != 0 || asked.Load() != 0 {
		t.Errorf("aborted %v, capabilities read %d times", got, asked.Load())
	}
}
