package openclaw

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
)

// running is an Adapter running against a fake gateway.
type running struct {
	t   *testing.T
	a   *Adapter
	g   *fakeGateway
	dir string

	mu   sync.Mutex
	msgs []string

	cancel context.CancelFunc
	done   chan error
}

// newRunning makes an Adapter for g with fast timings; tune may change its
// options before New.
func newRunning(t *testing.T, g *fakeGateway, tune func(o *Options)) *running {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "gateway-token"), g.sharedToken+"\n")
	r := &running{t: t, g: g, dir: dir}
	o := Options{
		URL:            g.URL,
		Identity:       filepath.Join(dir, "identity.json"),
		DeviceToken:    filepath.Join(dir, "device-token.json"),
		BootstrapToken: filepath.Join(dir, "gateway-token"),
		RequestTimeout: 2 * time.Second,
		OnError: func(msg string, err error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if err != nil {
				msg += ": " + err.Error()
			}
			r.msgs = append(r.msgs, msg)
		},
	}
	if tune != nil {
		tune(&o)
	}
	a, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	a.c.minBackoff = 10 * time.Millisecond
	a.c.maxBackoff = 40 * time.Millisecond
	a.c.handshakeTimeout = 2 * time.Second
	r.a = a
	return r
}

// start runs the Adapter until the test ends.
func (r *running) start() *running {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.done = make(chan error, 1)
	go func() { r.done <- r.a.Run(ctx) }()
	r.t.Cleanup(func() {
		cancel()
		select {
		case err := <-r.done:
			if err != nil {
				r.t.Errorf("Run: %v", err)
			}
		case <-time.After(5 * time.Second):
			r.t.Error("Run did not return after its context ended")
		}
	})
	return r
}

// result waits for Run to return.
func (r *running) result() error {
	r.t.Helper()
	select {
	case err := <-r.done:
		r.done <- nil // the cleanup reads it again
		return err
	case <-time.After(5 * time.Second):
		r.t.Fatal("Run did not return")
		return nil
	}
}

func (r *running) messages() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.msgs, "\n")
}

func (r *running) connected() bool {
	r.a.c.mu.Lock()
	defer r.a.c.mu.Unlock()
	return r.a.c.conn != nil
}

func (r *running) deviceID() string {
	r.t.Helper()
	id, err := loadIdentity(r.a.o.Identity)
	if err != nil {
		r.t.Fatal(err)
	}
	return id.deviceID
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func okConnects(recs []connectRecord) int {
	n := 0
	for _, r := range recs {
		if r.ok {
			n++
		}
	}
	return n
}

// TestPairingBootstrapThenDeviceToken: an unpaired device bootstraps with
// the gateway token, waits for approval with the request id reported, then
// stores the device token and uses it, alone, from then on.
func TestPairingBootstrapThenDeviceToken(t *testing.T) {
	g := newFakeGateway(t)
	r := newRunning(t, g, nil).start()
	waitFor(t, "a refused connect", func() bool { return len(g.connectRecords()) >= 2 })
	waitFor(t, "the pairing request reported", func() bool {
		return strings.Contains(r.messages(), "openclaw devices approve req-")
	})
	if r.connected() {
		t.Fatal("connected before the pairing was approved")
	}
	dev := r.deviceID()
	g.approve(dev)
	waitFor(t, "the connection", r.connected)
	assertMode(t, r.a.o.DeviceToken, 0o600)
	stored, err := readDeviceToken(r.a.o.DeviceToken, dev)
	if err != nil || stored == "" || stored != g.tokenOf(dev) {
		t.Fatalf("stored device token %q (%v), want the issued one", stored, err)
	}
	for _, rec := range g.connectRecords() {
		if rec.auth != "token" || rec.deviceID != dev {
			t.Fatalf("connect before pairing used %+v, want the gateway token", rec)
		}
	}
	select {
	case <-r.a.Reconnected():
		t.Fatal("the first connection signalled Reconnected")
	default:
	}
	n := len(g.connectRecords())
	g.dropAll()
	waitFor(t, "the reconnect", func() bool { return okConnects(g.connectRecords()) >= 2 && r.connected() })
	recs := g.connectRecords()
	for _, rec := range recs[n:] {
		if rec.auth != "deviceToken" {
			t.Fatalf("a connect after pairing used %q, want the device token alone", rec.auth)
		}
	}
	select {
	case <-r.a.Reconnected():
	case <-time.After(5 * time.Second):
		t.Fatal("no Reconnected value after the reconnect")
	}
	assertNoSecrets(t, r.messages(), g.sharedToken, stored)
}

func assertNoSecrets(t *testing.T, text string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			t.Fatalf("a secret appears in what the client reported:\n%s", text)
		}
	}
}

// TestPairingAutoApproved: a gateway that approves a loopback device at
// once issues its token on the first connect.
func TestPairingAutoApproved(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	r := newRunning(t, g, nil).start()
	waitFor(t, "the connection", r.connected)
	dev := r.deviceID()
	if tok, err := readDeviceToken(r.a.o.DeviceToken, dev); err != nil || tok != g.tokenOf(dev) {
		t.Fatalf("stored %q, %v", tok, err)
	}
	if recs := g.connectRecords(); len(recs) != 1 || !recs[0].ok {
		t.Fatalf("connects %+v, want one", recs)
	}
}

// TestRefusedDeviceTokenFallsBack: a device token the gateway no longer
// knows is set aside, the device pairs again with the gateway token, and
// the new token replaces the old one on disk.
func TestRefusedDeviceTokenFallsBack(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	r := newRunning(t, g, nil)
	id, err := loadOrCreateIdentity(r.a.o.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDeviceToken(r.a.o.DeviceToken, id.deviceID, "operator", scopes, "revoked-token"); err != nil {
		t.Fatal(err)
	}
	r.start()
	waitFor(t, "the connection", r.connected)
	recs := g.connectRecords()
	if len(recs) != 2 || recs[0].auth != "deviceToken" || recs[0].ok || recs[1].auth != "token" || !recs[1].ok {
		t.Fatalf("connects %+v, want the refused device token then the gateway token", recs)
	}
	if tok, _ := readDeviceToken(r.a.o.DeviceToken, id.deviceID); tok != g.tokenOf(id.deviceID) {
		t.Fatal("the new device token was not stored")
	}
	assertNoSecrets(t, r.messages(), g.sharedToken, "revoked-token", g.tokenOf(id.deviceID))
}

// TestRefusedDeviceTokenWithoutGatewayToken: with no gateway token to pair
// again with, a refused device token stops Run.
func TestRefusedDeviceTokenWithoutGatewayToken(t *testing.T) {
	g := newFakeGateway(t)
	r := newRunning(t, g, func(o *Options) { o.BootstrapToken = "" })
	id, err := loadOrCreateIdentity(r.a.o.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDeviceToken(r.a.o.DeviceToken, id.deviceID, "operator", scopes, "revoked-token"); err != nil {
		t.Fatal(err)
	}
	r.start()
	if err := r.result(); err == nil || !strings.Contains(err.Error(), "no gateway token") {
		t.Fatalf("Run: %v", err)
	}
}

// TestNoCredentialIsRefused: with neither token, the connect carries no
// credential and the gateway's refusal is reported, not fatal.
func TestNoCredentialIsRefused(t *testing.T) {
	g := newFakeGateway(t)
	r := newRunning(t, g, func(o *Options) { o.BootstrapToken = "" }).start()
	waitFor(t, "the refusal reported", func() bool {
		return strings.Contains(r.messages(), "gateway token missing") && len(g.connectRecords()) > 0
	})
	if recs := g.connectRecords(); recs[0].auth != "none" || recs[0].ok {
		t.Fatalf("connect %+v", recs[0])
	}
}

// TestBadGatewayTokenFileStopsRun: a credential file open to others stops
// Run with the reason; it is not retried.
func TestBadCredentialFilesStopRun(t *testing.T) {
	for _, name := range []string{"gateway-token", "device-token.json", "identity.json"} {
		t.Run(name, func(t *testing.T) {
			g := newFakeGateway(t)
			r := newRunning(t, g, nil)
			if _, err := loadOrCreateIdentity(r.a.o.Identity); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(r.dir, name)
			if name == "device-token.json" {
				writeFile(t, path, `{"version":1,"deviceId":"x","token":"t"}`)
			}
			chmodOpen(t, path, 0o640)
			r.start()
			if err := r.result(); err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("Run: %v, want a refusal naming %s", err, path)
			}
		})
	}
}

// TestChallengeRules: a challenge without a usable nonce or ts is refused
// before any connect is sent.
func TestChallengeRules(t *testing.T) {
	for name, payload := range map[string]func(string, int64) any{
		"no ts":       func(n string, _ int64) any { return map[string]any{"nonce": n} },
		"negative ts": func(n string, _ int64) any { return map[string]any{"nonce": n, "ts": -1} },
		"ts not int":  func(n string, ts int64) any { return map[string]any{"nonce": n, "ts": float64(ts) + 0.5} },
		"no nonce":    func(_ string, ts int64) any { return map[string]any{"ts": ts} },
	} {
		t.Run(name, func(t *testing.T) {
			g := newFakeGateway(t)
			g.set(func(g *fakeGateway) { g.challenge = payload })
			r := newRunning(t, g, nil).start()
			waitFor(t, "the refusal", func() bool { return strings.Contains(r.messages(), "connect challenge") })
			if recs := g.connectRecords(); len(recs) != 0 {
				t.Fatalf("connect sent after a bad challenge: %+v", recs)
			}
		})
	}
}

// TestProtocolMismatch: a gateway on another protocol stops Run with an
// error naming both versions, whether it refuses the connect or states
// another version in its hello.
func TestProtocolMismatch(t *testing.T) {
	for name, tune := range map[string]func(g *fakeGateway){
		"refused":        func(g *fakeGateway) { g.protocol = 5 },
		"hello protocol": func(g *fakeGateway) { g.helloProtocol = 5 },
	} {
		t.Run(name, func(t *testing.T) {
			g := newFakeGateway(t)
			g.set(func(g *fakeGateway) { g.autoApprove = true; tune(g) })
			r := newRunning(t, g, nil).start()
			err := r.result()
			var pe *ProtocolError
			if !errors.As(err, &pe) || pe.Client != 4 || pe.Gateway != 5 {
				t.Fatalf("Run: %v, want a ProtocolError 4/5", err)
			}
			if !strings.Contains(err.Error(), "protocol 4") || !strings.Contains(err.Error(), "protocol 5") {
				t.Fatalf("the error does not name both versions: %v", err)
			}
		})
	}
	e := &ProtocolError{Client: 4, Message: "protocol mismatch"}
	if !strings.Contains(e.Error(), "protocol 4") || !strings.Contains(e.Error(), "refused") {
		t.Fatalf("a mismatch without the gateway's version: %v", e)
	}
}

// TestConnectUnavailableRetried: a gateway still starting answers
// UNAVAILABLE; the client waits its retry hint (at least 100ms) and
// connects, without counting it as a failure.
func TestConnectUnavailableRetried(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true; g.connectUnavailable = 2 })
	r := newRunning(t, g, nil).start()
	waitFor(t, "the connection", r.connected)
	at := g.acceptTimes()
	if len(at) != 3 {
		t.Fatalf("%d connects, want 3", len(at))
	}
	for i := 1; i < len(at); i++ {
		if gap := at[i].Sub(at[i-1]); gap < minRetryAfter {
			t.Fatalf("retry %d after %v, want at least the %v floor", i, gap, minRetryAfter)
		}
	}
}

// TestReconnectBackoff: refused connections are retried after a delay that
// doubles up to its cap, and a dropped connection is retried at the floor
// again.
func TestReconnectBackoff(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true; g.dropOnAccept = 5 })
	r := newRunning(t, g, nil)
	r.a.c.minBackoff = 30 * time.Millisecond
	r.a.c.maxBackoff = 60 * time.Millisecond
	r.start()
	waitFor(t, "the connection", r.connected)
	at := g.acceptTimes()
	if len(at) != 6 {
		t.Fatalf("%d connects, want 6", len(at))
	}
	want := []time.Duration{30, 60, 60, 60, 60}
	for i, w := range want {
		if gap := at[i+1].Sub(at[i]); gap < w*time.Millisecond {
			t.Fatalf("attempt %d after %v, want at least %vms", i+2, gap, w)
		}
	}
	// Uncapped, the last delay would be 480ms.
	if gap := at[5].Sub(at[4]); gap >= 240*time.Millisecond {
		t.Fatalf("the last delay %v is not capped", gap)
	}
	dropped := time.Now()
	g.dropAll()
	waitFor(t, "the reconnect", func() bool { return len(g.acceptTimes()) == 7 })
	if gap := g.acceptTimes()[6].Sub(dropped); gap >= 240*time.Millisecond {
		t.Fatalf("a dropped connection retried after %v, want the floor again", gap)
	}
	waitFor(t, "the connection", r.connected)
}

// TestReconnectedCoalesces: no value for the first connection, one value
// for any number of reconnects nobody read, then one again.
func TestReconnectedCoalesces(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	r := newRunning(t, g, nil).start()
	waitFor(t, "the connection", r.connected)
	if n := len(r.a.Reconnected()); n != 0 {
		t.Fatalf("%d values after the first connection", n)
	}
	for i := 2; i <= 4; i++ {
		g.dropAll()
		waitFor(t, "the reconnect", func() bool { return okConnects(g.connectRecords()) == i && r.connected() })
	}
	if n := len(r.a.Reconnected()); n != 1 {
		t.Fatalf("%d values after three reconnects, want 1", n)
	}
	<-r.a.Reconnected()
	g.dropAll()
	select {
	case <-r.a.Reconnected():
	case <-time.After(5 * time.Second):
		t.Fatal("no value after a reconnect that followed a read")
	}
}

// TestTickTimeoutReconnects: a gateway silent past two tick intervals is
// taken for dead; the client drops the socket and reconnects.
func TestTickTimeoutReconnects(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true; g.tickInterval = 500 * time.Millisecond })
	r := newRunning(t, g, nil).start()
	waitFor(t, "the connection", r.connected)
	time.Sleep(1500 * time.Millisecond) // ticks keep it alive past two intervals; a stall of a whole interval on a loaded runner still leaves one tick before the limit
	if n := len(g.acceptTimes()); n != 1 {
		t.Fatalf("%d connects while the gateway ticked", n)
	}
	g.set(func(g *fakeGateway) { g.silent = true })
	waitFor(t, "a reconnect after the silence", func() bool { return len(g.acceptTimes()) >= 2 })
	g.set(func(g *fakeGateway) { g.silent = false })
	if !strings.Contains(r.messages(), "dropped") {
		t.Fatalf("the drop was not reported: %s", r.messages())
	}
}

func agentRequest(key string) map[string]any {
	return map[string]any{
		"message": "hello", "agentId": "drafter", "sessionKey": "agent:drafter:pipe-r_1",
		"idempotencyKey": key, "deliver": false, "timeout": 60,
	}
}

func paramString(p *format.Object, k string) string {
	v, _ := p.Get(k)
	s, _ := v.(string)
	return s
}

// TestAcceptedThenFinal: a request that answers twice on one id returns at
// its acceptance; the final answer that follows is ignored.
func TestAcceptedThenFinal(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	finalSent := make(chan struct{})
	g.handle("agent", func(fc *fakeConn, id string, p *format.Object) {
		key := paramString(p, "idempotencyKey")
		switch key {
		case "accepted":
			fc.respond(id, map[string]any{"runId": key, "status": "accepted"})
			time.Sleep(30 * time.Millisecond)
			fc.respond(id, map[string]any{"runId": key, "status": "ok"})
			close(finalSent)
		case "final-only":
			fc.respond(id, map[string]any{"runId": key, "status": "ok"})
		case "refused":
			fc.fail(id, "INVALID_REQUEST", "unknown agent", map[string]any{"details": map[string]any{"code": "UNKNOWN_AGENT_ID", "agentId": "drafter"}})
		case "dropped":
			_ = fc.ws.CloseNow() // the gateway goes before it accepts
		}
	})
	g.handle("tasks.get", func(fc *fakeConn, id string, p *format.Object) {
		fc.respond(id, map[string]any{"task": map[string]any{"id": paramString(p, "taskId"), "status": "running"}})
	})
	r := newRunning(t, g, nil).start()
	waitFor(t, "the connection", r.connected)
	ctx := context.Background()

	payload, err := r.a.c.call(ctx, "agent", agentRequest("accepted"), callOptions{})
	if err != nil || !strings.Contains(string(payload), `"accepted"`) {
		t.Fatalf("accepted: %s, %v", payload, err)
	}
	<-finalSent
	if _, err := r.a.c.call(ctx, "tasks.get", map[string]any{"taskId": "t1"}, callOptions{}); err != nil {
		t.Fatalf("a request after the ignored final: %v", err)
	}

	payload, err = r.a.c.call(ctx, "agent", agentRequest("final-only"), callOptions{})
	if err != nil || !strings.Contains(string(payload), `"ok"`) {
		t.Fatalf("final only: %s, %v", payload, err)
	}

	_, err = r.a.c.call(ctx, "agent", agentRequest("refused"), callOptions{})
	var ge *GatewayError
	if !errors.As(err, &ge) || ge.Code != "INVALID_REQUEST" || ge.detailCode() != "UNKNOWN_AGENT_ID" || errors.Is(err, ErrUnavailable) {
		t.Fatalf("refused: %v", err)
	}

	_, err = r.a.c.call(ctx, "agent", agentRequest("dropped"), callOptions{})
	var re *RequestError
	if !errors.As(err, &re) || !re.Sent || !errors.Is(err, ErrConnectionLost) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("dropped before acceptance: %v, want a sent request whose connection was lost", err)
	}
	// Each request was sent once: a request that may have started is never
	// sent again by the client itself.
	if got := strings.Join(g.receivedMethods(), ","); got != "agent,tasks.get,agent,agent,agent" {
		t.Fatalf("the gateway received %s", got)
	}
}

// TestTimeoutAboveServerWait: the client waits for a request's own server
// wait plus its request timeout, so an answer the gateway holds for its
// wait is not cut off by the client.
func TestTimeoutAboveServerWait(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	g.handle("agent.wait", func(fc *fakeConn, id string, p *format.Object) {
		time.Sleep(600 * time.Millisecond)
		fc.respond(id, map[string]any{"runId": paramString(p, "runId"), "status": "timeout"})
	})
	r := newRunning(t, g, func(o *Options) { o.RequestTimeout = 200 * time.Millisecond }).start()
	waitFor(t, "the connection", r.connected)
	ctx := context.Background()
	params := map[string]any{"runId": "r1", "timeoutMs": 5000}
	if _, err := r.a.c.call(ctx, "agent.wait", params, callOptions{serverWait: 5 * time.Second}); err != nil {
		t.Fatalf("with the server wait: %v", err)
	}
	start := time.Now()
	_, err := r.a.c.call(ctx, "agent.wait", params, callOptions{})
	var re *RequestError
	if !errors.As(err, &re) || !re.Sent || !errors.Is(err, ErrTimeout) {
		t.Fatalf("without the server wait: %v, want the client timeout", err)
	}
	if took := time.Since(start); took < 200*time.Millisecond || took > 5*time.Second {
		t.Fatalf("timed out after %v, want about the 200ms request timeout", took)
	}
	time.Sleep(800 * time.Millisecond) // the late answer comes and is ignored
	if !r.connected() {
		t.Fatal("a late answer dropped the connection")
	}
}

// TestRequestUnavailableRetried: UNAVAILABLE is tried again within the
// request timeout; past it the error says "try again", not a failure.
func TestRequestUnavailableRetried(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	var mu sync.Mutex
	calls := map[string]int{}
	g.handle("tasks.get", func(fc *fakeConn, id string, p *format.Object) {
		task := paramString(p, "taskId")
		mu.Lock()
		calls[task]++
		n := calls[task]
		mu.Unlock()
		if task == "always" || n <= 2 {
			fc.fail(id, "UNAVAILABLE", "gateway request start capacity exceeded", map[string]any{"retryable": true, "retryAfterMs": 1})
			return
		}
		fc.respond(id, map[string]any{"task": map[string]any{"id": task, "status": "running"}})
	})
	g.handle("sessions.describe", func(fc *fakeConn, id string, _ *format.Object) {
		fc.fail(id, "UNAVAILABLE", "gateway closing before request dispatch", map[string]any{"retryable": true})
	})
	r := newRunning(t, g, func(o *Options) { o.RequestTimeout = 400 * time.Millisecond }).start()
	waitFor(t, "the connection", r.connected)
	ctx := context.Background()
	if _, err := r.a.c.call(ctx, "tasks.get", map[string]any{"taskId": "twice"}, callOptions{}); err != nil {
		t.Fatalf("after two UNAVAILABLE answers: %v", err)
	}
	mu.Lock()
	n := calls["twice"]
	mu.Unlock()
	if n != 3 {
		t.Fatalf("%d attempts, want 3", n)
	}
	_, err := r.a.c.call(ctx, "tasks.get", map[string]any{"taskId": "always"}, callOptions{})
	var ge *GatewayError
	if !errors.Is(err, ErrUnavailable) || !errors.As(err, &ge) || ge.RetryAfter != time.Millisecond {
		t.Fatalf("always unavailable: %v, want ErrUnavailable", err)
	}
	// Without a hint the default delay applies, and past the request
	// timeout the last answer is returned.
	if _, err := r.a.c.call(ctx, "sessions.describe", map[string]any{"key": "agent:drafter:pipe-r_1"}, callOptions{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("describe: %v", err)
	}
	// The caller's context ends the retries.
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := r.a.c.call(cctx, "tasks.get", map[string]any{"taskId": "always"}, callOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("with the caller's deadline: %v", err)
	}
}

// TestNotConnected: a request with no connection waits for one within the
// request timeout, then says "try again"; one sent once the connection
// comes goes through.
func TestNotConnected(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	g.handle("tasks.get", func(fc *fakeConn, id string, p *format.Object) {
		fc.respond(id, map[string]any{"task": map[string]any{"id": paramString(p, "taskId"), "status": "running"}})
	})
	r := newRunning(t, g, func(o *Options) { o.RequestTimeout = 50 * time.Millisecond })
	_, err := r.a.c.call(context.Background(), "tasks.get", map[string]any{"taskId": "t"}, callOptions{})
	var re *RequestError
	if !errors.As(err, &re) || re.Sent || !errors.Is(err, ErrUnavailable) || !errors.Is(err, ErrNotConnected) {
		t.Fatalf("not connected: %v", err)
	}
	if !strings.Contains(err.Error(), "not sent") {
		t.Fatalf("message %q", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.a.c.call(ctx, "tasks.get", map[string]any{"taskId": "t"}, callOptions{}); !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("cancelled: %v", err)
	}
	r.a.c.requestTimeout = 5 * time.Second
	got := make(chan error, 1)
	go func() {
		_, err := r.a.c.call(context.Background(), "tasks.get", map[string]any{"taskId": "t"}, callOptions{})
		got <- err
	}()
	r.start()
	if err := <-got; err != nil {
		t.Fatalf("a request waiting for the connection: %v", err)
	}
}

// TestRequestEdges: an unencodable request is refused before sending; a
// cancelled caller stops waiting for a sent request.
func TestRequestEdges(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	release := make(chan struct{})
	g.handle("tasks.get", func(fc *fakeConn, id string, _ *format.Object) {
		<-release
		fc.respond(id, map[string]any{"task": map[string]any{"id": "t", "status": "running"}})
	})
	r := newRunning(t, g, nil).start()
	waitFor(t, "the connection", r.connected)
	if _, err := r.a.c.call(context.Background(), "tasks.get", map[string]any{"x": func() {}}, callOptions{}); err == nil || !strings.Contains(err.Error(), "encode") {
		t.Fatalf("unencodable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := r.a.c.call(ctx, "tasks.get", map[string]any{"taskId": "t"}, callOptions{})
	var re *RequestError
	if !errors.As(err, &re) || !re.Sent || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled while waiting: %v", err)
	}
	close(release)
}

func TestRunTwiceAndStop(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	r := newRunning(t, g, nil).start()
	waitFor(t, "the connection", r.connected)
	if err := r.a.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("a second Run: %v", err)
	}
	r.cancel()
	if err := r.result(); err != nil {
		t.Fatalf("Run after cancel: %v", err)
	}
}

// TestDialFailureRetried: a gateway that is not listening is retried, and
// the failure reported, until it is.
func TestDialFailureRetried(t *testing.T) {
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	r := newRunning(t, g, func(o *Options) { o.URL = "ws://127.0.0.1:1" }).start()
	waitFor(t, "the failure reported", func() bool { return strings.Contains(r.messages(), "could not connect") })
	if r.connected() {
		t.Fatal("connected to nothing")
	}
}

func TestDefaultReport(t *testing.T) {
	c := newClient(Options{OnError: func(string, error) { panic("a handler's panic") }})
	c.report("ignored", nil) // a panicking handler is ignored
	old := os.Stderr
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = wr
	c = newClient(Options{})
	c.report("one", nil)
	c.report("two", errors.New("why"))
	os.Stderr = old
	_ = wr.Close() // the pipe's writer is done
	out := make([]byte, 256)
	n, _ := rd.Read(out)
	if got := string(out[:n]); got != "sekaisen: openclaw: one\nsekaisen: openclaw: two: why\n" {
		t.Fatalf("stderr %q", got)
	}
}

func TestNewOptions(t *testing.T) {
	ok := Options{URL: "ws://127.0.0.1:9", Identity: "id", DeviceToken: "tok"}
	if _, err := New(ok); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"ws://localhost:1", "ws://[::1]:1", "wss://gateway.example:443"} {
		o := ok
		o.URL = u
		if _, err := New(o); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	a, err := New(ok)
	if err != nil || a.c.requestTimeout != 10*time.Second {
		t.Fatalf("the default request timeout: %v, %v", a.c.requestTimeout, err)
	}
	// A URL that carries a secret is refused, and the refusal does not
	// repeat it.
	for _, u := range []string{
		"ws://user:s3cr3t@127.0.0.1:9", "ws://s3cr3t@127.0.0.1:9", "ws://127.0.0.1:9/?token=s3cr3t",
		"ws://127.0.0.1:9?", "ws://127.0.0.1:9/#s3cr3t", "wss://gateway.example/p?t=s3cr3t", "ws://127.0.0.1:9/%zz?s3cr3t",
	} {
		o := ok
		o.URL = u
		_, err := New(o)
		if err == nil || strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: %v", u, err)
		}
	}
	cases := map[string]func(o *Options){
		"URL is required":            func(o *Options) { o.URL = "" },
		"only on loopback":           func(o *Options) { o.URL = "ws://192.0.2.1:9" },
		"scheme must be ws or wss":   func(o *Options) { o.URL = "http://127.0.0.1:1" },
		"no host":                    func(o *Options) { o.URL = "wss:///x" },
		"%":                          func(o *Options) { o.URL = "ws://%zz" },
		"Identity is required":       func(o *Options) { o.Identity = "" },
		"DeviceToken is required":    func(o *Options) { o.DeviceToken = "" },
		"RequestTimeout must not be": func(o *Options) { o.RequestTimeout = -1 },
	}
	for want, change := range cases {
		o := ok
		change(&o)
		if _, err := New(o); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

func TestErrorTexts(t *testing.T) {
	ge := &GatewayError{Method: "tasks.get", Code: "FORBIDDEN", Message: "missing scope: operator.admin"}
	if ge.Error() != "openclaw: tasks.get: FORBIDDEN: missing scope: operator.admin" || errors.Is(ge, ErrUnavailable) || ge.detailCode() != "" {
		t.Fatalf("%v", ge)
	}
	// A request not sent is "try again"; a caller's own cancellation or
	// deadline is not the gateway being unavailable.
	for e, want := range map[error]bool{ErrNotConnected: true, context.Canceled: false, context.DeadlineExceeded: false} {
		if got := errors.Is(&RequestError{Method: "m", Err: e}, ErrUnavailable); got != want {
			t.Errorf("a request not sent, %v: Is(ErrUnavailable) = %v", e, got)
		}
	}
	if errors.Is(&RequestError{Method: "m", Sent: true, Err: ErrConnectionLost}, ErrUnavailable) {
		t.Error("a sent request is not unavailable")
	}
	if !errors.Is(&GatewayError{Code: "UNAVAILABLE"}, ErrUnavailable) {
		t.Fatal("UNAVAILABLE is not ErrUnavailable")
	}
	w := &wireError{Code: "X", Message: "m", Details: json.RawMessage("null")}
	if e := w.gatewayError("m"); e.Details != nil {
		t.Fatal("null details kept")
	}
	if err := connectFailure(nil); err == nil {
		t.Fatal("a refusal without an error")
	}
	// A pairing request id that is not of the gateway's form is not repeated.
	err := connectFailure(&wireError{Code: "NOT_PAIRED", Message: "device pairing required", Details: json.RawMessage(`{"code":"PAIRING_REQUIRED","requestId":"bad id; rm -rf"}`)})
	if strings.Contains(err.Error(), "rm -rf") || !strings.Contains(err.Error(), "approved") {
		t.Fatalf("%v", err)
	}
	// An UNAVAILABLE connect without a hint waits the default.
	var rl *retryLater
	if !errors.As(connectFailure(&wireError{Code: "UNAVAILABLE", Message: "m"}), &rl) || rl.after != defaultRetryAfter {
		t.Fatal("UNAVAILABLE connect without a hint")
	}
	f := &fatal{errors.New("x")}
	if f.Error() != "x" || rl.Error() != (&GatewayError{Method: "connect", Code: "UNAVAILABLE", Message: "m"}).Error() {
		t.Fatal(f, rl)
	}
}
