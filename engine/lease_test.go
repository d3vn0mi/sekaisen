package engine

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/scheduler"
	"github.com/d3vn0mi/sekaisen/store"
)

// aheadOfLease gives an engine a clock a lease and a minute ahead of the
// rig's: every lease the rig's engines take has lapsed by it.
func aheadOfLease(o *Options) {
	o.Clock = NewManualClock(t0.Add(leaseCalls*DefaultCallTimeout + time.Minute))
}

// withinLimits checks the turns the harness was asked to start, none of
// which has ended: no more of them than lanes, and never two in one session.
func withinLimits(t *testing.T, r *rig, lanes int) {
	t.Helper()
	turns, sessions := map[string]bool{}, map[string]string{}
	for _, call := range r.h.Calls() {
		turns[call.IdempotencyKey] = true
		if k, ok := sessions[call.SessionKey]; ok && k != call.IdempotencyKey {
			t.Errorf("two turns in session %s: %s and %s", call.SessionKey, k, call.IdempotencyKey)
		}
		sessions[call.SessionKey] = call.IdempotencyKey
	}
	if len(turns) > lanes {
		t.Errorf("%d turns live on %d lanes: %q", len(turns), lanes, keys(r))
	}
}

// A reservation another engine's live lease holds is neither sent again
// nor released: engine A is inside X's harness call while engine B ticks
// twice, with no pause and with a pause written meanwhile. B counts X and
// leaves its row exactly as it is.
func TestLiveLeaseLeftAlone(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(map[bool]string{false: "no pause", true: "a pause"}[paused], func(t *testing.T) {
			s := &reservedSpy{}
			r := newRig(t, agentSrc(""), nil)
			lanes(r, 1)
			b := r.engine(t, r.h, scheduled(s))
			x := r.start(t, "draft", nil)
			xID := r.live(t, x).ID
			var once atomic.Bool
			r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
				if !once.CompareAndSwap(false, true) {
					return nil
				}
				held := readStageRun(t, r.st, xID)
				if !reservation(held) || !held.ReservedUntil.Equal(t0.Add(leaseCalls*DefaultCallTimeout)) {
					t.Errorf("x inside A's call: %+v", held)
				}
				if paused {
					putLimit(t, r.st, store.Limit{Scope: "provider", Key: "included", PausedUntil: t0.Add(time.Hour), Reason: "limit", SetAt: t0})
				}
				for tick := range 2 {
					if err := b.Tick(context.Background()); err != nil {
						t.Error(err)
					}
					in := s.last()
					if got := slotIDs(in.Reserved); !reflect.DeepEqual(got, []string{xID}) || slices.Contains(candidateIDs(in), xID) {
						t.Errorf("B's tick %d: reserved %q, candidates %q", tick, got, candidateIDs(in))
					}
					if got := readStageRun(t, r.st, xID); !reflect.DeepEqual(got, held) {
						t.Errorf("B's tick %d wrote x:\n got %+v\nwant %+v", tick, got, held)
					}
				}
				return nil
			})
			r.tick(t)
			if got := keys(r); !reflect.DeepEqual(got, []string{x + ":draft:1"}) {
				t.Errorf("calls %q", got)
			}
			if sr := r.live(t, x); sr.State != store.StateWorking || !sr.ReservedUntil.IsZero() {
				t.Errorf("x: %+v", sr)
			}
			noReports(t, r)
		})
	}
}

// A pass leases every reservation it records, not only the one it is
// calling for: engine B, ticking inside the call of the first of engine
// A's two turns, leaves the second as it is, and A then sends it.
func TestQueuedReservationLeased(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	lanes(r, 2)
	b := r.engine(t, r.h)
	z := r.start(t, "draft", nil)
	r.advance(t, time.Millisecond)
	x := r.start(t, "draft", nil)
	xID := r.live(t, x).ID
	var once atomic.Bool
	r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
		if !once.CompareAndSwap(false, true) {
			return nil
		}
		held := readStageRun(t, r.st, xID)
		if !reservation(held) || !held.ReservedUntil.Equal(t0.Add(time.Millisecond+leaseCalls*DefaultCallTimeout)) {
			t.Errorf("x inside the call of z: %+v", held)
		}
		if err := b.Tick(context.Background()); err != nil {
			t.Error(err)
		}
		if got := readStageRun(t, r.st, xID); !reflect.DeepEqual(got, held) {
			t.Errorf("B wrote x:\n got %+v\nwant %+v", got, held)
		}
		return nil
	})
	r.tick(t)
	if got := keys(r); !reflect.DeepEqual(got, []string{z + ":draft:1", x + ":draft:1"}) {
		t.Errorf("calls %q", got)
	}
	noReports(t, r)
}

// The lease is renewed just before each call, so it covers that call
// however long the turns before it in the pass took: engine A's first call
// outlasts a lease, and engine B, ticking inside A's second call, still
// finds that reservation held.
func TestLeaseRenewedBeforeTheCall(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	lanes(r, 2)
	b := r.engine(t, r.h)
	z := r.start(t, "draft", nil)
	r.advance(t, time.Millisecond)
	x := r.start(t, "draft", nil)
	r.h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
		switch p.IdempotencyKey {
		case z + ":draft:1":
			r.advance(t, leaseCalls*DefaultCallTimeout+time.Minute)
		case x + ":draft:1":
			r.h.BeforeStart(nil)
			if err := b.Tick(context.Background()); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	r.tick(t)
	if got := keys(r); !reflect.DeepEqual(got, []string{z + ":draft:1", x + ":draft:1"}) {
		t.Errorf("calls %q", got)
	}
	noReports(t, r)
}

// A lapsed lease, as a stopped engine leaves it, is taken by exactly one
// of two engines: the first to admit it sets its own lease, and the other,
// ticking inside that call, leaves it.
func TestLapsedLeaseTakenByOne(t *testing.T) {
	for _, lease := range []string{"lapsed", "cleared"} {
		t.Run(lease, func(t *testing.T) {
			r := newRig(t, agentSrc(""), nil)
			b := r.engine(t, r.h)
			x := r.start(t, "draft", nil)
			xID := r.live(t, x).ID
			edit(t, r.st, xID, func(sr *store.StageRun) {
				sr.DispatchSeq = 1
				if lease == "lapsed" {
					sr.ReservedUntil = t0
				}
			})
			r.advance(t, time.Millisecond)
			var once atomic.Bool
			r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
				if once.CompareAndSwap(false, true) {
					if err := b.Tick(context.Background()); err != nil {
						t.Error(err)
					}
				}
				return nil
			})
			r.tick(t)
			if got := keys(r); !reflect.DeepEqual(got, []string{x + ":draft:1"}) {
				t.Errorf("calls %q", got)
			}
			if sr := r.live(t, x); sr.State != store.StateWorking || sr.DispatchSeq != 1 {
				t.Errorf("x: %+v", sr)
			}
			noReports(t, r)
		})
	}
}

// A failed start clears the lease, so the next pass of one engine, either
// one, sends it again under the same key, and the other engine, ticking
// inside that call, leaves it.
func TestFailedStartResentByOneEngine(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	b := r.engine(t, r.h)
	x := r.start(t, "draft", nil)
	xID := r.live(t, x).ID
	var calls atomic.Int32
	r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
		switch calls.Add(1) {
		case 1:
			return errStoreDown
		case 2:
			// B's resend: A ticks inside it.
			r.tick(t)
		}
		return nil
	})
	r.tick(t)
	if sr := readStageRun(t, r.st, xID); !reservation(sr) || sr.StartError == "" || !sr.ReservedUntil.IsZero() {
		t.Fatalf("after the failed start: %+v", sr)
	}
	if err := b.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := keys(r); !reflect.DeepEqual(got, []string{x + ":draft:1", x + ":draft:1"}) {
		t.Errorf("calls %q", got)
	}
	if sr := r.live(t, x); sr.State != store.StateWorking || sr.DispatchSeq != 1 || sr.StartError != "" {
		t.Errorf("x: %+v", sr)
	}
}

// A start that fails again with the same error clears the lease again,
// though nothing new is logged: each tick sends the turn once more until
// it starts.
func TestRepeatedStartFailureResent(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	x := r.start(t, "draft", nil)
	var calls atomic.Int32
	r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
		if calls.Add(1) <= 2 {
			return errStoreDown
		}
		return nil
	})
	for range 3 {
		r.tick(t)
	}
	if got := keys(r); len(got) != 3 || got[2] != x+":draft:1" {
		t.Errorf("calls %q", got)
	}
	if got := startFailures(t, r, x); len(got) != 1 {
		t.Errorf("start failures logged %q, want one", got)
	}
	if sr := r.live(t, x); sr.State != store.StateWorking {
		t.Errorf("x: %+v", sr)
	}
}

// The engine that made a reservation does not release a reservation
// another engine took since. Engine A reserves Z and X in one pass and is
// inside Z's call when engine B, whose clock is a lease ahead, takes both
// (Z's turn comes back to it as the same turn) and enters X's call. A
// limit is written then. A's recheck of X finds the pause, but A no longer
// holds X, so X stays reserved, A's next pass counts it, and W, which
// shares X's session and which the limit does not hold, waits.
func TestMakerDoesNotReleaseATakenReservation(t *testing.T) {
	session := "    session: project\n"
	r := newRig(t, agentSrc(session), nil)
	r.addPipeline(t, strings.Replace(agentSrc(session), "id: draft\n", "id: keyed\nproviders: { allow: [key-1] }\n", 1))
	lanes(r, 2)
	b := r.engine(t, r.h, aheadOfLease)
	z := r.start(t, "draft", map[string]any{"project": "q"})
	r.advance(t, time.Millisecond)
	x := r.start(t, "draft", map[string]any{"project": "p"})
	r.advance(t, time.Millisecond)
	w := r.start(t, "keyed", map[string]any{"project": "p"})
	zKey, xKey := z+":draft:1", x+":draft:1"

	var (
		mu       sync.Mutex
		seen     = map[string]int{}
		bInX     = make(chan struct{})
		releaseB = make(chan struct{})
		bDone    = make(chan error, 1)
	)
	r.h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
		mu.Lock()
		seen[p.IdempotencyKey]++
		n := seen[p.IdempotencyKey]
		mu.Unlock()
		switch {
		case p.IdempotencyKey == zKey && n == 1:
			// A's call of Z: B ticks meanwhile and enters X's call.
			go func() { bDone <- b.Tick(t.Context()) }()
			<-bInX
			putLimit(t, r.st, store.Limit{Scope: "provider", Key: "included", PausedUntil: t0.Add(time.Hour), Reason: "limit", SetAt: t0})
		case p.IdempotencyKey == xKey && n == 1:
			// B's call of X, held until A's pass and A's next pass are done.
			close(bInX)
			<-releaseB
		}
		return nil
	})
	r.tick(t)
	if sr := r.live(t, x); !reservation(sr) {
		t.Errorf("x released while B starts its turn: %+v", sr)
	}
	r.tick(t)
	withinLimits(t, r, 2)
	if sr := r.live(t, w); sr.State != store.StateSubmitted || sr.WaitReason != scheduler.WIPReason("drafter") {
		t.Errorf("w: %+v", sr)
	}
	close(releaseB)
	if err := <-bDone; err != nil {
		t.Fatal(err)
	}
	withinLimits(t, r, 2)
	if got := keys(r); !reflect.DeepEqual(got, []string{zKey, zKey, xKey}) {
		t.Errorf("calls %q", got)
	}
	if sr := r.live(t, x); sr.State != store.StateWorking {
		t.Errorf("x: %+v", sr)
	}
	noReports(t, r)
}

// A start abandoned at the call timeout keeps its lease: the harness may
// still be starting the turn, so another engine neither resends it nor
// clears it before the lease lapses, and sends it, under the same key,
// once it has.
func TestAbandonedStartKeepsItsLease(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	hung := &scripted{}
	hung.start = func(context.Context, adapter.StartTurn) (string, error) {
		<-release // ignores its ctx
		return "", errStoreDown
	}
	r := newRig(t, agentSrc(""), nil)
	hung.Harness = r.h
	const callTimeout = 50 * time.Millisecond
	a := r.engine(t, r.h, func(o *Options) { o.Harness, o.CallTimeout = hung, callTimeout })
	b := r.engine(t, r.h, func(o *Options) { o.CallTimeout = callTimeout })
	x := r.start(t, "draft", nil)
	xID := r.live(t, x).ID

	if err := a.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	held := readStageRun(t, r.st, xID)
	if !reservation(held) || !strings.Contains(held.StartError, "timed out") || !held.ReservedUntil.Equal(t0.Add(leaseCalls*callTimeout)) {
		t.Fatalf("after the abandoned start: %+v", held)
	}
	for range 2 {
		if err := b.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := keys(r); len(got) != 0 {
		t.Errorf("resent inside the lease: %q", got)
	}
	if got := readStageRun(t, r.st, xID); !reflect.DeepEqual(got, held) {
		t.Errorf("B wrote x:\n got %+v\nwant %+v", got, held)
	}

	r.advance(t, leaseCalls*callTimeout)
	if err := b.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := keys(r); !reflect.DeepEqual(got, []string{x + ":draft:1"}) {
		t.Errorf("calls after the lease lapsed %q", got)
	}
	if sr := r.live(t, x); sr.State != store.StateWorking || sr.DispatchSeq != 1 || !sr.ReservedUntil.IsZero() {
		t.Errorf("x: %+v", sr)
	}
}

// A pause found on a reservation taken over does not release it: the turn
// may already be live in the harness under the same sequence, sent by a
// call that was abandoned, answered with an error, or cut off by a ctx
// that ended before a restart. The engine that takes it over finds the
// pause, does not send, and keeps it reserved with its lease cleared, so
// W, in X's session or lane and not held by the limit, waits, and X goes
// out again under the same key once the pause ends.
func TestPauseKeepsATakenReservation(t *testing.T) {
	for _, c := range []struct {
		mode, session string
		lanes         int
		reason        string
	}{
		{"abandoned", "    session: project\n", 2, scheduler.WIPReason("drafter")},
		{"answered", "    session: project\n", 2, scheduler.WIPReason("drafter")},
		{"ctx-ended-then-restart", "    session: project\n", 2, scheduler.WIPReason("drafter")},
		{"abandoned-one-lane", "", 1, scheduler.LaneFull},
	} {
		t.Run(c.mode, func(t *testing.T) {
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			r := newRig(t, agentSrc(c.session), nil)
			r.addPipeline(t, strings.Replace(agentSrc(c.session), "id: draft\n", "id: keyed\nproviders: { allow: [key-1] }\n", 1))
			lanes(r, c.lanes)
			project := map[string]any{"project": "p"}
			x := r.start(t, "draft", project)
			r.advance(t, time.Millisecond)
			w := r.start(t, "keyed", project)
			xKey := x + ":draft:1"
			var mu sync.Mutex
			live := map[string]string{} // turn key -> session: the turns the harness started
			first := true
			tickCtx, stop := context.WithCancel(context.Background())
			defer stop()
			hung := &scripted{Harness: r.h}
			hung.start = func(ctx context.Context, p adapter.StartTurn) (string, error) {
				mu.Lock()
				live[p.IdempotencyKey] = p.SessionKey // the harness starts it
				ambiguous := p.IdempotencyKey == xKey && first
				first = false
				mu.Unlock()
				if ambiguous {
					switch c.mode {
					case "answered":
					case "ctx-ended-then-restart":
						stop()
						<-release
					default:
						<-release // the answer never comes in time
					}
					return "", errStoreDown
				}
				return r.h.StartTurn(ctx, p)
			}
			const callTimeout = 50 * time.Millisecond
			a := r.engine(t, r.h, func(o *Options) { o.Harness, o.CallTimeout = hung, callTimeout })
			if err := a.Tick(tickCtx); err != nil && c.mode != "ctx-ended-then-restart" {
				t.Fatal(err)
			}
			if c.mode == "ctx-ended-then-restart" {
				a = r.engine(t, r.h, func(o *Options) { o.Harness, o.CallTimeout = hung, callTimeout })
			}
			putLimit(t, r.st, store.Limit{Scope: "provider", Key: "included", PausedUntil: t0.Add(time.Hour), Reason: "limit", SetAt: t0})
			r.advance(t, leaseCalls*callTimeout+time.Millisecond)
			for tick := range 2 {
				if err := a.Tick(context.Background()); err != nil {
					t.Fatal(err)
				}
				if sr := r.live(t, x); !reservation(sr) || leased(sr, r.clock.Now()) || !sr.HeldSince.IsZero() || sr.DispatchSeq != 1 {
					t.Errorf("tick %d: x released or still leased: %+v", tick, sr)
				}
				if sr := r.live(t, w); sr.State != store.StateSubmitted || sr.WaitReason != c.reason {
					t.Errorf("tick %d: w %+v", tick, sr)
				}
			}
			checkLive := func() {
				t.Helper()
				mu.Lock()
				defer mu.Unlock()
				sessions := map[string]int{}
				for _, s := range live {
					sessions[s]++
				}
				for s, n := range sessions {
					if n > 1 {
						t.Errorf("%d turns live in session %s", n, s)
					}
				}
				if len(live) > c.lanes {
					t.Errorf("%d turns live on %d lanes", len(live), c.lanes)
				}
			}
			checkLive()

			r.advance(t, time.Hour)
			if err := a.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			checkLive()
			if got := keys(r); !reflect.DeepEqual(got, []string{xKey}) {
				t.Errorf("calls after the pause %q", got)
			}
			if sr := r.live(t, x); sr.State != store.StateWorking || sr.DispatchSeq != 1 {
				t.Errorf("x after the pause: %+v", sr)
			}
		})
	}
}

// A reservation nobody holds, under a live pause, is left alone: no engine
// stamps it, clears it or writes a wait on it, so its version stays put
// tick after tick. It still counts toward capacity. Once the pause lifts,
// exactly one engine takes it and sends it.
func TestPausedFreeReservationLeftAlone(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	b := r.engine(t, r.h)
	r.addPipeline(t, strings.Replace(agentSrc(""), "id: draft\n", "id: keyed\nproviders: { allow: [key-1] }\n", 1))
	lanes(r, 1)
	x := r.start(t, "draft", nil)
	r.advance(t, time.Millisecond)
	w := r.start(t, "keyed", nil) // not under the pause
	var calls atomic.Int32
	r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
		if calls.Add(1) == 1 {
			return errStoreDown // answered: X is a reservation with its lease cleared
		}
		return nil
	})
	r.tick(t)
	before := r.live(t, x)
	if !reservation(before) || !before.ReservedUntil.IsZero() {
		t.Fatalf("x after the failed start: %+v", before)
	}
	putLimit(t, r.st, store.Limit{Scope: "provider", Key: "included", PausedUntil: t0.Add(time.Hour), Reason: "limit", SetAt: t0})
	for tick := range 3 {
		r.tick(t)
		if err := b.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := r.live(t, x); !reflect.DeepEqual(got, before) {
			t.Errorf("tick %d: x was written:\n got %+v\nwant %+v", tick, got, before)
		}
		if sr := r.live(t, w); sr.State != store.StateSubmitted || sr.WaitReason != scheduler.LaneFull {
			t.Errorf("tick %d: w, behind x's slot: %+v", tick, sr)
		}
	}
	if got := keys(r); !reflect.DeepEqual(got, []string{x + ":draft:1"}) {
		t.Errorf("calls during the pause %q", got)
	}

	r.advance(t, time.Hour)
	r.tick(t)
	if err := b.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := keys(r); !reflect.DeepEqual(got, []string{x + ":draft:1", x + ":draft:1"}) {
		t.Errorf("calls after the pause %q", got)
	}
	if sr := r.live(t, x); sr.State != store.StateWorking || sr.DispatchSeq != 1 {
		t.Errorf("x after the pause: %+v", sr)
	}
}

// A pause written between the admission transaction and the call, on a
// reservation the pass took over, is not recorded on it: a turn sent
// before under its sequence may be live, so the row stays a reservation,
// with no wait reason and no hold, keeping its lane and session slot, and
// only the pass's own lease is cleared. Z, ahead of X in admission order,
// hits the limit inside its own call, which is what the recheck before
// X's call is for. Once the pause lifts, X goes out under its first key.
func TestPauseMidPassKeepsATakenReservation(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	lanes(r, 2)
	z := r.start(t, "draft", nil)
	r.advance(t, time.Millisecond)
	x := r.start(t, "draft", nil)
	xID := r.live(t, x).ID
	// Sent before by an engine whose lease has lapsed.
	edit(t, r.st, xID, func(sr *store.StageRun) { sr.DispatchSeq, sr.ReservedUntil = 1, t0 })
	zKey, xKey := z+":draft:1", x+":draft:1"
	r.h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
		if p.IdempotencyKey == zKey {
			putLimit(t, r.st, store.Limit{Scope: "provider", Key: "included", PausedUntil: t0.Add(time.Hour), Reason: "limit", SetAt: t0})
		}
		return nil
	})
	r.tick(t)
	if got := keys(r); !reflect.DeepEqual(got, []string{zKey}) {
		t.Errorf("calls %q", got)
	}
	sr := r.live(t, x)
	if !reservation(sr) || !sr.ReservedUntil.IsZero() || !sr.HeldSince.IsZero() || sr.DispatchSeq != 1 {
		t.Errorf("x after the pause found before its call: %+v", sr)
	}
	if got := startFailures(t, r, x); len(got) != 0 {
		t.Errorf("start failures logged %q", got)
	}

	r.advance(t, time.Hour)
	r.tick(t)
	if got := keys(r); !reflect.DeepEqual(got, []string{zKey, xKey}) {
		t.Errorf("calls after the pause %q", got)
	}
	if sr := r.live(t, x); sr.State != store.StateWorking || sr.DispatchSeq != 1 {
		t.Errorf("x after the pause: %+v", sr)
	}
	noReports(t, r)
}

// A start error answered after the engine's lease lapsed, once another
// engine has taken the reservation over, writes nothing: no error text, no
// log entry, no lease change, so the new holder's version still holds,
// whether the late call was answered or abandoned.
func TestLateStartErrorWritesNothing(t *testing.T) {
	for _, abandoned := range []bool{false, true} {
		t.Run(map[bool]string{false: "answered", true: "abandoned"}[abandoned], func(t *testing.T) {
			r := newRig(t, agentSrc(""), nil)
			x := r.start(t, "draft", nil)
			id := r.live(t, x).ID
			edit(t, r.st, id, func(sr *store.StageRun) { sr.DispatchSeq, sr.ReservedUntil = 1, t0.Add(time.Minute) })
			former := readStageRun(t, r.st, id)
			// Another engine takes it over once the lease has lapsed.
			edit(t, r.st, id, func(sr *store.StageRun) { sr.ReservedUntil = t0.Add(time.Hour) })
			want := readStageRun(t, r.st, id)
			p := &prepared{stageRunID: id, attempt: former.Attempt, dispatchSeq: 1, version: former.Version}
			if err := r.e.commit(context.Background(), func(tc *txc) error {
				return tc.recordStartError(p, "a late answer", abandoned)
			}); err != nil {
				t.Fatal(err)
			}
			if got := readStageRun(t, r.st, id); !reflect.DeepEqual(got, want) {
				t.Errorf("the former holder wrote x:\n got %+v\nwant %+v", got, want)
			}
			if got := startFailures(t, r, x); len(got) != 0 {
				t.Errorf("start failures logged %q", got)
			}
		})
	}
}

// A recheck whose lease renewal loses its compare-and-set, to a write
// made between its read and its renewal, skips the turn: the row is
// another engine's now, so send starts nothing and returns no error.
func TestRenewalLostSkipsTheTurn(t *testing.T) {
	r, f := faultRig(t, agentSrc(""), nil)
	x := r.start(t, "draft", nil)
	xID := r.live(t, x).ID
	edit(t, r.st, xID, func(sr *store.StageRun) { sr.DispatchSeq, sr.ReservedUntil = 1, t0.Add(time.Minute) })
	held := readStageRun(t, r.st, xID)
	f.set(func(f *faultStore) { f.loseStageRunID = xID })
	p := &prepared{stageRunID: xID, attempt: held.Attempt, dispatchSeq: 1, key: x + ":draft:1", version: held.Version}
	if err := r.e.send(context.Background(), p, fakeharness.DefaultCapabilities()); err != nil {
		t.Errorf("send = %v, want a skip", err)
	}
	if got := keys(r); len(got) != 0 {
		t.Errorf("calls %q", got)
	}
	if got := readStageRun(t, r.st, xID); !reflect.DeepEqual(got, held) {
		t.Errorf("x was written:\n got %+v\nwant %+v", got, held)
	}
}

// The listings may read a lease lapsed that its holder has renewed since:
// the row the claim locks is read once more, and a live lease there is
// left alone, neither sent nor written.
func TestClaimReadsTheLease(t *testing.T) {
	r, f := faultRig(t, agentSrc(""), nil)
	x := r.start(t, "draft", nil)
	xID := r.live(t, x).ID
	edit(t, r.st, xID, func(sr *store.StageRun) { sr.DispatchSeq, sr.ReservedUntil = 1, t0.Add(time.Hour) })
	held := readStageRun(t, r.st, xID)
	f.set(func(f *faultStore) { f.lapsedListed = xID })
	r.advance(t, time.Millisecond)
	r.tick(t)
	if got := keys(r); len(got) != 0 {
		t.Errorf("calls %q", got)
	}
	if got := readStageRun(t, r.st, xID); !reflect.DeepEqual(got, held) {
		t.Errorf("x was written:\n got %+v\nwant %+v", got, held)
	}
	noReports(t, r)
}
