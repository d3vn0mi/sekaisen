package openclaw

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/limits"
)

const (
	limitText = "You've hit your weekly limit · resets 7pm (Europe/Berlin)"
	runKey    = "agent:drafter:pipe-r_7q2m8k4n1p0z"
)

// ledgerRig is an adapter connected to a fake gateway with a task ledger.
type ledgerRig struct {
	*running
	l *fakeLedger
}

func newLedgerRig(t *testing.T, tune func(o *Options)) *ledgerRig {
	t.Helper()
	l := newFakeLedger(t)
	r := newRunning(t, l.g, func(o *Options) {
		o.Agents = []string{"checker", "drafter"}
		if tune != nil {
			tune(o)
		}
	}).start()
	waitFor(t, "the connection", r.connected)
	return &ledgerRig{running: r, l: l}
}

func turn(key string) adapter.StartTurn {
	return adapter.StartTurn{
		Agent: "drafter", SessionKey: "run:r_7Q2M8K4N1P0Z:drafter", Message: "write it",
		Cap: 90 * time.Second, IdempotencyKey: key, Tools: []string{"stage_complete"},
	}
}

func (r *ledgerRig) methods() string { return strings.Join(r.g.receivedMethods(), ",") }

func (r *ledgerRig) read(t *testing.T, runID string) adapter.RunOutcome {
	t.Helper()
	o, err := r.a.ReadRunOutcome(context.Background(), runID)
	if err != nil {
		t.Fatalf("read %s: %v", runID, err)
	}
	return o
}

func TestCapabilities(t *testing.T) {
	a, err := New(Options{URL: "ws://127.0.0.1:1", Identity: "i", DeviceToken: "d"})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := a.Capabilities(context.Background())
	if err != nil || caps.TurnCap != 90*time.Minute || caps.MaxConcurrent != 8 || !caps.CanAbort ||
		caps.SubscriptionProvider != "claude-cli" || caps.ReportsRuntime || caps.AgentTools != nil {
		t.Fatalf("defaults: %+v, %v", caps, err)
	}
	a, err = New(Options{URL: "ws://127.0.0.1:1", Identity: "i", DeviceToken: "d", TurnCap: time.Minute, MaxConcurrent: 2, SubscriptionProvider: "other"})
	if err != nil {
		t.Fatal(err)
	}
	caps, _ = a.Capabilities(context.Background())
	if caps.TurnCap != time.Minute || caps.MaxConcurrent != 2 || caps.SubscriptionProvider != "other" || caps.ReportsRuntime || !caps.CanAbort {
		t.Fatalf("options: %+v", caps)
	}
	for _, o := range []Options{{TurnCap: -1}, {MaxConcurrent: -1}} {
		o.URL, o.Identity, o.DeviceToken = "ws://127.0.0.1:1", "i", "d"
		if _, err := New(o); err == nil {
			t.Errorf("%+v accepted", o)
		}
	}
}

// OpenSession does nothing, and Deliver is refused, each without a call.
func TestOpenSessionAndDeliver(t *testing.T) {
	r := newLedgerRig(t, nil)
	ctx := context.Background()
	if err := r.a.OpenSession(ctx, "drafter", "run:r_1:drafter"); err != nil {
		t.Fatal(err)
	}
	if err := r.a.Deliver(ctx, "run:r_1:drafter", "hello"); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("deliver: %v", err)
	}
	if m := r.methods(); m != "" {
		t.Fatalf("calls made: %s", m)
	}
}

func TestSessionKeyFor(t *testing.T) {
	for _, c := range []struct{ engine, agent, want string }{
		{"run:r_7Q2M8K4N1P0Z:drafter", "drafter", "agent:drafter:pipe-r_7q2m8k4n1p0z"},
		{"project:site-a:checker", "checker", "agent:checker:proj-site-a"},
		{"project:Site A/b:c:checker", "checker", "agent:checker:proj-site-a-b-c"},
		{"project:Ünïcode:checker", "checker", "agent:checker:proj--n-code"},
		{"project:a😀b:checker", "checker", "agent:checker:proj-a--b"},
		{"run:r_1:x:drafter", "Drafter", "agent:drafter:pipe-r_1"},
	} {
		got, err := sessionKeyFor(c.engine, c.agent)
		if err != nil || got != c.want {
			t.Errorf("%q: %q, %v; want %q", c.engine, got, err, c.want)
		}
	}
	for _, bad := range []string{"weird", "run::drafter", "run:r_1", "project::drafter", "project:x"} {
		if got, err := sessionKeyFor(bad, "drafter"); err == nil || !strings.Contains(err.Error(), "session key") {
			t.Errorf("%q: %q, %v", bad, got, err)
		}
	}
}

// A turn is looked up in its session's ledger, then started with the
// mapped key, its turn key, deliver false and its cap in whole seconds;
// its run id carries the session.
func TestStartTurnRequest(t *testing.T) {
	r := newLedgerRig(t, nil)
	ctx := context.Background()
	id, err := r.a.StartTurn(ctx, turn("k1"))
	if err != nil || id != runKey+"|k1" {
		t.Fatalf("%q, %v", id, err)
	}
	if m := r.methods(); m != "tasks.list,agent" {
		t.Fatalf("calls: %s", m)
	}
	req := r.l.Requests()[0]
	if req.Agent != "drafter" || req.SessionKey != runKey || req.Key != "k1" || req.Message != "write it" || req.Deliver != false || req.Timeout != 90 {
		t.Fatalf("request %+v", req)
	}
	for cap, want := range map[time.Duration]int64{1500 * time.Millisecond: 2, time.Millisecond: 1, 0: -1} {
		p := turn("k-" + cap.String())
		p.Cap = cap
		if _, err := r.a.StartTurn(ctx, p); err != nil {
			t.Fatal(err)
		}
		reqs := r.l.Requests()
		if got := reqs[len(reqs)-1].Timeout; got != want {
			t.Errorf("cap %v: timeout %d, want %d", cap, got, want)
		}
	}
	p := turn("k2")
	p.Agent, p.SessionKey = "checker", "project:Site A:checker"
	if id, err := r.a.StartTurn(ctx, p); err != nil || id != "agent:checker:proj-site-a|k2" {
		t.Fatalf("project session: %q, %v", id, err)
	}
	if o := r.read(t, id); o.State != adapter.StateRunning {
		t.Fatalf("read after the start: %+v", o)
	}
}

// What is refused before anything is sent: an agent not listed, an
// unrecognised session key, no key, and a run id too long to keep.
func TestStartTurnRefusedBeforeSending(t *testing.T) {
	r := newLedgerRig(t, nil)
	ctx := context.Background()
	for name, p := range map[string]adapter.StartTurn{
		"unlisted agent": func() adapter.StartTurn { p := turn("k"); p.Agent = "publisher"; return p }(),
		"session key":    func() adapter.StartTurn { p := turn("k"); p.SessionKey = "weird"; return p }(),
		"no key":         turn(""),
		"too long":       turn(strings.Repeat("k", 1000)),
		"separator":      func() adapter.StartTurn { p := turn("k"); p.SessionKey = "run:r|1:drafter"; return p }(),
	} {
		if _, err := r.a.StartTurn(ctx, p); err == nil || errors.Is(err, adapter.ErrMaybeStarted) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if m := r.methods(); m != "" {
		t.Fatalf("calls: %s", m)
	}
}

// A gateway that names the run under an id other than the key breaks the
// resend and the read: the turn is refused as maybe started (the lease
// holds) and the difference is reported.
func TestStartTurnRefusesAnotherRunID(t *testing.T) {
	r := newLedgerRig(t, nil)
	r.l.OnAgent(func(q *AgentReq) {
		q.Record()
		q.fc.respond(q.id, map[string]any{"runId": "gateway-chose-this", "status": "accepted"})
	})
	_, err := r.a.StartTurn(context.Background(), turn("k1"))
	if !errors.Is(err, adapter.ErrMaybeStarted) {
		t.Fatalf("another run id: %v", err)
	}
	if m := r.messages(); !strings.Contains(m, "run id other than its key") {
		t.Fatalf("not reported: %q", m)
	}
	// The same id as the key is the normal answer.
	r.l.OnAgent(nil)
	if id, err := r.a.StartTurn(context.Background(), turn("k2")); err != nil || id != runKey+"|k2" {
		t.Fatalf("the key as run id: %q, %v", id, err)
	}
}

// Resend: a key already in the ledger is returned as started and not sent
// again, whatever its row's state; a row cut by a restart then reads lost.
func TestStartTurnResendFindsTheLedger(t *testing.T) {
	r := newLedgerRig(t, nil)
	ctx := context.Background()
	if _, err := r.a.StartTurn(ctx, turn("k1")); err != nil {
		t.Fatal(err)
	}
	r.l.Restart(true) // the gateway forgets the key; its row is cut
	waitFor(t, "the reconnect", func() bool { return len(r.g.acceptTimes()) >= 2 && r.connected() })
	id, err := r.a.StartTurn(ctx, turn("k1"))
	if err != nil || id != runKey+"|k1" {
		t.Fatalf("resend: %q, %v", id, err)
	}
	if n := len(r.l.Requests()); n != 1 {
		t.Fatalf("the key was sent %d times", n)
	}
	if o := r.read(t, id); o.State != adapter.StateEnded || o.Ending != adapter.EndingLost || o.Error != restartAbort {
		t.Fatalf("the cut row reads %+v", o)
	}
	// A key whose row has finished, on a later page, is not sent either.
	r.l.set(func(l *fakeLedger) { l.pageSize = 1 })
	r.l.Add("k2", runKey, "drafter", "succeeded")
	r.l.Add("other", runKey, "drafter", "running")
	if id, err := r.a.StartTurn(ctx, turn("k2")); err != nil || id != runKey+"|k2" {
		t.Fatalf("finished: %q, %v", id, err)
	}
	if n := len(r.l.Requests()); n != 1 {
		t.Fatalf("the finished key was sent")
	}
}

// A ledger that cannot be read sends nothing, and the error is ordinary.
func TestStartTurnLedgerUnreadable(t *testing.T) {
	r := newLedgerRig(t, nil)
	r.l.set(func(l *fakeLedger) { l.refuseLists = 1 })
	_, err := r.a.StartTurn(context.Background(), turn("k1"))
	var ge *GatewayError
	if !errors.As(err, &ge) || errors.Is(err, adapter.ErrMaybeStarted) || !strings.Contains(err.Error(), "looking for it") {
		t.Fatalf("%v", err)
	}
	if n := len(r.l.Requests()); n != 0 {
		t.Fatalf("%d agent requests", n)
	}
}

// Ambiguous starts: a request that may have reached the gateway without
// its answer wraps ErrMaybeStarted; a refusal and a request never sent do
// not.
func TestStartTurnAmbiguous(t *testing.T) {
	r := newLedgerRig(t, func(o *Options) { o.RequestTimeout = 300 * time.Millisecond })
	ctx := context.Background()
	r.l.OnAgent(func(req *AgentReq) {
		switch req.Key {
		case "dropped":
			req.Drop()
		case "recorded-dropped":
			req.Record()
			req.Drop()
		case "silent":
		case "refused":
			req.Refuse("INVALID_REQUEST", "unknown agent id")
		case "unavailable":
			req.Refuse("UNAVAILABLE", "gateway draining")
		}
	})
	for _, c := range []struct {
		key  string
		also error
	}{{"dropped", ErrConnectionLost}, {"recorded-dropped", ErrConnectionLost}, {"silent", ErrTimeout}} {
		waitFor(t, "the connection", r.connected)
		_, err := r.a.StartTurn(ctx, turn(c.key))
		if !errors.Is(err, adapter.ErrMaybeStarted) || !errors.Is(err, c.also) || strings.Contains(err.Error(), "write it") {
			t.Errorf("%s: %v", c.key, err)
		}
	}
	waitFor(t, "the connection", r.connected)
	for _, key := range []string{"refused", "unavailable"} {
		_, err := r.a.StartTurn(ctx, turn(key))
		var ge *GatewayError
		if !errors.As(err, &ge) || errors.Is(err, adapter.ErrMaybeStarted) {
			t.Errorf("%s: %v", key, err)
		}
	}
	// The turn the gateway recorded before the drop is found on the resend.
	waitFor(t, "the connection", r.connected)
	before := len(r.l.Requests())
	if id, err := r.a.StartTurn(ctx, turn("recorded-dropped")); err != nil || id != runKey+"|recorded-dropped" {
		t.Fatalf("resend: %q, %v", id, err)
	}
	if len(r.l.Requests()) != before {
		t.Fatal("the recorded key was sent again")
	}
}

// With no connection nothing is sent, and the error is ordinary.
func TestStartTurnNotConnected(t *testing.T) {
	l := newFakeLedger(t)
	r := newRunning(t, l.g, func(o *Options) { o.Agents = []string{"drafter"}; o.RequestTimeout = 50 * time.Millisecond })
	_, err := r.a.StartTurn(context.Background(), turn("k1"))
	if !errors.Is(err, ErrNotConnected) || errors.Is(err, adapter.ErrMaybeStarted) {
		t.Fatalf("%v", err)
	}
}

// Every ledger status, as the gateway's public ledger names it.
func TestReadRunOutcomeStatuses(t *testing.T) {
	r := newLedgerRig(t, nil)
	r.l.SetSession(runKey, map[string]any{"modelProvider": "claude-cli", "model": "claude-sonnet-5-5"})
	for _, c := range []struct {
		status, errText string
		want            adapter.RunOutcome
	}{
		{"queued", "", adapter.RunOutcome{State: adapter.StateRunning}},
		{"running", "", adapter.RunOutcome{State: adapter.StateRunning}},
		{"succeeded", "", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK}},
		{"failed", "boom", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError, Error: "boom"}},
		{"timed_out", "", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingTimeout}},
		{"cancelled", "", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingKilled}},
		// A task the gateway marked lost reads failed with its lost text.
		{"lost", "backing session missing", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingLost, Error: "backing session missing"}},
	} {
		r.l.Add("k-"+c.status, runKey, "drafter", c.status)
		if c.errText != "" {
			r.l.Finish("k-"+c.status, c.status, c.errText, "")
		}
		got := r.read(t, runKey+"|k-"+c.status)
		if c.want.State == adapter.StateEnded && c.want.Ending != adapter.EndingLost {
			c.want.Runtime = &adapter.Runtime{Provider: "claude-cli", Model: "claude-sonnet-5-5"}
		}
		if !sameOutcome(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.status, got, c.want)
		}
	}
}

func sameOutcome(a, b adapter.RunOutcome) bool {
	if (a.Runtime == nil) != (b.Runtime == nil) || (a.Runtime != nil && *a.Runtime != *b.Runtime) {
		return false
	}
	a.Runtime, b.Runtime = nil, nil
	return a == b
}

// A turn the gateway cut ends lost; text that only resembles it does not.
func TestReadRunOutcomeCutByGateway(t *testing.T) {
	r := newLedgerRig(t, nil)
	for i, c := range []struct {
		errText, summary string
		lost             bool
	}{
		{restartAbort, "", true},
		{"gateway is draining for restart", "", true},
		{"Gateway is draining; new tasks are not accepted", "", true},
		{"gateway runtime reset", "", true},
		{"backing session missing", "", true},
		{"owning process exited", "", true},
		{"Native subagent stopped reporting progress", "", true},
		{restartAbort + ", then something else", "", false},
		{"tool failed: the queue said gateway is draining", "", false},
		{"", "gateway is draining for restart", false},
		{"", restartAbort, false},
	} {
		key := "k" + string(rune('a'+i))
		r.l.Add(key, runKey, "drafter", "running")
		r.l.Finish(key, "failed", c.errText, c.summary)
		o := r.read(t, runKey+"|"+key)
		if lost := o.Ending == adapter.EndingLost; lost != c.lost || o.State != adapter.StateEnded {
			t.Errorf("error %q, summary %q: %+v", c.errText, c.summary, o)
		}
	}
}

// Only the gateway's own error can carry a usage-limit refusal: a summary
// or a task result is the agent's output, so a refusal line there is never
// the turn's error, ended in error or ok.
func TestReadRunOutcomeRefusalOnlyFromTheGatewaysError(t *testing.T) {
	r := newLedgerRig(t, nil)
	long := strings.Repeat("the tool said something long. ", 6)
	for _, c := range []struct {
		key, status, errText, summary, want string
		refusal                             bool
	}{
		{"summary", "failed", "generic", limitText, "generic", false},
		{"long-summary", "failed", "generic", long + limitText, "generic", false},
		{"no-error", "failed", "", limitText, "", false},
		// The gateway's sanitising puts a warning sign before the line.
		{"in-error", "failed", "⚠️ " + limitText, "other", "⚠️ " + limitText, true},
		{"ok", "succeeded", "", long + limitText, "", false},
	} {
		r.l.Add(c.key, runKey, "drafter", "running")
		r.l.Finish(c.key, c.status, c.errText, c.summary)
		o := r.read(t, runKey+"|"+c.key)
		line, refusal := limits.RefusalLine(o.Error)
		if o.Error != c.want || refusal != c.refusal || (refusal && line != limitText) {
			t.Errorf("%s: %+v; want error %q", c.key, o, c.want)
		}
		if c.status == "succeeded" && o.Ending != adapter.EndingOK {
			t.Errorf("%s: %+v", c.key, o)
		}
	}
	r.l.mu.Lock()
	gets := len(r.l.gets)
	r.l.mu.Unlock()
	if gets != 0 {
		t.Fatalf("%d tasks.get calls for errors the gateway did not cut", gets)
	}
}

// The 120-character cut: a cut error sends the read to tasks.get, whose
// error is used when it is longer; a cut refusal line at the error's start
// still reads; the result is never used.
func TestReadRunOutcomeCutError(t *testing.T) {
	r := newLedgerRig(t, nil)
	long := strings.Repeat("the tool said something long. ", 6)
	r.l.Add("cut", runKey, "drafter", "running")
	r.l.Finish("cut", "failed", long+"end", limitText)
	o := r.read(t, runKey+"|cut")
	if !strings.HasSuffix(o.Error, cutMark) || len([]rune(o.Error)) != 120 {
		t.Fatalf("a cut error with nothing longer: %q", o.Error)
	}
	r.l.Add("cut-refusal", runKey, "drafter", "running")
	r.l.Finish("cut-refusal", "failed", limitText+" "+long, "")
	o = r.read(t, runKey+"|cut-refusal")
	if _, ok := limits.RefusalLine(o.Error); !ok || !strings.HasSuffix(o.Error, cutMark) {
		t.Fatalf("a refusal at the start of a cut error: %q", o.Error)
	}
	r.l.mu.Lock()
	gets := slices.Clone(r.l.gets)
	r.l.mu.Unlock()
	if len(gets) != 2 {
		t.Fatalf("tasks.get calls %v, want one per cut error", gets)
	}
	// A task view with the error whole is used; its result never is.
	full := long + "the end of the error"
	r.g.handle("tasks.get", func(fc *fakeConn, id string, p *format.Object) {
		fc.respond(id, map[string]any{"task": map[string]any{
			"id": paramString(p, "taskId"), "status": "failed", "error": full, "result": limitText,
		}})
	})
	if o := r.read(t, runKey+"|cut"); o.Error != full {
		t.Fatalf("the whole error: %q", o.Error)
	}
	// A task gone before tasks.get keeps the cut text.
	r.g.handle("tasks.get", func(fc *fakeConn, id string, p *format.Object) {
		fc.fail(id, "INVALID_REQUEST", "task not found: "+paramString(p, "taskId"), nil)
	})
	if o := r.read(t, runKey+"|cut"); o.Ending != adapter.EndingError || !strings.HasSuffix(o.Error, cutMark) {
		t.Fatalf("a task gone: %+v", o)
	}
}

func TestCutText(t *testing.T) {
	if got := cutText(strings.Repeat("x", 130), 120); got != strings.Repeat("x", 119)+cutMark {
		t.Fatalf("%q", got)
	}
	if got := cutText(" a \n b  ", 120); got != "a b" {
		t.Fatalf("%q", got)
	}
	if got := cutText(strings.Repeat("x", 118)+"😀😀", 120); got != strings.Repeat("x", 118)+cutMark {
		t.Fatalf("a pair is never split: %q", got)
	}
}

// Unknown: no row carries the run, or the run id is not this adapter's.
func TestReadRunOutcomeUnknown(t *testing.T) {
	r := newLedgerRig(t, nil)
	r.l.Add("other", runKey, "drafter", "running")
	if o := r.read(t, runKey+"|k1"); o.State != adapter.StateUnknown {
		t.Fatalf("%+v", o)
	}
	before := r.methods()
	for _, id := range []string{"k1", "", "|k1", runKey + "|", "x:y|k1"} {
		if o := r.read(t, id); o.State != adapter.StateUnknown {
			t.Fatalf("%q: %+v", id, o)
		}
	}
	if r.methods() != before {
		t.Fatal("a run id not this adapter's was looked up")
	}
}

// The newest row of a run decides.
func TestReadRunOutcomeNewestRow(t *testing.T) {
	r := newLedgerRig(t, nil)
	r.l.Add("k1", runKey, "drafter", "failed")
	r.l.Add("k1", runKey, "drafter", "succeeded")
	if o := r.read(t, runKey+"|k1"); o.Ending != adapter.EndingOK {
		t.Fatalf("%+v", o)
	}
	r.l.Add("k1", runKey, "drafter", "running")
	if o := r.read(t, runKey+"|k1"); o.State != adapter.StateRunning {
		t.Fatalf("a newer running row: %+v", o)
	}
}

// The ledger is read page by page; an expired cursor restarts the read
// once; a failure is an error, never unknown.
func TestReadRunOutcomePaging(t *testing.T) {
	r := newLedgerRig(t, nil)
	r.l.Add("k1", runKey, "drafter", "succeeded")
	for range 4 {
		r.l.Add("other", runKey, "drafter", "running")
	}
	r.l.set(func(l *fakeLedger) { l.pageSize = 2 })
	if o := r.read(t, runKey+"|k1"); o.Ending != adapter.EndingOK {
		t.Fatalf("on the last page: %+v", o)
	}
	r.l.set(func(l *fakeLedger) { l.expireCursors = 1 })
	if o := r.read(t, runKey+"|k1"); o.Ending != adapter.EndingOK {
		t.Fatalf("after an expired cursor: %+v", o)
	}
	ctx := context.Background()
	r.l.set(func(l *fakeLedger) { l.expireCursors = 2 })
	if _, err := r.a.ReadRunOutcome(ctx, runKey+"|k1"); err == nil || !strings.Contains(err.Error(), "cursor") {
		t.Fatalf("a cursor expired twice: %v", err)
	}
	r.l.set(func(l *fakeLedger) { l.refuseLists = 1 })
	if _, err := r.a.ReadRunOutcome(ctx, runKey+"|k1"); err == nil {
		t.Fatal("a refused read read as an outcome")
	}
	r.l.set(func(l *fakeLedger) { l.pageSize = 1 })
	for range maxLedgerPages {
		r.l.Add("other", runKey, "drafter", "running")
	}
	if _, err := r.a.ReadRunOutcome(ctx, runKey+"|k1"); err == nil || !strings.Contains(err.Error(), "pages") {
		t.Fatalf("an endless ledger: %v", err)
	}
}

// A row updated while the ledger is read moves to the front, and the
// gateway expires the cursor of a ledger that changed: the read starts
// again and finds the row, running.
func TestReadRunOutcomeRowUpdatedMidWalk(t *testing.T) {
	r := newLedgerRig(t, nil)
	r.l.Add("k1", runKey, "drafter", "running")
	for range 3 {
		r.l.Add("other", runKey, "drafter", "running")
	}
	var once sync.Once
	r.l.set(func(l *fakeLedger) {
		l.pageSize = 2
		l.afterPage = func(l *fakeLedger, cursored bool) {
			if !cursored {
				once.Do(func() { l.Finish("k1", "running", "", "") })
			}
		}
	})
	if o := r.read(t, runKey+"|k1"); o.State != adapter.StateRunning {
		t.Fatalf("a row updated mid-walk: %+v", o)
	}
}

// A gateway whose cursors do not expire still must not lose a row that
// moved to the front during the walk: a multi-page walk that finds
// nothing reads the first page once more.
func TestReadRunOutcomeLooseCursorRereadsFirstPage(t *testing.T) {
	r := newLedgerRig(t, nil)
	r.l.Add("k1", runKey, "drafter", "running")
	for range 3 {
		r.l.Add("other", runKey, "drafter", "running")
	}
	var once sync.Once
	r.l.set(func(l *fakeLedger) {
		l.pageSize, l.looseCursors = 2, true
		l.afterPage = func(l *fakeLedger, cursored bool) {
			if !cursored {
				once.Do(func() { l.Finish("k1", "running", "", "") })
			}
		}
	})
	if o := r.read(t, runKey+"|k1"); o.State != adapter.StateRunning {
		t.Fatalf("a row moved to the front during the walk: %+v", o)
	}
	// A run with no row anywhere is still unknown, after one more read of
	// the first page.
	r.l.set(func(l *fakeLedger) { l.afterPage = nil })
	if o := r.read(t, runKey+"|nobody"); o.State != adapter.StateUnknown {
		t.Fatalf("a missing run: %+v", o)
	}
}

// The runtime is the session's, the active fallback's when one is named,
// and nothing when either part is missing.
func TestReadRunOutcomeRuntime(t *testing.T) {
	r := newLedgerRig(t, nil)
	r.l.Add("k1", runKey, "drafter", "succeeded")
	for _, c := range []struct {
		row  map[string]any
		want *adapter.Runtime
	}{
		{nil, nil},
		{map[string]any{"modelProvider": "claude-cli"}, nil},
		{map[string]any{"modelProvider": "claude-cli", "model": "m1"}, &adapter.Runtime{Provider: "claude-cli", Model: "m1"}},
		{map[string]any{"modelProvider": "claude-cli", "model": "m1", "activeModelProvider": "anthropic", "activeModel": "m2"}, &adapter.Runtime{Provider: "anthropic", Model: "m2"}},
		{map[string]any{"modelProvider": "claude-cli", "model": "m1", "activeModelProvider": "anthropic"}, &adapter.Runtime{Provider: "anthropic", Model: "m1"}},
	} {
		r.l.SetSession(runKey, c.row)
		o := r.read(t, runKey+"|k1")
		if (o.Runtime == nil) != (c.want == nil) || (o.Runtime != nil && *o.Runtime != *c.want) {
			t.Errorf("%v: %+v", c.row, o.Runtime)
		}
	}
	// A refused describe leaves the runtime out; the read stands.
	r.g.handle("sessions.describe", func(fc *fakeConn, id string, _ *format.Object) {
		fc.fail(id, "INVALID_REQUEST", "unknown agent", nil)
	})
	if o := r.read(t, runKey+"|k1"); o.Ending != adapter.EndingOK || o.Runtime != nil {
		t.Fatalf("%+v", o)
	}
}

// AbortTurn aborts by session and run; an aborted run reads killed for
// good, even with a restart's text; one not running is not aborted.
func TestAbortTurn(t *testing.T) {
	r := newLedgerRig(t, nil)
	ctx := context.Background()
	id, err := r.a.StartTurn(ctx, turn("k1"))
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := r.a.AbortTurn(ctx, id); !ok || err != nil {
		t.Fatalf("abort: %v, %v", ok, err)
	}
	r.l.mu.Lock()
	aborts := slices.Clone(r.l.aborts)
	r.l.mu.Unlock()
	if len(aborts) != 1 || aborts[0]["key"] != runKey || aborts[0]["runId"] != "k1" {
		t.Fatalf("abort requests %v", aborts)
	}
	r.l.Finish("k1", "failed", restartAbort, "")
	for range 2 {
		if o := r.read(t, id); o.Ending != adapter.EndingKilled {
			t.Fatalf("an aborted run: %+v", o)
		}
	}
	if ok, err := r.a.AbortTurn(ctx, id); ok || err != nil {
		t.Fatalf("a finished run: %v, %v", ok, err)
	}
	if ok, err := r.a.AbortTurn(ctx, "k1"); ok || err != nil {
		t.Fatalf("an id not this adapter's: %v, %v", ok, err)
	}
	r.g.handle("sessions.abort", func(fc *fakeConn, id string, _ *format.Object) {
		fc.fail(id, "INVALID_REQUEST", "runId does not match session", nil)
	})
	if ok, err := r.a.AbortTurn(ctx, id); ok || err == nil {
		t.Fatalf("a refused abort: %v, %v", ok, err)
	}
}
