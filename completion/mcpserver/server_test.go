package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/completion"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// reply is one JSON-RPC answer as a client reads it.
type reply struct {
	ID     any             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	raw string
}

// toolResult is a tools/call result.
type toolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError *bool `json:"isError"`
}

// wire runs Serve over pipes: send writes a line to its input, next reads
// the next line of its output.
type wire struct {
	t      *testing.T
	writes chan []byte // written to the input in order, so a sender never waits on the server
	stop   sync.Once
	lines  chan string
	done   chan error
}

func serve(t *testing.T, tools []completion.Tool, caller completion.Caller) *wire {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	w := &wire{t: t, writes: make(chan []byte, 1024), lines: make(chan string, 64), done: make(chan error, 1)}
	go func() {
		for b := range w.writes {
			if _, err := inW.Write(b); err != nil {
				break
			}
		}
		_ = inW.Close()
	}()
	go func() {
		w.done <- Serve(context.Background(), tools, caller, inR, outW)
		_ = outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(nil, 4<<20)
		for sc.Scan() {
			w.lines <- sc.Text()
		}
		close(w.lines)
	}()
	t.Cleanup(func() {
		w.closeInput()
		select {
		case err := <-w.done:
			w.done <- err
			if err != nil {
				t.Errorf("Serve = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Serve did not end after its input closed")
		}
	})
	return w
}

// write queues bytes for the input.
func (w *wire) write(b []byte) { w.writes <- b }

func (w *wire) closeInput() { w.stop.Do(func() { close(w.writes) }) }

func (w *wire) raw(line string) { w.write([]byte(line + "\n")) }

func (w *wire) send(msg any) {
	w.t.Helper()
	b, err := json.Marshal(msg)
	if err != nil {
		w.t.Fatal(err)
	}
	w.raw(string(b))
}

func (w *wire) next() reply {
	w.t.Helper()
	select {
	case l, ok := <-w.lines:
		if !ok {
			w.t.Fatal("the output ended")
		}
		var r reply
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			w.t.Fatalf("not JSON: %q", l)
		}
		r.raw = l
		return r
	case <-time.After(10 * time.Second):
		w.t.Fatal("no answer")
	}
	return reply{}
}

// none fails if anything is written within a short wait.
func (w *wire) none() {
	w.t.Helper()
	select {
	case l := <-w.lines:
		w.t.Fatalf("unexpected answer %s", l)
	case <-time.After(50 * time.Millisecond):
	}
}

// end closes the input and returns what Serve returned.
func (w *wire) end() error {
	w.t.Helper()
	w.closeInput()
	select {
	case err := <-w.done:
		w.done <- err
		return err
	case <-time.After(10 * time.Second):
		w.t.Fatal("Serve did not end")
	}
	return nil
}

func (w *wire) initialize() {
	w.t.Helper()
	w.send(map[string]any{"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1"},
	}})
	if r := w.next(); r.Error != nil {
		w.t.Fatalf("initialize: %s", r.raw)
	}
	w.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
}

func callMsg(id any, tool string, args any) map[string]any {
	p := map[string]any{"name": tool}
	if args != nil {
		p["arguments"] = args
	}
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": p}
}

func (r reply) tool(t *testing.T) toolResult {
	t.Helper()
	if r.Error != nil {
		t.Fatalf("protocol error: %s", r.raw)
	}
	var tr toolResult
	if err := json.Unmarshal(r.Result, &tr); err != nil {
		t.Fatal(err)
	}
	if len(tr.Content) != 1 || tr.Content[0].Type != "text" || tr.IsError == nil {
		t.Fatalf("result shape: %s", r.Result)
	}
	return tr
}

// --- a rig of two engines on one store ----------------------------------------

const pipeline = "format: 1\nid: review\nversion: 1\ninputs: { type: object }\nstart: draft\nstages:\n" +
	"  draft:\n    type: agent\n    agent: drafter\n    brief: briefs/draft.md\n" +
	"    outcomes:\n      drafted: { fields: { pr: string }, next: check }\n" +
	"  check:\n    type: agent\n    agent: checker\n    brief: briefs/check.md\n" +
	"    outcomes:\n      approved: { next: done }\n" +
	"  done: { type: end, status: completed }\n"

type definitions map[string]*format.Loaded

func (d definitions) Current(id string) (*format.Loaded, bool) { l, ok := d[id]; return l, ok }

type rig struct {
	store       *memstore.Store
	dispatching *engine.Engine
	completing  *engine.Engine
	harness     *fakeharness.Harness
	run         string
	token       string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	st := memstore.New()
	r := newRigOn(t, st, st)
	r.store = st
	return r
}

// newRigOn is a rig whose dispatching engine runs on owned and whose
// completion-only engine runs on attached; store is left nil.
func newRigOn(t *testing.T, owned, attached store.Store) *rig {
	t.Helper()
	loaded, err := format.LoadBytes("/p/pipeline.yaml", []byte(pipeline), func(rel string) ([]byte, error) {
		switch rel {
		case "briefs/draft.md":
			return []byte("Draft it.\n"), nil
		case "briefs/check.md":
			return []byte("Check the draft.\n"), nil
		}
		return nil, fs.ErrNotExist
	})
	if err != nil || len(loaded.Problems) > 0 {
		t.Fatalf("load: %v %q", err, loaded.Problems)
	}
	h := fakeharness.New()
	d, err := engine.New(engine.Options{
		Store: owned, Harness: h, Definitions: definitions{"review": loaded},
		TokenSecret: bytes.Repeat([]byte{7}, 32),
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := engine.New(engine.Options{Store: attached, CompletionOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	run, err := d.StartRun(ctx, "review", map[string]any{}, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	calls := h.Calls()
	if len(calls) != 1 {
		t.Fatalf("%d turns started", len(calls))
	}
	tok, ok := brief.TokenFromMessage(calls[0].Message)
	if !ok {
		t.Fatal("no token in the brief")
	}
	return &rig{dispatching: d, completing: c, harness: h, run: run, token: tok}
}

func (r *rig) live(t *testing.T) *store.StageRun {
	t.Helper()
	v, err := r.dispatching.Status(context.Background(), r.run)
	if err != nil {
		t.Fatal(err)
	}
	return v.Live
}

// --- the protocol -------------------------------------------------------------

func TestInitializeAndList(t *testing.T) {
	r := newRig(t)
	tools := completion.Tools(r.completing)
	w := serve(t, tools, completion.Caller{})
	w.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-03-26"}})
	init := w.next()
	var ir struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Capabilities    json.RawMessage `json:"capabilities"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(init.Result, &ir); err != nil || init.Error != nil {
		t.Fatalf("initialize: %s", init.raw)
	}
	if ir.ProtocolVersion != "2025-03-26" || string(ir.Capabilities) != `{"tools":{}}` || ir.ServerInfo.Name != "sekaisen" || ir.ServerInfo.Version == "" {
		t.Fatalf("initialize: %s", init.raw)
	}
	w.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	w.send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	list := w.next()
	if list.ID != float64(2) { // the notification got no answer
		t.Fatalf("list: %s", list.raw)
	}
	var lr struct {
		Tools []map[string]json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(list.Result, &lr); err != nil || len(lr.Tools) != len(tools) {
		t.Fatalf("list: %s", list.raw)
	}
	for i, got := range lr.Tools {
		want := tools[i]
		if len(got) != 3 {
			t.Errorf("tool %d has keys beyond name, description and inputSchema: %s", i, list.raw)
		}
		var name, desc string
		_ = json.Unmarshal(got["name"], &name)
		_ = json.Unmarshal(got["description"], &desc)
		if name != want.Name || desc != want.Description {
			t.Errorf("tool %d = %q %q", i, name, desc)
		}
		// The schema reaches the client as the reference wrote it, byte for
		// byte: the SDK neither infers nor rewrites it.
		if !bytes.Equal(got["inputSchema"], want.InputSchema) {
			t.Errorf("tool %d schema = %s, want %s", i, got["inputSchema"], want.InputSchema)
		}
	}
	// A client asking for no version, or one not served, is answered with
	// the newest served.
	for _, params := range []map[string]any{{}, {"protocolVersion": "1999-01-01"}} {
		w2 := serve(t, tools, completion.Caller{})
		w2.send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "initialize", "params": params})
		if again := w2.next(); !strings.Contains(string(again.Result), `"protocolVersion":"2025-06-18"`) {
			t.Fatalf("initialize with %v: %s", params, again.raw)
		}
	}
	w.send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "ping"})
	if p := w.next(); p.ID != float64(4) || string(p.Result) != `{}` {
		t.Fatalf("ping: %s", p.raw)
	}
	if err := w.end(); err != nil {
		t.Fatalf("Serve = %v", err)
	}
}

func TestCompleteAdvancesTheRun(t *testing.T) {
	r := newRig(t)
	w := serve(t, completion.Tools(r.completing), completion.Caller{Agent: "drafter"})
	w.initialize()
	adapterRun := r.live(t).AdapterRunID
	w.send(callMsg(1, "stage_complete", map[string]any{"token": r.token, "outcome": "drafted", "fields": map[string]any{"pr": "u"}}))
	got := w.next()
	tr := got.tool(t)
	if *tr.IsError || tr.Content[0].Text != "Recorded outcome drafted. Your part of this stage is done; you can end your turn." {
		t.Fatalf("complete: %s", got.raw)
	}
	// The answer reads as the reference's: content, then isError spelled out.
	if !strings.HasSuffix(got.raw, `"isError":false}}`) {
		t.Fatalf("result shape: %s", got.raw)
	}
	// The dispatching engine on the same store goes on at its next tick.
	r.harness.SetOutcome(adapterRun, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
	if err := r.dispatching.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := r.harness.Calls()
	if len(calls) != 2 || !strings.Contains(calls[1].Message, "Check the draft") {
		t.Fatalf("%d turns, last %+v", len(calls), calls[len(calls)-1])
	}
}

func TestToolErrors(t *testing.T) {
	r := newRig(t)
	w := serve(t, completion.Tools(r.completing), completion.Caller{Agent: "drafter"})
	w.initialize()
	w.send(callMsg(1, "stage_complete", map[string]any{"token": r.token, "outcome": "nope"}))
	tr := w.next().tool(t)
	if !*tr.IsError || !strings.Contains(tr.Content[0].Text, `unknown outcome "nope"`) || !strings.Contains(tr.Content[0].Text, "drafted") {
		t.Fatalf("bad outcome: %+v", tr)
	}
	// No arguments at all reads as an empty object, as the reference's do.
	w.send(callMsg(2, "stage_complete", nil))
	if tr := w.next().tool(t); !*tr.IsError || tr.Content[0].Text != "token must be a string" {
		t.Fatalf("no arguments: %+v", tr)
	}
	if st := r.live(t); st.State != store.StateWorking {
		t.Fatalf("state = %s", st.State)
	}
}

func TestOtherCallerRefused(t *testing.T) {
	r := newRig(t)
	w := serve(t, completion.Tools(r.completing), completion.Caller{Agent: "intruder"})
	w.initialize()
	w.send(callMsg(1, "stage_progress", map[string]any{"token": r.token, "note": "x"}))
	if tr := w.next().tool(t); !*tr.IsError {
		t.Fatalf("intruder: %+v", tr)
	}
}

func TestProgressSaves(t *testing.T) {
	r := newRig(t)
	w := serve(t, completion.Tools(r.completing), completion.Caller{})
	w.initialize()
	w.send(callMsg("p", "stage_progress", map[string]any{"token": r.token, "note": "half done"}))
	got := w.next()
	if tr := got.tool(t); *tr.IsError || !strings.Contains(tr.Content[0].Text, "Checkpoint saved") || got.ID != "p" {
		t.Fatalf("progress: %s", got.raw)
	}
}

func TestProtocolErrors(t *testing.T) {
	r := newRig(t)
	w := serve(t, completion.Tools(r.completing), completion.Caller{})
	w.initialize()
	cases := []struct {
		line string
		id   any
		code int
		msg  string
	}{
		{`{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, float64(1), -32601, "method not found: resources/list"},
		{`{nope`, nil, -32700, "parse error"},
		{`[{"jsonrpc":"2.0","id":9,"method":"ping"}]`, nil, -32600, "invalid request"},
		{`{"jsonrpc":"2.0","id":2}x`, nil, -32700, "parse error"},
		{`{"jsonrpc":"2.0","id":{"a":1},"method":"ping"}`, nil, -32600, "id must be a string or number"},
		{`{"jsonrpc":"2.0","id":null,"method":"ping"}`, nil, -32600, "id must be a string or number"},
		{`{"jsonrpc":"2.0","id":1.5,"method":"ping"}`, nil, -32600, "id must be a string or number"},
		{`{"jsonrpc":"2.0","id":9223372036854775808,"method":"ping"}`, nil, -32600, "id must be a string or number"},
		{`{"jsonrpc":"2.0","id":1e400,"method":"ping"}`, nil, -32600, "id must be a string or number"},
		{`{"jsonrpc":"2.0","id":1e-999999,"method":"ping"}`, nil, -32600, "id must be a string or number"},
		{`{"jsonrpc":"2.0","id":9.223372036854775808e18,"method":"ping"}`, nil, -32600, "id must be a string or number"},
		{`{"jsonrpc":"2.0","id":2,"method":7}`, nil, -32600, "invalid request"},
		{`{"jsonrpc":"2.0","method":7}`, nil, -32600, "invalid request"},
		{`{"id":3,"method":"ping"}`, nil, -32600, "invalid request"},
		{`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{}}`, float64(4), -32602, "params.name must be a tool name"},
		{`{"jsonrpc":"2.0","id":5,"method":"tools/call"}`, float64(5), -32602, "params.name must be a tool name"},
		{`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":7}}`, float64(6), -32602, "params.name must be a tool name"},
		{`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"nope"}}`, float64(7), -32602, "unknown tool nope"},
		{`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"stage_complete","arguments":[]}}`, float64(8), -32602, "params.arguments must be an object"},
		{`{"jsonrpc":"2.0","id":"n","method":"tools/call","params":{"name":"stage_complete","arguments":null}}`, "n", -32602, "params.arguments must be an object"},
	}
	for _, c := range cases {
		w.raw(c.line)
		got := w.next()
		if got.Error == nil || got.ID != c.id || got.Error.Code != c.code || got.Error.Message != c.msg {
			t.Errorf("%s -> %s", c.line, got.raw)
		}
	}
	// A notification, a response and a blank line get no answer.
	w.raw(`{"jsonrpc":"2.0","method":"whatever"}`)
	w.raw(`{"jsonrpc":"2.0","id":99,"result":{}}`)
	w.raw(`   `)
	w.none()
	w.send(map[string]any{"jsonrpc": "2.0", "id": 10, "method": "ping"})
	if got := w.next(); got.ID != float64(10) {
		t.Fatalf("after them: %s", got.raw)
	}
}

// A whole number is answered under the same number, to the last digit.
func TestIntegralNumberIDs(t *testing.T) {
	w := serve(t, nil, completion.Caller{})
	w.initialize()
	for id, want := range map[string]string{"1.0": "1", "1e3": "1000", "2E0": "2", "-5.0": "-5", "0.5e1": "5", "1e0": "1"} {
		w.raw(`{"jsonrpc":"2.0","id":` + id + `,"method":"ping"}`)
		if got := w.next().raw; got != `{"jsonrpc":"2.0","id":`+want+`,"result":{}}` {
			t.Errorf("id %s -> %s", id, got)
		}
	}
}

// A number id written in more than 32 characters is refused before it is
// expanded, however whole its value: half a MiB of digits must not hold up
// the serve loop. One of 32 is still answered as its integer.
func TestLongNumberIDs(t *testing.T) {
	w := serve(t, nil, completion.Caller{})
	w.initialize()
	for _, c := range []struct{ id, want string }{
		{"1." + strings.Repeat("0", 30), `"id":1,"result":{}`},
		{"1." + strings.Repeat("0", 31), `"id":null,"error":{"code":-32600,"message":"id must be a string or number"}`},
		{"1." + strings.Repeat("0", 1<<19), `"id":null,"error":{"code":-32600,"message":"id must be a string or number"}`},
	} {
		w.raw(`{"jsonrpc":"2.0","id":` + c.id + `,"method":"ping"}`)
		if got := w.next().raw; got != `{"jsonrpc":"2.0",`+c.want+`}` {
			t.Errorf("id of %d characters -> %s", len(c.id), got)
		}
	}
}

func TestWholeNumberIDs(t *testing.T) {
	w := serve(t, nil, completion.Caller{})
	w.initialize()
	for _, id := range []string{"0", "9007199254740993", "9223372036854775807", "-9223372036854775808"} {
		w.raw(`{"jsonrpc":"2.0","id":` + id + `,"method":"ping"}`)
		if got := w.next().raw; got != `{"jsonrpc":"2.0","id":`+id+`,"result":{}}` {
			t.Errorf("id %s -> %s", id, got)
		}
	}
}

// --- order and framing ----------------------------------------------------------

// recorder is a tool that records each call, held until release is closed
// when it is set.
type recorder struct {
	mu      sync.Mutex
	calls   []string
	release chan struct{}
}

func (rc *recorder) tool() completion.Tool {
	return completion.Tool{
		Name: "stage_complete", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`),
		Handle: func(_ context.Context, args json.RawMessage, _ completion.Caller) completion.Result {
			if rc.release != nil {
				<-rc.release
			}
			var a struct{ Token string }
			_ = json.Unmarshal(args, &a)
			rc.mu.Lock()
			rc.calls = append(rc.calls, a.Token)
			rc.mu.Unlock()
			return completion.Result{Text: "ok " + a.Token}
		},
	}
}

func (rc *recorder) got() []string {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]string(nil), rc.calls...)
}

func TestArrivalOrder(t *testing.T) {
	rc := &recorder{release: make(chan struct{})}
	w := serve(t, []completion.Tool{rc.tool()}, completion.Caller{})
	w.initialize()
	// A slow call, then pings: the pings wait for it.
	w.send(callMsg(1, "stage_complete", map[string]any{"token": "a"}))
	for i := 2; i <= 5; i++ {
		w.send(map[string]any{"jsonrpc": "2.0", "id": i, "method": "ping"})
	}
	w.none()
	close(rc.release)
	for i := 1; i <= 5; i++ {
		if got := w.next(); got.ID != float64(i) {
			t.Fatalf("answer %d: %s", i, got.raw)
		}
	}
}

func TestEndOfInput(t *testing.T) {
	rc := &recorder{}
	w := serve(t, []completion.Tool{rc.tool()}, completion.Caller{})
	w.initialize()
	// A call that is the last line, without its newline, is served before
	// the server ends.
	b, _ := json.Marshal(callMsg(1, "stage_complete", map[string]any{"token": "last"}))
	w.write(b)
	if err := w.end(); err != nil {
		t.Fatalf("Serve = %v", err)
	}
	if got := w.next(); got.tool(t).Content[0].Text != "ok last" {
		t.Fatalf("last: %s", got.raw)
	}
	if got := rc.got(); len(got) != 1 {
		t.Fatalf("calls = %q", got)
	}
}

// padded is a tools/call line for token padded with spaces to n bytes.
func padded(t *testing.T, token string, n int) string {
	t.Helper()
	b, _ := json.Marshal(callMsg(token, "stage_complete", map[string]any{"token": token}))
	if len(b) > n {
		t.Fatal("too short to pad")
	}
	return string(b[:len(b)-1]) + strings.Repeat(" ", n-len(b)) + "}"
}

func TestLineBound(t *testing.T) {
	rc := &recorder{}
	w := serve(t, []completion.Tool{rc.tool()}, completion.Caller{})
	w.initialize()
	w.raw(padded(t, "at-bound", MaxLineBytes))
	if got := w.next(); got.ID != "at-bound" || got.Error != nil {
		t.Fatalf("a line of %d bytes: %.200s", MaxLineBytes, got.raw)
	}
	// One byte more is refused, its call never decoded nor made.
	w.raw(padded(t, "over", MaxLineBytes+1))
	w.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if got := w.next(); got.raw != `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"line too long"}}` {
		t.Fatalf("over the bound: %.200s", got.raw)
	}
	if got := w.next(); got.ID != float64(1) {
		t.Fatalf("after: %s", got.raw)
	}
	if got := rc.got(); len(got) != 1 || got[0] != "at-bound" {
		t.Fatalf("calls = %q", got)
	}
	// A line of more than twice the bound is refused once, its rest
	// skipped, and the next line served.
	w.raw(padded(t, "far-over", 5*MaxLineBytes/2))
	w.send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"})
	if got := w.next(); got.Error == nil || got.Error.Message != "line too long" {
		t.Fatalf("far over the bound: %.200s", got.raw)
	}
	if got := w.next(); got.ID != float64(2) || got.Error != nil {
		t.Fatalf("after the long line: %.200s", got.raw)
	}
	w.none()
	if got := rc.got(); len(got) != 1 {
		t.Fatalf("calls = %q", got)
	}
}

func TestLongLineInChunks(t *testing.T) {
	w := serve(t, nil, completion.Caller{})
	chunk := strings.Repeat("y", 64<<10)
	for range 20 {
		w.write([]byte(chunk))
	}
	w.raw("\n" + `{"jsonrpc":"2.0","id":9,"method":"ping"}`)
	if got := w.next(); got.Error == nil || got.Error.Message != "line too long" {
		t.Fatalf("first: %s", got.raw)
	}
	if got := w.next(); got.ID != float64(9) {
		t.Fatalf("second: %s", got.raw)
	}
	// A line too long that the input ends in is refused too.
	w.write([]byte(strings.Repeat("z", MaxLineBytes+1)))
	if err := w.end(); err != nil {
		t.Fatal(err)
	}
	if got := w.next(); got.Error == nil || got.Error.Message != "line too long" {
		t.Fatalf("at the end: %s", got.raw)
	}
}

func TestCRLFAndSplitCharacter(t *testing.T) {
	w := serve(t, nil, completion.Caller{})
	b := []byte(`{"jsonrpc":"2.0","id":"é€","method":"ping"}` + "\r\n")
	cut := bytes.IndexByte(b, 0xe2) + 1 // inside the euro sign
	w.write(b[:cut])
	w.write(b[cut:])
	if got := w.next(); got.ID != "é€" {
		t.Fatalf("got %s", got.raw)
	}
}

// --- failures ---------------------------------------------------------------------

// brokenOut fails every write after the first n.
type brokenOut struct {
	mu sync.Mutex
	n  int
	w  io.Writer
}

func (b *brokenOut) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.n == 0 {
		return 0, errors.New("EPIPE")
	}
	b.n--
	return b.w.Write(p)
}

func captureLog(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	old := logf
	logf = func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, "sekaisen-mcp: "+fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	t.Cleanup(func() { logf = old })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

// Once the output has failed, nothing more is served: neither a line read
// ahead with the request whose answer failed, nor a line sent later.
func TestNothingServedAfterOutputFails(t *testing.T) {
	logged := captureLog(t)
	rc := &recorder{}
	inR, inW := io.Pipe()
	var answers bytes.Buffer
	out := &brokenOut{n: 1, w: &answers} // the initialize answer gets through
	done := make(chan error, 1)
	go func() {
		done <- Serve(context.Background(), []completion.Tool{rc.tool()}, completion.Caller{}, inR, out)
	}()
	init, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": map[string]any{}})
	ping, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	buffered, _ := json.Marshal(callMsg(2, "stage_complete", map[string]any{"token": "buffered"}))
	later, _ := json.Marshal(callMsg(3, "stage_complete", map[string]any{"token": "later"}))
	// The ping's answer fails; the call travels in the same write.
	go func() {
		_, _ = inW.Write([]byte(string(init) + "\n" + string(ping) + "\n" + string(buffered) + "\n"))
		_, _ = inW.Write([]byte(string(later) + "\n"))
		_ = inW.Close()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not end")
	}
	_ = inW.Close()
	if got := rc.got(); len(got) != 0 {
		t.Fatalf("calls after the failure: %q", got)
	}
	if got := logged(); len(got) != 1 || got[0] != "sekaisen-mcp: EPIPE" {
		t.Fatalf("logged %q", got)
	}
	if !strings.Contains(answers.String(), `"id":0`) {
		t.Fatalf("answers before the failure: %q", answers.String())
	}
}

func TestOutputFailsOnARefusal(t *testing.T) {
	logged := captureLog(t)
	inR, inW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- Serve(context.Background(), nil, completion.Caller{}, inR, &brokenOut{})
	}()
	go func() {
		_, _ = io.WriteString(inW, "{nope\n")
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not end")
	}
	_ = inW.Close()
	if got := logged(); len(got) != 1 {
		t.Fatalf("logged %q", got)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read broke") }

func TestInputError(t *testing.T) {
	err := Serve(context.Background(), nil, completion.Caller{}, failingReader{}, io.Discard)
	if err == nil || err.Error() != "read broke" {
		t.Fatalf("Serve = %v", err)
	}
	// A partial line the error cuts off is not served.
	var out bytes.Buffer
	in := io.MultiReader(strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), failingReader{})
	if err := Serve(context.Background(), nil, completion.Caller{}, in, &out); err == nil || err.Error() != "read broke" {
		t.Fatalf("Serve = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("served %q", out.String())
	}
}

func TestContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	inR, inW := io.Pipe()
	defer func() { _ = inW.Close() }()
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, nil, completion.Caller{}, inR, io.Discard) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not end")
	}
}

// A call that outlives its deadline is answered with the engine's failure
// and commits nothing: the store refuses a transaction whose context ended
// while it waited.
func TestDeadlineCommitsNothing(t *testing.T) {
	old := callTimeout
	callTimeout = 50 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
	r := newRig(t)
	w := serve(t, completion.Tools(r.completing), completion.Caller{Agent: "drafter"})
	w.initialize()

	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = r.store.InTx(context.Background(), func(context.Context, store.Tx) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	args := map[string]any{"token": r.token, "outcome": "drafted", "fields": map[string]any{"pr": "u"}}
	w.send(callMsg(1, "stage_complete", args))
	time.Sleep(4 * callTimeout)
	close(release)
	tr := w.next().tool(t)
	if !*tr.IsError || tr.Content[0].Text != "the pipeline engine failed: context deadline exceeded" {
		t.Fatalf("past the deadline: %+v", tr)
	}
	if st := r.live(t); st == nil || st.State != store.StateWorking {
		t.Fatalf("live = %+v", st)
	}
	// Nothing was recorded: the same call now records the outcome afresh.
	w.send(callMsg(2, "stage_complete", args))
	if tr := w.next().tool(t); *tr.IsError || !strings.HasPrefix(tr.Content[0].Text, "Recorded outcome drafted.") {
		t.Fatalf("again: %+v", tr)
	}
}

func TestDeadlineIsSet(t *testing.T) {
	var left atomic.Int64
	tool := completion.Tool{
		Name: "t", InputSchema: json.RawMessage(`{"type":"object"}`),
		Handle: func(ctx context.Context, _ json.RawMessage, _ completion.Caller) completion.Result {
			if d, ok := ctx.Deadline(); ok {
				left.Store(int64(time.Until(d)))
			}
			return completion.Result{}
		},
	}
	w := serve(t, []completion.Tool{tool}, completion.Caller{})
	w.initialize()
	w.send(callMsg(1, "t", map[string]any{}))
	w.next()
	if d := time.Duration(left.Load()); d <= CallTimeout-5*time.Second || d > CallTimeout {
		t.Fatalf("deadline in %v", d)
	}
}

func TestWithIsError(t *testing.T) {
	for in, want := range map[string]string{
		`{"content":[]}`:                `{"content":[],"isError":false}`,
		`{"content":[],"isError":true}`: `{"content":[],"isError":true}`,
		`[]`:                            `[]`,
		`null`:                          `null`,
		`{}`:                            `{}`,
	} {
		if got := string(withIsError(json.RawMessage(in))); got != want {
			t.Errorf("withIsError(%s) = %s", in, got)
		}
	}
}

func TestVersionFrom(t *testing.T) {
	const mod = "github.com/d3vn0mi/sekaisen"
	cases := []struct {
		info *debug.BuildInfo
		want string
	}{
		{nil, "devel"},
		{&debug.BuildInfo{Main: debug.Module{Path: mod, Version: "v1.2.3"}}, "v1.2.3"},
		{&debug.BuildInfo{Main: debug.Module{Path: mod, Version: "(devel)"}}, "devel"},
		{&debug.BuildInfo{Main: debug.Module{Path: "example.test/host"}, Deps: []*debug.Module{{Path: mod, Version: "v0.9.0"}}}, "v0.9.0"},
	}
	for _, c := range cases {
		if got := versionFrom(c.info); got != c.want {
			t.Errorf("versionFrom = %q, want %q", got, c.want)
		}
	}
	if version() == "" {
		t.Fatal("no version")
	}
}

// The SDK serves nothing but initialize and ping before initialize, where
// the reference served every call: an MCP client always initializes first.
func TestCallsWaitForInitialize(t *testing.T) {
	w := serve(t, nil, completion.Caller{})
	w.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if got := w.next(); got.Error == nil || got.Error.Code != -32600 {
		t.Fatalf("tools/list first: %s", got.raw)
	}
	w.send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"})
	if got := w.next(); got.Error != nil {
		t.Fatalf("ping first: %s", got.raw)
	}
}

// The connection itself hands on nothing once a write has failed, even a
// request already read and waiting, whatever the SDK does after the failure.
func TestConnAfterOutputFails(t *testing.T) {
	captureLog(t)
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"
	c := newConn(strings.NewReader(ping+ping), &brokenOut{}, nil)
	defer func() { _ = c.Close() }()
	msg, err := c.Read(context.Background())
	if err != nil || msg == nil {
		t.Fatalf("first read: %v", err)
	}
	if err := c.Write(context.Background(), msg); err == nil {
		t.Fatal("the write did not fail")
	}
	for range 20 {
		if _, err := c.Read(context.Background()); !errors.Is(err, errOutputFailed) {
			t.Fatalf("read after the failure: %v", err)
		}
	}
}
