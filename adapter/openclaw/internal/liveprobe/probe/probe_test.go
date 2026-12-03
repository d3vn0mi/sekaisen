package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter/openclaw"
)

type answer struct {
	body string
	err  error
}

// stub is a gateway whose answers the test chooses; it records the methods
// asked of it.
type stub struct {
	hello   func() (openclaw.Hello, bool)
	answers map[string]answer
	calls   []string
	params  map[string]any
}

func (s *stub) Hello() (openclaw.Hello, bool) { return s.hello() }
func (s *stub) DeviceID() (string, error)     { return "dev-1", nil }
func (s *stub) ReadCall(_ context.Context, method string, params any) (json.RawMessage, error) {
	s.calls = append(s.calls, method)
	if s.params == nil {
		s.params = map[string]any{}
	}
	s.params[method] = params
	a, ok := s.answers[method]
	if !ok {
		return nil, errors.New("no answer set for " + method)
	}
	return json.RawMessage(a.body), a.err
}

func ready() (openclaw.Hello, bool) {
	return openclaw.Hello{Protocol: 4, Scopes: []string{"operator.read", "operator.write"}, ServerVersion: "2026.9.2"}, true
}

const secretKey = "agent:drafter:pipe-secret-run"

func goodAnswers() map[string]answer {
	return map[string]answer{
		"sessions.list": {body: `{"sessions":[{"key":"` + secretKey + `","lastMessagePreview":"SECRET text"},{"key":"agent:b:chat"}],"hasMore":true}`},
		"tasks.list": {body: `{"tasks":[
			{"id":"t1","status":"completed","sessionKey":"` + secretKey + `","runId":"r1","createdAt":1,"error":"SECRET error","title":"SECRET title"},
			{"id":"t2","status":"running","sessionKey":"` + secretKey + `","runId":"r2","createdAt":2,"odd name":1}]}`},
		"sessions.describe": {body: `{"session":{"key":"` + secretKey + `","modelProvider":"claude-cli","model":"SECRET-MODEL","activeModelProvider":""}}`},
	}
}

func cfg() Config { return Config{Timeout: 500 * time.Millisecond} }

func runSteps(t *testing.T, s *stub, c Config) (string, bool, *notes) {
	t.Helper()
	var out bytes.Buffer
	n := &notes{}
	ok := steps(context.Background(), s, n, make(chan error), c, &out)
	return out.String(), ok, n
}

func TestShape(t *testing.T) {
	for in, want := range map[string]string{
		"agent:drafter:pipe-r_1": "agent:drafter:…",
		"agent:drafter:chat":     "agent:drafter:…",
		"agent:drafter":          "agent:drafter:…",
		"agent:we ird:x":         "agent:…",
		"agent:":                 "agent:…",
		"agent:" + strings.Repeat("a", 65) + ":x": "agent:…",
		"telegram:12345:99":                       "…(3 parts)",
		"main":                                    "…(1 parts)",
	} {
		if got := Shape(in); got != want {
			t.Errorf("Shape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStepsAllPassAndLeakNothing(t *testing.T) {
	s := &stub{hello: ready, answers: goodAnswers()}
	out, ok, _ := runSteps(t, s, cfg())
	if !ok {
		t.Fatalf("not all passed:\n%s", out)
	}
	for _, leak := range []string{"SECRET", "pipe-secret-run", "claude-cli", "odd name"} {
		if strings.Contains(out, leak) {
			t.Errorf("the output leaks %q:\n%s", leak, out)
		}
	}
	for _, want := range []string{
		"PASS connect: protocol 4 accepted; scopes operator.read operator.write; server version 2026.9.2",
		"PASS sessions.list: 2 sessions (more exist); chose agent:drafter:…",
		"PASS tasks.list: 2 rows; fields createdAt,error,id,runId,sessionKey,status,title and 1 other; statuses completed,running; the adapter reads these, absent from every row: childSessionKey",
		"PASS sessions.describe: fields activeModelProvider,key,model,modelProvider;",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, want := range []string{"modelProvider set: true", "activeModelProvider set: false", "model set: true", "activeModel set: false"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if p := s.params["tasks.list"].(map[string]any); p["sessionKey"] != secretKey {
		t.Errorf("tasks.list params = %v", p)
	}
}

// The probe's whole request set is the read methods, no more and no fewer.
func TestRequestSetIsExactlyTheReadMethods(t *testing.T) {
	s := &stub{hello: ready, answers: goodAnswers()}
	if _, ok, _ := runSteps(t, s, cfg()); !ok {
		t.Fatal("steps failed")
	}
	got := slices.Clone(s.calls)
	slices.Sort(got)
	want := []string{"sessions.describe", "sessions.list", "tasks.list"}
	if !slices.Equal(got, want) {
		t.Errorf("requests = %v, want exactly %v", got, want)
	}
	allowed := slices.Clone(Allowed)
	slices.Sort(allowed)
	if !slices.Equal(allowed, want) {
		t.Errorf("Allowed = %v, want %v", allowed, want)
	}
	adapterSet := openclaw.ReadMethods()
	slices.Sort(adapterSet)
	if !slices.Equal(adapterSet, want) {
		t.Errorf("the adapter's read methods = %v, want %v", adapterSet, want)
	}
}

func TestReaderRefusesEverythingElse(t *testing.T) {
	s := &stub{hello: ready, answers: goodAnswers()}
	r := reader{s}
	for _, m := range []string{"agent", "agent.wait", "sessions.send", "sessions.abort", "sessions.create", "sessions.delete", "sessions.reset",
		"chat.send", "chat.history", "chat.inject", "chat.abort", "tasks.cancel", "tasks.get", "connect", "config.set", ""} {
		if _, err := r.call(context.Background(), m, nil); err == nil {
			t.Errorf("%q was allowed", m)
		}
	}
	if len(s.calls) != 0 {
		t.Errorf("the gateway was asked %v", s.calls)
	}
}

func TestSessionGivenSkipsTheList(t *testing.T) {
	s := &stub{hello: ready, answers: goodAnswers()}
	c := cfg()
	c.Session = secretKey
	out, ok, _ := runSteps(t, s, c)
	if !ok || slices.Contains(s.calls, "sessions.list") {
		t.Fatalf("ok=%v calls=%v\n%s", ok, s.calls, out)
	}
	if !strings.Contains(out, "SKIP sessions.list: --session given, agent:drafter:…") || strings.Contains(out, "pipe-secret") {
		t.Errorf("output:\n%s", out)
	}
}

func TestStepFailures(t *testing.T) {
	gwErr := func(m string) error {
		return &openclaw.GatewayError{Method: m, Code: "INVALID_REQUEST", Message: "no such session " + secretKey, Details: json.RawMessage(`{"code":"SESSION_GONE"}`)}
	}
	for name, tc := range map[string]struct {
		mutate func(a map[string]answer)
		want   string
	}{
		"list refused":     {func(a map[string]answer) { a["sessions.list"] = answer{err: gwErr("sessions.list")} }, "FAIL sessions.list: the gateway refused sessions.list: INVALID_REQUEST (SESSION_GONE)"},
		"list unreadable":  {func(a map[string]answer) { a["sessions.list"] = answer{body: `{}`} }, "FAIL sessions.list: the answer has no sessions array"},
		"list empty":       {func(a map[string]answer) { a["sessions.list"] = answer{body: `{"sessions":[]}`} }, "FAIL sessions.list: 0 sessions listed, none with a key to read"},
		"tasks refused":    {func(a map[string]answer) { a["tasks.list"] = answer{err: gwErr("tasks.list")} }, "FAIL tasks.list: the gateway refused tasks.list"},
		"tasks unreadable": {func(a map[string]answer) { a["tasks.list"] = answer{body: `[]`} }, "FAIL tasks.list: the answer has no tasks array"},
		"describe refused": {func(a map[string]answer) { a["sessions.describe"] = answer{err: errors.New("boom")} }, "FAIL sessions.describe: boom"},
		"describe null":    {func(a map[string]answer) { a["sessions.describe"] = answer{body: `{"session":null}`} }, "FAIL sessions.describe: the gateway has no such session"},
		"describe garbage": {func(a map[string]answer) { a["sessions.describe"] = answer{body: `7`} }, "FAIL sessions.describe: the answer cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			a := goodAnswers()
			tc.mutate(a)
			out, ok, _ := runSteps(t, &stub{hello: ready, answers: a}, cfg())
			if ok || !strings.Contains(out, tc.want) {
				t.Errorf("ok=%v, want a line %q in:\n%s", ok, tc.want, out)
			}
			if strings.Contains(out, "pipe-secret-run") {
				t.Errorf("the output names the session:\n%s", out)
			}
		})
	}
}

func TestTasksListShapes(t *testing.T) {
	a := goodAnswers()
	a["tasks.list"] = answer{body: `{"tasks":[],"nextCursor":"c"}`}
	out, ok, _ := runSteps(t, &stub{hello: ready, answers: a}, cfg())
	if !ok || !strings.Contains(out, "PASS tasks.list: 0 rows (more pages); no row to take field names from") {
		t.Errorf("ok=%v\n%s", ok, out)
	}
	a["tasks.list"] = answer{body: `{"tasks":[{"id":"t","status":"WEIRD value","sessionKey":"k","runId":"r","createdAt":1,"childSessionKey":"c","error":"e"}]}`}
	out, ok, _ = runSteps(t, &stub{hello: ready, answers: a}, cfg())
	if !ok || !strings.Contains(out, "statuses (other)") || strings.Contains(out, "absent") || strings.Contains(out, "WEIRD") {
		t.Errorf("ok=%v\n%s", ok, out)
	}
}

func TestConnectNeedsReadScope(t *testing.T) {
	s := &stub{hello: func() (openclaw.Hello, bool) {
		return openclaw.Hello{Protocol: 4, Scopes: []string{"operator.write"}, ServerVersion: "x y"}, true
	}}
	out, ok, _ := runSteps(t, s, cfg())
	if ok || !strings.Contains(out, "FAIL connect: operator.read not granted; granted scopes: operator.write") || len(s.calls) != 0 {
		t.Errorf("ok=%v calls=%v\n%s", ok, s.calls, out)
	}
	if got := safeVersion("x y"); got != "(unreadable)" {
		t.Errorf("safeVersion = %q", got)
	}
}

func pairingErr(requestID string) error {
	d, _ := json.Marshal(map[string]any{"code": "PAIRING_REQUIRED", "requestId": requestID})
	return &openclaw.GatewayError{Method: "connect", Code: "NOT_PAIRED", Message: "device pairing required", Details: d}
}

func TestPairingPendingThenApproved(t *testing.T) {
	var polls atomic.Int32
	n := &notes{}
	s := &stub{answers: goodAnswers(), hello: func() (openclaw.Hello, bool) {
		if polls.Add(1) == 2 {
			n.report("waiting", pairingErr("req-7"))
		}
		if polls.Load() < 5 {
			return openclaw.Hello{}, false
		}
		return ready()
	}}
	var out bytes.Buffer
	ok := steps(context.Background(), s, n, make(chan error), Config{Timeout: 5 * time.Second}, &out)
	text := out.String()
	if !ok {
		t.Fatalf("not all passed:\n%s", text)
	}
	want := "PENDING pairing: device dev-1 waits for approval; on the gateway host run: openclaw devices approve req-7\n"
	if strings.Count(text, "PENDING") != 1 || !strings.Contains(text, want) || strings.Index(text, "PENDING") > strings.Index(text, "PASS connect") {
		t.Errorf("output:\n%s", text)
	}
}

func TestPairingRequestIDNotRepeatedUnlessSafe(t *testing.T) {
	var polls atomic.Int32
	n := &notes{}
	s := &stub{answers: goodAnswers(), hello: func() (openclaw.Hello, bool) {
		if polls.Add(1) == 1 {
			n.report("waiting", pairingErr("req; rm -rf ~"))
		}
		if polls.Load() < 3 {
			return openclaw.Hello{}, false
		}
		return ready()
	}}
	var out bytes.Buffer
	steps(context.Background(), s, n, make(chan error), Config{Timeout: 5 * time.Second}, &out)
	text := out.String()
	if strings.Contains(text, "rm -rf") || !strings.Contains(text, "`openclaw devices list`") {
		t.Errorf("output:\n%s", text)
	}
}

func TestConnectEnds(t *testing.T) {
	never := func() (openclaw.Hello, bool) { return openclaw.Hello{}, false }
	t.Run("timeout names the last attempt", func(t *testing.T) {
		n := &notes{}
		n.report("x", &openclaw.GatewayError{Method: "connect", Code: "INVALID_REQUEST", Message: "token abc", Details: json.RawMessage(`{"code":"AUTH_TOKEN_MISMATCH"}`)})
		var out bytes.Buffer
		ok := steps(context.Background(), &stub{hello: never}, n, make(chan error), Config{Timeout: 150 * time.Millisecond}, &out)
		want := "FAIL connect: no handshake within 150ms; last attempt: the gateway refused connect: INVALID_REQUEST (AUTH_TOKEN_MISMATCH)"
		if ok || !strings.Contains(out.String(), want) || strings.Contains(out.String(), "abc") {
			t.Errorf("ok=%v\n%s", ok, out.String())
		}
	})
	t.Run("the loop ends with an error", func(t *testing.T) {
		done := make(chan error, 1)
		done <- errors.New("openclaw: protocol mismatch")
		var out bytes.Buffer
		ok := steps(context.Background(), &stub{hello: never}, &notes{}, done, cfg(), &out)
		if ok || !strings.Contains(out.String(), "FAIL connect: openclaw: protocol mismatch") {
			t.Errorf("ok=%v\n%s", ok, out.String())
		}
	})
	t.Run("the loop ends without one", func(t *testing.T) {
		done := make(chan error, 1)
		done <- nil
		var out bytes.Buffer
		if steps(context.Background(), &stub{hello: never}, &notes{}, done, cfg(), &out) || !strings.Contains(out.String(), "the connection loop ended") {
			t.Errorf("output:\n%s", out.String())
		}
	})
	t.Run("a timeout without a last attempt", func(t *testing.T) {
		var out bytes.Buffer
		steps(context.Background(), &stub{hello: never}, &notes{}, make(chan error), Config{Timeout: 120 * time.Millisecond}, &out)
		if strings.Contains(out.String(), "last attempt") {
			t.Errorf("output:\n%s", out.String())
		}
	})
}

func TestNotesIgnoresOtherErrors(t *testing.T) {
	n := &notes{}
	n.report("x", nil)
	n.report("x", errors.New("dial: refused"))
	n.report("x", &openclaw.GatewayError{Method: "connect", Code: "x", Details: json.RawMessage(`{"code":"OTHER"}`)})
	if p, id := n.pending(); p || id != "" {
		t.Errorf("pending = %v %q", p, id)
	}
	if got := reason(&openclaw.GatewayError{Method: "m", Code: "lower", Details: json.RawMessage(`nope`)}); got != "the gateway refused m" {
		t.Errorf("reason = %q", got)
	}
}

func TestRunRefusals(t *testing.T) {
	var out bytes.Buffer
	if Run(context.Background(), Config{URL: "ws://127.0.0.1:1", Timeout: time.Second}, &out) || !strings.Contains(out.String(), "FAIL state: --state-dir is required") {
		t.Errorf("no state dir:\n%s", out.String())
	}
	open := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(open, 0o750); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if Run(context.Background(), Config{URL: "ws://127.0.0.1:1", StateDir: open, Timeout: time.Second}, &out) || !strings.Contains(out.String(), "FAIL state: the state dir must be a folder only its owner can enter") {
		t.Errorf("open state dir:\n%s", out.String())
	}
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if Run(context.Background(), Config{URL: "ws://127.0.0.1:1", StateDir: filepath.Join(file, "sub"), Timeout: time.Second}, &out) || !strings.Contains(out.String(), "FAIL state: state dir:") {
		t.Errorf("state dir under a file:\n%s", out.String())
	}
	out.Reset()
	dir := filepath.Join(t.TempDir(), "state")
	if Run(context.Background(), Config{URL: "ws://example.com:1", StateDir: dir, Timeout: time.Second}, &out) || !strings.Contains(out.String(), "FAIL connect:") {
		t.Errorf("remote ws URL:\n%s", out.String())
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("state dir: %v %v", fi, err)
	}
}

func TestRunUnreachableGateway(t *testing.T) {
	var out bytes.Buffer
	c := Config{URL: "ws://127.0.0.1:1", StateDir: filepath.Join(t.TempDir(), "state"), Timeout: 400 * time.Millisecond, Retry: 20 * time.Millisecond}
	if Run(context.Background(), c, &out) || !strings.Contains(out.String(), "FAIL connect: no handshake within 400ms; last attempt: ") {
		t.Errorf("output:\n%s", out.String())
	}
	// Nothing was paired and nothing waits, so there is nothing to remove.
	if strings.Contains(out.String(), "DONE") {
		t.Errorf("a cleanup line for a device that never paired:\n%s", out.String())
	}
}
