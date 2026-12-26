package route_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/adapter/route"
)

// backend records the calls it gets and answers with its name.
type backend struct {
	name string
	caps adapter.Capabilities
	mu   sync.Mutex
	got  []string
	// caps2 is the cap each turn was started with.
	caps2 []time.Duration
}

func (b *backend) note(call string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.got = append(b.got, call)
}

func (b *backend) calls() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.got...)
}

func (b *backend) Capabilities(context.Context) (adapter.Capabilities, error) { return b.caps, nil }

func (b *backend) OpenSession(_ context.Context, agent, key string) error {
	b.note("open " + agent + " " + key)
	return nil
}

func (b *backend) StartTurn(_ context.Context, p adapter.StartTurn) (string, error) {
	b.note("start " + p.Agent)
	b.mu.Lock()
	b.caps2 = append(b.caps2, p.Cap)
	b.mu.Unlock()
	return b.name + "-run", nil
}

func (b *backend) ReadRunOutcome(_ context.Context, runID string) (adapter.RunOutcome, error) {
	b.note("read " + runID)
	return adapter.RunOutcome{State: adapter.StateRunning}, nil
}

func (b *backend) Deliver(_ context.Context, key, _ string) error {
	b.note("deliver " + key)
	return nil
}

// full is a backend that also aborts and takes answers.
type full struct{ *backend }

func (f full) AbortTurn(_ context.Context, runID string) (bool, error) {
	f.note("abort " + runID)
	return true, nil
}

func (f full) Respond(_ context.Context, runID, answer string) error {
	f.note("respond " + runID + " " + answer)
	return nil
}

func newRouter(t *testing.T) (*route.Router, full, *backend) {
	t.Helper()
	gw := full{&backend{name: "gw", caps: adapter.Capabilities{
		TurnCap: time.Hour, MaxConcurrent: 8, CanAbort: true, SubscriptionProvider: "sub",
		AgentTools: func(context.Context, string) ([]string, error) { return []string{"gw-tool"}, nil },
	}}}
	cmd := &backend{name: "cmd", caps: adapter.Capabilities{TurnCap: 2 * time.Hour, MaxConcurrent: 2}}
	r, err := route.New(route.Options{
		Default:  gw,
		Backends: map[string]adapter.Harness{"local": cmd},
		Agents:   map[string]string{"checker": "local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r, gw, cmd
}

func TestRoutesByAgentAndRunID(t *testing.T) {
	ctx := context.Background()
	r, gw, cmd := newRouter(t)
	id, err := r.StartTurn(ctx, adapter.StartTurn{Agent: "checker"})
	if err != nil || id != "local/cmd-run" {
		t.Fatalf("checker's turn %q, %v", id, err)
	}
	if id, err := r.StartTurn(ctx, adapter.StartTurn{Agent: "builder"}); err != nil || id != "gw-run" {
		t.Fatalf("builder's turn %q, %v", id, err)
	}
	if err := r.OpenSession(ctx, "checker", "run:r1:checker"); err != nil {
		t.Fatal(err)
	}
	for _, runID := range []string{"local/cmd-run", "gw-run", "agent:builder:pipe-r1|r1:build:1", "other/x"} {
		if _, err := r.ReadRunOutcome(ctx, runID); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Deliver(ctx, "run:r1:checker", "hello"); err != nil {
		t.Fatal(err)
	}
	if err := r.Deliver(ctx, "project:a:b:builder", "hello"); err != nil {
		t.Fatal(err)
	}
	wantCmd := []string{"start checker", "open checker run:r1:checker", "read cmd-run", "deliver run:r1:checker"}
	if got := cmd.calls(); !reflect.DeepEqual(got, wantCmd) {
		t.Errorf("command backend got %q", got)
	}
	wantGW := []string{"start builder", "read gw-run", "read agent:builder:pipe-r1|r1:build:1", "read other/x", "deliver project:a:b:builder"}
	if got := gw.calls(); !reflect.DeepEqual(got, wantGW) {
		t.Errorf("default backend got %q", got)
	}
}

func TestCapabilitiesMerge(t *testing.T) {
	ctx := context.Background()
	r, _, _ := newRouter(t)
	caps, err := r.Capabilities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if caps.TurnCap != 2*time.Hour || caps.MaxConcurrent != 10 || !caps.CanAbort || caps.SubscriptionProvider != "sub" || caps.ReportsRuntime {
		t.Errorf("caps %+v", caps)
	}
	// Each harness keeps its own lanes: a pool per named harness, and the
	// default's for every other agent.
	if want := []adapter.LanePool{{Agents: []string{"checker"}, MaxConcurrent: 2}, {MaxConcurrent: 8}}; !reflect.DeepEqual(caps.LanePools, want) {
		t.Errorf("lane pools %+v, want %+v", caps.LanePools, want)
	}
	if tools, err := caps.AgentTools(ctx, "builder"); err != nil || !reflect.DeepEqual(tools, []string{"gw-tool"}) {
		t.Errorf("builder's tools %q, %v", tools, err)
	}
	if tools, err := caps.AgentTools(ctx, "checker"); err != nil || tools != nil {
		t.Errorf("checker's tools %q, %v", tools, err)
	}
}

func TestReportsRuntimeOnlyWhenEveryBackendDoes(t *testing.T) {
	both := func(a, b bool) bool {
		r, err := route.New(route.Options{
			Default:  &backend{caps: adapter.Capabilities{ReportsRuntime: a}},
			Backends: map[string]adapter.Harness{"x": &backend{caps: adapter.Capabilities{ReportsRuntime: b}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		caps, err := r.Capabilities(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if caps.AgentTools != nil {
			t.Error("AgentTools set when no backend can tell")
		}
		return caps.ReportsRuntime
	}
	if !both(true, true) || both(true, false) || both(false, true) {
		t.Error("ReportsRuntime is not every backend's")
	}
}

func TestAbortAndRespond(t *testing.T) {
	ctx := context.Background()
	r, gw, cmd := newRouter(t)
	if ok, err := r.AbortTurn(ctx, "gw-run"); !ok || err != nil {
		t.Errorf("abort on the default: %v %v", ok, err)
	}
	if err := r.Respond(ctx, "gw-run", "yes"); err != nil {
		t.Errorf("respond on the default: %v", err)
	}
	if ok, err := r.AbortTurn(ctx, "local/cmd-run"); ok || err != nil {
		t.Errorf("abort on a backend that cannot: %v %v", ok, err)
	}
	if err := r.Respond(ctx, "local/cmd-run", "yes"); err == nil || !strings.Contains(err.Error(), "harness local cannot take an answer") {
		t.Errorf("respond on a backend that cannot: %v", err)
	}
	if got := gw.calls(); !reflect.DeepEqual(got, []string{"abort gw-run", "respond gw-run yes"}) {
		t.Errorf("default backend got %q", got)
	}
	if got := cmd.calls(); len(got) != 0 {
		t.Errorf("command backend got %q", got)
	}
}

// failing answers every capability read with an error.
type failing struct{ *backend }

func (failing) Capabilities(context.Context) (adapter.Capabilities, error) {
	return adapter.Capabilities{}, errors.New("not connected")
}

func TestCapabilitiesErrorNamesTheBackend(t *testing.T) {
	r, err := route.New(route.Options{Default: &backend{}, Backends: map[string]adapter.Harness{"x": failing{&backend{}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Capabilities(context.Background()); err == nil || err.Error() != "route: harness x: not connected" {
		t.Errorf("err %v", err)
	}
}

func TestNewRefuses(t *testing.T) {
	b := &backend{}
	for _, c := range []struct {
		name string
		o    route.Options
		want string
	}{
		{"no default", route.Options{}, "route: Options.Default is required"},
		{"bad name", route.Options{Default: b, Backends: map[string]adapter.Harness{"Bad/": b}}, `route: the harness name "Bad/" must match`},
		{"nil backend", route.Options{Default: b, Backends: map[string]adapter.Harness{"x": nil}}, "route: harness x is nil"},
		{"unknown backend", route.Options{Default: b, Agents: map[string]string{"a": "y"}}, `route: agent "a" names harness "y", which Options.Backends does not hold`},
		{"empty agent", route.Options{Default: b, Backends: map[string]adapter.Harness{"x": b}, Agents: map[string]string{"": "x"}}, "route: an agent name is empty"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := route.New(c.o); err == nil || !strings.HasPrefix(err.Error(), c.want) {
				t.Errorf("err %v, want %q", err, c.want)
			}
		})
	}
}

// TestTurnCapIsTheBackends: a turn is started with at most its own
// harness's turn cap, though the merged cap is the longest of all.
func TestTurnCapIsTheBackends(t *testing.T) {
	ctx := context.Background()
	r, gw, cmd := newRouter(t)
	for _, c := range []time.Duration{3 * time.Hour, 30 * time.Minute} {
		for _, agent := range []string{"builder", "checker"} {
			if _, err := r.StartTurn(ctx, adapter.StartTurn{Agent: agent, Cap: c}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !reflect.DeepEqual(gw.caps2, []time.Duration{time.Hour, 30 * time.Minute}) {
		t.Errorf("the default's turns had caps %v", gw.caps2)
	}
	if !reflect.DeepEqual(cmd.caps2, []time.Duration{2 * time.Hour, 30 * time.Minute}) {
		t.Errorf("the command's turns had caps %v", cmd.caps2)
	}
}

func TestStartTurnWithoutCapabilities(t *testing.T) {
	r, err := route.New(route.Options{Default: &backend{}, Backends: map[string]adapter.Harness{"x": failing{&backend{}}}, Agents: map[string]string{"a": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.StartTurn(context.Background(), adapter.StartTurn{Agent: "a"}); err == nil || err.Error() != `route: the capabilities of agent "a"'s harness: not connected` {
		t.Errorf("err %v", err)
	}
}

// A harness that runs no agent, kept so its run ids still reach it, takes
// no lanes from the default's agents.
func TestBackendWithoutAgentsHasNoPool(t *testing.T) {
	r, err := route.New(route.Options{
		Default:  &backend{caps: adapter.Capabilities{MaxConcurrent: 8}},
		Backends: map[string]adapter.Harness{"old": &backend{caps: adapter.Capabilities{MaxConcurrent: 1}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := r.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []adapter.LanePool{{MaxConcurrent: 8}}; !reflect.DeepEqual(caps.LanePools, want) {
		t.Errorf("lane pools %+v, want %+v", caps.LanePools, want)
	}
}
