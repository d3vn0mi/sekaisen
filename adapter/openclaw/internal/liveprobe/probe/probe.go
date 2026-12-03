// Package probe is a read-only look at a live OpenClaw gateway, for the
// owner to run once before trusting the adapter against it. It pairs as a
// device, reads a session list, one session's task ledger and the session's
// description, and prints for each step PASS or FAIL with shapes only: field
// names, counts and booleans, never a message, a token or a full session key.
// It sends no request but the read methods in Allowed.
package probe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter/openclaw"
)

// Allowed are the only gateway methods the probe sends. Anything that
// starts a turn, writes to a session or cancels a task is absent, and
// reader refuses it before it reaches the connection.
var Allowed = []string{"sessions.list", "tasks.list", "sessions.describe"}

// Config is what the probe is asked to do.
type Config struct {
	// URL is the gateway's WebSocket address.
	URL string
	// TokenFile is the path of the gateway token file; it may be empty once
	// the device is paired.
	TokenFile string
	// StateDir holds the probe's own identity and device-token files.
	StateDir string
	// Session is the session key to read; the first listed when empty.
	Session string
	// Timeout is how long the connect, pairing included, may take, and how
	// long one read may take.
	Timeout time.Duration
	// Retry is the pause between connect attempts; 3 s when zero.
	Retry time.Duration
}

// gateway is what the steps use of the adapter.
type gateway interface {
	Hello() (openclaw.Hello, bool)
	DeviceID() (string, error)
	ReadCall(ctx context.Context, method string, params any) (json.RawMessage, error)
}

// reader is the gateway as the steps see it: only Allowed methods pass.
type reader struct{ g gateway }

func (r reader) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if !slices.Contains(Allowed, method) {
		return nil, fmt.Errorf("%s is not a method this probe may send", method)
	}
	return r.g.ReadCall(ctx, method, params)
}

// pollEvery is how often the connect step looks for a handshake.
const pollEvery = 100 * time.Millisecond

// notes collects what the adapter reports while it connects.
type notes struct {
	mu        sync.Mutex
	requestID string // the pending pairing request, when the gateway named one
	pairing   bool
	reason    string // why the last attempt failed
}

// requestIDForm is the form of a pairing request id that is safe to print
// inside a command.
var requestIDForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// codeForm is the form of a gateway error code that is safe to print.
var codeForm = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,59}$`)

// report receives the adapter's OnError.
func (n *notes) report(_ string, err error) {
	if err == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.reason = reason(err)
	var ge *openclaw.GatewayError
	if !errors.As(err, &ge) {
		return
	}
	var d struct {
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
	}
	if json.Unmarshal(ge.Details, &d) != nil || d.Code != "PAIRING_REQUIRED" {
		return
	}
	n.pairing = true
	n.requestID = ""
	if requestIDForm.MatchString(d.RequestID) {
		n.requestID = d.RequestID
	}
}

func (n *notes) pending() (pairing bool, requestID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.pairing, n.requestID
}

func (n *notes) lastReason() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.reason
}

// reason says why a call failed without quoting the gateway's text, which
// may name a session: for a gateway refusal, its code and its details code.
func reason(err error) string {
	var ge *openclaw.GatewayError
	if !errors.As(err, &ge) {
		return err.Error()
	}
	s := "the gateway refused " + ge.Method
	if codeForm.MatchString(ge.Code) {
		s += ": " + ge.Code
	}
	var d struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(ge.Details, &d) == nil && codeForm.MatchString(d.Code) {
		s += " (" + d.Code + ")"
	}
	return s
}

var (
	agentKey  = regexp.MustCompile(`^agent:([A-Za-z0-9._-]{1,64})(:|$)`)
	agentOnly = regexp.MustCompile(`^agent:`)
)

// Shape is a session key with everything after the agent name replaced by
// an ellipsis: agent:<name>:…. A key of another form shows only its number
// of parts.
func Shape(key string) string {
	if m := agentKey.FindStringSubmatch(key); m != nil {
		return "agent:" + m[1] + ":…"
	}
	if agentOnly.MatchString(key) {
		return "agent:…"
	}
	return fmt.Sprintf("…(%d parts)", strings.Count(key, ":")+1)
}

// Run runs the steps, writing one line to out for each, and reports whether
// every step passed.
func Run(ctx context.Context, cfg Config, out io.Writer) bool {
	if err := prepareState(cfg.StateDir); err != nil {
		fail(out, "state", err.Error())
		return false
	}
	n := &notes{}
	retry := cfg.Retry
	if retry == 0 {
		retry = 3 * time.Second
	}
	a, err := openclaw.New(openclaw.Options{
		URL:            cfg.URL,
		Identity:       filepath.Join(cfg.StateDir, "identity.json"),
		DeviceToken:    filepath.Join(cfg.StateDir, "device-token.json"),
		BootstrapToken: cfg.TokenFile,
		RequestTimeout: cfg.Timeout,
		Backoff:        retry,
		OnError:        n.report,
	})
	if err != nil {
		fail(out, "connect", err.Error())
		return false
	}
	rctx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- a.Run(rctx) }()
	ok := steps(ctx, a, n, done, cfg, out)
	if _, paired := a.Hello(); paired {
		cleanup(out, a, cfg.StateDir)
	} else if pending, _ := n.pending(); pending {
		cleanup(out, a, cfg.StateDir)
	}
	stop()
	return ok
}

// cleanup tells the owner what the run left behind: the device the gateway
// paired, or holds for approval, and the state folder with its device
// token. The probe asks for the adapter's scopes, write among them, so
// neither should outlive the look.
func cleanup(out io.Writer, g gateway, stateDir string) {
	dev, err := g.DeviceID()
	if err != nil {
		dev = "<device id>"
	}
	line(out, "DONE: this probe left device %s on the gateway (paired or waiting for approval), and its device token in %s. When finished, run `openclaw devices remove %s` on the gateway host and delete that folder.\n", dev, stateDir, dev)
}

// prepareState makes the state folder, mode 0700, and refuses one that
// others can enter.
func prepareState(dir string) error {
	if dir == "" {
		return errors.New("--state-dir is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("state dir: %w", err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("state dir: %w", err)
	}
	if !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		return errors.New("the state dir must be a folder only its owner can enter (mode 0700)")
	}
	return nil
}

func pass(out io.Writer, step, text string) { line(out, "PASS %s: %s\n", step, text) }
func fail(out io.Writer, step, why string)  { line(out, "FAIL %s: %s\n", step, why) }

// line writes one report line; a report that cannot be written has nowhere
// to say so.
func line(out io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(out, format, args...) }

// steps runs the four steps in order, stopping at the first failure.
func steps(ctx context.Context, g gateway, n *notes, done <-chan error, cfg Config, out io.Writer) bool {
	if !connect(ctx, g, n, done, cfg, out) {
		return false
	}
	r := reader{g}
	key := cfg.Session
	if key == "" {
		var ok bool
		if key, ok = pick(ctx, r, cfg, out); !ok {
			return false
		}
	} else {
		line(out, "SKIP sessions.list: --session given, %s\n", Shape(key))
	}
	return ledger(ctx, r, key, cfg, out) && describe(ctx, r, key, cfg, out)
}

// connect waits for the handshake, telling the owner what to approve when
// the gateway holds the pairing for approval.
func connect(ctx context.Context, g gateway, n *notes, done <-chan error, cfg Config, out io.Writer) bool {
	wctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	announced := ""
	for {
		if h, ok := g.Hello(); ok {
			return granted(out, h)
		}
		if pairing, id := n.pending(); pairing && announced != "pending:"+id {
			announced = "pending:" + id
			announce(out, g, id)
		}
		select {
		case err := <-done:
			if err == nil {
				err = errors.New("the connection loop ended")
			}
			fail(out, "connect", reason(err))
			return false
		case <-wctx.Done():
			why := fmt.Sprintf("no handshake within %s", cfg.Timeout)
			if r := n.lastReason(); r != "" {
				why += "; last attempt: " + r
			}
			fail(out, "connect", why)
			return false
		case <-t.C:
		}
	}
}

func announce(out io.Writer, g gateway, requestID string) {
	dev, err := g.DeviceID()
	if err != nil {
		dev = "(unreadable)"
	}
	if requestID == "" {
		line(out, "PENDING pairing: device %s waits for approval; list requests with `openclaw devices list`, then `openclaw devices approve <id>`\n", dev)
		return
	}
	line(out, "PENDING pairing: device %s waits for approval; on the gateway host run: openclaw devices approve %s\n", dev, requestID)
}

func granted(out io.Writer, h openclaw.Hello) bool {
	if !slices.Contains(h.Scopes, "operator.read") {
		fail(out, "connect", fmt.Sprintf("operator.read not granted; granted scopes: %s", strings.Join(h.Scopes, " ")))
		return false
	}
	pass(out, "connect", fmt.Sprintf("protocol %d accepted; scopes %s; server version %s", h.Protocol, strings.Join(h.Scopes, " "), safeVersion(h.ServerVersion)))
	return true
}

var versionForm = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,40}$`)

func safeVersion(v string) string {
	if versionForm.MatchString(v) {
		return v
	}
	return "(unreadable)"
}

// pick reads the session list and chooses the first session.
func pick(ctx context.Context, r reader, cfg Config, out io.Writer) (string, bool) {
	cctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	raw, err := r.call(cctx, "sessions.list", map[string]any{"limit": 200})
	if err != nil {
		fail(out, "sessions.list", reason(err))
		return "", false
	}
	var res struct {
		Sessions []struct {
			Key string `json:"key"`
		} `json:"sessions"`
		HasMore bool `json:"hasMore"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Sessions == nil {
		fail(out, "sessions.list", "the answer has no sessions array")
		return "", false
	}
	more := ""
	if res.HasMore {
		more = " (more exist)"
	}
	for _, s := range res.Sessions {
		if s.Key != "" {
			pass(out, "sessions.list", fmt.Sprintf("%d sessions%s; chose %s", len(res.Sessions), more, Shape(s.Key)))
			return s.Key, true
		}
	}
	fail(out, "sessions.list", fmt.Sprintf("%d sessions listed, none with a key to read", len(res.Sessions)))
	return "", false
}

// adapterReads are the ledger row fields the adapter reads.
var adapterReads = []string{"id", "status", "sessionKey", "childSessionKey", "runId", "createdAt", "error"}

var (
	nameForm   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,40}$`)
	statusForm = regexp.MustCompile(`^[a-z_]{1,20}$`)
)

// ledger reads the session's task ledger and reports its shape.
func ledger(ctx context.Context, r reader, key string, cfg Config, out io.Writer) bool {
	cctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	raw, err := r.call(cctx, "tasks.list", map[string]any{"sessionKey": key, "limit": 500})
	if err != nil {
		fail(out, "tasks.list", reason(err))
		return false
	}
	var res struct {
		Tasks      []map[string]json.RawMessage `json:"tasks"`
		NextCursor string                       `json:"nextCursor"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Tasks == nil {
		fail(out, "tasks.list", "the answer has no tasks array")
		return false
	}
	names, statuses := map[string]bool{}, map[string]bool{}
	other := 0
	for _, row := range res.Tasks {
		for k, v := range row {
			if nameForm.MatchString(k) {
				names[k] = true
			} else {
				other++
			}
			var s string
			if k == "status" && json.Unmarshal(v, &s) == nil {
				if statusForm.MatchString(s) {
					statuses[s] = true
				} else {
					statuses["(other)"] = true
				}
			}
		}
	}
	text := fmt.Sprintf("%d rows", len(res.Tasks))
	if res.NextCursor != "" {
		text += " (more pages)"
	}
	if len(res.Tasks) == 0 {
		pass(out, "tasks.list", text+"; no row to take field names from")
		return true
	}
	text += "; fields " + joined(names)
	if other > 0 {
		text += fmt.Sprintf(" and %d other", other)
	}
	text += "; statuses " + joined(statuses)
	var missing []string
	for _, f := range adapterReads {
		if !names[f] {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		text += "; the adapter reads these, absent from every row: " + strings.Join(missing, " ")
	}
	pass(out, "tasks.list", text)
	return true
}

// described are the session fields whose presence is reported.
var described = []string{"modelProvider", "activeModelProvider", "model", "activeModel"}

// describe reads the session's description and reports its shape.
func describe(ctx context.Context, r reader, key string, cfg Config, out io.Writer) bool {
	cctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	raw, err := r.call(cctx, "sessions.describe", map[string]any{"key": key})
	if err != nil {
		fail(out, "sessions.describe", reason(err))
		return false
	}
	var res struct {
		Session map[string]json.RawMessage `json:"session"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		fail(out, "sessions.describe", "the answer cannot be read")
		return false
	}
	if res.Session == nil {
		fail(out, "sessions.describe", "the gateway has no such session")
		return false
	}
	names := map[string]bool{}
	other := 0
	for k := range res.Session {
		if nameForm.MatchString(k) {
			names[k] = true
		} else {
			other++
		}
	}
	text := "fields " + joined(names)
	if other > 0 {
		text += fmt.Sprintf(" and %d other", other)
	}
	for _, f := range described {
		var s string
		set := json.Unmarshal(res.Session[f], &s) == nil && s != ""
		text += fmt.Sprintf("; %s set: %t", f, set)
	}
	pass(out, "sessions.describe", text)
	return true
}

func joined(set map[string]bool) string {
	if len(set) == 0 {
		return "(none)"
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}
