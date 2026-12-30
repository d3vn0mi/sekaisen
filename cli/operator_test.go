package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServe answers the control API on a Unix socket: reply maps
// "METHOD path" to a status and a body, and every request is recorded.
type fakeServe struct {
	socket string
	mu     sync.Mutex
	seen   []seenCall
}

type seenCall struct {
	key  string
	body map[string]any
}

func newFakeServe(t *testing.T, reply map[string][2]any) *fakeServe {
	t.Helper()
	f := &fakeServe{socket: filepath.Join(t.TempDir(), "c.sock")}
	l, err := net.Listen("unix", f.socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		key := r.Method + " " + r.URL.Path
		f.mu.Lock()
		f.seen = append(f.seen, seenCall{key, body})
		f.mu.Unlock()
		rep, ok := reply[key]
		if !ok {
			rep = [2]any{404, `{"error":{"kind":"unknown_run","message":"no such run"}}`}
		}
		w.WriteHeader(rep[0].(int))
		_, _ = io.WriteString(w, rep[1].(string))
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

func (f *fakeServe) last(t *testing.T) seenCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) == 0 {
		t.Fatal("no call reached the socket")
	}
	return f.seen[len(f.seen)-1]
}

func runCmd(argv ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := Main(context.Background(), argv, IO{Out: &out, Err: &errOut}, Options{})
	return code, out.String(), errOut.String()
}

const pipelinesBody = `{"pipelines":[{"id":"demo","version":2,"hash":"0123456789abcdef0123","state":"ready"},` +
	`{"id":"bad","version":0,"state":"refused","findings":[{"check":"graph","severity":"error","message":"no end"}]}]}`

func TestOperatorUsage(t *testing.T) {
	for _, c := range []struct {
		name string
		argv []string
		want string
	}{
		{"pipelines without control", []string{"pipelines"}, "usage: sekaisen pipelines --control <socket> [--json]\n"},
		{"pipelines with a positional", []string{"pipelines", "x", "--control", "s"}, "usage: sekaisen pipelines"},
		{"start without pipeline", []string{"start", "--control", "s"}, "usage: sekaisen start <pipeline> --control <socket> [--input key=value]... [--inputs-file <json>|-] [--actor <name>]\n"},
		{"start with both inputs", []string{"start", "p", "--control", "s", "--input", "a=b", "--inputs-file", "f"}, "--input and --inputs-file exclude each other\nusage: sekaisen start"},
		{"start with a bad pair", []string{"start", "p", "--control", "s", "--input", "ab"}, "--input takes key=value"},
		{"cancel without run", []string{"cancel", "--control", "s"}, "usage: sekaisen cancel <run_id> --control <socket> [--reason <text>] [--actor <name>]\n"},
		{"resolve with one positional", []string{"resolve", "r", "--control", "s"}, "usage: sekaisen resolve <run_id> <outcome> --control <socket> [--note <text>] [--actor <name>]\n"},
		{"answer without text", []string{"answer", "r", "--question", "q", "--control", "s"}, "usage: sekaisen answer <run_id> --text <text> --question <text> --control <socket> [--actor <name>]\n"},
		{"answer without run", []string{"answer", "--text", "x", "--question", "q", "--control", "s"}, "usage: sekaisen answer"},
		{"answer without question", []string{"answer", "r", "--text", "x", "--control", "s"}, "usage: sekaisen answer"},
		{"reload without control", []string{"reload"}, "usage: sekaisen reload --control <socket> [--actor <name>]\n"},
		{"serve without config", []string{"serve"}, "usage: sekaisen serve --config <file>\n"},
		{"serve with a positional", []string{"serve", "--config", "c", "x"}, "usage: sekaisen serve --config <file>\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out, errOut := runCmd(c.argv...)
			if code != 2 || out != "" || !strings.Contains(errOut, c.want) {
				t.Errorf("got %d %q %q", code, out, errOut)
			}
		})
	}
}

func TestOperatorHelp(t *testing.T) {
	code, out, errOut := runCmd("resolve", "--help")
	if code != 0 || errOut != "" || !strings.HasPrefix(out, "usage: sekaisen resolve ") {
		t.Errorf("got %d %q %q", code, out, errOut)
	}
}

func TestPipelines(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{"GET /v1/pipelines": {200, pipelinesBody}})
	code, out, errOut := runCmd("pipelines", "--control", f.socket)
	want := "demo v2 ready 0123456789ab\nbad v0 refused\n  error graph no end\n"
	if code != 0 || out != want || errOut != "" {
		t.Errorf("got %d %q %q", code, out, errOut)
	}
	code, out, _ = runCmd("pipelines", "--control", f.socket, "--json")
	var got []map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || len(got) != 2 || got[0]["id"] != "demo" {
		t.Errorf("json: %d %q", code, out)
	}
}

func TestPipelinesJSONEmpty(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{"GET /v1/pipelines": {200, `{"pipelines":[]}`}})
	code, out, _ := runCmd("pipelines", "--control", f.socket, "--json")
	if code != 0 || out != "[]\n" {
		t.Errorf("got %d %q", code, out)
	}
}

func TestStartInputs(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{"POST /v1/runs": {200, `{"run_id":"r-1"}`}})
	code, out, errOut := runCmd("start", "demo", "--control", f.socket, "--input", "a=1", "--input", "b=x=y", "--actor", "ann")
	if code != 0 || out != "r-1\n" || errOut != "" {
		t.Fatalf("got %d %q %q", code, out, errOut)
	}
	c := f.last(t)
	in, _ := c.body["inputs"].(map[string]any)
	if c.key != "POST /v1/runs" || c.body["pipeline"] != "demo" || c.body["actor"] != "ann" || in["a"] != "1" || in["b"] != "x=y" {
		t.Errorf("sent %+v", c)
	}
}

func TestStartInputsFile(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{"POST /v1/runs": {200, `{"run_id":"r-2"}`}})
	file := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(file, []byte(`{"n":3,"tags":["a"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ := runCmd("start", "demo", "--control", f.socket, "--inputs-file", file)
	if code != 0 || out != "r-2\n" {
		t.Fatalf("got %d %q", code, out)
	}
	in, _ := f.last(t).body["inputs"].(map[string]any)
	if in["n"] != float64(3) {
		t.Errorf("inputs %v", in)
	}
	// The default actor is the OS user.
	u, err := user.Current()
	if err != nil {
		t.Skip("no OS user")
	}
	if f.last(t).body["actor"] != u.Username {
		t.Errorf("actor %v, want %q", f.last(t).body["actor"], u.Username)
	}
}

func TestStartInputsFileProblems(t *testing.T) {
	f := newFakeServe(t, nil)
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{nope`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{bad, filepath.Join(t.TempDir(), "missing.json")} {
		code, out, errOut := runCmd("start", "demo", "--control", f.socket, "--inputs-file", file)
		if code != 1 || out != "" || !strings.HasPrefix(errOut, "sekaisen: ") {
			t.Errorf("%s: got %d %q %q", file, code, out, errOut)
		}
	}
	if len(f.seen) != 0 {
		t.Error("a call went out")
	}
}

func TestCancel(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{"POST /v1/runs/r-1/cancel": {200, `{}`}})
	code, out, errOut := runCmd("cancel", "r-1", "--control", f.socket, "--reason", "stale", "--actor", "ann")
	if code != 0 || out != "" || errOut != "" {
		t.Fatalf("got %d %q %q", code, out, errOut)
	}
	if c := f.last(t); c.body["reason"] != "stale" || c.body["actor"] != "ann" {
		t.Errorf("sent %+v", c)
	}
}

func TestResolve(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{"POST /v1/runs/r-1/gate": {200, `{}`}})
	code, out, errOut := runCmd("resolve", "r-1", "approved", "--control", f.socket, "--note", "ok", "--actor", "ann")
	if code != 0 || out != "" || errOut != "" {
		t.Fatalf("got %d %q %q", code, out, errOut)
	}
	if c := f.last(t); c.body["outcome"] != "approved" || c.body["note"] != "ok" || c.body["actor"] != "ann" {
		t.Errorf("sent %+v", c)
	}
	runCmd("resolve", "r-1", "approved", "--control", f.socket, "--actor", "ann")
	if _, has := f.last(t).body["note"]; has {
		t.Error("a note went out without --note")
	}
}

func TestAnswer(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{"POST /v1/runs/r-1/answer": {200, `{}`}})
	code, out, errOut := runCmd("answer", "r-1", "--text", "main", "--question", "Which branch?", "--control", f.socket, "--actor", "ann")
	if code != 0 || out != "" || errOut != "" {
		t.Fatalf("got %d %q %q", code, out, errOut)
	}
	if c := f.last(t); c.body["text"] != "main" || c.body["question"] != "Which branch?" || c.body["actor"] != "ann" {
		t.Errorf("sent %+v", c)
	}
	// An empty question is a question: a turn may ask without words.
	runCmd("answer", "r-1", "--text", "main", "--question", "", "--control", f.socket, "--actor", "ann")
	if q, has := f.last(t).body["question"]; !has || q != "" {
		t.Errorf("the empty question went out as %v", q)
	}
}

func TestReload(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{"POST /v1/reload": {200, pipelinesBody}})
	code, out, _ := runCmd("reload", "--control", f.socket, "--actor", "ann")
	if code != 0 || !strings.HasPrefix(out, "demo v2 ready") || f.last(t).body["actor"] != "ann" {
		t.Errorf("got %d %q %+v", code, out, f.last(t))
	}
}

func TestControlErrors(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{
		"POST /v1/runs/r-1/gate":   {409, `{"error":{"kind":"gate","message":"no open gate"}}`},
		"POST /v1/runs/r-1/cancel": {409, `{"error":{"kind":"run_ended","message":"the run ended"}}`},
		"POST /v1/runs":            {400, `{"error":{"kind":"refused","message":"pipeline refused"}}`},
		"POST /v1/runs/r-1/answer": {409, `{"error":{"kind":"turn","message":"run r-1 has no turn waiting on an answer"}}`},
	})
	for _, c := range []struct {
		argv []string
		want string
	}{
		{[]string{"resolve", "r-1", "x"}, "gate: no open gate\n"},
		{[]string{"cancel", "r-1"}, "run_ended: the run ended\n"},
		{[]string{"answer", "r-1", "--text", "x", "--question", "q"}, "turn: run r-1 has no turn waiting on an answer\n"},
		{[]string{"start", "bad"}, "refused: pipeline refused\n"},
		{[]string{"cancel", "r-9"}, "unknown_run: no such run\n"},
	} {
		code, out, errOut := runCmd(append(c.argv, "--control", f.socket)...)
		if code != 1 || out != "" || errOut != c.want {
			t.Errorf("%v: got %d %q %q", c.argv, code, out, errOut)
		}
	}
}

func TestNoSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "none.sock")
	code, out, errOut := runCmd("reload", "--control", sock)
	if code != 1 || out != "" || !strings.HasPrefix(errOut, "sekaisen: ") || !strings.Contains(errOut, sock) {
		t.Errorf("got %d %q %q", code, out, errOut)
	}
}

// No command prints the peer's credentials or anything of the socket's
// owner: the output of every command holds only what the control API
// returned.
func TestNoPeerCredentials(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{
		"GET /v1/pipelines":        {200, pipelinesBody},
		"POST /v1/runs":            {200, `{"run_id":"r-1"}`},
		"POST /v1/runs/r-1/cancel": {200, `{}`},
		"POST /v1/runs/r-1/gate":   {200, `{}`},
		"POST /v1/reload":          {200, pipelinesBody},
		"POST /v1/runs/r-1/answer": {200, `{}`},
	})
	for _, argv := range [][]string{
		{"pipelines"}, {"start", "demo"}, {"cancel", "r-1"}, {"resolve", "r-1", "ok"}, {"reload"}, {"answer", "r-1", "--text", "x", "--question", "q"},
	} {
		_, out, errOut := runCmd(append(argv, "--control", f.socket)...)
		for _, w := range []string{"uid", "gid", "pid", "peer", "cred"} {
			if strings.Contains(strings.ToLower(out+errOut), w) {
				t.Errorf("%v printed %q: %q %q", argv, w, out, errOut)
			}
		}
	}
}
