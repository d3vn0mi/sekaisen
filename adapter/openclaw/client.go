// Package openclaw drives an OpenClaw gateway from outside it, as a client
// of the gateway's WebSocket protocol (version 4).
//
// The client pairs as an ordinary operator device: it keeps an Ed25519
// identity, signs the gateway's connect challenge, presents the gateway
// token until a human approves the pairing once, and the device token the
// gateway then issues afterwards. It asks for operator.read and
// operator.write only.
package openclaw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// The wire contract. Every field below is in the signed connect payload or
// in the device's paired metadata, so changing one makes the gateway ask
// for the pairing to be approved again.
const (
	protocolVersion = 4
	// clientID and clientMode are an ordinary operator client: neither the
	// gateway's internal backend helper (gateway-client with mode backend)
	// nor its own command line (cli with mode cli), each of which the
	// gateway treats specially.
	clientID          = "gateway-client"
	clientMode        = "cli"
	clientDisplayName = "sekaisen"
	clientVersion     = "1"
	role              = "operator"
	// deviceFamily is empty: the payload then ends with an empty field.
	deviceFamily = ""
)

// scopes are the operator scopes the client asks for. No model override is
// sent, so operator.admin is never needed.
var scopes = []string{"operator.read", "operator.write"}

// Defaults the gateway's own reference client uses.
const (
	defaultRequestTimeout   = 10 * time.Second
	defaultHandshakeTimeout = 15 * time.Second
	defaultMinBackoff       = time.Second
	defaultMaxBackoff       = 30 * time.Second
	defaultTickInterval     = 30 * time.Second
	defaultWriteTimeout     = 10 * time.Second
	// handshakeReadLimit bounds a frame before the gateway states its own
	// limit; it is the gateway's default frame limit.
	handshakeReadLimit = 25 << 20
	// maxReadLimit bounds the limit a gateway may state.
	maxReadLimit = 64 << 20
	// The gateway's bounds on its retry-after hint.
	minRetryAfter     = 100 * time.Millisecond
	maxRetryAfter     = 2 * time.Second
	defaultRetryAfter = 500 * time.Millisecond
	// tickTimeoutClose is the close code for a gateway silent past two tick
	// intervals, the reference client's.
	tickTimeoutClose = websocket.StatusCode(4000)
)

// Options configure an Adapter. Credentials are paths of files, never
// values; no secret is logged.
type Options struct {
	// URL is the gateway's WebSocket address, such as ws://127.0.0.1:18789.
	// A ws:// address must be a loopback one; any other host needs wss://.
	URL string
	// Identity is the path of the device's Ed25519 identity, created on
	// first run.
	Identity string
	// DeviceToken is the path of the device token, written once the gateway
	// issues one after pairing.
	DeviceToken string
	// BootstrapToken is the path of the gateway token, sent only while there
	// is no device token. The file holds one line: the bare token, or
	// NAME=token as an environment file has it.
	BootstrapToken string
	// Agents are the agents pipelines may use; a turn for any other is
	// refused.
	Agents []string
	// TurnCap is the longest turn, reported in Capabilities; 90 minutes
	// when zero.
	TurnCap time.Duration
	// MaxConcurrent is how many turns may run at once, reported in
	// Capabilities; 8 when zero.
	MaxConcurrent int
	// SubscriptionProvider is the provider that counts as the subscription;
	// "claude-cli" when empty.
	SubscriptionProvider string
	// RequestTimeout is how long a request may wait for its answer beyond
	// any wait the request itself asks the gateway for, and how long it
	// waits for a connection. Zero means 10s. One adapter call makes
	// several requests in turn (a read of a ledger of many pages, then a
	// send), so this must stay well below the engine's call timeout, or the
	// engine gives up on a call that is still working; and it must stay
	// above the time the gateway needs to answer a request that holds no
	// wait.
	RequestTimeout time.Duration
	// Backoff, when set, is both the floor and the cap of the reconnect
	// backoff; it is for a short-lived tool that wants to retry at a
	// steady pace. Zero keeps the 1 s to 30 s doubling.
	Backoff time.Duration
	// OnError receives what the client carried on past: a lost connection,
	// a refused handshake, a pairing waiting for approval. When nil, the
	// message goes to stderr, prefixed "sekaisen: openclaw: ".
	OnError func(msg string, err error)
	// OnLedgerRead, when set, is told of each turn ReadRunOutcome reads in
	// its session's task ledger: the turn's idempotency key, and whether a
	// ledger row carried it (false: the read was unknown). A read that fails,
	// or of a run id this adapter did not hand out, is not reported. It is
	// called from a goroutine of its own, one report at a time in the order
	// of the reads, so it never holds up a read; reports that pile up behind
	// a slow handler past a queue of 64 are dropped, and told through
	// OnError at most once a minute with their count; a handler that panics
	// is ignored.
	OnLedgerRead func(idempotencyKey string, fromLedger bool)
}

// State is the adapter's connection to its gateway, as a host reports its
// health. It holds no credential.
type State struct {
	// Connected is whether a connection is live.
	Connected bool
	// Paired is whether the gateway has accepted this device: it did on a
	// connection of this process, and has not since refused its device
	// token or asked for its pairing to be approved. It stays true after the
	// connection drops.
	Paired bool
	// PairingRequest is the id of the pairing request the gateway waits for
	// the owner to approve (openclaw devices approve <id>), while it holds
	// the device's pairing; empty otherwise, or when the gateway sent an id
	// of another form.
	PairingRequest string
}

// Adapter is a client of one OpenClaw gateway.
type Adapter struct {
	o Options
	c *client

	mu sync.Mutex
	// aborted are the run ids this adapter aborted itself; they read as
	// killed for the process's life.
	aborted map[string]bool

	// reads hands turn reads to Options.OnLedgerRead.
	reads *ledgerReads
}

// New checks o and returns an Adapter. It does not connect; Run does.
func New(o Options) (*Adapter, error) {
	if err := checkURL(o.URL); err != nil {
		return nil, err
	}
	if o.Identity == "" {
		return nil, errors.New("openclaw: Identity is required: the path of the device identity file")
	}
	if o.DeviceToken == "" {
		return nil, errors.New("openclaw: DeviceToken is required: the path of the device token file")
	}
	if o.RequestTimeout < 0 {
		return nil, errors.New("openclaw: RequestTimeout must not be negative")
	}
	if o.Backoff < 0 {
		return nil, errors.New("openclaw: Backoff must not be negative")
	}
	if o.TurnCap < 0 || o.MaxConcurrent < 0 {
		return nil, errors.New("openclaw: TurnCap and MaxConcurrent must not be negative")
	}
	o.Agents = slices.Clone(o.Agents)
	c := newClient(o)
	reads := &ledgerReads{fn: o.OnLedgerRead, onDrop: func(msg string) { c.report(msg, nil) }, now: time.Now}
	return &Adapter{o: o, c: c, aborted: map[string]bool{}, reads: reads}, nil
}

// Run connects to the gateway and keeps connected, reconnecting with
// backoff, until ctx ends; it then returns nil. It returns an error only
// for what reconnecting cannot mend: an unusable credential file, or a
// gateway that speaks another protocol version.
func (a *Adapter) Run(ctx context.Context) error { return a.c.run(ctx) }

// State returns the connection's state. It is safe to call from any
// goroutine at any time.
func (a *Adapter) State() State {
	a.c.mu.Lock()
	defer a.c.mu.Unlock()
	return State{Connected: a.c.conn != nil, Paired: a.c.paired, PairingRequest: a.c.pairingRequest}
}

// Reconnected receives a value after every connection but the first, so a
// host can settle the turns a gateway restart may have cut. It holds one
// value and coalesces: a host that reads late still sees that a reconnect
// happened.
func (a *Adapter) Reconnected() <-chan struct{} { return a.c.reconnected }

func checkURL(raw string) error {
	if raw == "" {
		return errors.New("openclaw: URL is required, such as ws://127.0.0.1:18789")
	}
	u, err := url.Parse(raw)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // url.Error quotes the whole URL
		}
		return fmt.Errorf("openclaw: the URL cannot be parsed: %w", err)
	}
	// Errors and logs name the URL, so it carries no secret: the gateway
	// token and the device token are read from files.
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("openclaw: the URL must not carry user information, a query or a fragment; credentials come from files")
	}
	switch u.Scheme {
	case "wss":
	case "ws":
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("openclaw: URL %q: ws:// is allowed only on loopback; use wss:// for another host", raw)
		}
	default:
		return fmt.Errorf("openclaw: URL %q: the scheme must be ws or wss", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("openclaw: URL %q has no host", raw)
	}
	return nil
}

// ErrUnavailable is wrapped by every error that means "try again": the
// gateway is starting, draining or at capacity, or there is no connection.
// It is never a turn's failure.
var ErrUnavailable = errors.New("openclaw: the gateway is unavailable; try again")

// ErrTimeout is wrapped by a RequestError whose answer did not come within
// the client's timeout.
var ErrTimeout = errors.New("openclaw: no answer within the client timeout")

// ErrConnectionLost is wrapped by a RequestError whose connection dropped
// before the answer came.
var ErrConnectionLost = errors.New("openclaw: the connection dropped before the answer")

// ErrNotConnected is wrapped by a RequestError that found no connection
// within the request timeout.
var ErrNotConnected = errors.New("openclaw: not connected to the gateway")

// GatewayError is a request the gateway answered with an error.
type GatewayError struct {
	Method  string
	Code    string
	Message string
	// Details is the error's details object as sent, or nil.
	Details    json.RawMessage
	Retryable  bool
	RetryAfter time.Duration
}

func (e *GatewayError) Error() string {
	return fmt.Sprintf("openclaw: %s: %s: %s", e.Method, e.Code, e.Message)
}

// Is reports an UNAVAILABLE answer as ErrUnavailable.
func (e *GatewayError) Is(target error) bool {
	return target == ErrUnavailable && e.Code == "UNAVAILABLE"
}

// detailCode is the details' own code, as the gateway's connect errors
// carry it.
func (e *GatewayError) detailCode() string {
	var d struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(e.Details, &d) // details are optional and free-form; no code reads as ""
	return d.Code
}

// RequestError is a request that got no answer.
type RequestError struct {
	Method string
	// Sent is whether the request may have reached the gateway: a request
	// that fails with Sent set may have been accepted.
	Sent bool
	// Err is ErrTimeout, ErrConnectionLost, ErrNotConnected or the caller's
	// context error.
	Err error
}

func (e *RequestError) Error() string {
	state := "not sent"
	if e.Sent {
		state = "sent"
	}
	return fmt.Sprintf("openclaw: %s (%s): %v", e.Method, state, e.Err)
}

func (e *RequestError) Unwrap() error { return e.Err }

// Is reports a request that was never sent as ErrUnavailable: nothing
// reached the gateway, so it can be tried again. A caller's own
// cancellation or deadline is not the gateway being unavailable.
func (e *RequestError) Is(target error) bool {
	return target == ErrUnavailable && !e.Sent &&
		!errors.Is(e.Err, context.Canceled) && !errors.Is(e.Err, context.DeadlineExceeded)
}

// ProtocolError is a gateway that speaks another protocol version.
type ProtocolError struct {
	Client, Gateway int
	// Message is the gateway's own message when it gave no version.
	Message string
}

func (e *ProtocolError) Error() string {
	if e.Gateway == 0 {
		return fmt.Sprintf("openclaw: protocol mismatch: this client speaks protocol %d, which the gateway refused: %s", e.Client, e.Message)
	}
	return fmt.Sprintf("openclaw: protocol mismatch: this client speaks protocol %d, the gateway protocol %d", e.Client, e.Gateway)
}

// client is the connection and its requests.
type client struct {
	url              string
	identityPath     string
	tokenPath        string
	bootstrapPath    string
	requestTimeout   time.Duration
	onError          func(msg string, err error)
	handshakeTimeout time.Duration
	writeTimeout     time.Duration
	minBackoff       time.Duration
	maxBackoff       time.Duration

	reconnected chan struct{}
	running     atomic.Bool
	seq         atomic.Uint64

	mu          sync.Mutex
	conn        *conn
	connChanged chan struct{} // closed and replaced when conn changes
	connected   bool          // a connection has been made before
	// refusedToken is a device token the gateway refused; until another is
	// issued the gateway token is sent instead.
	refusedToken string
	// hello is the hello-ok of the live connection.
	hello *helloOK
	// paired and pairingRequest are what State reports of the pairing.
	paired         bool
	pairingRequest string
}

func newClient(o Options) *client {
	rt := o.RequestTimeout
	if rt == 0 {
		rt = defaultRequestTimeout
	}
	minBackoff, maxBackoff := defaultMinBackoff, defaultMaxBackoff
	if o.Backoff > 0 {
		minBackoff, maxBackoff = o.Backoff, o.Backoff
	}
	return &client{
		url:              o.URL,
		identityPath:     o.Identity,
		tokenPath:        o.DeviceToken,
		bootstrapPath:    o.BootstrapToken,
		requestTimeout:   rt,
		onError:          o.OnError,
		handshakeTimeout: defaultHandshakeTimeout,
		writeTimeout:     defaultWriteTimeout,
		minBackoff:       minBackoff,
		maxBackoff:       maxBackoff,
		reconnected:      make(chan struct{}, 1),
		connChanged:      make(chan struct{}),
	}
}

// report hands what the client carried on past to onError. A handler that
// panics is ignored.
func (c *client) report(msg string, err error) {
	defer func() { _ = recover() }() // the handler's panic is its own; the client carries on
	if c.onError != nil {
		c.onError(msg, err)
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "sekaisen: openclaw: %s: %v\n", msg, err)
		return
	}
	fmt.Fprintf(os.Stderr, "sekaisen: openclaw: %s\n", msg)
}

// retryLater is a connection failure the gateway asked to be retried after
// a delay of its choosing.
type retryLater struct {
	after time.Duration
	err   error
}

func (r *retryLater) Error() string { return r.err.Error() }
func (r *retryLater) Unwrap() error { return r.err }

// fatal is an error reconnecting cannot mend.
type fatal struct{ err error }

func (f *fatal) Error() string { return f.err.Error() }
func (f *fatal) Unwrap() error { return f.err }

func (c *client) run(ctx context.Context) error {
	if !c.running.CompareAndSwap(false, true) {
		return errors.New("openclaw: Run is already running")
	}
	defer c.running.Store(false)
	id, err := loadOrCreateIdentity(c.identityPath)
	if err != nil {
		return err
	}
	backoff := c.minBackoff
	for {
		served, err := c.session(ctx, id)
		if ctx.Err() != nil {
			return nil
		}
		if f := (*fatal)(nil); errors.As(err, &f) {
			return f.err
		}
		if served {
			backoff = c.minBackoff
		}
		delay := backoff
		if r := (*retryLater)(nil); errors.As(err, &r) {
			delay = r.after
		} else {
			backoff = min(backoff*2, c.maxBackoff)
		}
		msg := "could not connect to the gateway; trying again in " + delay.String()
		if served {
			msg = "the connection to the gateway dropped; reconnecting in " + delay.String()
		}
		c.report(msg, err)
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

// session makes one connection and serves it until it drops. Served is
// whether the handshake completed.
func (c *client) session(ctx context.Context, id *identity) (served bool, err error) {
	auth, signToken, usingDeviceToken, err := c.connectAuth(id)
	if err != nil {
		return false, &fatal{err}
	}
	hctx, cancel := context.WithTimeout(ctx, c.handshakeTimeout)
	defer cancel()
	ws, _, err := websocket.Dial(hctx, c.url, nil) //nolint:bodyclose // the library owns the handshake response body
	if err != nil {
		return false, fmt.Errorf("dial: %w", err)
	}
	ws.SetReadLimit(handshakeReadLimit)
	hello, err := c.handshake(hctx, ws, id, auth, signToken)
	if err != nil {
		_ = ws.CloseNow() // the handshake failed; the connection is dropped either way
		var ge *GatewayError
		if errors.As(err, &ge) {
			request, waiting := pairingRequestOf(ge)
			c.mu.Lock()
			switch {
			case usingDeviceToken && ge.detailCode() == "AUTH_DEVICE_TOKEN_MISMATCH":
				c.refusedToken = signToken
				c.paired = false
			case waiting:
				c.paired, c.pairingRequest = false, request
			}
			c.mu.Unlock()
		}
		return false, err
	}
	c.adopt(id, hello, signToken)
	cn := newConn(ws, hello)
	c.mu.Lock()
	c.conn = cn
	c.hello = hello
	c.paired, c.pairingRequest = true, ""
	first := !c.connected
	c.connected = true
	close(c.connChanged)
	c.connChanged = make(chan struct{})
	c.mu.Unlock()
	if !first {
		select {
		case c.reconnected <- struct{}{}:
		default:
		}
	}
	err = cn.serve(ctx)
	c.mu.Lock()
	if c.conn == cn {
		c.conn, c.hello = nil, nil
		close(c.connChanged)
		c.connChanged = make(chan struct{})
	}
	c.mu.Unlock()
	return true, err
}

// connectAuth chooses the credential for the next connect: the device
// token when there is one the gateway has not refused, else the gateway
// token. SignToken is the one the device signs.
func (c *client) connectAuth(id *identity) (auth map[string]string, signToken string, usingDeviceToken bool, err error) {
	token, err := readDeviceToken(c.tokenPath, id.deviceID)
	if err != nil {
		return nil, "", false, err
	}
	c.mu.Lock()
	refused := c.refusedToken
	c.mu.Unlock()
	if token != "" && token != refused {
		return map[string]string{"deviceToken": token}, token, true, nil
	}
	if c.bootstrapPath == "" {
		if token != "" {
			return nil, "", false, errors.New("openclaw: the gateway refused the device token and there is no gateway token to pair again with")
		}
		return nil, "", false, nil
	}
	gw, err := readGatewayToken(c.bootstrapPath)
	if err != nil {
		return nil, "", false, err
	}
	return map[string]string{"token": gw}, gw, false, nil
}

// helloOK is what the client reads of the gateway's hello-ok.
type helloOK struct {
	Type     string `json:"type"`
	Protocol int    `json:"protocol"`
	Auth     struct {
		DeviceToken string   `json:"deviceToken"`
		Role        string   `json:"role"`
		Scopes      []string `json:"scopes"`
	} `json:"auth"`
	Server struct {
		Version string `json:"version"`
	} `json:"server"`
	Policy struct {
		MaxPayload     int64 `json:"maxPayload"`
		TickIntervalMs int64 `json:"tickIntervalMs"`
	} `json:"policy"`
}

// inFrame is any frame the gateway sends.
type inFrame struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	OK      bool            `json:"ok"`
	Payload json.RawMessage `json:"payload"`
	Error   *wireError      `json:"error"`
	Event   string          `json:"event"`
}

type wireError struct {
	Code         string          `json:"code"`
	Message      string          `json:"message"`
	Details      json.RawMessage `json:"details"`
	Retryable    bool            `json:"retryable"`
	RetryAfterMs *int64          `json:"retryAfterMs"`
}

func (w *wireError) gatewayError(method string) *GatewayError {
	e := &GatewayError{Method: method, Code: w.Code, Message: w.Message, Retryable: w.Retryable}
	if len(w.Details) > 0 && string(w.Details) != "null" {
		e.Details = w.Details
	}
	if w.RetryAfterMs != nil && *w.RetryAfterMs >= 0 {
		e.RetryAfter = time.Duration(*w.RetryAfterMs) * time.Millisecond
	}
	return e
}

type reqFrame struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type connectParams struct {
	MinProtocol int               `json:"minProtocol"`
	MaxProtocol int               `json:"maxProtocol"`
	Client      connectClient     `json:"client"`
	Caps        []string          `json:"caps"`
	Role        string            `json:"role"`
	Scopes      []string          `json:"scopes"`
	Auth        map[string]string `json:"auth,omitempty"`
	Device      connectDevice     `json:"device"`
}

type connectClient struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Version     string `json:"version"`
	Platform    string `json:"platform"`
	Mode        string `json:"mode"`
}

type connectDevice struct {
	ID        string `json:"id"`
	PublicKey string `json:"publicKey"`
	Signature string `json:"signature"`
	SignedAt  int64  `json:"signedAt"`
	Nonce     string `json:"nonce"`
}

// signPayload is the v3 device-auth payload: the fields joined by "|",
// platform and device family trimmed and in lower case (ASCII only), an
// absent token as "".
func signPayload(deviceID, clientID, clientMode, role string, scopes []string, signedAtMs int64, token, nonce, platform, deviceFamily string) string {
	return strings.Join([]string{
		"v3", deviceID, clientID, clientMode, role, strings.Join(scopes, ","),
		strconv.FormatInt(signedAtMs, 10), token, nonce,
		asciiLower(strings.TrimSpace(platform)), asciiLower(strings.TrimSpace(deviceFamily)),
	}, "|")
}

// asciiLower lowers A-Z only, as the gateway normalises device metadata.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

// handshake reads the challenge, sends connect and reads its answer.
func (c *client) handshake(ctx context.Context, ws *websocket.Conn, id *identity, auth map[string]string, signToken string) (*helloOK, error) {
	nonce, ts, err := readChallenge(ctx, ws)
	if err != nil {
		return nil, err
	}
	platform := runtime.GOOS
	params := connectParams{
		MinProtocol: protocolVersion,
		MaxProtocol: protocolVersion,
		Client:      connectClient{ID: clientID, DisplayName: clientDisplayName, Version: clientVersion, Platform: platform, Mode: clientMode},
		Caps:        []string{},
		Role:        role,
		Scopes:      scopes,
		Auth:        auth,
		Device: connectDevice{
			ID:        id.deviceID,
			PublicKey: id.publicKey(),
			Signature: id.sign(signPayload(id.deviceID, clientID, clientMode, role, scopes, ts, signToken, nonce, platform, deviceFamily)),
			SignedAt:  ts,
			Nonce:     nonce,
		},
	}
	reqID := c.nextID()
	data, err := json.Marshal(reqFrame{Type: "req", ID: reqID, Method: "connect", Params: params})
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := ws.Write(ctx, websocket.MessageText, data); err != nil {
		return nil, fmt.Errorf("connect: send: %w", err)
	}
	for {
		_, raw, err := ws.Read(ctx)
		if err != nil {
			return nil, fmt.Errorf("connect: no answer: %w", err)
		}
		var f inFrame
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, fmt.Errorf("connect: the gateway sent a frame that is not JSON: %w", err)
		}
		if f.Type != "res" || f.ID != reqID {
			continue
		}
		if !f.OK {
			return nil, connectFailure(f.Error)
		}
		var hello helloOK
		if err := json.Unmarshal(f.Payload, &hello); err != nil || hello.Type != "hello-ok" {
			return nil, errors.New("connect: the gateway's answer is not a hello-ok")
		}
		if hello.Protocol != protocolVersion {
			return nil, &fatal{&ProtocolError{Client: protocolVersion, Gateway: hello.Protocol}}
		}
		return &hello, nil
	}
}

// readChallenge reads the connect.challenge the gateway sends first. Its ts
// must be a non-negative integer: the device signs it as its time.
func readChallenge(ctx context.Context, ws *websocket.Conn) (nonce string, ts int64, err error) {
	_, raw, err := ws.Read(ctx)
	if err != nil {
		return "", 0, fmt.Errorf("no connect challenge: %w", err)
	}
	var f struct {
		Type    string `json:"type"`
		Event   string `json:"event"`
		Payload struct {
			Nonce string      `json:"nonce"`
			TS    json.Number `json:"ts"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &f); err != nil || f.Type != "event" || f.Event != "connect.challenge" {
		return "", 0, errors.New("the gateway's first frame is not a connect challenge")
	}
	if f.Payload.Nonce == "" {
		return "", 0, errors.New("the connect challenge has no nonce")
	}
	ts, err = strconv.ParseInt(f.Payload.TS.String(), 10, 64)
	if err != nil || ts < 0 {
		return "", 0, errors.New("the connect challenge's ts is not a non-negative integer")
	}
	return f.Payload.Nonce, ts, nil
}

// pairingRequestID is the form of a pairing request id the gateway sends;
// anything else is not repeated in a message.
var pairingRequestID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// pairingRequestOf reports whether ge is the gateway holding the device's
// pairing for approval, and the request id it names when the id has the
// gateway's form.
func pairingRequestOf(ge *GatewayError) (id string, ok bool) {
	if ge.detailCode() != "PAIRING_REQUIRED" {
		return "", false
	}
	var d struct {
		RequestID string `json:"requestId"`
	}
	_ = json.Unmarshal(ge.Details, &d) // details are free-form; no id reads as ""
	if !pairingRequestID.MatchString(d.RequestID) {
		return "", true
	}
	return d.RequestID, true
}

// connectFailure classifies a refused connect.
func connectFailure(w *wireError) error {
	if w == nil {
		return errors.New("connect: refused without an error")
	}
	ge := w.gatewayError("connect")
	switch ge.detailCode() {
	case "PROTOCOL_MISMATCH":
		var d struct {
			ExpectedProtocol int `json:"expectedProtocol"`
		}
		_ = json.Unmarshal(ge.Details, &d) // read only for the message; absent reads as 0
		return &fatal{&ProtocolError{Client: protocolVersion, Gateway: d.ExpectedProtocol, Message: ge.Message}}
	case "PAIRING_REQUIRED":
		id, _ := pairingRequestOf(ge)
		msg := "the device waits for its pairing to be approved on the gateway host"
		if id != "" {
			msg += " (openclaw devices approve " + id + ")"
		}
		return fmt.Errorf("%s: %w", msg, ge)
	}
	if ge.Code == "UNAVAILABLE" {
		after := ge.RetryAfter
		if after == 0 {
			after = defaultRetryAfter
		}
		return &retryLater{after: min(max(after, minRetryAfter), maxRetryAfter), err: ge}
	}
	return ge
}

// adopt stores a device token the hello issued, and reports a grant
// narrower than asked for.
func (c *client) adopt(id *identity, hello *helloOK, signToken string) {
	if t := hello.Auth.DeviceToken; t != "" && t != signToken {
		r := hello.Auth.Role
		if r == "" {
			r = role
		}
		if err := writeDeviceToken(c.tokenPath, id.deviceID, r, hello.Auth.Scopes, t); err != nil {
			c.report("the gateway issued a device token that could not be stored", err)
		} else {
			c.mu.Lock()
			c.refusedToken = ""
			c.mu.Unlock()
		}
	}
	for _, s := range scopes {
		found := false
		for _, g := range hello.Auth.Scopes {
			found = found || g == s
		}
		if !found {
			c.report("the gateway did not grant "+s+"; requests that need it will be refused", nil)
		}
	}
}

func (c *client) nextID() string { return strconv.FormatUint(c.seq.Add(1), 10) }

// conn is one live connection: the requests waiting on it and the reader
// that answers them.
type conn struct {
	ws           *websocket.Conn
	tickInterval time.Duration
	lastFrame    atomic.Int64 // unix nanoseconds

	mu      sync.Mutex
	pending map[string]*pending
	down    bool
	done    chan struct{}
}

type pending struct {
	ch chan answer // buffered 1; written once, by whoever removes the entry
}

type answer struct {
	payload json.RawMessage
	err     *wireError
	lost    bool
}

func newConn(ws *websocket.Conn, hello *helloOK) *conn {
	limit := hello.Policy.MaxPayload
	if limit <= 0 {
		limit = handshakeReadLimit
	}
	ws.SetReadLimit(min(limit, maxReadLimit))
	tick := time.Duration(hello.Policy.TickIntervalMs) * time.Millisecond
	if tick <= 0 {
		tick = defaultTickInterval
	}
	cn := &conn{ws: ws, tickInterval: tick, pending: map[string]*pending{}, done: make(chan struct{})}
	cn.lastFrame.Store(time.Now().UnixNano())
	return cn
}

// serve reads frames until the connection drops or ctx ends, then fails
// every request still waiting on it.
func (cn *conn) serve(ctx context.Context) error {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go cn.watchTicks(cctx)
	var err error
	for {
		var raw []byte
		_, raw, err = cn.ws.Read(cctx)
		if err != nil {
			break
		}
		cn.lastFrame.Store(time.Now().UnixNano())
		var f inFrame
		if json.Unmarshal(raw, &f) != nil || f.Type != "res" {
			continue // events carry nothing the client acts on but their arrival
		}
		cn.deliver(&f)
	}
	_ = cn.ws.CloseNow() // already dropped or about to be; nothing is lost
	cn.mu.Lock()
	cn.down = true
	close(cn.done)
	for id, p := range cn.pending {
		delete(cn.pending, id)
		p.ch <- answer{lost: true}
	}
	cn.mu.Unlock()
	return err
}

func (cn *conn) deliver(f *inFrame) {
	cn.mu.Lock()
	defer cn.mu.Unlock()
	p := cn.pending[f.ID]
	if p == nil {
		return // an answer nobody waits for, such as a final after its acceptance
	}
	delete(cn.pending, f.ID)
	if f.OK {
		p.ch <- answer{payload: f.Payload}
		return
	}
	w := f.Error
	if w == nil {
		w = &wireError{Code: "UNKNOWN", Message: "refused without an error"}
	}
	p.ch <- answer{err: w}
}

// watchTicks closes a connection the gateway has left silent for two tick
// intervals: its ticks stopped, so the socket is likely dead.
func (cn *conn) watchTicks(ctx context.Context) {
	t := time.NewTicker(max(cn.tickInterval/2, time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if now.Sub(time.Unix(0, cn.lastFrame.Load())) > 2*cn.tickInterval {
				_ = cn.ws.Close(tickTimeoutClose, "tick timeout") // the reader sees the close and reconnects
				return
			}
		}
	}
}

// callOptions shape one request.
type callOptions struct {
	// serverWait is the longest the request asks the gateway to hold it; the
	// client waits that long plus its request timeout.
	serverWait time.Duration
}

// call sends one request and returns its first answer's payload. A
// request that answers twice on one id, as agent does with its acceptance
// and then its final answer, returns at the acceptance; the final answer
// comes for an id nobody waits for and is ignored. A request the
// gateway answers UNAVAILABLE, or that finds no connection, is tried again
// until the request timeout has passed since the call began; the error
// then wraps ErrUnavailable.
func (c *client) call(ctx context.Context, method string, params any, o callOptions) (json.RawMessage, error) {
	retryUntil := time.Now().Add(c.requestTimeout)
	for {
		cn, err := c.waitConn(ctx, retryUntil)
		if err != nil {
			return nil, &RequestError{Method: method, Err: err}
		}
		payload, err := c.attempt(ctx, cn, method, params, o)
		if err == nil {
			return payload, nil
		}
		var delay time.Duration
		var ge *GatewayError
		var re *RequestError
		switch {
		case errors.As(err, &ge) && ge.Code == "UNAVAILABLE":
			delay = ge.RetryAfter
			if delay == 0 {
				delay = defaultRetryAfter
			}
			delay = min(max(delay, minRetryAfter), maxRetryAfter)
		case errors.As(err, &re) && !re.Sent && ctx.Err() == nil:
			delay = 0 // the connection went down first; wait for the next one
		default:
			return nil, err
		}
		if time.Now().Add(delay).After(retryUntil) {
			return nil, err
		}
		if delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, &RequestError{Method: method, Err: ctx.Err()}
			case <-t.C:
			}
		}
	}
}

// waitConn returns the live connection, waiting for one until deadline.
func (c *client) waitConn(ctx context.Context, deadline time.Time) (*conn, error) {
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	for {
		c.mu.Lock()
		cn, changed := c.conn, c.connChanged
		c.mu.Unlock()
		if cn != nil {
			return cn, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
			return nil, ErrNotConnected
		case <-changed:
		}
	}
}

// attempt sends the request once on cn and waits for its answer.
func (c *client) attempt(ctx context.Context, cn *conn, method string, params any, o callOptions) (json.RawMessage, error) {
	id := c.nextID()
	data, err := json.Marshal(reqFrame{Type: "req", ID: id, Method: method, Params: params})
	if err != nil {
		return nil, fmt.Errorf("openclaw: %s: encode the request: %w", method, err)
	}
	p := &pending{ch: make(chan answer, 1)}
	cn.mu.Lock()
	if cn.down {
		cn.mu.Unlock()
		return nil, &RequestError{Method: method, Err: ErrConnectionLost}
	}
	cn.pending[id] = p
	cn.mu.Unlock()
	// The write has its own deadline: a cancelled context would close the
	// whole connection, not just this request.
	wctx, cancel := context.WithTimeout(context.Background(), c.writeTimeout)
	err = cn.ws.Write(wctx, websocket.MessageText, data)
	cancel()
	if err != nil {
		// The frame may have left before the error: it counts as sent.
		cn.forget(id)
		return nil, &RequestError{Method: method, Sent: true, Err: ErrConnectionLost}
	}
	t := time.NewTimer(o.serverWait + c.requestTimeout)
	defer t.Stop()
	select {
	case a := <-p.ch:
		switch {
		case a.lost:
			return nil, &RequestError{Method: method, Sent: true, Err: ErrConnectionLost}
		case a.err != nil:
			return nil, a.err.gatewayError(method)
		}
		return a.payload, nil
	case <-t.C:
		cn.forget(id)
		return nil, &RequestError{Method: method, Sent: true, Err: ErrTimeout}
	case <-ctx.Done():
		cn.forget(id)
		return nil, &RequestError{Method: method, Sent: true, Err: ctx.Err()}
	}
}

// forget stops waiting for an answer to id; one that comes is ignored.
func (cn *conn) forget(id string) {
	cn.mu.Lock()
	delete(cn.pending, id)
	cn.mu.Unlock()
}
