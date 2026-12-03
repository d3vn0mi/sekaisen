package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
)

// cut is a turn the harness says it cut itself, as by its own restart.
var cut = adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingLost, Error: "the harness restarted"}

// A turn the harness reports cut (ending lost) ends its attempt lost on
// any tick, with its retry policy, as start-up reconciliation ends a turn
// the harness no longer knows. A start-up turn's is reconciliation's.
func TestLostEndingAnyTick(t *testing.T) {
	t.Run("a tick ends it lost and retries", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		before := len(r.events(t, id))
		r.h.SetOutcome("fr_1", cut)
		r.tick(t)
		rows := r.rows(t, id)
		if lost := rows[0]; lost.State != store.StateFailed || lost.Ending != store.EndingLost || !lost.DispatchedAt.IsZero() {
			t.Errorf("lost: %+v", lost)
		}
		if got := byActor(t, r, id, before)[:2]; !reflect.DeepEqual(got, []string{"lost engine", "stage_submitted engine"}) {
			t.Errorf("written: %q", got)
		}
		if got := detailOf(t, r, id, "lost"); got != `{"adapterRunId":"fr_1","retry":{"attempt":2}}` {
			t.Errorf("lost: %s", got)
		}
		if retry := rows[1]; retry.Attempt != 2 || retry.State != store.StateWorking || retry.AdapterRunID != "fr_2" {
			t.Errorf("retry, sent in the same pass: %+v", retry)
		}
	})

	t.Run("a start-up turn is reconciliation's", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		before := len(r.events(t, id))
		h := fakeharness.New()
		h.Adopt(id+":draft:1", "fr_1")
		h.SetOutcome("fr_1", cut)
		// Past its deadline: the harness cut it, not the clock.
		r.advance(t, 31*time.Minute)
		reconcile(t, r.restarted(t, h))
		if got := byActor(t, r, id, before); !reflect.DeepEqual(got, []string{"lost " + reconciled, "stage_submitted " + reconciled}) {
			t.Errorf("written: %q", got)
		}
	})

	t.Run("a completed stage run only stops watching it", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		if res := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)}); !res.OK {
			t.Fatalf("complete: %+v", res)
		}
		r.h.SetOutcome("fr_1", cut)
		events := r.events(t, id)
		r.tick(t)
		first := r.rows(t, id)[0]
		if first.State != store.StateCompleted || first.Ending != "" || !first.DispatchedAt.IsZero() {
			t.Errorf("completed: %+v", first)
		}
		if got := r.events(t, id); count(got, "lost") != 0 || count(got, "turn_ended") != 0 || len(got) < len(events) {
			t.Errorf("events: %q", got)
		}
	})
}

// A start the harness says may have started (the answer to a request it
// may have taken was lost) is an abandoned call: it keeps its lease, so no
// engine resends it before the lease lapses, and the resend then reaches
// the same turn under the same key. An answered error releases the lease.
func TestMaybeStartedKeepsLease(t *testing.T) {
	const callTimeout = 50 * time.Millisecond
	newPair := func(t *testing.T) (*rig, *Engine, *Engine) {
		r := newRig(t, agentSrc(""), nil)
		a := r.engine(t, r.h, func(o *Options) { o.CallTimeout = callTimeout })
		b := r.engine(t, r.h, func(o *Options) { o.CallTimeout = callTimeout })
		return r, a, b
	}

	t.Run("a maybe-started call keeps its lease", func(t *testing.T) {
		r, a, b := newPair(t)
		var lost atomic.Bool
		lost.Store(true)
		r.h.AfterStart(func(context.Context, adapter.StartTurn, string) error {
			if lost.Load() {
				return fmt.Errorf("the connection closed after sending: %w", adapter.ErrMaybeStarted)
			}
			return nil
		})
		x := r.start(t, "draft", nil)
		xID := r.live(t, x).ID
		tick(t, a)
		held := readStageRun(t, r.st, xID)
		if !reservation(held) || !strings.Contains(held.StartError, "the connection closed") ||
			!held.ReservedUntil.Equal(t0.Add(leaseCalls*callTimeout)) {
			t.Fatalf("after the lost answer: %+v", held)
		}
		lost.Store(false)
		tick(t, b)
		tick(t, a)
		if got := keys(r); len(got) != 1 {
			t.Errorf("resent inside the lease: %q", got)
		}
		r.advance(t, leaseCalls*callTimeout)
		tick(t, b)
		if got := keys(r); !reflect.DeepEqual(got, []string{x + ":draft:1", x + ":draft:1"}) {
			t.Errorf("calls: %q", got)
		}
		if sr := r.live(t, x); sr.State != store.StateWorking || sr.AdapterRunID != "fr_1" || sr.DispatchSeq != 1 {
			t.Errorf("x: %+v", sr)
		}
	})

	t.Run("an answered error releases it", func(t *testing.T) {
		r, a, b := newPair(t)
		var refused atomic.Bool
		refused.Store(true)
		r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
			if refused.Load() {
				return errors.New("agent busy")
			}
			return nil
		})
		x := r.start(t, "draft", nil)
		tick(t, a)
		if held := r.live(t, x); !reservation(held) || !held.ReservedUntil.IsZero() {
			t.Fatalf("after the refusal: %+v", held)
		}
		refused.Store(false)
		tick(t, b)
		if sr := r.live(t, x); sr.State != store.StateWorking || len(keys(r)) != 2 {
			t.Errorf("x: %+v, calls %q", sr, keys(r))
		}
	})
}

// Resettle takes a fresh stock of the turns in flight, whenever they
// started, and settles them as start-up reconciliation does: an ended turn
// classified, an unknown one lost, a running one kept.
func TestResettle(t *testing.T) {
	t.Run("settles every turn in flight", func(t *testing.T) {
		r := loopRig(t)
		reconcile(t, r.e) // the start-up stock, empty
		var ids []string
		for _, topic := range []string{"a", "b", "c"} {
			ids = append(ids, r.start(t, "review-loop", map[string]any{"topic": topic}))
		}
		r.tick(t)
		befores := make([]int, len(ids))
		for i, id := range ids {
			befores[i] = len(r.events(t, id))
		}
		forgotten, running, ended := ids[0], ids[1], ids[2]
		turnOf := func(id string) string { return r.live(t, id).AdapterRunID }
		r.h.SetOutcome(turnOf(forgotten), adapter.RunOutcome{State: adapter.StateUnknown})

		// Neither a tick nor Reconcile again ends a turn the harness forgot
		// while the engine ran: it is left to its deadline.
		r.tick(t)
		reconcile(t, r.e)
		if got := len(r.events(t, forgotten)); got != befores[0] {
			t.Fatalf("before Resettle: %q", r.events(t, forgotten)[befores[0]:])
		}
		calls := len(r.h.Calls())
		r.h.SetOutcome(turnOf(ended), ok)

		r.pastLag(t)
		if err := r.e.Resettle(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := byActor(t, r, forgotten, befores[0]); !reflect.DeepEqual(got, []string{"lost " + reconciled, "stage_submitted " + reconciled}) {
			t.Errorf("forgotten: %q", got)
		}
		if got := len(r.events(t, running)); got != befores[1] {
			t.Errorf("running: %q", r.events(t, running)[befores[1]:])
		}
		if got := byActor(t, r, ended, befores[2]); len(got) == 0 || got[0] != "no_result "+reconciled {
			t.Errorf("ended: %q", got)
		}
		if got := len(r.h.Calls()); got != calls {
			t.Errorf("Resettle dispatched: %d calls, %d before", got, calls)
		}
	})

	t.Run("a completion-only engine has nothing to settle", func(t *testing.T) {
		r := loopRig(t)
		e := r.engine(t, nil, func(o *Options) { o.Harness, o.CompletionOnly, o.TokenSecret = nil, true, nil })
		if err := e.Resettle(context.Background()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("takes its own stock after a reconciliation in progress", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		before := len(r.events(t, id))
		h := fakeharness.New()
		h.Adopt(id+":draft:1", "fr_1")
		e := r.restarted(t, h)
		r.pastLag(t)
		entered, release := make(chan struct{}), make(chan struct{})
		var reads atomic.Int32
		h.OnRead(func(context.Context, string) (adapter.RunOutcome, error) {
			if reads.Add(1) == 1 {
				// The pass reads the turn as running, and stays mid-pass
				// while the harness forgets it.
				close(entered)
				<-release
				return adapter.RunOutcome{State: adapter.StateRunning}, nil
			}
			return adapter.RunOutcome{State: adapter.StateUnknown}, nil
		})
		errs := make(chan error, 2)
		go func() { errs <- e.Reconcile(context.Background()) }()
		<-entered
		go func() { errs <- e.Resettle(context.Background()) }()
		select {
		case err := <-errs:
			t.Fatalf("returned while the reconciliation was in progress: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		close(release)
		for range 2 {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		if got := byActor(t, r, id, before); len(got) == 0 || got[0] != "lost "+reconciled {
			t.Errorf("written: %q", got)
		}
	})

	t.Run("gives up waiting when its ctx ends", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		h := fakeharness.New()
		h.Adopt(id+":draft:1", "fr_1")
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		h.BeforeRead(func(context.Context, string) error {
			once.Do(func() { close(entered) })
			<-release
			return nil
		})
		e := r.restarted(t, h)
		done := make(chan error, 1)
		go func() { done <- e.Reconcile(context.Background()) }()
		<-entered
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := e.Resettle(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Resettle: %v", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a tick does not take a turn out of a newer stock", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		before := len(r.events(t, id))
		r.pastLag(t)
		var reads atomic.Int32
		r.h.OnRead(func(ctx context.Context, _ string) (adapter.RunOutcome, error) {
			switch reads.Add(1) {
			case 1:
				// The harness restarts while the tick reads the turn: the
				// host resettles, and that read fails, so the turn stays
				// in the new stock.
				if err := r.e.Resettle(ctx); err != nil {
					t.Error(err)
				}
				return adapter.RunOutcome{State: adapter.StateRunning}, nil
			case 2:
				return adapter.RunOutcome{}, errors.New("harness unreachable")
			}
			return adapter.RunOutcome{State: adapter.StateUnknown}, nil
		})
		r.tick(t)
		if settling, _ := r.e.settling(r.live(t, id).ID); !settling {
			t.Fatal("the tick's read took the turn out of the new stock")
		}
		r.tick(t)
		if got := byActor(t, r, id, before); len(got) < 2 || got[0] != "lost "+reconciled {
			t.Errorf("written: %q", got)
		}
	})
}

// lagging is a harness that reads fr_1 unknown the first n times, as an
// out-of-process harness does for a turn it accepted before its ledger
// lists it, and running after.
func lagging(h *fakeharness.Harness, n int32) *atomic.Int32 {
	var reads atomic.Int32
	h.OnRead(func(_ context.Context, runID string) (adapter.RunOutcome, error) {
		if runID == "fr_1" && reads.Add(1) <= n {
			return adapter.RunOutcome{State: adapter.StateUnknown}, nil
		}
		return adapter.RunOutcome{State: adapter.StateRunning}, nil
	})
	return &reads
}

// A turn a settling read finds unknown less than one call timeout after
// it was dispatched is not ended: the harness may not list a turn it has
// just accepted. It stays reconciliation's, a later tick reads it again,
// and no second turn goes into its session.
func TestFreshUnknownReadAgain(t *testing.T) {
	t.Run("by Resettle", func(t *testing.T) {
		r := loopRig(t)
		reconcile(t, r.e)
		id, _ := r.started(t)
		before := len(r.events(t, id))
		reads := lagging(r.h, 1)
		r.advance(t, DefaultCallTimeout-time.Millisecond)
		if err := r.e.Resettle(context.Background()); err != nil {
			t.Fatal(err)
		}
		if settling, _ := r.e.settling(r.live(t, id).ID); !settling {
			t.Fatal("the fresh turn was taken as settled")
		}
		r.tick(t)
		if n := reads.Load(); n != 2 {
			t.Errorf("%d reads", n)
		}
		if settling, _ := r.e.settling(r.live(t, id).ID); settling {
			t.Error("the turn read running is still settling")
		}
		if rows := r.rows(t, id); len(rows) != 1 || rows[0].State != store.StateWorking || rows[0].AdapterRunID != "fr_1" {
			t.Errorf("rows: %+v", rows)
		}
		if calls := r.h.Calls(); len(calls) != 1 {
			t.Errorf("calls: %+v", calls)
		}
		if got := r.events(t, id)[before:]; len(got) != 0 {
			t.Errorf("wrote: %q", got)
		}
	})

	t.Run("by start-up reconciliation", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		before := len(r.events(t, id))
		// Only the engine restarted; the harness kept the turn it had
		// just accepted.
		h := fakeharness.New()
		h.Adopt(id+":draft:1", "fr_1")
		reads := lagging(h, 1)
		e := r.restarted(t, h)
		reconcile(t, e)
		tick(t, e)
		if n := reads.Load(); n != 2 {
			t.Errorf("%d reads", n)
		}
		if rows := r.rows(t, id); len(rows) != 1 || rows[0].State != store.StateWorking || rows[0].AdapterRunID != "fr_1" {
			t.Errorf("rows: %+v", rows)
		}
		if calls := h.Calls(); len(calls) != 0 {
			t.Errorf("calls: %+v", calls)
		}
		if got := r.events(t, id)[before:]; len(got) != 0 {
			t.Errorf("wrote: %q", got)
		}
	})

	t.Run("one call timeout after its dispatch it is lost", func(t *testing.T) {
		r := loopRig(t)
		reconcile(t, r.e)
		id, _ := r.started(t)
		before := len(r.events(t, id))
		reads := lagging(r.h, 1<<30) // the harness never lists it
		if err := r.e.Resettle(context.Background()); err != nil {
			t.Fatal(err)
		}
		r.advance(t, DefaultCallTimeout-time.Millisecond)
		r.tick(t)
		if got := r.events(t, id)[before:]; len(got) != 0 {
			t.Fatalf("lost before the grace ended: %q", got)
		}
		r.advance(t, time.Millisecond)
		r.tick(t)
		if n := reads.Load(); n != 3 {
			t.Errorf("%d reads", n)
		}
		if got := byActor(t, r, id, before); len(got) < 2 || !reflect.DeepEqual(got[:2], []string{"lost " + reconciled, "stage_submitted " + reconciled}) {
			t.Errorf("written: %q", got)
		}
		if row := r.rows(t, id)[0]; row.State != store.StateFailed || row.Ending != store.EndingLost {
			t.Errorf("row: %+v", row)
		}
	})

	// A dispatch time ahead of this engine's clock (another engine's clock
	// runs fast, or this one was stepped back) is fresh within one call
	// timeout of it, as one behind is: skew within what the engine allows
	// must not end a live turn. Further ahead gives no grace.
	t.Run("a dispatch dated half a call timeout ahead is read again", func(t *testing.T) {
		r := loopRig(t)
		reconcile(t, r.e)
		id, _ := r.started(t)
		before := len(r.events(t, id))
		edit(t, r.st, r.live(t, id).ID, func(sr *store.StageRun) {
			sr.DispatchedAt = r.clock.Now().Add(DefaultCallTimeout / 2)
		})
		reads := lagging(r.h, 1)
		if err := r.e.Resettle(context.Background()); err != nil {
			t.Fatal(err)
		}
		r.tick(t)
		if n := reads.Load(); n != 2 {
			t.Errorf("%d reads", n)
		}
		if rows := r.rows(t, id); len(rows) != 1 || rows[0].State != store.StateWorking || rows[0].AdapterRunID != "fr_1" {
			t.Errorf("rows: %+v", rows)
		}
		if calls := r.h.Calls(); len(calls) != 1 {
			t.Errorf("calls: %+v", calls)
		}
		if got := r.events(t, id)[before:]; len(got) != 0 {
			t.Errorf("wrote: %q", got)
		}
	})

	for _, c := range []struct {
		name string
		at   time.Duration // the dispatch time, from the clock
		lost bool
	}{
		{"more than a call timeout ahead is lost", DefaultCallTimeout + time.Second, true},
		{"behind, within the grace, it is read again", -DefaultCallTimeout / 2, false},
		{"behind, past the grace, it is lost", -DefaultCallTimeout - time.Second, true},
	} {
		t.Run("a dispatch dated "+c.name, func(t *testing.T) {
			r := loopRig(t)
			reconcile(t, r.e)
			id, _ := r.started(t)
			before := len(r.events(t, id))
			edit(t, r.st, r.live(t, id).ID, func(sr *store.StageRun) {
				sr.DispatchedAt = r.clock.Now().Add(c.at)
			})
			lagging(r.h, 1<<30)
			if err := r.e.Resettle(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := byActor(t, r, id, before)
			if !c.lost {
				if len(got) != 0 {
					t.Errorf("settled within the grace: %q", got)
				}
				return
			}
			if len(got) < 2 || !reflect.DeepEqual(got[:2], []string{"lost " + reconciled, "stage_submitted " + reconciled}) {
				t.Errorf("written: %q", got)
			}
			if row := r.rows(t, id)[0]; row.State != store.StateFailed || row.Ending != store.EndingLost {
				t.Errorf("row: %+v", row)
			}
		})
	}

	// Past its deadline, a fresh turn the harness does not list yet is
	// still read again rather than timed out: the restart, not the clock,
	// is what the read settles. Once the grace ends it is lost.
	t.Run("past its deadline it is read again, then lost", func(t *testing.T) {
		r := loopRig(t)
		reconcile(t, r.e)
		id, _ := r.started(t)
		before := len(r.events(t, id))
		edit(t, r.st, r.live(t, id).ID, func(sr *store.StageRun) {
			sr.DeadlineAt = r.clock.Now().Add(-time.Millisecond)
		})
		reads := lagging(r.h, 1<<30)
		if err := r.e.Resettle(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := r.events(t, id)[before:]; len(got) != 0 {
			t.Fatalf("settled within the grace: %q", got)
		}
		r.advance(t, DefaultCallTimeout)
		r.tick(t)
		if n := reads.Load(); n != 2 {
			t.Errorf("%d reads", n)
		}
		if got := byActor(t, r, id, before); len(got) < 2 || !reflect.DeepEqual(got[:2], []string{"lost " + reconciled, "stage_submitted " + reconciled}) {
			t.Errorf("written: %q", got)
		}
	})
}

// freshTurn grants the grace to a dispatch time less than one call timeout
// from now, either side of it.
func TestFreshTurn(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, c := range []struct {
		name string
		at   time.Time
		want bool
	}{
		{"no dispatch time", time.Time{}, false},
		{"dispatched now", now, true},
		{"just inside the grace", now.Add(-DefaultCallTimeout + time.Millisecond), true},
		{"one call timeout ago", now.Add(-DefaultCallTimeout), false},
		{"a millisecond ahead", now.Add(time.Millisecond), true},
		{"just inside the grace ahead", now.Add(DefaultCallTimeout - time.Millisecond), true},
		{"one call timeout ahead", now.Add(DefaultCallTimeout), false},
		{"an hour ahead", now.Add(time.Hour), false},
	} {
		if got := freshTurn(store.StageRun{DispatchedAt: c.at}, now, DefaultCallTimeout); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// A start-up turn a tick reads as reconciliation's, while a Resettle takes a
// new stock, stays in the new one: the tick read it under the old stock.
func TestResettleKeepsAStartUpTurnReadBefore(t *testing.T) {
	r := loopRig(t)
	id, _ := r.started(t)
	before := len(r.events(t, id))
	h := fakeharness.New()
	h.Adopt(id+":draft:1", "fr_1")
	e := r.restarted(t, h)
	r.pastLag(t)
	var reads atomic.Int32
	h.OnRead(func(ctx context.Context, _ string) (adapter.RunOutcome, error) {
		switch reads.Add(1) {
		case 1, 3:
			// Reconcile's read, then Resettle's, fail: the turn stays
			// pending.
			return adapter.RunOutcome{}, errors.New("harness unreachable")
		case 2:
			// The tick's read, as reconciliation's: the harness restarts
			// meanwhile and the host resettles.
			if err := e.Resettle(ctx); err != nil {
				t.Error(err)
			}
			return adapter.RunOutcome{State: adapter.StateRunning}, nil
		}
		return adapter.RunOutcome{State: adapter.StateUnknown}, nil
	})
	reconcile(t, e)
	tick(t, e)
	if settling, _ := e.settling(r.rows(t, id)[0].ID); !settling {
		t.Fatal("the tick's read took the turn out of the new stock")
	}
	tick(t, e)
	if got := byActor(t, r, id, before); len(got) < 2 || got[0] != "lost "+reconciled {
		t.Errorf("written: %q", got)
	}
}

// A provider policy other than fleet is judged on the provider each turn
// ran on: StartRun refuses one when the harness cannot report it.
func TestPolicyNeedsRuntime(t *testing.T) {
	const blind = " cannot start: providers: %s needs the provider each turn ran on, and the harness cannot report which provider ran"
	newBlind := func(t *testing.T, reports bool) *rig {
		r := newRig(t, loopSrc("fleet", "fleet", ""), nil)
		r.addPipeline(t, loopSrc("sub", "subscription", ""))
		r.addPipeline(t, loopSrc("allowed", "{ allow: [included] }", ""))
		caps := capsWith("included")
		caps.ReportsRuntime = reports
		r.h.SetCapabilities(caps)
		return r
	}

	t.Run("refused on a harness that cannot report the runtime", func(t *testing.T) {
		r := newBlind(t, false)
		for _, c := range []struct{ pipeline, policy string }{{"sub", "subscription"}, {"allowed", "allow"}} {
			_, err := r.e.StartRun(context.Background(), c.pipeline, nil, StartOptions{})
			if !errors.Is(err, ErrInvalid) || err.Error() != "pipeline "+c.pipeline+fmt.Sprintf(blind, c.policy) {
				t.Errorf("%s: %v", c.pipeline, err)
			}
		}
		id := r.start(t, "fleet", nil)
		r.tick(t)
		if sr := r.live(t, id); sr.State != store.StateWorking {
			t.Errorf("fleet: %+v", sr)
		}
	})

	t.Run("started on one that can", func(t *testing.T) {
		r := newBlind(t, true)
		for _, p := range []string{"sub", "allowed"} {
			r.start(t, p, nil)
		}
	})

	t.Run("the harness's error when it cannot be read", func(t *testing.T) {
		r := newBlind(t, true)
		r.h.OnCapabilities(func(context.Context) error { return errors.New("harness down") })
		if _, err := r.e.StartRun(context.Background(), "sub", nil, StartOptions{}); err == nil || errors.Is(err, ErrInvalid) ||
			err.Error() != "harness down" {
			t.Errorf("sub: %v", err)
		}
		r.start(t, "fleet", nil)
	})
}
