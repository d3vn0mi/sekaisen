package completion_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/completion"
	"github.com/d3vn0mi/sekaisen/serve"
)

// call is one request the test socket got.
type call struct {
	Method, Path, Query, Body string
}

// controlSocket serves canned replies on a Unix socket and records what it
// was asked.
type controlSocket struct {
	path  string
	mu    sync.Mutex
	calls []call
	reply func(c call) (int, string)
}

func newControlSocket(t *testing.T, reply func(c call) (int, string)) *controlSocket {
	t.Helper()
	dir, err := os.MkdirTemp("", "ctl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s := &controlSocket{path: filepath.Join(dir, "c.sock"), reply: reply}
	l, err := net.Listen("unix", s.path)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c := call{r.Method, r.URL.Path, r.URL.RawQuery, string(b)}
		s.mu.Lock()
		s.calls = append(s.calls, c)
		s.mu.Unlock()
		code, body := s.reply(c)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return s
}

func (s *controlSocket) got() []call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]call(nil), s.calls...)
}

func tool(t *testing.T, tools []completion.Tool, name string) completion.Tool {
	t.Helper()
	for _, tl := range tools {
		if tl.Name == name {
			return tl
		}
	}
	t.Fatalf("no tool %s", name)
	return completion.Tool{}
}

func names(tools []completion.Tool) []string {
	var out []string
	for _, tl := range tools {
		out = append(out, tl.Name)
	}
	return out
}

func TestOperatorToolNames(t *testing.T) {
	c := serve.NewClient("/nowhere")
	all := strings.Join(names(completion.OperatorTools(c, "ops", false)), ",")
	if want := "pipeline_list,pipeline_status,pipeline_start,pipeline_cancel,gate_resolve,pipeline_reload"; all != want {
		t.Errorf("tools = %s", all)
	}
	ro := strings.Join(names(completion.OperatorTools(c, "ops", true)), ",")
	if ro != "pipeline_list,pipeline_status" {
		t.Errorf("read-only tools = %s", ro)
	}
	for _, tl := range completion.OperatorTools(c, "ops", false) {
		var v map[string]any
		if err := json.Unmarshal(tl.InputSchema, &v); err != nil || v["type"] != "object" || v["additionalProperties"] != false {
			t.Errorf("%s: schema %s: %v", tl.Name, tl.InputSchema, err)
		}
		if tl.Description == "" {
			t.Errorf("%s: no description", tl.Name)
		}
	}
}

func TestOperatorToolsCallTheSocket(t *testing.T) {
	runJSON := `{"id":"r1","pipeline":"demo","def_hash":"h","status":"working","stage":"ask","priority":0,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`
	s := newControlSocket(t, func(c call) (int, string) {
		switch {
		case c.Method == "GET" && c.Path == "/v1/pipelines":
			return 200, `{"pipelines":[{"id":"demo","version":1,"hash":"abc","state":"ready"}]}`
		case c.Method == "GET" && c.Path == "/v1/runs":
			return 200, `{"runs":[` + runJSON + `]}`
		case c.Method == "GET" && c.Path == "/v1/runs/r1":
			return 200, `{"run":` + runJSON + `,"transitions":[]}`
		case c.Method == "POST" && c.Path == "/v1/runs":
			return 200, `{"run_id":"r2"}`
		case c.Path == "/v1/runs/r1/cancel", c.Path == "/v1/runs/r1/gate":
			return 200, `{}`
		case c.Path == "/v1/reload":
			return 200, `{"pipelines":[{"id":"demo","version":2,"state":"ready"}]}`
		}
		return 400, `{"error":{"kind":"invalid","message":"unexpected"}}`
	})
	tools := completion.OperatorTools(serve.NewClient(s.path), "ops", false)
	run := func(name, args string) completion.Result {
		t.Helper()
		return tool(t, tools, name).Handle(context.Background(), json.RawMessage(args), completion.Caller{Agent: "someone"})
	}

	if r := run("pipeline_list", `{}`); r.IsError || !strings.Contains(r.Text, `"id":"demo"`) || !strings.Contains(r.Text, `"state":"ready"`) {
		t.Errorf("list: %+v", r)
	}
	if r := run("pipeline_status", `{"run_id":"r1"}`); r.IsError || !strings.Contains(r.Text, `"id":"r1"`) {
		t.Errorf("status one: %+v", r)
	}
	if r := run("pipeline_status", `{}`); r.IsError || !strings.Contains(r.Text, `"id":"r1"`) {
		t.Errorf("status live: %+v", r)
	}
	if r := run("pipeline_start", `{"pipeline":"demo","inputs":{"b":1,"a":"x"}}`); r.IsError || !strings.Contains(r.Text, `"run_id":"r2"`) {
		t.Errorf("start: %+v", r)
	}
	if r := run("pipeline_cancel", `{"run_id":"r1","reason":"stale"}`); r.IsError || !strings.Contains(r.Text, "r1") {
		t.Errorf("cancel: %+v", r)
	}
	if r := run("gate_resolve", `{"run_id":"r1","outcome":"approve","note":"ok"}`); r.IsError || !strings.Contains(r.Text, "approve") {
		t.Errorf("gate: %+v", r)
	}
	if r := run("gate_resolve", `{"run_id":"r1","outcome":"approve"}`); r.IsError {
		t.Errorf("gate without note: %+v", r)
	}
	if r := run("pipeline_reload", `{}`); r.IsError || !strings.Contains(r.Text, `"version":2`) {
		t.Errorf("reload: %+v", r)
	}

	calls := s.got()
	if len(calls) != 8 {
		t.Fatalf("calls = %+v", calls)
	}
	// the live runs: both live statuses, a bounded list
	if q := calls[2].Query; !strings.Contains(q, "status=working%2Cinput_required") || !strings.Contains(q, "limit=200") {
		t.Errorf("live runs query = %q", calls[2].Query)
	}
	// the actor is the flag's, on every change; the inputs keep their order
	if b := calls[3].Body; !strings.Contains(b, `"actor":"ops"`) || !strings.Contains(b, `"inputs":{"b":1,"a":"x"}`) {
		t.Errorf("start body = %s", b)
	}
	if b := calls[4].Body; !strings.Contains(b, `"actor":"ops"`) || !strings.Contains(b, `"reason":"stale"`) {
		t.Errorf("cancel body = %s", b)
	}
	if b := calls[5].Body; !strings.Contains(b, `"actor":"ops"`) || !strings.Contains(b, `"note":"ok"`) || !strings.Contains(b, `"outcome":"approve"`) {
		t.Errorf("gate body = %s", b)
	}
	if strings.Contains(calls[6].Body, `"note"`) {
		t.Errorf("gate body without a note = %s", calls[6].Body)
	}
	if b := calls[7].Body; !strings.Contains(b, `"actor":"ops"`) {
		t.Errorf("reload body = %s", b)
	}
}

func TestOperatorActorIsNotAnArgument(t *testing.T) {
	s := newControlSocket(t, func(call) (int, string) { return 200, `{}` })
	tools := completion.OperatorTools(serve.NewClient(s.path), "ops", false)
	for _, name := range []string{"pipeline_cancel", "gate_resolve", "pipeline_start", "pipeline_reload"} {
		args := `{"actor":"someone else","run_id":"r1","reason":"x","outcome":"a","pipeline":"p","inputs":{}}`
		if name == "pipeline_reload" {
			args = `{"actor":"someone else"}`
		}
		r := tool(t, tools, name).Handle(context.Background(), json.RawMessage(args), completion.Caller{})
		if !r.IsError {
			t.Errorf("%s accepted an actor: %+v", name, r)
		}
	}
	if n := len(s.got()); n != 0 {
		t.Errorf("%d calls reached the socket", n)
	}
}

func TestOperatorBadArguments(t *testing.T) {
	s := newControlSocket(t, func(call) (int, string) { return 200, `{}` })
	tools := completion.OperatorTools(serve.NewClient(s.path), "ops", false)
	for _, c := range []struct{ tool, args string }{
		{"pipeline_start", `{"inputs":{}}`},
		{"pipeline_start", `{"pipeline":"p"}`},
		{"pipeline_start", `{"pipeline":7,"inputs":{}}`},
		{"pipeline_start", `[]`},
		{"pipeline_cancel", `{"run_id":"r1"}`},
		{"pipeline_cancel", `{"run_id":"r1","reason":"  "}`},
		{"pipeline_cancel", `{"reason":"x"}`},
		{"gate_resolve", `{"run_id":"r1"}`},
		{"gate_resolve", `{"outcome":"a"}`},
		{"gate_resolve", `{"run_id":"r1","outcome":"a","note":3}`},
		{"pipeline_status", `{"run_id":3}`},
		{"pipeline_status", `{"run_id":""}`},
		{"pipeline_list", `{"x":1}`},
		{"pipeline_reload", `7`},
	} {
		if r := tool(t, tools, c.tool).Handle(context.Background(), json.RawMessage(c.args), completion.Caller{}); !r.IsError || r.Text == "" {
			t.Errorf("%s %s = %+v", c.tool, c.args, r)
		}
	}
	if n := len(s.got()); n != 0 {
		t.Errorf("%d calls reached the socket", n)
	}
}

func TestOperatorControlErrorsAreToolErrors(t *testing.T) {
	s := newControlSocket(t, func(call) (int, string) {
		return 409, `{"error":{"kind":"gate","message":"run r1 has no open operator gate"}}`
	})
	tools := completion.OperatorTools(serve.NewClient(s.path), "ops", false)
	r := tool(t, tools, "gate_resolve").Handle(context.Background(), json.RawMessage(`{"run_id":"r1","outcome":"approve"}`), completion.Caller{})
	if !r.IsError || r.Text != "gate: run r1 has no open operator gate" {
		t.Errorf("gate error = %+v", r)
	}
}

// A failure of the connection or an unreadable reply is a fixed message: the
// transport's text names the socket's path.
func TestOperatorTransportErrorsAreFixed(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "secret-folder", "gone.sock")
	garbage := newControlSocket(t, func(call) (int, string) { return 200, `not json at all` })
	html := newControlSocket(t, func(call) (int, string) { return 502, `<html>/var/lib/db host=10.0.0.7</html>` })
	for name, sock := range map[string]string{"missing": missing, "garbage": garbage.path, "html": html.path} {
		tools := completion.OperatorTools(serve.NewClient(sock), "ops", false)
		for _, tl := range tools {
			args := `{"run_id":"r1","reason":"x","outcome":"a","pipeline":"p","inputs":{}}`
			if tl.Name == "pipeline_list" || tl.Name == "pipeline_reload" || tl.Name == "pipeline_status" {
				args = `{}`
			}
			r := tl.Handle(context.Background(), json.RawMessage(args), completion.Caller{})
			if !r.IsError || r.Text == "" {
				t.Errorf("%s %s: %+v", name, tl.Name, r)
				continue
			}
			for _, leak := range []string{"secret-folder", dir, "gone.sock", "c.sock", "/var/lib", "10.0.0.7", "unix", "dial", "json"} {
				if strings.Contains(r.Text, leak) {
					t.Errorf("%s %s: text %q carries %q", name, tl.Name, r.Text, leak)
				}
			}
		}
	}
}

// Text an agent supplies is data: it is sent as given.
func TestOperatorAgentTextIsData(t *testing.T) {
	s := newControlSocket(t, func(call) (int, string) { return 200, `{}` })
	tools := completion.OperatorTools(serve.NewClient(s.path), "ops", false)
	reason := "x\"}; DROP TABLE runs; {\"actor\":\"root\n<b>"
	args, _ := json.Marshal(map[string]string{"run_id": "r1/../x", "reason": reason})
	r := tool(t, tools, "pipeline_cancel").Handle(context.Background(), args, completion.Caller{})
	if r.IsError {
		t.Fatalf("%+v", r)
	}
	c := s.got()[0]
	var body struct{ Actor, Reason string }
	if err := json.Unmarshal([]byte(c.Body), &body); err != nil || body.Actor != "ops" || body.Reason != reason {
		t.Errorf("body = %s: %v", c.Body, err)
	}
}
