package serve

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/adapter/command"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
)

// TestHarnessGatewayAlone: with no harnesses configured, the engine drives
// the gateway itself.
func TestHarnessGatewayAlone(t *testing.T) {
	s := &Server{cfg: testConfig(t)}
	gw := &fakeGateway{Harness: fakeharness.New()}
	h, cmds, err := s.harness(gw)
	if err != nil || h != gw || cmds != nil {
		t.Fatalf("harness %T, %d command harnesses, %v", h, len(cmds), err)
	}
}

// TestHarnessRoutes: with harnesses configured, the engine drives a router
// whose lanes and cap add the commands' to the gateway's.
func TestHarnessRoutes(t *testing.T) {
	cfg := testConfig(t)
	cfg.Harnesses = map[string]HarnessConfig{
		"local": {Command: []string{"/bin/true"}, Agents: []string{"checker"}, TurnCap: 3 * time.Hour, MaxConcurrent: 2},
		"other": {Command: []string{"/bin/true"}, Agents: []string{"scribe"}},
	}
	s := &Server{cfg: cfg, log: slog.New(slog.DiscardHandler)}
	fh := fakeharness.New()
	fh.SetCapabilities(testCaps)
	h, cmds, err := s.harness(&fakeGateway{Harness: fh})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, c := range cmds {
			c.Close()
		}
	}()
	if len(cmds) != 2 {
		t.Fatalf("%d command harnesses", len(cmds))
	}
	caps, err := h.Capabilities(context.Background())
	if err != nil || caps.MaxConcurrent != testCaps.MaxConcurrent+3 || caps.TurnCap != 3*time.Hour {
		t.Errorf("caps %+v, %v", caps, err)
	}
	id, err := h.StartTurn(context.Background(), adapter.StartTurn{Agent: "checker", IdempotencyKey: "r1:test:1"})
	if err != nil || !strings.HasPrefix(id, "local/") {
		t.Errorf("checker's turn %q, %v", id, err)
	}
}

// TestHarnessRefused: a harness command.New refuses fails serve's start
// with its name.
func TestHarnessRefused(t *testing.T) {
	cfg := testConfig(t)
	cfg.Harnesses = map[string]HarnessConfig{
		"a": {Command: []string{"/bin/true"}, Agents: []string{"x"}},
		"b": {Command: []string{"/bin/true"}, Agents: []string{"y"}, Stdout: "json"},
	}
	s := &Server{cfg: cfg, log: slog.New(slog.DiscardHandler)}
	if _, _, err := s.harness(&fakeGateway{Harness: fakeharness.New()}); err == nil || !strings.HasPrefix(err.Error(), "serve: harnesses.b: command: Options.Stdout") {
		t.Errorf("err %v", err)
	}
	cfg.Harnesses = map[string]HarnessConfig{"Bad": {Command: []string{"/bin/true"}, Agents: []string{"x"}}}
	if _, _, err := s.harness(&fakeGateway{Harness: fakeharness.New()}); err == nil || !strings.HasPrefix(err.Error(), "serve: harnesses: route: the harness name") {
		t.Errorf("err %v", err)
	}
}

// TestTurnEndedLogs: a turn's end is logged, as a warning with its error
// when it did not end ok.
func TestTurnEndedLogs(t *testing.T) {
	logs := &syncBuffer{}
	s := &Server{log: slog.New(slog.NewTextHandler(logs, nil))}
	log := s.turnEnded("local")
	log(command.TurnEnd{Key: "r1:test:1", Ending: adapter.EndingOK})
	log(command.TurnEnd{Key: "r1:test:2", Ending: adapter.EndingError, Error: "exit status 3: no network"})
	for _, want := range []string{
		`level=INFO msg="command turn ended" harness=local turn=r1:test:1 ending=ok`,
		`level=WARN msg="command turn ended" harness=local turn=r1:test:2 ending=error err="exit status 3: no network"`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no %s in\n%s", want, logs)
		}
	}
}

// TestCompleterRetriesARace: a completion that lost a race is made again
// until it goes through; a refusal is passed on, and a race still lost when
// the context ends is an error.
func TestCompleterRetriesARace(t *testing.T) {
	var calls int
	lost := engine.Result{Error: "the stage changed meanwhile; call again", Retry: true}
	answers := func(rs ...engine.Result) func(context.Context, engine.CompleteParams) (engine.Result, error) {
		calls = 0
		return func(_ context.Context, p engine.CompleteParams) (engine.Result, error) {
			if p.Token != "tok" || p.CallerAgent != "checker" || p.Outcome != "passed" {
				t.Errorf("params %+v", p)
			}
			r := rs[min(calls, len(rs)-1)]
			calls++
			return r, nil
		}
	}
	r := command.Result{Token: "tok", Agent: "checker", Outcome: "passed"}
	ctx := context.Background()
	if refused, err := completer(answers(lost, lost, engine.Result{OK: true}))(ctx, r); refused != "" || err != nil || calls != 3 {
		t.Errorf("after two lost races: %q, %v, %d calls", refused, err, calls)
	}
	if refused, err := completer(answers(engine.Result{Error: "outcome x is not declared"}))(ctx, r); refused != "outcome x is not declared" || err != nil || calls != 1 {
		t.Errorf("a refusal: %q, %v, %d calls", refused, err, calls)
	}
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := completer(answers(lost))(short, r); err == nil || !strings.Contains(err.Error(), "the stage changed meanwhile") {
		t.Errorf("a race lost until the end: %v", err)
	}
}
