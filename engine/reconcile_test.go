package engine

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
)

// restarted is another engine on the rig's store, as after a restart of
// the process, on h (a harness that knows nothing when nil).
func (r *rig) restarted(t *testing.T, h *fakeharness.Harness, opts ...func(o *Options)) *Engine {
	t.Helper()
	if h == nil {
		h = fakeharness.New()
	}
	return r.engine(t, h, opts...)
}

// pastLag moves the clock one call timeout on: a turn the harness does not
// know is then lost to a settling read, not read again as one it may have
// accepted a moment ago.
func (r *rig) pastLag(t *testing.T) {
	t.Helper()
	r.advance(t, DefaultCallTimeout)
}

func reconcile(t *testing.T, e *Engine) {
	t.Helper()
	if err := e.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func tick(t *testing.T, e *Engine) {
	t.Helper()
	if err := e.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// byActor is the run's log from transition from on, as "event actor".
func byActor(t *testing.T, r *rig, runID string, from int) []string {
	t.Helper()
	_, _, ts := snapshot(t, r.st, runID)
	var out []string
	for _, tr := range ts[from:] {
		out = append(out, tr.Event+" "+tr.Actor)
	}
	return out
}

// unreachable makes every read of a turn fail while *down.
func unreachable(h *fakeharness.Harness, down *bool) {
	h.BeforeRead(func(context.Context, string) error {
		if *down {
			return errors.New("harness unreachable")
		}
		return nil
	})
}

// reports counts the messages reported that contain text.
func reports(r *rig, text string) int {
	n := 0
	for _, m := range r.errs.got() {
		if strings.Contains(m, text) {
			n++
		}
	}
	return n
}

const reconciled = "engine:reconcile"

func TestReconcile(t *testing.T) {
	t.Run("a turn the harness no longer knows is lost and retried", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		before := len(r.events(t, id))
		h := fakeharness.New()
		r.pastLag(t)
		e := r.restarted(t, h)
		reconcile(t, e)
		rows := r.rows(t, id)
		lost, retry := rows[0], rows[1]
		if lost.State != store.StateFailed || lost.Ending != store.EndingLost || lost.Attempt != 1 || lost.AdapterRunID != "fr_1" ||
			!lost.DispatchedAt.IsZero() || lost.TokenHash == "" {
			t.Errorf("lost: %+v", lost)
		}
		if retry.State != store.StateSubmitted || retry.Attempt != 2 || retry.RetryIndex != 1 || retry.IdempotencyKey != id+":draft:2" {
			t.Errorf("retry: %+v", retry)
		}
		if got := byActor(t, r, id, before); !reflect.DeepEqual(got, []string{"lost " + reconciled, "stage_submitted " + reconciled}) {
			t.Errorf("written: %q", got)
		}
		if got := detailOf(t, r, id, "lost"); got != `{"adapterRunId":"fr_1","retry":{"attempt":2}}` {
			t.Errorf("lost: %s", got)
		}
		late, err := e.Complete(context.Background(), CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)})
		if err != nil || late != deny("this attempt has ended (failed)") {
			t.Errorf("late: %+v %v", late, err)
		}
		if got := detailOf(t, r, id, "completion_refused"); got != `{"reason":"attempt ended"}` {
			t.Errorf("refused: %s", got)
		}
		tick(t, e)
		if calls := h.Calls(); len(calls) != 1 || calls[0].IdempotencyKey != id+":draft:2" || r.rows(t, id)[1].State != store.StateWorking {
			t.Errorf("calls: %+v", calls)
		}
	})

	t.Run("a lost attempt with no retry left takes the failed end", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		r.pastLag(t)
		first := r.restarted(t, nil)
		reconcile(t, first)
		tick(t, first)
		r.pastLag(t)
		reconcile(t, r.restarted(t, nil))
		var got []string
		for _, sr := range r.rows(t, id) {
			got = append(got, string(sr.Ending))
		}
		if !reflect.DeepEqual(got, []string{"lost", "lost"}) {
			t.Errorf("endings: %q", got)
		}
		if run := r.run(t, id); run.Status != store.RunFailed || run.CurrentStage != "failed" {
			t.Errorf("run: %+v", run)
		}
		log := byActor(t, r, id, 0)
		if got := log[len(log)-2:]; !reflect.DeepEqual(got, []string{"lost " + reconciled, "run_ended " + reconciled}) {
			t.Errorf("last: %q", got)
		}
	})

	t.Run("an ended turn is classified as a tick would, with its note and turn count", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		r.progress(t, ProgressParams{Token: tok, Note: "half done; next: the rest"})
		before := len(r.events(t, id))
		h := fakeharness.New()
		h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK, Runtime: &adapter.Runtime{Provider: "p1", Model: "m1"}})
		reconcile(t, r.restarted(t, h))
		if got := byActor(t, r, id, before)[0]; got != "no_result "+reconciled {
			t.Errorf("first: %s", got)
		}
		if got := detailOf(t, r, id, "no_result"); !strings.Contains(got, `"turns":{"used":1,"max":1}`) {
			t.Errorf("no_result: %s", got)
		}
		if first := r.rows(t, id)[0]; first.Ending != store.EndingNoResult || first.Runtime == nil || *first.Runtime != (store.Runtime{Provider: "p1", Model: "m1"}) {
			t.Errorf("first: %+v", first)
		}
	})

	t.Run("a turn still running is kept", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		before := logOf(t, r.st, id)
		reconcile(t, r.restarted(t, r.h))
		if got := logOf(t, r.st, id); !reflect.DeepEqual(got, before) {
			t.Errorf("wrote: %q", got[len(before):])
		}
		if rows := r.rows(t, id); len(rows) != 1 || rows[0].State != store.StateWorking || rows[0].AdapterRunID != "fr_1" {
			t.Errorf("rows: %+v", rows)
		}
	})

	t.Run("a failed read keeps the row and is reported; the next tick settles it", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		before := logOf(t, r.st, id)
		h, down := fakeharness.New(), true
		unreachable(h, &down)
		r.pastLag(t)
		e := r.restarted(t, h)
		reconcile(t, e)
		if got := logOf(t, r.st, id); !reflect.DeepEqual(got, before) || r.rows(t, id)[0].State != store.StateWorking {
			t.Errorf("wrote: %q", got[len(before):])
		}
		if got := r.errs.got(); !slices.Contains(got, "reading turn fr_1: harness unreachable") {
			t.Errorf("reported: %q", got)
		}
		down = false
		tick(t, e)
		if row := r.rows(t, id)[0]; row.Ending != store.EndingLost {
			t.Errorf("row: %+v", row)
		}
		if got := byActor(t, r, id, len(before)); !reflect.DeepEqual(got[:2], []string{"lost " + reconciled, "stage_submitted " + reconciled}) {
			t.Errorf("written: %q", got)
		}
	})

	t.Run("a failed read's report has the attempt's token hidden and is clipped", func(t *testing.T) {
		r := loopRig(t)
		_, tok := r.started(t)
		h := fakeharness.New()
		h.BeforeRead(func(context.Context, string) error { return errors.New("echo " + tok + strings.Repeat("x", 2000)) })
		reconcile(t, r.restarted(t, h))
		got := r.errs.got()
		if len(got) != 1 || strings.Contains(got[0], tok) || !strings.HasPrefix(got[0], "reading turn fr_1: echo [token]xxx") || !strings.HasSuffix(got[0], "x…") {
			t.Errorf("reported: %.80q", got)
		}
	})

	t.Run("capabilities unreadable at start: the turn is settled once they are", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		h, ready := fakeharness.New(), false
		h.OnCapabilities(func(context.Context) error {
			if !ready {
				return errors.New("not ready")
			}
			return nil
		})
		h.SetOutcome("fr_1", turnError)
		e := r.restarted(t, h)
		reconcile(t, e)
		tick(t, e)
		if n := reports(r, "not ready"); n != 2 || r.rows(t, id)[0].State != store.StateWorking {
			t.Errorf("%d reports, row %+v", n, r.rows(t, id)[0])
		}
		ready = true
		tick(t, e)
		if row := r.rows(t, id)[0]; row.Ending != store.EndingTurnError {
			t.Errorf("row: %+v", row)
		}
		if got := r.find(t, id, "turn_error"); !strings.HasPrefix(got, "working>failed "+reconciled+" ") {
			t.Errorf("turn_error: %s", got)
		}
	})

	t.Run("a turn the harness forgets after reconciliation is left to its deadline", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		e := r.restarted(t, r.h)
		reconcile(t, e)
		r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateUnknown})
		tick(t, e)
		if rows := r.rows(t, id); len(rows) != 1 || rows[0].State != store.StateWorking {
			t.Errorf("rows: %+v", rows)
		}
	})

	t.Run("a turn lost in the restart is lost even past its deadline", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		r.advance(t, 30*time.Minute)
		h := fakeharness.New()
		reconcile(t, r.restarted(t, h))
		rows := r.rows(t, id)
		if rows[0].Ending != store.EndingLost || rows[1].State != store.StateSubmitted || rows[1].IdempotencyKey != id+":draft:2" {
			t.Errorf("rows: %+v", rows)
		}
		if got := r.find(t, id, "lost"); !strings.HasPrefix(got, "working>failed "+reconciled) {
			t.Errorf("lost: %s", got)
		}
		if got := h.Aborted(); len(got) != 0 {
			t.Errorf("aborted %q", got)
		}
	})

	t.Run("a turn still running past its deadline times out", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		r.advance(t, 30*time.Minute)
		reconcile(t, r.restarted(t, r.h))
		if row := r.rows(t, id)[0]; row.State != store.StateFailed || row.Ending != store.EndingTimeout || row.AbortRunID != "" {
			t.Errorf("row: %+v", row)
		}
		if got := r.find(t, id, "timeout"); !strings.HasPrefix(got, "working>failed "+reconciled) {
			t.Errorf("timeout: %s", got)
		}
		if r.run(t, id).Status != store.RunFailed || !reflect.DeepEqual(r.h.Aborted(), []string{"fr_1"}) {
			t.Errorf("run %+v, aborted %q", r.run(t, id), r.h.Aborted())
		}
	})

	t.Run("an overdue turn the harness cannot be asked about waits for it", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		r.advance(t, 30*time.Minute)
		h, down := fakeharness.New(), true
		unreachable(h, &down)
		e := r.restarted(t, h)
		reconcile(t, e)
		tick(t, e)
		if rows := r.rows(t, id); len(rows) != 1 || rows[0].State != store.StateWorking {
			t.Errorf("rows: %+v", rows)
		}
		down = false
		tick(t, e)
		if row := r.rows(t, id)[0]; row.Ending != store.EndingLost {
			t.Errorf("row: %+v", row)
		}
	})

	t.Run("a second reconcile writes nothing new", func(t *testing.T) {
		r := loopRig(t)
		lostRun, _ := r.started(t)
		keptRun, _ := r.started(t)
		h := fakeharness.New()
		h.OnRead(func(ctx context.Context, id string) (adapter.RunOutcome, error) {
			if id == "fr_2" {
				return r.h.ReadRunOutcome(ctx, id)
			}
			return adapter.RunOutcome{State: adapter.StateUnknown}, nil
		})
		r.pastLag(t)
		e := r.restarted(t, h)
		reconcile(t, e)
		if rows := r.rows(t, lostRun); len(rows) != 2 || rows[0].State != store.StateFailed || rows[1].State != store.StateSubmitted {
			t.Fatalf("rows: %+v", rows)
		}
		snap := func() [2][]string { return [2][]string{logOf(t, r.st, lostRun), logOf(t, r.st, keptRun)} }
		once := snap()
		reconcile(t, e)
		reconcile(t, r.restarted(t, h))
		if got := snap(); !reflect.DeepEqual(got, once) {
			t.Errorf("wrote:\n%q", got)
		}
	})

	t.Run("an unexpected turn state is read again on the next tick, still settling", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		h := fakeharness.New()
		state := adapter.RunState("odd")
		h.OnRead(func(context.Context, string) (adapter.RunOutcome, error) {
			return adapter.RunOutcome{State: state}, nil
		})
		r.pastLag(t)
		e := r.restarted(t, h)
		reconcile(t, e)
		if settling, _ := e.settling(r.rows(t, id)[0].ID); !settling {
			t.Error("the turn was taken as settled")
		}
		state = adapter.StateUnknown
		tick(t, e)
		if row := r.rows(t, id)[0]; row.Ending != store.EndingLost {
			t.Errorf("row: %+v", row)
		}
	})

	t.Run("aborts still due are asked again", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		edit(t, r.st, r.live(t, id).ID, func(sr *store.StageRun) { requestAbort(sr, "fr_old", instant(r.clock.Now())) })
		h := fakeharness.New()
		h.Adopt(id+":draft:1", "fr_1")
		reconcile(t, r.restarted(t, h))
		if got := h.Aborted(); !reflect.DeepEqual(got, []string{"fr_old"}) {
			t.Errorf("aborted %q", got)
		}
		if row := r.rows(t, id)[0]; row.AbortRunID != "" || row.State != store.StateWorking {
			t.Errorf("row: %+v", row)
		}
	})

	t.Run("does nothing when the engine only takes completions", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		before := logOf(t, r.st, id)
		e := r.restarted(t, nil, func(o *Options) { o.CompletionOnly = true })
		reconcile(t, e)
		if err := e.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := logOf(t, r.st, id); !reflect.DeepEqual(got, before) || r.rows(t, id)[0].State != store.StateWorking {
			t.Errorf("wrote: %q", got[len(before):])
		}
	})

	t.Run("drops a stage run from reconciliation once it is no longer working", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		h, down := fakeharness.New(), true
		unreachable(h, &down)
		e := r.restarted(t, h)
		reconcile(t, e)
		pending := func() int {
			e.recon.mu.Lock()
			defer e.recon.mu.Unlock()
			return len(e.recon.pending)
		}
		if n := pending(); n != 1 {
			t.Fatalf("%d pending", n)
		}
		if got, err := e.Complete(context.Background(), CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)}); err != nil || !got.OK {
			t.Fatalf("complete: %+v %v", got, err)
		}
		tick(t, e)
		if n := pending(); n != 0 || r.rows(t, id)[0].State != store.StateCompleted {
			t.Errorf("%d pending, row %+v", n, r.rows(t, id)[0])
		}
	})
}
