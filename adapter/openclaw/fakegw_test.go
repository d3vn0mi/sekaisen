package openclaw

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/d3vn0mi/sekaisen/format"
)

// fakeGateway is a WebSocket server on a random loopback port that speaks
// the subset of the gateway protocol the client uses: the challenge, the
// connect with device signature and pairing, ticks, and requests answered
// by handlers. Every frame it receives and every frame it sends is
// validated against the vendored contract; a problem fails the test.
type fakeGateway struct {
	t   *testing.T
	ps  *protoSchema
	srv *httptest.Server
	URL string

	mu sync.Mutex
	// sharedToken is the gateway token a device bootstraps with.
	sharedToken string
	// autoApprove pairs a device on its first bootstrap connect, as the
	// gateway may for a loopback client.
	autoApprove bool
	paired      map[string]string // device id -> its device token
	requestSeq  int
	// protocol is the version the fake speaks; helloProtocol, when set, is
	// the version its hello-ok states instead.
	protocol      int
	helloProtocol int
	tickInterval  time.Duration
	silent        bool // send no ticks
	// connectUnavailable refuses that many connects with UNAVAILABLE.
	connectUnavailable int
	// dropOnAccept closes that many sockets right after the upgrade.
	dropOnAccept int
	// challenge, when set, replaces the challenge payload.
	challenge func(nonce string, ts int64) any
	handlers  map[string]func(fc *fakeConn, id string, params *format.Object)
	conns     map[*fakeConn]bool
	connects  []connectRecord
	accepts   []time.Time
	requests  []string // methods received after the handshake
	problems  []string
}

// connectRecord is one connect the fake answered.
type connectRecord struct {
	auth     string // token, deviceToken or none
	deviceID string
	ok       bool
}

type fakeConn struct {
	g        *fakeGateway
	ws       *websocket.Conn
	mu       sync.Mutex
	methodOf map[string]string
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	g := &fakeGateway{
		t:            t,
		ps:           protocol(t),
		sharedToken:  "shared-" + randomHex(8),
		paired:       map[string]string{},
		protocol:     protocolVersion,
		tickInterval: time.Second,
		handlers:     map[string]func(*fakeConn, string, *format.Object){},
		conns:        map[*fakeConn]bool{},
	}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	g.URL = "ws" + strings.TrimPrefix(g.srv.URL, "http")
	t.Cleanup(func() {
		g.dropAll()
		g.srv.Close()
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, p := range g.problems {
			t.Errorf("protocol: %s", p)
		}
	})
	return g
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return hex.EncodeToString(b)
}

func (g *fakeGateway) problem(format string, args ...any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.problems = append(g.problems, fmt.Sprintf(format, args...))
}

func (g *fakeGateway) set(f func(g *fakeGateway)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f(g)
}

// approve pairs deviceID, as `openclaw devices approve` does.
func (g *fakeGateway) approve(deviceID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.paired[deviceID] == "" {
		g.paired[deviceID] = "device-" + randomHex(16)
	}
}

func (g *fakeGateway) tokenOf(deviceID string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paired[deviceID]
}

func (g *fakeGateway) handle(method string, h func(fc *fakeConn, id string, params *format.Object)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.handlers[method] = h
}

func (g *fakeGateway) connectRecords() []connectRecord {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]connectRecord(nil), g.connects...)
}

func (g *fakeGateway) acceptTimes() []time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]time.Time(nil), g.accepts...)
}

func (g *fakeGateway) receivedMethods() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.requests...)
}

// dropAll closes every connection, as a gateway restart does.
func (g *fakeGateway) dropAll() {
	g.mu.Lock()
	conns := make([]*fakeConn, 0, len(g.conns))
	for fc := range g.conns {
		conns = append(conns, fc)
	}
	g.mu.Unlock()
	for _, fc := range conns {
		_ = fc.ws.Close(websocket.StatusServiceRestart, "gateway restarting") // the test only needs the socket gone
		_ = fc.ws.CloseNow()
	}
}

// send writes a frame after validating it as the gateway's.
func (fc *fakeConn) send(frame map[string]any) {
	data, err := json.Marshal(frame)
	if err != nil {
		fc.g.problem("fake: marshal: %v", err)
		return
	}
	method := ""
	if id, _ := frame["id"].(string); id != "" {
		fc.mu.Lock()
		method = fc.methodOf[id]
		fc.mu.Unlock()
	}
	for _, p := range fc.g.ps.checkServerFrame(data, method) {
		fc.g.problem("%s", p)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = fc.ws.Write(ctx, websocket.MessageText, data) // a write to a closed socket is the client's loss, which the test observes
}

func (fc *fakeConn) respond(id string, payload any) {
	fc.send(map[string]any{"type": "res", "id": id, "ok": true, "payload": payload})
}

func (fc *fakeConn) fail(id, code, message string, extra map[string]any) {
	e := map[string]any{"code": code, "message": message}
	for k, v := range extra {
		e[k] = v
	}
	fc.send(map[string]any{"type": "res", "id": id, "ok": false, "error": e})
}

func (g *fakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.accepts = append(g.accepts, time.Now())
	drop := g.dropOnAccept > 0
	if drop {
		g.dropOnAccept--
	}
	g.mu.Unlock()
	if r.Header.Get("Origin") != "" {
		g.problem("the client sent an Origin header, which the gateway reads as a browser")
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	if drop {
		_ = ws.CloseNow() // the test wants the socket dropped at once
		return
	}
	ws.SetReadLimit(1 << 20)
	fc := &fakeConn{g: g, ws: ws, methodOf: map[string]string{}}
	g.mu.Lock()
	g.conns[fc] = true
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.conns, fc)
		g.mu.Unlock()
		_ = ws.CloseNow() // the connection is over either way
	}()
	ctx := r.Context()
	if !g.handshake(ctx, fc) {
		return
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go g.tick(cctx, fc)
	for {
		_, raw, err := ws.Read(cctx)
		if err != nil {
			return
		}
		problems, id, method, params := g.ps.checkClientFrame(raw)
		for _, p := range problems {
			g.problem("%s", p)
		}
		fc.mu.Lock()
		fc.methodOf[id] = method
		fc.mu.Unlock()
		g.mu.Lock()
		g.requests = append(g.requests, method)
		h := g.handlers[method]
		g.mu.Unlock()
		if h == nil {
			fc.fail(id, "INVALID_REQUEST", "unknown method: "+method, nil)
			continue
		}
		go h(fc, id, params)
	}
}

func (g *fakeGateway) tick(ctx context.Context, fc *fakeConn) {
	g.mu.Lock()
	interval := g.tickInterval
	g.mu.Unlock()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			g.mu.Lock()
			silent := g.silent
			g.mu.Unlock()
			if !silent {
				fc.send(map[string]any{"type": "event", "event": "tick", "payload": map[string]any{"ts": now.UnixMilli()}})
			}
		}
	}
}

// handshake sends the challenge, checks the connect and answers it. It
// reports whether the connection is now open for requests.
func (g *fakeGateway) handshake(ctx context.Context, fc *fakeConn) bool {
	nonce := randomHex(12)
	ts := time.Now().UnixMilli()
	g.mu.Lock()
	challenge := g.challenge
	g.mu.Unlock()
	var payload any = map[string]any{"nonce": nonce, "ts": ts}
	if challenge != nil {
		payload = challenge(nonce, ts)
	}
	data, _ := json.Marshal(map[string]any{"type": "event", "event": "connect.challenge", "payload": payload})
	if challenge == nil {
		for _, p := range g.ps.checkServerFrame(data, "") {
			g.problem("%s", p)
		}
	}
	if err := fc.ws.Write(ctx, websocket.MessageText, data); err != nil {
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, raw, err := fc.ws.Read(rctx)
	if err != nil {
		return false
	}
	problems, id, method, params := g.ps.checkClientFrame(raw)
	for _, p := range problems {
		g.problem("%s", p)
	}
	if method != "connect" || params == nil {
		g.problem("the first request is %q, not connect", method)
		return false
	}
	fc.mu.Lock()
	fc.methodOf[id] = "connect"
	fc.mu.Unlock()
	var p struct {
		MinProtocol int               `json:"minProtocol"`
		MaxProtocol int               `json:"maxProtocol"`
		Client      map[string]string `json:"client"`
		Role        string            `json:"role"`
		Scopes      []string          `json:"scopes"`
		Auth        map[string]string `json:"auth"`
		Device      struct {
			ID        string `json:"id"`
			PublicKey string `json:"publicKey"`
			Signature string `json:"signature"`
			SignedAt  int64  `json:"signedAt"`
			Nonce     string `json:"nonce"`
		} `json:"device"`
	}
	text, _ := json.Marshal(params)
	if err := json.Unmarshal(text, &p); err != nil {
		g.problem("connect params: %v", err)
		return false
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	rec := connectRecord{auth: "none", deviceID: p.Device.ID}
	switch {
	case p.Auth["deviceToken"] != "":
		rec.auth = "deviceToken"
	case p.Auth["token"] != "":
		rec.auth = "token"
	}
	if p.Auth["token"] != "" && p.Auth["deviceToken"] != "" {
		g.problems = append(g.problems, "connect sent both the gateway token and a device token")
	}
	if p.Auth["bootstrapToken"] != "" {
		g.problems = append(g.problems, "connect used bootstrapToken, the setup-code path")
	}
	// The record is kept before the answer is sent, so a test that sees
	// the client's reaction also sees the record.
	fail := func(code, message string, details map[string]any, extra map[string]any, closeCode websocket.StatusCode) bool {
		g.connects = append(g.connects, rec)
		e := map[string]any{"details": details}
		for k, v := range extra {
			e[k] = v
		}
		g.mu.Unlock()
		fc.fail(id, code, message, e)
		_ = fc.ws.Close(closeCode, message) // the refusal is sent; the close is courtesy
		g.mu.Lock()
		return false
	}
	if g.connectUnavailable > 0 {
		g.connectUnavailable--
		return fail("UNAVAILABLE", "gateway starting; retry shortly", map[string]any{"reason": "startup-sidecars"},
			map[string]any{"retryable": true, "retryAfterMs": 10}, websocket.StatusTryAgainLater)
	}
	if p.MinProtocol > g.protocol || p.MaxProtocol < g.protocol {
		return fail("INVALID_REQUEST", "protocol mismatch", map[string]any{
			"code": "PROTOCOL_MISMATCH", "clientMinProtocol": p.MinProtocol, "clientMaxProtocol": p.MaxProtocol,
			"expectedProtocol": g.protocol, "minimumProbeProtocol": 3,
		}, nil, websocket.StatusProtocolError)
	}
	// The device proof, checked against the documented v3 payload built
	// here independently of the client.
	pub, err := b64.DecodeString(p.Device.PublicKey)
	sum := sha256.Sum256(pub)
	signToken := p.Auth["token"]
	if signToken == "" {
		signToken = p.Auth["deviceToken"]
	}
	payloadText := strings.Join([]string{"v3", p.Device.ID, p.Client["id"], p.Client["mode"], p.Role,
		strings.Join(p.Scopes, ","), fmt.Sprint(p.Device.SignedAt), signToken, p.Device.Nonce,
		strings.ToLower(p.Client["platform"]), strings.ToLower(p.Client["deviceFamily"])}, "|")
	sig, sigErr := b64.DecodeString(p.Device.Signature)
	switch {
	case err != nil || len(pub) != ed25519.PublicKeySize || hex.EncodeToString(sum[:]) != p.Device.ID:
		g.problems = append(g.problems, "device id is not the SHA-256 of the public key")
		return fail("INVALID_REQUEST", "device identity mismatch", map[string]any{"code": "DEVICE_AUTH_DEVICE_ID_MISMATCH"}, nil, websocket.StatusPolicyViolation)
	case p.Device.Nonce != nonce || p.Device.SignedAt != ts:
		g.problems = append(g.problems, "the device proof does not carry the challenge's nonce and ts")
		return fail("INVALID_REQUEST", "device nonce mismatch", map[string]any{"code": "DEVICE_AUTH_NONCE_MISMATCH"}, nil, websocket.StatusPolicyViolation)
	case sigErr != nil || !ed25519.Verify(pub, []byte(payloadText), sig):
		g.problems = append(g.problems, "device signature does not verify against the v3 payload")
		return fail("INVALID_REQUEST", "device signature invalid", map[string]any{"code": "DEVICE_AUTH_SIGNATURE_INVALID"}, nil, websocket.StatusPolicyViolation)
	}
	issued := ""
	switch rec.auth {
	case "deviceToken":
		if g.paired[p.Device.ID] == "" || g.paired[p.Device.ID] != p.Auth["deviceToken"] {
			return fail("INVALID_REQUEST", "unauthorized: device token mismatch", map[string]any{"code": "AUTH_DEVICE_TOKEN_MISMATCH"}, nil, websocket.StatusPolicyViolation)
		}
		issued = g.paired[p.Device.ID]
	case "token":
		if p.Auth["token"] != g.sharedToken {
			return fail("INVALID_REQUEST", "unauthorized: gateway token mismatch", map[string]any{"code": "AUTH_TOKEN_MISMATCH"}, nil, websocket.StatusPolicyViolation)
		}
		if g.paired[p.Device.ID] == "" && g.autoApprove {
			g.paired[p.Device.ID] = "device-" + randomHex(16)
		}
		if g.paired[p.Device.ID] == "" {
			g.requestSeq++
			return fail("NOT_PAIRED", "device pairing required", map[string]any{
				"code": "PAIRING_REQUIRED", "reason": "not-paired", "requestId": fmt.Sprintf("req-%d", g.requestSeq),
				"recommendedNextStep": "wait_then_retry", "retryable": true, "pauseReconnect": false,
			}, nil, websocket.StatusPolicyViolation)
		}
		issued = g.paired[p.Device.ID]
	default:
		return fail("INVALID_REQUEST", "unauthorized: gateway token missing", map[string]any{"code": "AUTH_TOKEN_MISSING"}, nil, websocket.StatusPolicyViolation)
	}
	rec.ok = true
	stated := g.protocol
	if g.helloProtocol != 0 {
		stated = g.helloProtocol
	}
	hello := map[string]any{
		"type":     "hello-ok",
		"protocol": stated,
		"server":   map[string]any{"version": "2026.9.2", "connId": "conn-" + randomHex(4)},
		"features": map[string]any{"methods": []string{"agent", "agent.wait", "sessions.list", "tasks.list", "tasks.get", "sessions.describe", "sessions.abort"}, "events": []string{"tick"}},
		"snapshot": map[string]any{
			"presence":     []any{},
			"health":       map[string]any{"channels": map[string]any{}, "channelLabels": map[string]any{"demo": "Demo"}},
			"stateVersion": map[string]any{"presence": 0, "health": 0},
			"uptimeMs":     1,
		},
		"pluginSurfaceUrls": map[string]any{},
		"auth":              map[string]any{"deviceToken": issued, "role": "operator", "scopes": p.Scopes},
		"policy":            map[string]any{"maxPayload": 1 << 20, "maxBufferedBytes": 1 << 21, "tickIntervalMs": g.tickInterval.Milliseconds()},
	}
	g.connects = append(g.connects, rec)
	g.mu.Unlock()
	fc.respond(id, hello)
	g.mu.Lock()
	return true
}
