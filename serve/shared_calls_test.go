package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/fields"
)

// tokenOf is the completion token of agent's last turn.
func (r *rig) tokenOf(agent string) string {
	r.t.Helper()
	var msg string
	for _, c := range r.h.Calls() {
		if c.Agent == agent {
			msg = c.Message
		}
	}
	m := tokenLine.FindStringSubmatch(msg)
	if m == nil {
		r.t.Fatalf("no turn of %s carries a token", agent)
	}
	return m[1]
}

func withShared(calls ...string) func(o *rigOptions) {
	return func(o *rigOptions) { o.shared = calls }
}

var everyCall = []string{CallRead, CallComplete, CallProgress, CallGate, CallAnswer, CallCancel, CallStart, CallReload}

// The two completion calls work on the control socket.
func TestControlStageComplete(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id := r.start("demo")
	r.tick()
	tok := r.tokenOf("builder")

	res, err := r.c.Progress(ctx, engine.ProgressParams{Token: tok, Note: "half done", CallerAgent: "builder"})
	if err != nil || !res.OK {
		t.Fatalf("progress: %+v, %v", res, err)
	}
	v, _ := r.c.Run(ctx, id)
	if v.Live == nil || v.Live.ProgressNote != "half done" {
		t.Errorf("live = %+v", v.Live)
	}

	res, err = r.c.Complete(ctx, engine.CompleteParams{Token: tok, Outcome: "built", CallerAgent: "checker"})
	if err != nil || res.OK || !strings.Contains(res.Error, "builder") {
		t.Errorf("another agent: %+v, %v", res, err)
	}
	res, err = r.c.Complete(ctx, engine.CompleteParams{Token: "not-a-token", Outcome: "built", CallerAgent: "builder"})
	if err != nil || res.OK || res.Error == "" {
		t.Errorf("wrong token: %+v, %v", res, err)
	}
	res, err = r.c.Complete(ctx, engine.CompleteParams{Token: tok, Outcome: "built", CallerAgent: "builder", Fields: json.RawMessage(`{}`)})
	if err != nil || !res.OK || res.Applied != "now" || res.Next != "done" {
		t.Fatalf("complete: %+v, %v", res, err)
	}
	res, err = r.c.Complete(ctx, engine.CompleteParams{Token: tok, Outcome: "built", CallerAgent: "builder"})
	if err != nil || !res.OK || res.Applied != "already" {
		t.Errorf("repeat: %+v, %v", res, err)
	}
	v, _ = r.c.Run(ctx, id)
	if v.Run.Status != "completed" {
		t.Errorf("run = %+v", v.Run)
	}
	// An empty agent is the engine's to judge on the control socket.
	if code, kind, msg := r.raw(http.MethodPost, "/v1/stages/complete", `{"token":"x","outcome":"built","extra":1}`); code != 400 || kind != KindInvalid {
		t.Errorf("unknown field: %d %s %s", code, kind, msg)
	}
}

// Each call the shared socket does not list is forbidden before the engine
// sees it.
func TestSharedForbidden(t *testing.T) {
	for _, call := range everyCall {
		t.Run(call, func(t *testing.T) {
			r := newRig(t, withShared(slices.DeleteFunc(slices.Clone(everyCall), func(c string) bool { return c == call })...))
			id := r.start("gated")
			r.tick()
			reqs := map[string][2]string{
				CallRead:     {http.MethodGet, "/v1/runs/" + id},
				CallStart:    {http.MethodPost, "/v1/runs"},
				CallCancel:   {http.MethodPost, "/v1/runs/" + id + "/cancel"},
				CallGate:     {http.MethodPost, "/v1/runs/" + id + "/gate"},
				CallAnswer:   {http.MethodPost, "/v1/runs/" + id + "/answer"},
				CallReload:   {http.MethodPost, "/v1/reload"},
				CallComplete: {http.MethodPost, "/v1/stages/complete"},
				CallProgress: {http.MethodPost, "/v1/stages/progress"},
			}
			req := reqs[call]
			code, kind, msg := r.rawAt(r.shared, req[0], req[1], `{"actor":"operator","outcome":"approve","pipeline":"gated","reason":"x"}`)
			if code != http.StatusForbidden || kind != KindForbidden || !strings.Contains(msg, call) {
				t.Errorf("%s: %d %s %q", call, code, kind, msg)
			}
			v, err := r.c.Run(context.Background(), id)
			if err != nil || v.Run.Status != "input_required" {
				t.Errorf("the run moved: %+v, %v", v.Run, err)
			}
			if call == CallRead {
				for _, p := range []string{"/v1/pipelines", "/v1/runs", "/v1/health"} {
					if code, kind, _ := r.rawAt(r.shared, http.MethodGet, p, ""); code != http.StatusForbidden || kind != KindForbidden {
						t.Errorf("GET %s: %d %s", p, code, kind)
					}
				}
			}
		})
	}
}

// The calls a shared socket lists work on it, and each one that changes
// something is logged.
func TestSharedAllowed(t *testing.T) {
	r := newRig(t, withShared(CallRead, CallComplete, CallProgress, CallGate, CallCancel))
	ctx := context.Background()

	ps, err := r.sc.Pipelines(ctx)
	if err != nil || len(ps) == 0 {
		t.Fatalf("pipelines: %v, %v", ps, err)
	}
	if _, err := r.sc.Health(ctx); err != nil {
		t.Errorf("health: %v", err)
	}
	id := r.start("demo")
	r.tick()
	tok := r.tokenOf("builder")
	if res, err := r.sc.Progress(ctx, engine.ProgressParams{Token: tok, Note: "half", CallerAgent: "builder"}); err != nil || !res.OK {
		t.Fatalf("progress: %+v, %v", res, err)
	}
	if res, err := r.sc.Complete(ctx, engine.CompleteParams{Token: tok, Outcome: "built", CallerAgent: "builder"}); err != nil || !res.OK {
		t.Fatalf("complete: %+v, %v", res, err)
	}
	runs, err := r.sc.Runs(ctx, RunsQuery{})
	if err != nil || len(runs) != 1 || runs[0].ID != id || runs[0].Status != "completed" {
		t.Errorf("runs = %+v, %v", runs, err)
	}

	gated := r.start("gated")
	r.tick()
	if err := r.sc.Gate(ctx, gated, "approve", "operator", nil); err != nil {
		t.Fatalf("gate: %v", err)
	}
	other := r.start("gated")
	if err := r.sc.Cancel(ctx, other, "operator", "not needed"); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	logs := r.logs.String()
	for _, want := range []string{
		`call=progress agent=builder run=` + id + ` stage=build applied=now`,
		`call=complete agent=builder outcome=built run=` + id + ` stage=build applied=now`,
		`call=gate run=` + gated + ` actor=operator`,
		`call=cancel run=` + other + ` actor=operator`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log lacks %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "call=read") {
		t.Errorf("a read was logged:\n%s", logs)
	}
	if strings.Contains(logs, tok) {
		t.Error("the log holds a token")
	}
}

// On the shared socket a completion or a progress note names its agent.
func TestSharedNeedsAgent(t *testing.T) {
	r := newRig(t, withShared(CallRead, CallComplete, CallProgress))
	r.start("demo")
	r.tick()
	tok := r.tokenOf("builder")
	for _, path := range []string{"/v1/stages/complete", "/v1/stages/progress"} {
		var body string
		if strings.HasSuffix(path, "progress") {
			body = `{"token":"` + tok + `","note":"n"}`
		} else {
			body = `{"token":"` + tok + `","outcome":"built"}`
		}
		code, kind, msg := r.rawAt(r.shared, http.MethodPost, path, body)
		if code != http.StatusBadRequest || kind != KindInvalid || !strings.Contains(msg, "agent") {
			t.Errorf("%s: %d %s %q", path, code, kind, msg)
		}
	}
	ctx := context.Background()
	if res, err := r.sc.Complete(ctx, engine.CompleteParams{Token: tok, Outcome: "built", CallerAgent: "  "}); kindOfErr(err) != KindInvalid {
		t.Errorf("blank agent: %+v, %v", res, err)
	}
	if res, err := r.sc.Complete(ctx, engine.CompleteParams{Token: tok, Outcome: "built", CallerAgent: "checker"}); err != nil || res.OK {
		t.Errorf("another agent: %+v, %v", res, err)
	}
}

// withSharedSocket gives the serve rig a shared socket answering calls.
func withSharedSocket(t *testing.T, calls ...string) func(cfg *Config, d *deps) {
	t.Helper()
	path := sharedSocketPath(t)
	return func(cfg *Config, _ *deps) {
		cfg.Control.Shared = &SharedConfig{Socket: path, Group: "test", Calls: calls, GID: os.Getgid()}
	}
}

// TestRunSharedSocket: serve answers on both sockets, logs the shared one,
// and removes both when it stops.
func TestRunSharedSocket(t *testing.T) {
	r := newServeRig(t, withSharedSocket(t, CallRead))
	r.start()
	sc := NewClient(r.cfg.Control.Shared.Socket)
	if _, err := sc.Health(context.Background()); err != nil {
		t.Fatalf("shared health: %v", err)
	}
	if _, err := sc.Reload(context.Background(), "operator"); kindOfErr(err) != KindForbidden {
		t.Errorf("reload on the shared socket: %v", err)
	}
	// The serving line comes once both sockets answer; a client can be
	// served before it is written.
	waitFor(t, "the serving line", func() bool { return len(r.logs.lines("shared="+r.cfg.Control.Shared.Socket)) == 1 })
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{r.cfg.Control.Socket, r.cfg.Control.Shared.Socket} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s outlived serve: %v", p, err)
		}
	}
}

// TestRunSharedSocketStops: a shared socket that stops serving on its own
// stops serve with its error.
func TestRunSharedSocketStops(t *testing.T) {
	r := newServeRig(t, func(cfg *Config, d *deps) {
		withSharedSocket(t, CallRead)(cfg, d)
		d.listenShared = func(path string, gid int) (net.Listener, error) {
			l, err := ListenShared(path, gid)
			if err != nil {
				return nil, err
			}
			return failingListener{l}, nil
		}
	})
	err := r.srv.Run(context.Background())
	if err == nil || err.Error() != "serve: the shared socket: the socket broke" {
		t.Fatalf("Run = %v", err)
	}
	if _, err := os.Lstat(r.cfg.Control.Shared.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the shared socket outlived serve: %v", err)
	}
}

// TestRunSharedSocketRefused: a shared socket that cannot open stops the
// start, and the control socket is closed again.
func TestRunSharedSocketRefused(t *testing.T) {
	r := newServeRig(t, func(cfg *Config, d *deps) {
		withSharedSocket(t, CallRead)(cfg, d)
		d.listenShared = func(string, int) (net.Listener, error) { return nil, errors.New("no shared socket") }
	})
	err := r.srv.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no shared socket") {
		t.Fatalf("Run = %v", err)
	}
	if _, err := os.Lstat(r.cfg.Control.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the control socket outlived serve: %v", err)
	}
}

// A completion as large as the engine takes, and its HTML characters,
// reaches the engine through the socket: the answer is the engine's own,
// as a direct call gets it, on both sides of the engine's bound.
func TestStageCompleteLargeFields(t *testing.T) {
	r := newRig(t, withShared(CallRead, CallComplete))
	ctx := context.Background()
	r.start("demo")
	r.tick()
	tok := r.tokenOf("builder")
	for _, size := range []int{fields.MaxFieldsTextBytes - 64, fields.MaxFieldsTextBytes + 64} {
		body := `{"html":"` + strings.Repeat("<&>", (size-12)/3) + `"}`
		p := engine.CompleteParams{Token: tok, Outcome: "nope", CallerAgent: "builder", Fields: json.RawMessage(body)}
		want, err := r.e.Complete(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.sc.Complete(ctx, p)
		if err != nil || got != want || got.OK {
			t.Errorf("%d bytes: socket %+v, %v; engine %+v", len(body), got, err, want)
		}
	}
}

// A refused completion is logged with why, and no run or stage.
func TestSharedLogsRefusal(t *testing.T) {
	r := newRig(t, withShared(CallRead, CallComplete))
	r.start("demo")
	r.tick()
	if res, err := r.sc.Complete(context.Background(), engine.CompleteParams{Token: "x", Outcome: "built", CallerAgent: "builder"}); err != nil || res.OK {
		t.Fatalf("%+v, %v", res, err)
	}
	logs := r.logs.String()
	if !strings.Contains(logs, "call=complete agent=builder outcome=built refused=") || strings.Contains(logs, "stage=") {
		t.Errorf("logs:\n%s", logs)
	}
}
