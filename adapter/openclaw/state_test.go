package openclaw

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
)

// watchState reads the adapter's state from another goroutine until the
// test ends, as a health endpoint does, so the race detector sees it.
func watchState(t *testing.T, a *Adapter) {
	t.Helper()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = a.State()
				time.Sleep(time.Millisecond)
			}
		}
	}()
	t.Cleanup(func() { close(stop); wg.Wait() })
}

// TestStateThroughPairingAndDrop: the state while the pairing waits for
// approval names the request, after the approval it is connected and
// paired, and after a drop it stays paired but not connected.
func TestStateThroughPairingAndDrop(t *testing.T) {
	g := newFakeGateway(t)
	r := newRunning(t, g, nil)
	if st := r.a.State(); st != (State{}) {
		t.Fatalf("before Run: %+v", st)
	}
	watchState(t, r.a)
	r.start()
	// The state is set before the wait is reported, so wait for both: the
	// request in the state must be one the owner is told to approve.
	var st State
	waitFor(t, "the pairing request in the state and in a report", func() bool {
		st = r.a.State()
		return st.PairingRequest != "" && strings.Contains(r.messages(), "openclaw devices approve "+st.PairingRequest)
	})
	if st.Connected || st.Paired || !strings.HasPrefix(st.PairingRequest, "req-") {
		t.Fatalf("waiting for approval: %+v", st)
	}
	dev := r.deviceID()
	g.approve(dev)
	waitFor(t, "the connection", r.connected)
	if st := r.a.State(); st != (State{Connected: true, Paired: true}) {
		t.Fatalf("after the approval: %+v", st)
	}
	g.set(func(g *fakeGateway) { g.dropOnAccept = 1 << 20 })
	g.dropAll()
	waitFor(t, "the drop", func() bool { return !r.a.State().Connected })
	st = r.a.State()
	if st != (State{Paired: true}) {
		t.Fatalf("after the drop: %+v", st)
	}
	assertNoSecrets(t, fmt.Sprintf("%+v %#v", st, st), g.sharedToken, g.tokenOf(dev))
}

// TestStateRefusedDeviceToken: a device token the gateway no longer knows
// ends the pairing; the device then waits for approval again.
func TestStateRefusedDeviceToken(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	r := newRunning(t, g, nil).start()
	watchState(t, r.a)
	waitFor(t, "the connection", r.connected)
	dev := r.deviceID()
	g.set(func(g *fakeGateway) { g.autoApprove = false; delete(g.paired, dev) })
	g.dropAll()
	waitFor(t, "a new pairing request", func() bool { return r.a.State().PairingRequest != "" })
	if st := r.a.State(); st.Connected || st.Paired {
		t.Fatalf("after the refused device token: %+v", st)
	}
	g.approve(dev)
	waitFor(t, "the connection", r.connected)
	if st := r.a.State(); st != (State{Connected: true, Paired: true}) {
		t.Fatalf("after the approval: %+v", st)
	}
}

// TestPairingRequestOf: only a pairing refusal names a request, and only
// an id of the gateway's form is kept.
func TestPairingRequestOf(t *testing.T) {
	for _, c := range []struct {
		details string
		id      string
		ok      bool
	}{
		{`{"code":"PAIRING_REQUIRED","requestId":"req-7"}`, "req-7", true},
		{`{"code":"PAIRING_REQUIRED","requestId":"bad id; rm -rf"}`, "", true},
		{`{"code":"PAIRING_REQUIRED"}`, "", true},
		{`{"code":"AUTH_TOKEN_MISMATCH","requestId":"req-7"}`, "", false},
		{``, "", false},
	} {
		ge := (&wireError{Code: "NOT_PAIRED", Message: "m", Details: []byte(c.details)}).gatewayError("connect")
		if id, ok := pairingRequestOf(ge); id != c.id || ok != c.ok {
			t.Errorf("%s: %q, %v; want %q, %v", c.details, id, ok, c.id, c.ok)
		}
	}
}

type ledgerRead struct {
	key        string
	fromLedger bool
}

// readWithin reads runID and fails the test if the read takes longer than
// a request could.
func (r *ledgerRig) readWithin(t *testing.T, runID string) adapter.RunOutcome {
	t.Helper()
	type result struct {
		o   adapter.RunOutcome
		err error
	}
	ch := make(chan result, 1)
	go func() {
		o, err := r.a.ReadRunOutcome(context.Background(), runID)
		ch <- result{o, err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("read %s: %v", runID, res.err)
		}
		return res.o
	case <-time.After(5 * time.Second):
		t.Fatalf("read %s did not return", runID)
		return adapter.RunOutcome{}
	}
}

func nextRead(t *testing.T, ch <-chan ledgerRead) ledgerRead {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("no ledger read reported")
		return ledgerRead{}
	}
}

// TestOnLedgerRead: a read that finds the turn's row reports true, one
// that reads unknown reports false, each once and in order; a run id that
// is not this adapter's, and a ledger that cannot be read, report nothing.
func TestOnLedgerRead(t *testing.T) {
	ch := make(chan ledgerRead, 16)
	r := newLedgerRig(t, func(o *Options) {
		o.OnLedgerRead = func(key string, fromLedger bool) { ch <- ledgerRead{key, fromLedger} }
	})
	r.l.Add("k1", runKey, "drafter", "running")
	if o := r.readWithin(t, runKey+"|k1"); o.State != adapter.StateRunning {
		t.Fatalf("%+v", o)
	}
	if got := nextRead(t, ch); got != (ledgerRead{"k1", true}) {
		t.Fatalf("%+v, want k1 from the ledger", got)
	}
	r.readWithin(t, "not-this-adapters")
	r.l.set(func(l *fakeLedger) { l.refuseLists = 1 })
	if _, err := r.a.ReadRunOutcome(context.Background(), runKey+"|k1"); err == nil {
		t.Fatal("a refused ledger read")
	}
	if o := r.readWithin(t, runKey+"|k2"); o.State != adapter.StateUnknown {
		t.Fatalf("%+v", o)
	}
	if got := nextRead(t, ch); got != (ledgerRead{"k2", false}) {
		t.Fatalf("%+v, want k2 unknown", got)
	}
	select {
	case got := <-ch:
		t.Fatalf("an extra report %+v", got)
	default:
	}
}

// TestOnLedgerReadSlowOrPanicking: a callback that panics or never returns
// does not hold up or break a read; reports past the queue are dropped,
// and the rest arrive in order.
func TestOnLedgerReadSlowOrPanicking(t *testing.T) {
	ch := make(chan ledgerRead, 2*maxQueuedLedgerReads)
	release := make(chan struct{})
	r := newLedgerRig(t, func(o *Options) {
		o.OnLedgerRead = func(key string, fromLedger bool) {
			if key == "boom" {
				panic("the host's callback failed")
			}
			if key == "k-0" {
				<-release
			}
			ch <- ledgerRead{key, fromLedger}
		}
	})
	r.l.Add("boom", runKey, "drafter", "running")
	if o := r.readWithin(t, runKey+"|boom"); o.State != adapter.StateRunning {
		t.Fatalf("the read under a panicking callback: %+v", o)
	}
	n := maxQueuedLedgerReads + 6
	for i := range n {
		r.readWithin(t, fmt.Sprintf("%s|k-%d", runKey, i))
	}
	close(release)
	// k-0 and k-1 were both queued. Once k-1 has arrived the queue has
	// room, so the report of last cannot be dropped.
	got := []ledgerRead{nextRead(t, ch), nextRead(t, ch)}
	if got[0].key != "k-0" || got[1].key != "k-1" {
		t.Fatalf("first reports %+v, want k-0 then k-1", got)
	}
	r.readWithin(t, runKey+"|last")
	for {
		rd := nextRead(t, ch)
		if rd.key == "last" {
			break
		}
		got = append(got, rd)
	}
	if len(got) == 0 || len(got) > maxQueuedLedgerReads+1 || got[0].key != "k-0" {
		t.Fatalf("%d reports before the last, first %+v; want k-0 first and at most %d", len(got), got, maxQueuedLedgerReads+1)
	}
	prev := -1
	for _, rd := range got {
		var i int
		if _, err := fmt.Sscanf(rd.key, "k-%d", &i); err != nil || i <= prev || rd.fromLedger {
			t.Fatalf("report %+v after k-%d: out of order or not unknown", rd, prev)
		}
		prev = i
	}
}

// TestLedgerReadDropsReported: reports dropped behind a slow callback are
// told through the error hook, at most once a minute, with how many.
func TestLedgerReadDropsReported(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	var told []string
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	l := &ledgerReads{
		fn: func(string, bool) { <-release },
		onDrop: func(msg string) {
			mu.Lock()
			defer mu.Unlock()
			told = append(told, msg)
		},
		now: func() time.Time { return now },
	}
	defer close(release)
	l.report("held", false) // the callback holds this one
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		l.mu.Lock()
		empty := len(l.queue) == 0
		l.mu.Unlock()
		if empty {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the callback never took the first report")
		}
	}
	for i := range maxQueuedLedgerReads {
		l.report(fmt.Sprintf("k-%d", i), false)
	}
	got := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), told...)
	}
	if len(got()) != 0 {
		t.Fatalf("told %q before any drop", got())
	}
	l.report("x-1", false)
	l.report("x-2", false)
	l.report("x-3", false)
	want := []string{"1 ledger read report was dropped: the OnLedgerRead callback is behind"}
	if g := got(); fmt.Sprint(g) != fmt.Sprint(want) {
		t.Fatalf("after three drops: %q, want %q", g, want)
	}
	now = now.Add(time.Minute)
	l.report("x-4", false)
	want = append(want, "3 ledger read reports were dropped: the OnLedgerRead callback is behind")
	if g := got(); fmt.Sprint(g) != fmt.Sprint(want) {
		t.Fatalf("a minute later: %q, want %q", g, want)
	}
}
