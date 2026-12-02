package engine

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
)

// Gates and waits keep their stored times across a restart:
// reconciliation does not touch them, and they wake when they would have.
func TestReconcileStoredTimes(t *testing.T) {
	t.Run("a wait and an operator gate", func(t *testing.T) {
		r := newRig(t, "format: 1\nid: paced\nversion: 1\nstart: w\nstages:\n"+
			"  w: { type: wait, for: 10m, next: done }\n  done: { type: end, status: completed }\n", nil)
		r.addPipeline(t, heldSrc(`who: operator, prompt: "Go?", timeout: 1h, on_timeout: { remind: 10m }, `+goOutcome))
		paced, held := r.start(t, "paced", nil), r.start(t, "held", nil)
		r.tick(t)
		gate := r.live(t, held).ID
		if w := r.live(t, paced); w.State != store.StateWorking || !w.WakeAt.Equal(t0.Add(10*time.Minute)) {
			t.Fatalf("wait: %+v", w)
		}
		if g := r.gate(t, gate); !g.RemindAt.Equal(t0.Add(time.Hour)) {
			t.Fatalf("gate: %+v", g)
		}
		snap := func() [3]any {
			_, a, la := snapshot(t, r.st, paced)
			_, b, lb := snapshot(t, r.st, held)
			return [3]any{[2]any{a, la}, [2]any{b, lb}, r.gate(t, gate)}
		}

		r.advance(t, 5*time.Minute)
		before := snap()
		e := r.restarted(t, nil)
		var reminders atomic.Int32
		e.Subscribe(func(ev Event) {
			if _, ok := ev.(GateReminder); ok {
				reminders.Add(1)
			}
		})
		reconcile(t, e)
		if got := snap(); !reflect.DeepEqual(got, before) {
			t.Error("reconciliation touched a wait or a gate")
		}
		r.advance(t, 5*time.Minute-time.Millisecond)
		tick(t, e)
		if r.run(t, paced).Status != store.RunWorking {
			t.Error("the wait woke early")
		}
		r.advance(t, time.Millisecond)
		tick(t, e)
		if r.run(t, paced).Status != store.RunCompleted {
			t.Error("the wait did not wake at its stored time")
		}
		r.advance(t, 50*time.Minute-time.Millisecond)
		tick(t, e)
		if n := reminders.Load(); n != 0 {
			t.Errorf("%d reminders early", n)
		}
		r.advance(t, time.Millisecond)
		tick(t, e)
		if n := reminders.Load(); n != 1 || !r.gate(t, gate).RemindAt.Equal(t0.Add(70*time.Minute)) {
			t.Errorf("%d reminders, gate %+v", n, r.gate(t, gate))
		}
	})

	t.Run("a poll gate", func(t *testing.T) {
		var polls []time.Duration
		var ready atomic.Bool
		var r *rig
		r = newRig(t, heldSrc("poll: { fact: demo.ready, every: 10m }, timeout: 24h, on_timeout: { remind: 24h }, "+goOutcome),
			func(reg *host.Registry) {
				_ = reg.RegisterFact("demo.ready", func(context.Context, host.StageCtx) (bool, error) {
					polls = append(polls, r.clock.Now().Sub(t0))
					return ready.Load(), nil
				})
			})
		id := r.start(t, "held", nil)
		r.tick(t)
		gate := r.live(t, id).ID
		if !reflect.DeepEqual(polls, []time.Duration{0}) || !r.gate(t, gate).PollAt.Equal(t0.Add(10*time.Minute)) {
			t.Fatalf("polls %v, gate %+v", polls, r.gate(t, gate))
		}
		r.advance(t, 5*time.Minute)
		before := logOf(t, r.st, id)
		e := r.restarted(t, nil)
		reconcile(t, e)
		ready.Store(true)
		r.advance(t, 5*time.Minute-time.Millisecond)
		tick(t, e)
		if !reflect.DeepEqual(polls, []time.Duration{0}) || !reflect.DeepEqual(logOf(t, r.st, id), before) {
			t.Errorf("polled early: %v", polls)
		}
		r.advance(t, time.Millisecond)
		tick(t, e)
		if !reflect.DeepEqual(polls, []time.Duration{0, 10 * time.Minute}) || r.run(t, id).Status != store.RunCompleted {
			t.Errorf("polls %v, run %+v", polls, r.run(t, id))
		}
	})
}

func TestReconcileBounds(t *testing.T) {
	t.Run("every turn in flight, past one tick's batch, and it says so", func(t *testing.T) {
		r := loopRig(t)
		caps := fakeharness.DefaultCapabilities()
		caps.MaxConcurrent = 500
		r.h.SetCapabilities(caps)
		var ids []string
		for i := range 120 {
			ids = append(ids, r.start(t, "review-loop", map[string]any{"topic": "t" + string(rune('a'+i%26))}))
		}
		r.tick(t)
		r.tick(t)
		if n := len(r.h.Calls()); n != 120 {
			t.Fatalf("%d calls", n)
		}
		r.pastLag(t)
		reconcile(t, r.restarted(t, nil))
		if got := r.errs.got(); !slices.Contains(got, "reconciling 120 turns in flight") {
			t.Errorf("reported: %q", got)
		}
		for _, id := range ids {
			if row := r.rows(t, id)[0]; row.Ending != store.EndingLost {
				t.Fatalf("row: %+v", row)
			}
		}
	})

	t.Run("an overdue turn the harness never answers about times out after a grace", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		r.advance(t, 30*time.Minute)
		h, down := fakeharness.New(), true
		unreachable(h, &down)
		e := r.restarted(t, h, func(o *Options) { o.CallTimeout = time.Second })
		reconcile(t, e)
		r.advance(t, 10*time.Second)
		tick(t, e)
		if row := r.rows(t, id)[0]; row.State != store.StateWorking {
			t.Errorf("row: %+v", row)
		}
		if n := reports(r, "reading turn fr_1: harness unreachable"); n != 2 || len(r.errs.got()) != 2 {
			t.Errorf("reported: %q", r.errs.got())
		}
		r.advance(t, time.Millisecond)
		tick(t, e)
		if row := r.rows(t, id)[0]; row.State != store.StateFailed || row.Ending != store.EndingTimeout {
			t.Errorf("row: %+v", row)
		}
		if got := r.find(t, id, "timeout"); !strings.HasPrefix(got, "working>failed "+reconciled) {
			t.Errorf("timeout: %s", got)
		}
	})

	t.Run("without capabilities, the grace still ends", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		r.advance(t, 30*time.Minute)
		h := fakeharness.New()
		h.OnCapabilities(func(context.Context) error { return errors.New("not ready") })
		e := r.restarted(t, h, func(o *Options) { o.CallTimeout = time.Second })
		reconcile(t, e)
		if row := r.rows(t, id)[0]; row.State != store.StateWorking {
			t.Errorf("row: %+v", row)
		}
		r.advance(t, 10*time.Second+time.Millisecond)
		tick(t, e)
		if row := r.rows(t, id)[0]; row.Ending != store.EndingTimeout || row.AbortRunID != "fr_1" {
			t.Errorf("row: %+v", row)
		}
	})

	t.Run("a tick waits for a reconciliation in progress", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		h := fakeharness.New()
		entered, release := make(chan struct{}), make(chan struct{})
		var reads atomic.Int32
		h.BeforeRead(func(context.Context, string) error {
			if reads.Add(1) == 1 {
				close(entered)
			}
			<-release
			return nil
		})
		e := r.restarted(t, h)
		r.pastLag(t)
		reconciling := make(chan error, 1)
		go func() { reconciling <- e.Reconcile(context.Background()) }()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the reconciliation read nothing")
		}
		ticking := make(chan error, 1)
		go func() { ticking <- e.Tick(context.Background()) }()
		select {
		case err := <-ticking:
			t.Fatalf("the tick ran during the reconciliation: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		close(release)
		if err := <-reconciling; err != nil {
			t.Fatal(err)
		}
		if err := <-ticking; err != nil {
			t.Fatal(err)
		}
		if n := reads.Load(); n != 1 || count(r.events(t, id), "lost") != 1 {
			t.Errorf("%d reads, events %q", n, r.events(t, id))
		}
		if calls := h.Calls(); len(calls) != 1 || calls[0].IdempotencyKey != id+":draft:2" {
			t.Errorf("calls: %+v", calls)
		}
	})

	t.Run("a later reconcile only checks again; new turns keep their deadlines", func(t *testing.T) {
		r := loopRig(t)
		reconcile(t, r.e)
		id, _ := r.started(t)
		r.advance(t, 30*time.Minute)
		down := true
		unreachable(r.h, &down)
		before := logOf(t, r.st, id)
		reconcile(t, r.e)
		if got := logOf(t, r.st, id); !reflect.DeepEqual(got, before) {
			t.Errorf("wrote: %q", got[len(before):])
		}
		r.tick(t)
		if row := r.rows(t, id)[0]; row.Ending != store.EndingTimeout {
			t.Errorf("row: %+v", row)
		}
		if got := r.find(t, id, "timeout"); !strings.HasPrefix(got, "working>failed engine ") {
			t.Errorf("timeout: %s", got)
		}
	})

	t.Run("Run reconciles before its first tick", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		h := fakeharness.New()
		dispatched := make(chan struct{})
		h.BeforeStart(func(context.Context, adapter.StartTurn) error {
			close(dispatched)
			return nil
		})
		r.pastLag(t)
		e := r.restarted(t, h, func(o *Options) { o.TickInterval = time.Hour })
		ctx, cancel := context.WithCancel(context.Background())
		ran := make(chan error, 1)
		go func() { ran <- e.Run(ctx) }()
		select {
		case <-dispatched:
		case <-time.After(10 * time.Second):
			t.Error("Run dispatched nothing")
		}
		cancel()
		if err := <-ran; err != nil {
			t.Fatal(err)
		}
		if got := byActor(t, r, id, 3)[:2]; !reflect.DeepEqual(got, []string{"lost " + reconciled, "stage_submitted " + reconciled}) {
			t.Errorf("log: %q", got)
		}
		if calls := h.Calls(); len(calls) != 1 || calls[0].IdempotencyKey != id+":draft:2" {
			t.Errorf("calls: %+v", calls)
		}
	})

	t.Run("Run returns the error of a reconciliation that cannot take stock", func(t *testing.T) {
		r, f := faultRig(t, agentSrc(""), nil)
		f.set(func(f *faultStore) { f.commitErr = errBoom })
		if err := r.e.Run(context.Background()); !errors.Is(err, errBoom) {
			t.Errorf("run: %v", err)
		}
	})
}

// The default retries: an agent stage retries a lost attempt once, any
// other none; a retry given without on takes its stage type's endings.
func TestDefaultRetry(t *testing.T) {
	src := "format: 1\nid: solo\nversion: 1\ninputs: { type: object }\nstart: solo\nstages:\n" +
		"  solo: { type: agent, agent: drafter, session: run, brief: briefs/draft.md, outcomes: { done: { next: act } } }\n" +
		"  twice: { type: agent, agent: drafter, brief: briefs/draft.md, retry: { max: 2 }, outcomes: { done: { next: act } } }\n" +
		"  act: { type: action, action: demo.act, next: again }\n" +
		"  again: { type: action, action: demo.act, retry: { max: 2 }, next: done }\n" +
		"  done: { type: end, status: completed }\n  failed: { type: end, status: failed }\n"
	r := newRig(t, src, func(reg *host.Registry) {
		_ = reg.RegisterAction("demo.act", func(context.Context, host.StageCtx, string) error { return nil })
	})
	def := r.src["solo"].Def
	want := map[string]format.RetryPolicy{
		"solo":  {Max: 1, On: []format.RetryEnding{format.RetryLost}},
		"twice": {Max: 2, On: []format.RetryEnding{format.RetryLost}},
		"act":   {Max: 0, On: []format.RetryEnding{}},
		"again": {Max: 2, On: []format.RetryEnding{format.RetryTurnError, format.RetryTimeout}},
	}
	for name, w := range want {
		st, _ := def.Stages.Get(name)
		if got := policyOf(st).retry; got.Max != w.Max || !slices.Equal(got.On, w.On) {
			t.Errorf("%s: %+v, want %+v", name, got, w)
		}
	}

	// A lost attempt of a stage with no retry of its own is retried, and the
	// run goes on.
	id := r.start(t, "solo", map[string]any{"topic": "x"})
	r.tick(t)
	h := fakeharness.New()
	r.pastLag(t)
	e := r.restarted(t, h)
	reconcile(t, e)
	tick(t, e)
	rows := r.rows(t, id)
	if rows[0].Ending != store.EndingLost || rows[1].State != store.StateWorking || rows[1].IdempotencyKey != id+":solo:2" {
		t.Fatalf("rows: %+v", rows)
	}
	res, err := e.Complete(context.Background(), CompleteParams{Token: tokenIn(t, h.Calls()[0].Message), Outcome: "done"})
	if err != nil || res.Next != "act" {
		t.Fatalf("complete: %+v %v", res, err)
	}
	tick(t, e)
	tick(t, e)
	if run := r.run(t, id); run.Status != store.RunCompleted {
		t.Errorf("run: %+v %q", run, r.events(t, id))
	}
}
