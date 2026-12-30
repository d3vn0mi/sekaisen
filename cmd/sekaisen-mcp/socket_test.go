package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/completion"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/serve"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

func TestSocketBadFlags(t *testing.T) {
	sock := []string{"--socket", "/nowhere/s.sock", "--agent", "drafter"}
	with := func(extra ...string) []string { return append(append([]string(nil), sock...), extra...) }
	for name, args := range map[string][]string{
		"with --store":     with("--store", "host=/nowhere"),
		"with --schema":    with("--schema", "s"),
		"with --harness":   with("--harness", "h"),
		"with --owner":     with("--owner", "o"),
		"with --operator":  with("--operator"),
		"with --control":   with("--control", "/nowhere/c.sock"),
		"with --actor":     with("--actor", "ops"),
		"with --read-only": with("--read-only"),
		"no --agent":       {"--socket", "/nowhere/s.sock"},
		"blank --agent":    {"--socket", "/nowhere/s.sock", "--agent", " "},
		"empty --socket":   {"--socket", "", "--agent", "drafter"},
		"extra argument":   with("extra"),
	} {
		code, errs := runCmd(t, args...)
		if code != 2 || !strings.Contains(errs, usage) {
			t.Errorf("%s: exit %d, %q", name, code, errs)
		}
	}
}

// socketRig is an engine on memstore with one run at its draft stage, and a
// shared socket answering the two stage calls over it.
type socketRig struct {
	e     *engine.Engine
	run   string
	token string
	sock  string
}

func newSocketRig(t *testing.T) *socketRig {
	t.Helper()
	ctx := context.Background()
	def, err := format.Load("../../store/pgstore/testdata/engines/pipeline.yaml")
	if err != nil || len(def.Problems) > 0 {
		t.Fatalf("Load: %v %q", err, def.Problems)
	}
	secret := []byte(strings.Repeat("s", token.MinSecretBytes))
	e, err := engine.New(engine.Options{
		Store: memstore.New(), Harness: fakeharness.New(), Definitions: singleDef{def},
		TickInterval: time.Hour, TokenSecret: secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := e.StartRun(ctx, "engines", map[string]any{"topic": "socket"}, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := e.Status(ctx, id)
	if err != nil || v.Live == nil {
		t.Fatalf("Status: %v, %+v", err, v.Live)
	}
	dir, err := os.MkdirTemp("", "mcp") // a short path: a socket's name is limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	h := serve.NewSharedHandler(e, nil, nil, nil, []string{serve.CallComplete, serve.CallProgress}, nil)
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return &socketRig{e: e, run: id, token: token.Derive(secret, v.Live.IdempotencyKey), sock: sock}
}

func toolCall(id int, name string, args map[string]any) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	return string(b)
}

// toolText is a tools/call reply's text and whether it is a tool error.
func toolText(t *testing.T, reply map[string]any) (string, bool) {
	t.Helper()
	res, ok := reply["result"].(map[string]any)
	if !ok {
		t.Fatalf("not a tool answer: %v", reply)
	}
	content, _ := res["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v", res["content"])
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	return text, res["isError"] == true
}

// Both tools reach the engine through the socket as the --agent.
func TestSocketCompletes(t *testing.T) {
	r := newSocketRig(t)
	args := []string{"--socket", r.sock, "--agent", "drafter"}
	replies := operatorRun(t, args, initLine, readyLn, listLine,
		toolCall(3, "stage_progress", map[string]any{"token": r.token, "note": "half done"}),
		toolCall(4, "stage_complete", map[string]any{"token": r.token, "outcome": "drafted"}),
		toolCall(5, "stage_complete", map[string]any{"token": r.token, "outcome": "drafted"}))
	if got := strings.Join(toolNames(t, replies[1]), ","); got != "stage_complete,stage_progress" {
		t.Errorf("tools = %s", got)
	}
	if text, isErr := toolText(t, replies[2]); isErr || !strings.HasPrefix(text, "Checkpoint saved.") {
		t.Errorf("progress = %q", text)
	}
	if text, isErr := toolText(t, replies[3]); isErr || !strings.HasPrefix(text, "Recorded outcome drafted.") {
		t.Errorf("complete = %q", text)
	}
	if text, isErr := toolText(t, replies[4]); isErr || !strings.HasPrefix(text, "Already recorded: outcome drafted.") {
		t.Errorf("repeat = %q", text)
	}
	v, err := r.e.Status(context.Background(), r.run)
	if err != nil || v.Run.CurrentStage != "review" {
		t.Errorf("run = %+v, %v", v.Run, err)
	}
	var progressBy, completedBy string
	for _, tr := range v.Transitions {
		switch tr.Event {
		case "progress":
			progressBy = tr.Actor
		case "stage_completed":
			completedBy = tr.Actor
		}
	}
	if progressBy != "agent:drafter" || completedBy != "agent:drafter" {
		t.Errorf("progress by %q, completion by %q", progressBy, completedBy)
	}
}

// A refusal reads as it does with --store: the socket carries the engine's
// own words.
func TestSocketRefusalsAsTheStore(t *testing.T) {
	r := newSocketRig(t)
	direct := completion.Tools(r.e)
	ctx := context.Background()
	for _, c := range []struct {
		name, agent string
		args        map[string]any
	}{
		{"wrong token", "drafter", map[string]any{"token": "not-a-token", "outcome": "drafted"}},
		{"another agent", "publisher", map[string]any{"token": r.token, "outcome": "drafted"}},
		{"unknown outcome", "drafter", map[string]any{"token": r.token, "outcome": "nope"}},
		{"progress, wrong token", "drafter", map[string]any{"token": "not-a-token", "note": "n"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tool := direct[0]
			if _, isProgress := c.args["note"]; isProgress {
				tool = direct[1]
			}
			b, _ := json.Marshal(c.args)
			want := tool.Handle(ctx, b, completion.Caller{Agent: c.agent})
			replies := operatorRun(t, []string{"--socket", r.sock, "--agent", c.agent}, initLine, readyLn,
				toolCall(2, tool.Name, c.args))
			text, isErr := toolText(t, replies[1])
			if !want.IsError || !isErr || text != want.Text {
				t.Errorf("socket %q (error %v), store %q (error %v)", text, isErr, want.Text, want.IsError)
			}
		})
	}
}

// A socket nobody answers on is a tool error that says so, and the process
// keeps serving.
func TestSocketUnreachable(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "none.sock")
	replies := operatorRun(t, []string{"--socket", sock, "--agent", "drafter"}, initLine, readyLn,
		toolCall(2, "stage_complete", map[string]any{"token": "t", "outcome": "drafted"}),
		toolCall(3, "stage_progress", map[string]any{"token": "t", "note": "n"}))
	for _, reply := range replies[1:] {
		text, isErr := toolText(t, reply)
		if !isErr || !strings.Contains(text, "gave no usable answer on "+sock) || !strings.Contains(text, "same token") {
			t.Errorf("unreachable = %q (error %v)", text, isErr)
		}
	}
}

// A refusal of the socket itself, such as a call it does not answer, is a
// tool error with its message.
func TestSocketForbidden(t *testing.T) {
	r := newSocketRig(t)
	dir, err := os.MkdirTemp("", "mcp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "r.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: serve.NewSharedHandler(r.e, nil, nil, nil, []string{serve.CallRead}, nil), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	var out, errw bytes.Buffer
	in := strings.NewReader(strings.Join([]string{initLine, readyLn,
		toolCall(2, "stage_complete", map[string]any{"token": r.token, "outcome": "drafted"})}, "\n") + "\n")
	if code := run(context.Background(), []string{"--socket", sock, "--agent", "drafter"}, in, &out, &errw); code != 0 {
		t.Fatalf("exit %d: %s", code, errw.String())
	}
	if !strings.Contains(out.String(), "this socket does not answer complete") || !strings.Contains(out.String(), `"isError":true`) {
		t.Errorf("out = %s", out.String())
	}
}
