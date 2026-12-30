package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

const gatedPipeline = `format: 1
id: gated
version: 1
start: ask
stages:
  ask:
    type: gate
    who: operator
    prompt: "Go?"
    timeout: 24h
    outcomes:
      approve: { next: done }
      reject: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

// rig is a control socket served over an engine on memstore with the fake
// harness, and a client of it.
type rig struct {
	t      *testing.T
	c      *Client
	e      *engine.Engine
	h      *fakeharness.Harness
	f      *Folder
	socket string
	errs   *hooked
	// shared and sc are the shared socket and its client, when the rig
	// has one; logs holds what the shared handler logged.
	shared string
	sc     *Client
	logs   *bytes.Buffer
}

type rigOptions struct {
	store  store.Store
	health func() Health
	// shared, when set, also serves a shared socket answering these calls.
	shared []string
}

// hooked records what the handler's error hook got.
type hooked struct {
	mu   sync.Mutex
	seen []string
}

func (h *hooked) add(op string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen = append(h.seen, op+": "+err.Error())
}

func (h *hooked) got() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.seen...)
}

// newRig serves the pipelines demo, approval, gated and broken (refused).
func newRig(t *testing.T, opts ...func(o *rigOptions)) *rig {
	t.Helper()
	o := rigOptions{store: memstore.New(), health: func() Health { return Health{} }}
	for _, fn := range opts {
		fn(&o)
	}
	dir := pipelinesCopy(t)
	write(t, filepath.Join(dir, "gated", "pipeline.yaml"), gatedPipeline)
	write(t, filepath.Join(dir, "broken", "pipeline.yaml"), strings.Replace(gatedPipeline, "id: gated", "id: broken", 1)+"  extra: { type: end, status: done }\n")
	f, err := OpenFolder(dir, nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	h := fakeharness.New()
	h.SetCapabilities(testCaps)
	e, err := engine.New(engine.Options{Store: o.store, Harness: h, Definitions: f, TickInterval: time.Hour, OnError: func(string, error) {}})
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(t.TempDir(), "run", "c.sock")
	l, err := ListenControl(socket)
	if err != nil {
		t.Fatal(err)
	}
	errs := &hooked{}
	srv := &http.Server{Handler: NewControlHandler(e, f, o.health, errs.add), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	r := &rig{t: t, c: NewClient(socket), e: e, h: h, f: f, socket: socket, errs: errs}
	if o.shared != nil {
		r.shared = sharedSocketPath(t)
		sl, err := ListenShared(r.shared, os.Getgid())
		if err != nil {
			t.Fatal(err)
		}
		r.logs = &bytes.Buffer{}
		log := slog.New(slog.NewTextHandler(lockWriter(r.logs), nil))
		ssrv := &http.Server{Handler: NewSharedHandler(e, f, o.health, errs.add, o.shared, log), ReadHeaderTimeout: time.Second}
		go func() { _ = ssrv.Serve(sl) }()
		t.Cleanup(func() { _ = ssrv.Close() })
		r.sc = NewClient(r.shared)
	}
	return r
}

func (r *rig) start(pipeline string) string {
	r.t.Helper()
	id, err := r.c.Start(context.Background(), StartRequest{Pipeline: pipeline, Actor: "operator"})
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

func (r *rig) tick() {
	r.t.Helper()
	if err := r.e.Tick(context.Background()); err != nil {
		r.t.Fatal(err)
	}
}

// raw sends body to path and returns the status and the error kind.
func (r *rig) raw(method, path, body string) (int, string, string) {
	r.t.Helper()
	return r.rawAt(r.socket, method, path, body)
}

// rawAt is raw on the socket at socket.
func (r *rig) rawAt(socket, method, path, body string) (int, string, string) {
	r.t.Helper()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}}
	req, err := http.NewRequestWithContext(context.Background(), method, "http://x"+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		r.t.Errorf("%s %s: content type %q", method, path, ct)
	}
	var e errorReply
	_ = json.Unmarshal(data, &e)
	return resp.StatusCode, e.Error.Kind, e.Error.Message
}

func kindOfErr(err error) string {
	var ce *ControlError
	if errors.As(err, &ce) {
		return ce.Kind
	}
	return ""
}

func events(v RunView) []string {
	out := make([]string, len(v.Transitions))
	for i, tr := range v.Transitions {
		out[i] = tr.Event
	}
	return out
}

func TestControlPipelines(t *testing.T) {
	r := newRig(t)
	ps, err := r.c.Pipelines(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Pipeline{}
	for _, p := range ps {
		got[p.ID] = p
	}
	if len(ps) != 4 || ps[0].ID != "approval" {
		t.Fatalf("pipelines = %+v", ps)
	}
	if d := got["demo"]; d.State != "ready" || d.Version != 1 || d.Hash == "" {
		t.Errorf("demo = %+v", d)
	}
	if b := got["broken"]; b.State != "refused" || b.Version != 0 || b.Hash != "" || len(b.Findings) == 0 {
		t.Errorf("broken = %+v", b)
	}

	// reload: a fixed definition becomes ready
	write(t, filepath.Join(r.f.dir, "broken", "pipeline.yaml"), strings.Replace(gatedPipeline, "id: gated", "id: broken", 1))
	ps, err = r.c.Reload(context.Background(), "operator")
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 4 || ps[1].ID != "broken" || ps[1].State != "ready" || ps[1].Version != 1 {
		t.Errorf("after reload = %+v", ps)
	}
	if _, err := r.c.Reload(context.Background(), " "); kindOfErr(err) != KindInvalid ||
		err.Error() != "invalid: reload needs an actor: who asks" {
		t.Errorf("reload without actor: %v", err)
	}
}

func TestControlStartAndRead(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	prio := 7
	id, err := r.c.Start(ctx, StartRequest{Pipeline: "demo", Inputs: json.RawMessage(`{"b": 1.50, "a": "<x>"}`), Priority: &prio, Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := r.c.Start(ctx, StartRequest{Pipeline: "gated", Inputs: map[string]any{"k": "v"}, Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := r.c.Run(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if v.Run.ID != id || v.Run.Pipeline != "demo" || v.Run.Status != "working" || v.Run.Stage != "build" ||
		v.Run.Priority != 7 || string(v.Run.Inputs) != `{"b":1.5,"a":"<x>"}` || v.Run.Ended != nil || v.Run.DefHash == "" {
		t.Errorf("run = %+v (inputs %s)", v.Run, v.Run.Inputs)
	}
	if v.Live == nil || v.Live.Stage != "build" || v.Live.State != "submitted" || v.Live.Attempt != 1 || v.Gate != nil {
		t.Errorf("live = %+v, gate = %+v", v.Live, v.Gate)
	}
	if got := events(v); !reflect.DeepEqual(got, []string{"run_created", "stage_submitted"}) || v.Transitions[0].Actor != "operator" {
		t.Errorf("transitions = %+v", v.Transitions)
	}
	if !strings.Contains(string(v.Transitions[0].Detail), `"pipeline":"demo"`) {
		t.Errorf("detail = %s", v.Transitions[0].Detail)
	}

	runs, err := r.c.Runs(ctx, RunsQuery{})
	if err != nil || len(runs) != 2 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	for _, tc := range []struct {
		q    RunsQuery
		want []string
	}{
		{RunsQuery{Pipeline: "gated"}, []string{other}},
		{RunsQuery{Status: []string{"working"}, Pipeline: "demo", Limit: 5}, []string{id}},
		{RunsQuery{Status: []string{"canceled", "failed"}}, nil},
		{RunsQuery{Limit: 1}, []string{runs[0].ID}},
	} {
		got, err := r.c.Runs(ctx, tc.q)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, run := range got {
			ids = append(ids, run.ID)
		}
		if !reflect.DeepEqual(ids, tc.want) {
			t.Errorf("%+v: %v, want %v", tc.q, ids, tc.want)
		}
	}
	// a repeated status parameter is read too
	if code, kind, msg := r.raw("GET", "/v1/runs?status=working&status=canceled", ""); code != 200 {
		t.Errorf("repeated status: %d %s %s", code, kind, msg)
	}
}

func TestControlGate(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id := r.start("gated")
	r.tick()
	v, err := r.c.Run(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if v.Run.Status != "input_required" || v.Gate == nil || v.Gate.Kind != "operator" || v.Gate.Prompt == nil ||
		*v.Gate.Prompt != "Go?" || !reflect.DeepEqual(v.Gate.Outcomes, []string{"approve", "reject"}) {
		t.Fatalf("view = %+v, gate %+v", v.Run, v.Gate)
	}
	if err := r.c.Gate(ctx, id, "maybe", "operator", nil); kindOfErr(err) != KindInvalid {
		t.Errorf("unknown outcome: %v", err)
	}
	note := "looks right"
	if err := r.c.Gate(ctx, id, "approve", "operator", &note); err != nil {
		t.Fatal(err)
	}
	v, _ = r.c.Run(ctx, id)
	if v.Run.Status != "completed" || v.Run.Ended == nil {
		t.Errorf("run = %+v", v.Run)
	}
	var resolved *Transition
	for i := range v.Transitions {
		if v.Transitions[i].Event == "gate_resolved" {
			resolved = &v.Transitions[i]
		}
	}
	if resolved == nil || resolved.Actor != "operator" || resolved.Outcome != "approve" || string(resolved.Detail) != `{"note":"looks right","next":"done"}` {
		t.Errorf("resolved = %+v", resolved)
	}
}

func TestControlAnswer(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id := r.start("demo")
	r.tick()
	if err := r.c.Answer(ctx, id, AnswerRequest{Text: "main", Actor: "operator"}); kindOfErr(err) != KindTurn {
		t.Errorf("a working turn: %v", err)
	}
	r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateInputRequired, Question: "Which branch?"})
	r.tick()
	v, err := r.c.Run(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if v.Run.Status != "input_required" || v.Live == nil || v.Live.State != "input_required" || v.Question == nil || *v.Question != "Which branch?" || v.Gate != nil {
		t.Fatalf("view = %+v, live %+v, question %v", v.Run, v.Live, v.Question)
	}
	if err := r.c.Answer(ctx, id, AnswerRequest{Text: "  ", Question: "Which branch?", Actor: "operator"}); kindOfErr(err) != KindInvalid {
		t.Errorf("an empty answer: %v", err)
	}
	if err := r.c.Answer(ctx, id, AnswerRequest{Text: "main", Question: "Which?", Actor: "operator"}); kindOfErr(err) != KindTurn {
		t.Errorf("an answer to another question: %v", err)
	}
	if err := r.c.Answer(ctx, id, AnswerRequest{Text: "main", Question: "Which branch?", Actor: "operator"}); err != nil {
		t.Fatal(err)
	}
	v, _ = r.c.Run(ctx, id)
	last := v.Transitions[len(v.Transitions)-1]
	if v.Run.Status != "working" || v.Question != nil || last.Event != "turn_input_given" || last.Actor != "operator" ||
		string(last.Detail) != `{"adapterRunId":"fr_1","answer":"main"}` {
		t.Errorf("run = %+v, last = %+v", v.Run, last)
	}
	r.h.OnRespond(func(context.Context, string, string) error { return errors.New("the session is gone") })
	r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateInputRequired, Question: "Again?"})
	r.tick()
	err = r.c.Answer(ctx, id, AnswerRequest{Text: "yes", Question: "Again?", Actor: "operator"})
	if kindOfErr(err) != KindTurn || !strings.Contains(err.Error(), "the harness refused the answer: the session is gone") {
		t.Errorf("a refused answer: %v", err)
	}
	// A turn that asks with no words is answered with the empty question.
	r.h.OnRespond(nil)
	r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateInputRequired})
	r.tick()
	if v, _ := r.c.Run(ctx, id); v.Question == nil || *v.Question != "" {
		t.Fatalf("the empty question reads %v", v.Question)
	}
	if err := r.c.Answer(ctx, id, AnswerRequest{Text: "go on", Actor: "operator"}); err != nil {
		t.Errorf("the empty question: %v", err)
	}
}

func TestControlCancel(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id := r.start("demo")
	if err := r.c.Cancel(ctx, id, "operator", "no longer needed"); err != nil {
		t.Fatal(err)
	}
	v, _ := r.c.Run(ctx, id)
	last := v.Transitions[len(v.Transitions)-1]
	if v.Run.Status != "canceled" || last.Event != "run_canceled" || last.Actor != "operator" ||
		string(last.Detail) != `{"stage":"build","reason":"no longer needed"}` {
		t.Errorf("run = %+v, last = %+v", v.Run, last)
	}
	if err := r.c.Cancel(ctx, id, "operator", ""); kindOfErr(err) != KindRunEnded {
		t.Errorf("again: %v", err)
	}
}

func TestControlErrorKinds(t *testing.T) {
	r := newRig(t)
	ended := r.start("demo")
	if err := r.c.Cancel(context.Background(), ended, "operator", ""); err != nil {
		t.Fatal(err)
	}
	working := r.start("demo")
	gated := r.start("gated")
	r.tick()
	for _, tc := range []struct {
		method, path, body string
		status             int
		kind, msg          string
	}{
		{"POST", "/v1/runs", `{"pipeline":"demo"}`, 400, KindInvalid, "start needs an actor: who asks"},
		{"POST", "/v1/runs", `{"actor":"operator"}`, 400, KindInvalid, "start needs a pipeline"},
		{"POST", "/v1/runs", `{"pipeline":"nope","actor":"operator"}`, 400, KindInvalid, "no pipeline nope in the pipelines folder"},
		{"POST", "/v1/runs", `{"pipeline":"broken","actor":"operator"}`, 503, KindRefused, "pipeline broken is refused: "},
		{"POST", "/v1/runs", `{"pipeline":"demo","actor":"operator","inputs":[1]}`, 400, KindInvalid, "invalid inputs: inputs must be an object"},
		{"POST", "/v1/runs", `{"pipeline":"demo","actor":"operator","inputs":{"a":1,"a":2}}`, 200, "", ""},
		{"POST", "/v1/runs", `{"pipeline":"demo","actor":"operator","inputs":null}`, 200, "", ""},
		{"POST", "/v1/runs", `{"pipeline":"demo","actor":"operator","extra":1}`, 400, KindInvalid, "invalid request body: json: unknown field"},
		{"POST", "/v1/runs", `{"pipeline":"demo","actor":"operator"} {}`, 400, KindInvalid, "invalid request body: text after the object"},
		{"POST", "/v1/runs", `{"pipeline":"demo","actor":"operator"}}`, 400, KindInvalid, "invalid request body: text after the object"},
		{"POST", "/v1/runs", `{"pipeline":"demo","actor":"operator"}]`, 400, KindInvalid, "invalid request body: text after the object"},
		{"POST", "/v1/runs", "{\"pipeline\":\"demo\",\"actor\":\"operator\"} \n", 200, "", ""},
		{"POST", "/v1/runs", ``, 400, KindInvalid, "invalid request body: the body is empty"},
		{"POST", "/v1/runs", `{"pipeline":"demo","actor":"operator","priority":1.5}`, 400, KindInvalid, "invalid request body"},
		{"POST", "/v1/runs", `{"pipeline":"demo","actor":"operator","inputs":"` + strings.Repeat("x", maxBodyBytes) + `"}`, 400, KindInvalid, "invalid request body"},
		{"GET", "/v1/runs/nope", "", 404, KindUnknownRun, "unknown run nope"},
		{"GET", "/v1/runs?limit=0", "", 400, KindInvalid, "limit must be a whole number from 1 to 200"},
		{"GET", "/v1/runs?limit=201", "", 400, KindInvalid, "limit must be a whole number from 1 to 200"},
		{"GET", "/v1/runs?limit=200", "", 200, "", ""},
		{"GET", "/v1/runs?limit=x", "", 400, KindInvalid, "limit must be a whole number"},
		{"GET", "/v1/runs?status=done", "", 400, KindInvalid, `unknown run status "done"`},
		{"POST", "/v1/runs/nope/cancel", `{"actor":"operator"}`, 404, KindUnknownRun, "unknown run nope"},
		{"POST", "/v1/runs/" + working + "/cancel", `{}`, 400, KindInvalid, "cancel needs an actor: who asks"},
		{"POST", "/v1/runs/" + working + "/cancel", `{"actor":"operator","reason":"` + strings.Repeat("x", 4097) + `"}`, 400, KindInvalid, "cancel reason is larger than 4096 bytes"},
		{"POST", "/v1/runs/" + ended + "/cancel", `{"actor":"operator"}`, 409, KindRunEnded, "already ended (canceled)"},
		{"POST", "/v1/runs/nope/gate", `{"outcome":"approve","actor":"operator"}`, 404, KindUnknownRun, "unknown run nope"},
		{"POST", "/v1/runs/" + working + "/gate", `{"outcome":"approve"}`, 400, KindInvalid, "gate needs an actor: who asks"},
		{"POST", "/v1/runs/" + ended + "/gate", `{"outcome":"approve","actor":"operator"}`, 409, KindRunEnded, "already ended (canceled)"},
		{"POST", "/v1/runs/" + working + "/gate", `{"outcome":"approve","actor":"operator"}`, 409, KindGate, "has no open operator gate"},
		{"POST", "/v1/runs/" + gated + "/gate", `{"outcome":"approve","actor":"operator","note":"` + strings.Repeat("n", 64*1024+1) + `"}`, 400, KindInvalid, "note is larger than 64 KiB"},
		{"POST", "/v1/runs/nope/answer", `{"text":"main","question":"q","actor":"operator"}`, 404, KindUnknownRun, "unknown run nope"},
		{"POST", "/v1/runs/" + working + "/answer", `{"text":"main","question":"q"}`, 400, KindInvalid, "answer needs an actor: who asks"},
		{"POST", "/v1/runs/" + working + "/answer", `{"text":"main","actor":"operator"}`, 400, KindInvalid, "answer needs the question it answers, as the run's view shows it"},
		{"POST", "/v1/runs/" + working + "/answer", `{"text":"main","question":null,"actor":"operator"}`, 400, KindInvalid, "answer needs the question it answers"},
		{"POST", "/v1/runs/" + ended + "/answer", `{"text":"main","question":"q","actor":"operator"}`, 409, KindRunEnded, "already ended (canceled)"},
		{"POST", "/v1/runs/" + working + "/answer", `{"text":"main","question":"q","actor":"operator"}`, 409, KindTurn, "has no turn waiting on an answer"},
		{"POST", "/v1/runs/" + gated + "/answer", `{"text":"main","question":"q","actor":"operator"}`, 409, KindTurn, "has no turn waiting on an answer"},
		{"POST", "/v1/reload", `{}`, 400, KindInvalid, "reload needs an actor"},
		{"GET", "/v1/nothing", "", 400, KindInvalid, "no call GET /v1/nothing"},
		{"POST", "/v1/pipelines", "{}", 400, KindInvalid, "no call POST /v1/pipelines"},
		{"GET", "/v1/health", "", 200, "", ""},
	} {
		code, kind, msg := r.raw(tc.method, tc.path, tc.body)
		if code != tc.status || kind != tc.kind || !strings.Contains(msg, tc.msg) || (tc.msg == "" && msg != "") {
			t.Errorf("%s %s %.60s: %d %s %q, want %d %s %q", tc.method, tc.path, tc.body, code, kind, msg, tc.status, tc.kind, tc.msg)
		}
	}
}

// failingStore fails every transaction.
type failingStore struct{ store.Store }

func (failingStore) InTx(context.Context, func(context.Context, store.Tx) error) error {
	return errors.New("the store is down")
}

func TestControlStoreFailureIsRefused(t *testing.T) {
	r := newRig(t, func(o *rigOptions) { o.store = failingStore{memstore.New()}; o.health = nil })
	for _, path := range []string{"/v1/runs/r_1", "/v1/runs", "/v1/health"} {
		if code, kind, _ := r.raw("GET", path, ""); code != 503 || kind != KindRefused {
			t.Errorf("%s: %d %s", path, code, kind)
		}
	}
	_, err := r.c.Start(context.Background(), StartRequest{Pipeline: "demo", Actor: "operator"})
	if kindOfErr(err) != KindRefused || err.Error() != "refused: the store is unavailable" {
		t.Errorf("start: %v", err)
	}
	// The store's own text goes to the hook, never to the client.
	code, _, msg := r.raw("GET", "/v1/runs/r_1", "")
	if code != 503 || msg != "the store is unavailable" || strings.Contains(msg, "down") {
		t.Errorf("message: %d %q", code, msg)
	}
	want := []string{"run: the store is down", "runs: the store is down", "start: the store is down", "run: the store is down"}
	if got := r.errs.got(); !reflect.DeepEqual(got, want) {
		t.Errorf("hook got %q", got)
	}
}

// A refusal of the engine's is the client's to read: the hook gets nothing.
func TestControlRefusalsSkipTheHook(t *testing.T) {
	r := newRig(t)
	if code, _, _ := r.raw("GET", "/v1/runs/nope", ""); code != 404 {
		t.Fatalf("status %d", code)
	}
	if got := r.errs.got(); len(got) != 0 {
		t.Errorf("hook got %q", got)
	}
	// A nil hook drops the error.
	h := NewControlHandler(r.e, r.f, nil, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/runs/nope", nil))
	if rec.Code != 404 {
		t.Errorf("nil hook: %d", rec.Code)
	}
}

// A kind without a status is the server's fault: 500, and a fixed message.
func TestControlUnknownKind(t *testing.T) {
	rec := httptest.NewRecorder()
	fail(rec, &ControlError{Kind: "odd", Message: "inner detail"})
	var e errorReply
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 500 || e.Error.Kind != KindRefused || e.Error.Message != "the server could not answer; see serve's log" {
		t.Errorf("%d %+v", rec.Code, e.Error)
	}
}

func TestControlHealth(t *testing.T) {
	want := Health{
		Store:     StoreHealth{OK: false, Error: "connection refused"},
		Gateway:   GatewayHealth{Connected: true, PairingRequest: "req-1"},
		TickAgeMS: 1200,
	}
	r := newRig(t, func(o *rigOptions) { o.health = func() Health { return want } })
	got, err := r.c.Health(context.Background())
	if err != nil || got != want {
		t.Errorf("health = %+v, %v", got, err)
	}
}

// A start makes the engine tick at once: with an hour between ticks, the
// first stage is dispatched within seconds.
func TestControlStartDispatchesBeforeTheTick(t *testing.T) {
	r := newRig(t)
	var reads atomic.Int32
	r.h.OnCapabilities(func(context.Context) error { reads.Add(1); return nil })
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.e.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	for deadline := time.Now().Add(5 * time.Second); reads.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("Run never ticked")
		}
	}
	r.tick() // Run's first pass is over; the next is an hour away

	r.start("demo")
	for deadline := time.Now().Add(5 * time.Second); len(r.h.Calls()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the start was not dispatched before the next tick")
		}
	}
	if call := r.h.Calls()[0]; call.Agent != "builder" {
		t.Errorf("call = %+v", call)
	}
}

// TestControlGateDispatchesBeforeTheTick: an agent stage a gate answer
// enters goes out at once, not at the next tick an hour away.
func TestControlGateDispatchesBeforeTheTick(t *testing.T) {
	r := newRig(t)
	dir := filepath.Join(r.f.dir, "approvebuild")
	write(t, filepath.Join(dir, "pipeline.yaml"), `format: 1
id: approvebuild
version: 1
start: ask
stages:
  ask: { type: gate, who: operator, prompt: "Build?", timeout: 24h, outcomes: { approve: { next: build } } }
  build: { type: agent, agent: builder, brief: briefs/build.md, outcomes: { built: { next: done } } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`)
	write(t, filepath.Join(dir, "briefs", "build.md"), "Build it.\n")
	r.f.Reload()
	if st, ok := r.f.State("approvebuild"); !ok || !st.Ready {
		t.Fatalf("approvebuild not ready: %+v", st)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.e.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	id := r.start("approvebuild")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if v, err := r.c.Run(context.Background(), id); err == nil && v.Gate != nil && v.Run.Status == "input_required" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the gate never opened")
		}
	}
	if err := r.c.Gate(context.Background(), id, "approve", "operator", nil); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); len(r.h.Calls()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the stage the answer entered was not dispatched before the next tick")
		}
	}
	if call := r.h.Calls()[0]; call.Agent != "builder" {
		t.Errorf("call = %+v", call)
	}
}

func TestClientErrors(t *testing.T) {
	ctx := context.Background()
	gone := NewClient(filepath.Join(t.TempDir(), "none.sock"))
	if _, err := gone.Pipelines(ctx); err == nil || kindOfErr(err) != "" || !strings.Contains(err.Error(), "none.sock") {
		t.Errorf("no socket: %v", err)
	}

	// A server that does not answer in the API's shape.
	socket := filepath.Join(t.TempDir(), "s.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var status atomic.Int32
	status.Store(500)
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte("not json"))
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	c := NewClient(socket)
	if _, err := c.Health(ctx); err == nil || kindOfErr(err) != "" || err.Error() != "serve: GET /v1/health: HTTP 500" {
		t.Errorf("500: %v", err)
	}
	status.Store(200)
	if _, err := c.Health(ctx); err == nil || !strings.Contains(err.Error(), "read the reply") {
		t.Errorf("200 not json: %v", err)
	}
	if _, err := c.Start(ctx, StartRequest{Pipeline: "demo", Inputs: func() {}, Actor: "operator"}); err == nil ||
		!strings.HasPrefix(err.Error(), "serve: the inputs: ") {
		t.Errorf("bad inputs: %v", err)
	}
}

// --- the socket ---

func socketPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "run", "c.sock")
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func dials(path string) bool {
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func TestControlSocketModes(t *testing.T) {
	path := socketPath(t)
	l, err := ListenControl(path)
	if err != nil {
		t.Fatal(err)
	}
	if m := mode(t, filepath.Dir(path)); m != 0o700 {
		t.Errorf("folder mode %04o", m)
	}
	if m := mode(t, path); m != 0o600 {
		t.Errorf("socket mode %04o", m)
	}
	_ = l.Close()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the socket outlived its listener: %v", err)
	}
}

// A socket left by a process that died is removed, and the new listener
// answers on its path.
func TestControlSocketStale(t *testing.T) {
	path := socketPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	_ = old.Close()
	if _, err := os.Lstat(path); err != nil || dials(path) {
		t.Fatalf("no stale socket: %v", err)
	}
	l, err := ListenControl(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if !dials(path) || mode(t, path) != 0o600 {
		t.Error("the new socket does not answer")
	}
}

// A socket another process answers on is refused and left alone: another
// serve holds the lock, and a process that took the path without it still
// answers.
func TestControlSocketLive(t *testing.T) {
	path := socketPath(t)
	first, err := ListenControl(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	_, err = ListenControl(path)
	if err == nil || !strings.Contains(err.Error(), "another process holds the control socket's lock") {
		t.Fatalf("second listener: %v", err)
	}
	if !dials(path) {
		t.Error("the first listener's socket was removed")
	}

	other := socketPath(t)
	if err := os.MkdirAll(filepath.Dir(other), 0o700); err != nil {
		t.Fatal(err)
	}
	foreign, err := net.Listen("unix", other)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreign.Close() }()
	_, err = ListenControl(other)
	if err == nil || !strings.Contains(err.Error(), "another process answers on the control socket") {
		t.Fatalf("over a foreign listener: %v", err)
	}
	if !dials(other) {
		t.Error("the foreign socket was removed")
	}
}

// The lock is held for the listener's life, whoever takes it first.
func TestControlSocketLock(t *testing.T) {
	path := socketPath(t)
	first, err := ListenControl(path)
	if err != nil {
		t.Fatal(err)
	}
	if m := mode(t, path+".lock"); m != 0o600 {
		t.Errorf("lock mode %04o", m)
	}
	if _, err := ListenControl(path); err == nil {
		t.Fatal("a second listener while the first holds the lock")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := ListenControl(path)
	if err != nil {
		t.Fatalf("after the first closed: %v", err)
	}
	if !dials(path) {
		t.Error("the second listener does not answer")
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}

	// The other order: the lock is taken before ListenControl runs.
	held, err := os.OpenFile(path+".lock", os.O_RDWR, 0) //nolint:gosec // the test's own lock file
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := ListenControl(path); err == nil || !strings.Contains(err.Error(), "holds the control socket's lock") {
		t.Errorf("while held: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("a socket was made while the lock was held")
	}
	_ = held.Close()
	l, err := ListenControl(path)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	_ = l.Close()
}

func TestControlSocketRefusals(t *testing.T) {
	t.Run("a file", func(t *testing.T) {
		path := socketPath(t)
		write(t, path, "keep")
		if _, err := ListenControl(path); err == nil || !strings.Contains(err.Error(), "is not a socket") {
			t.Errorf("err = %v", err)
		}
		if data, _ := os.ReadFile(path); !bytes.Equal(data, []byte("keep")) { //nolint:gosec // the test's own temporary file
			t.Error("the file was changed")
		}
	})
	t.Run("a link", func(t *testing.T) {
		path := socketPath(t)
		target := filepath.Join(t.TempDir(), "t.sock")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if _, err := ListenControl(path); err == nil || !strings.Contains(err.Error(), "is a link") {
			t.Errorf("err = %v", err)
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Error("a socket was made through the link")
		}
	})
	t.Run("a shared folder", func(t *testing.T) {
		path := socketPath(t)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Dir(path), 0o750); err != nil { //nolint:gosec // the folder under test
			t.Fatal(err)
		}
		if _, err := ListenControl(path); err == nil || !strings.Contains(err.Error(), "open to group or others") {
			t.Errorf("err = %v", err)
		}
		if m := mode(t, filepath.Dir(path)); m != 0o750 {
			t.Errorf("the folder was changed to %04o", m)
		}
	})
	t.Run("a linked folder", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "real")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "run")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := ListenControl(filepath.Join(link, "c.sock")); err == nil || !strings.Contains(err.Error(), "is a link") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a linked lock", func(t *testing.T) {
		path := socketPath(t)
		target := filepath.Join(t.TempDir(), "lock")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path+".lock"); err != nil {
			t.Fatal(err)
		}
		if _, err := ListenControl(path); err == nil || !strings.Contains(err.Error(), "lock") {
			t.Errorf("err = %v", err)
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Error("a lock file was made through the link")
		}
	})
	t.Run("a socket path that cannot be bound", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "run")
		path := filepath.Join(dir, strings.Repeat("s", 120))
		if _, err := ListenControl(path); err == nil || !strings.Contains(err.Error(), "open the control socket") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a relative path", func(t *testing.T) {
		if _, err := ListenControl("run/c.sock"); err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a folder that cannot be made", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "file")
		write(t, parent, "x")
		if _, err := ListenControl(filepath.Join(parent, "run", "c.sock")); err == nil {
			t.Error("no error")
		}
	})
}
