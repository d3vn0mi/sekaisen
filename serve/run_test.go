package serve

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/adapter/openclaw"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// The test's stand-ins for credentials: none may reach a log or an error.
const (
	sentinelDSN       = "host=/run/postgresql dbname=demo user=demo_owner application_name=sentinel-dsn-7f3a"
	sentinelSecret    = "sentinel-token-secret-0123456789abcdef"
	sentinelBootstrap = "sentinel-bootstrap-token-5e2c"
)

// fakeGateway is the adapter as serve sees it, over the fake harness.
type fakeGateway struct {
	*fakeharness.Harness
	o           openclaw.Options
	reconnected chan struct{}
	runErr      error
	running     chan struct{}

	mu    sync.Mutex
	state openclaw.State
}

func (g *fakeGateway) Run(ctx context.Context) error {
	close(g.running)
	if g.runErr != nil {
		return g.runErr
	}
	<-ctx.Done()
	return nil
}

func (g *fakeGateway) Reconnected() <-chan struct{} { return g.reconnected }

func (g *fakeGateway) State() openclaw.State {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state
}

// switchStore fails every transaction while failing is set.
type switchStore struct {
	store.Store
	mu      sync.Mutex
	failing error
}

func (s *switchStore) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing = err
}

func (s *switchStore) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	s.mu.Lock()
	err := s.failing
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.Store.InTx(ctx, fn)
}

// serveRig is serve over memstore and a fake gateway, and a client of its
// socket.
type serveRig struct {
	t      *testing.T
	cfg    *Config
	logs   *syncBuffer
	gw     *fakeGateway
	st     *switchStore
	srv    *Server
	c      *Client
	engine engine.Options

	mu    sync.Mutex
	steps []string

	cancel context.CancelFunc
	done   chan error
}

func testConfig(t *testing.T) *Config {
	t.Helper()
	state := t.TempDir()
	secret := filepath.Join(state, "token-secret")
	if err := os.WriteFile(secret, []byte(sentinelSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	bootstrap := filepath.Join(state, "gateway-token")
	if err := os.WriteFile(bootstrap, []byte(sentinelBootstrap+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := pipelinesCopy(t)
	write(t, filepath.Join(dir, "gated", "pipeline.yaml"), gatedPipeline)
	return &Config{
		Store:           StoreConfig{DSN: sentinelDSN, Schema: "demo", Harness: "openclaw@demo"},
		TokenSecretFile: secret,
		PipelinesDir:    dir,
		Gateway: GatewayConfig{
			URL: "ws://127.0.0.1:18789", Identity: filepath.Join(state, "identity.json"),
			DeviceToken: filepath.Join(state, "device-token.json"), BootstrapToken: bootstrap,
			Agents: []string{"planner", "builder", "verifier"}, TurnCap: 45 * time.Minute,
			CompletionTool: "demo_complete", CompletionProgressTool: "demo_progress",
		},
		Scheduler: SchedulerConfig{WIP: map[string]int{"builder": 2}},
		Control:   ControlConfig{Socket: filepath.Join(t.TempDir(), "run", "c.sock")},
	}
}

// newServeRig builds the rig; change adjusts the configuration and the
// dependencies first. Start it with start.
func newServeRig(t *testing.T, change func(cfg *Config, d *deps)) *serveRig {
	t.Helper()
	r := &serveRig{t: t, cfg: testConfig(t), logs: &syncBuffer{}, st: &switchStore{Store: memstore.New()}}
	h := fakeharness.New()
	h.SetCapabilities(testCaps)
	r.gw = &fakeGateway{Harness: h, reconnected: make(chan struct{}, 1), running: make(chan struct{})}
	d := deps{
		openStore: func(context.Context, *Config) (store.Store, func(), error) { return r.st, func() {}, nil },
		newGateway: func(o openclaw.Options) (gateway, error) {
			r.gw.o = o
			return r.gw, nil
		},
		listen: ListenControl,
		engine: func(o *engine.Options) {
			o.TickInterval = 10 * time.Millisecond
			r.engine = *o
		},
		step: func(name string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.steps = append(r.steps, name)
		},
	}
	if change != nil {
		change(r.cfg, &d)
	}
	r.srv = newServer(r.cfg, r.logs, d)
	r.c = NewClient(r.cfg.Control.Socket)
	return r
}

// start runs serve until the test ends, and waits for its socket.
func (r *serveRig) start() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan error, 1)
	go func() { r.done <- r.srv.Run(ctx) }()
	r.t.Cleanup(func() {
		if err := r.stop(); err != nil {
			r.t.Error(err)
		}
	})
	waitFor(r.t, "the control socket", func() bool {
		select {
		case err := <-r.done:
			r.done <- err
			r.t.Fatalf("serve stopped at start: %v\n%s", err, r.logs)
		default:
		}
		_, err := r.c.Health(context.Background())
		return err == nil
	})
}

// stop ends serve and returns what Run returned.
func (r *serveRig) stop() error {
	if r.cancel == nil {
		return nil
	}
	r.cancel()
	r.cancel = nil
	select {
	case err := <-r.done:
		return err
	case <-time.After(10 * time.Second):
		r.t.Fatal("serve did not stop")
		return nil
	}
}

func (r *serveRig) stepsSoFar() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.steps...)
}

// assertClean fails when a credential or the connection string is in text.
func assertClean(t *testing.T, what, text string) {
	t.Helper()
	for _, s := range []string{sentinelDSN, "sentinel-dsn", sentinelSecret, sentinelBootstrap} {
		if strings.Contains(text, s) {
			t.Errorf("%s holds %q:\n%s", what, s, text)
		}
	}
}

func TestRunStartupOrder(t *testing.T) {
	// The control socket answers before serve records its last step, so
	// the steps are read once that step is in. The delay holds that gap
	// open, as a slow runner may.
	r := newServeRig(t, func(_ *Config, d *deps) {
		step := d.step
		d.step = func(name string) {
			if name == "serve" {
				time.Sleep(100 * time.Millisecond)
			}
			step(name)
		}
	})
	r.start()
	want := []string{"store", "pipelines", "gateway", "engine", "reconcile", "control", "serve"}
	waitFor(t, "the serve step", func() bool { return len(r.stepsSoFar()) >= len(want) })
	if got := r.stepsSoFar(); !reflect.DeepEqual(got, want) {
		t.Fatalf("steps %v, want %v", got, want)
	}
	select {
	case <-r.gw.running:
	default:
		t.Fatal("the adapter is not running")
	}

	// The configuration reaches the adapter and the engine.
	g := r.gw.o
	if g.URL != r.cfg.Gateway.URL || g.Identity != r.cfg.Gateway.Identity || g.DeviceToken != r.cfg.Gateway.DeviceToken ||
		g.BootstrapToken != r.cfg.Gateway.BootstrapToken || !reflect.DeepEqual(g.Agents, r.cfg.Gateway.Agents) ||
		g.TurnCap != 45*time.Minute || g.OnError == nil || g.OnLedgerRead == nil {
		t.Errorf("adapter options %+v", g)
	}
	e := r.engine
	if e.Store != store.Store(r.st) || e.Harness != adapter.Harness(r.gw) || e.Definitions == nil || string(e.TokenSecret) != sentinelSecret ||
		e.CompletionTools != (engine.CompletionTools{Complete: "demo_complete", Progress: "demo_progress"}) || e.Scheduler == nil || e.OnError == nil {
		t.Errorf("engine options %+v", e)
	}
	if l := r.logs.lines("pipelines loaded: approval v1 ready, demo v1 ready, gated v1 ready"); len(l) != 1 {
		t.Errorf("no line of the loaded pipelines:\n%s", r.logs)
	}

	// The socket works, and serve stops on ctx with nil, its socket gone.
	id, err := r.c.Start(context.Background(), StartRequest{Pipeline: "gated", Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the gate", func() bool {
		v, err := r.c.Run(context.Background(), id)
		return err == nil && v.Run.Status == "input_required"
	})
	if err := r.stop(); err != nil {
		t.Fatalf("Run returned %v at the end of ctx", err)
	}
	if _, err := os.Lstat(r.cfg.Control.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the socket outlived serve: %v", err)
	}
	if !strings.Contains(r.logs.String(), "msg=stopped") {
		t.Errorf("no stop line:\n%s", r.logs)
	}
	var st store.Run
	if err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		st, _, err = tx.Run(ctx, id)
		return err
	}); err != nil || st.Status != store.RunInputRequired {
		t.Fatalf("run %s: %+v, %v", id, st, err)
	}
	assertClean(t, "the log", r.logs.String())
}

func TestRunStopsAtAFailedStep(t *testing.T) {
	ctx := context.Background()
	t.Run("store", func(t *testing.T) {
		r := newServeRig(t, func(_ *Config, d *deps) {
			d.openStore = func(context.Context, *Config) (store.Store, func(), error) {
				return nil, nil, fmt.Errorf("cannot reach %s: refused", sentinelDSN)
			}
		})
		err := r.srv.Run(ctx)
		if err == nil || err.Error() != "serve: open the store: cannot reach the connection string: refused" {
			t.Fatalf("Run = %v", err)
		}
		if got := r.stepsSoFar(); !reflect.DeepEqual(got, []string{"store"}) {
			t.Fatalf("steps %v", got)
		}
	})
	t.Run("token secret", func(t *testing.T) {
		r := newServeRig(t, func(cfg *Config, _ *deps) { cfg.TokenSecretFile = filepath.Join(t.TempDir(), "none") })
		if err := r.srv.Run(ctx); err == nil || !strings.Contains(err.Error(), "serve: read the token secret") {
			t.Fatalf("Run = %v", err)
		}
		if got := r.stepsSoFar(); len(got) != 0 {
			t.Fatalf("steps %v", got)
		}
	})
	t.Run("pipelines", func(t *testing.T) {
		r := newServeRig(t, func(cfg *Config, _ *deps) { cfg.PipelinesDir = filepath.Join(t.TempDir(), "none") })
		if err := r.srv.Run(ctx); err == nil || !strings.Contains(err.Error(), "pipelines folder") {
			t.Fatalf("Run = %v", err)
		}
	})
	t.Run("reconcile", func(t *testing.T) {
		r := newServeRig(t, nil)
		r.st.fail(errors.New("the store is down"))
		err := r.srv.Run(ctx)
		if err == nil || err.Error() != "serve: reconcile: the store is down" {
			t.Fatalf("Run = %v", err)
		}
		if got := r.stepsSoFar(); got[len(got)-1] != "reconcile" {
			t.Fatalf("steps %v", got)
		}
		if _, err := os.Lstat(r.cfg.Control.Socket); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a socket was opened: %v", err)
		}
	})
	t.Run("control", func(t *testing.T) {
		r := newServeRig(t, func(_ *Config, d *deps) {
			d.listen = func(string) (net.Listener, error) { return nil, errors.New("serve: the socket is taken") }
		})
		if err := r.srv.Run(ctx); err == nil || err.Error() != "serve: the socket is taken" {
			t.Fatalf("Run = %v", err)
		}
	})
	t.Run("gateway", func(t *testing.T) {
		r := newServeRig(t, nil)
		r.gw.runErr = errors.New("openclaw: the device token file cannot be read")
		err := r.srv.Run(ctx)
		if err == nil || err.Error() != "serve: the gateway: openclaw: the device token file cannot be read" {
			t.Fatalf("Run = %v", err)
		}
		if _, err := os.Lstat(r.cfg.Control.Socket); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the socket outlived serve: %v", err)
		}
	})
	t.Run("gateway options", func(t *testing.T) {
		r := newServeRig(t, func(_ *Config, d *deps) {
			d.newGateway = func(openclaw.Options) (gateway, error) { return nil, errors.New("openclaw: Identity is required") }
		})
		if err := r.srv.Run(ctx); err == nil || err.Error() != "serve: the gateway: openclaw: Identity is required" {
			t.Fatalf("Run = %v", err)
		}
	})
	t.Run("scheduler", func(t *testing.T) {
		r := newServeRig(t, func(cfg *Config, _ *deps) { cfg.Scheduler.WIP = map[string]int{"builder": 0} })
		if err := r.srv.Run(ctx); err == nil || !strings.Contains(err.Error(), "serve: scheduler.wip") {
			t.Fatalf("Run = %v", err)
		}
	})
	t.Run("ctx ended", func(t *testing.T) {
		r := newServeRig(t, nil)
		done, cancel := context.WithCancel(ctx)
		cancel()
		if err := r.srv.Run(done); err != nil {
			t.Fatalf("Run = %v, want nil once ctx ended", err)
		}
	})
}

// retriedPipeline retries a lost turn twice, so two reconnects can each
// end one.
const retriedPipeline = `format: 1
id: retried
version: 1
start: build
stages:
  build:
    type: agent
    agent: builder
    brief: briefs/build.md
    deadline: 30m
    retry: { max: 2, on: [lost] }
    outcomes:
      built: { next: done }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

// TestRunResettle: with resettle_on_reconnect false, each reconnect is
// logged once and the turns in flight are left alone; true settles them
// again on each reconnect, ending a turn the gateway does not know lost.
func TestRunResettle(t *testing.T) {
	for _, resettle := range []bool{false, true} {
		t.Run(fmt.Sprint(resettle), func(t *testing.T) {
			clock := engine.NewManualClock(time.Date(2026, 3, 4, 10, 0, 0, 0, time.UTC))
			r := newServeRig(t, func(cfg *Config, d *deps) {
				cfg.Gateway.ResettleOnReconnect = resettle
				write(t, filepath.Join(cfg.PipelinesDir, "retried", "pipeline.yaml"), retriedPipeline)
				write(t, filepath.Join(cfg.PipelinesDir, "retried", "briefs", "build.md"), "Build.\n")
				inner := d.engine
				d.engine = func(o *engine.Options) {
					o.Clock = clock
					inner(o)
				}
			})
			r.start()
			id, err := r.c.Start(context.Background(), StartRequest{Pipeline: "retried", Actor: "operator"})
			if err != nil {
				t.Fatal(err)
			}
			// working: the turn is recorded in flight, so a settling sees it.
			working := func(attempt int) func() bool {
				return func() bool {
					v, err := r.c.Run(context.Background(), id)
					return err == nil && v.Live != nil && v.Live.Attempt == attempt && v.Live.State == "working"
				}
			}
			waitFor(t, "the turn", working(1))
			r.gw.OnRead(func(context.Context, string) (adapter.RunOutcome, error) {
				return adapter.RunOutcome{State: adapter.StateUnknown}, nil
			})
			const skipped = "reconnected to the gateway; the turns in flight were not settled again"
			const settling = "reconnected to the gateway; settling the turns in flight again"
			for i := 1; i <= 2; i++ {
				// Past one call timeout since the dispatch, so an unknown
				// turn counts as one the gateway does not know.
				if err := clock.Advance(time.Minute); err != nil {
					t.Fatal(err)
				}
				r.gw.reconnected <- struct{}{}
				if resettle {
					waitFor(t, "the retry after lost", working(i+1))
					waitFor(t, "the settling line", func() bool { return len(r.logs.lines(settling)) == i })
					continue
				}
				waitFor(t, "the reconnect line", func() bool { return len(r.logs.lines(skipped)) == i })
			}
			if resettle {
				if l := r.logs.lines(skipped); len(l) != 0 {
					t.Fatalf("logged %q", l)
				}
				return
			}
			time.Sleep(100 * time.Millisecond) // ticks pass; none ends the turn
			if n := len(r.gw.Calls()); n != 1 {
				t.Fatalf("%d turns; the unknown turn was settled", n)
			}
			if l := r.logs.lines(skipped)[0]; !strings.Contains(l, "resettle_on_reconnect is false") {
				t.Fatalf("the line does not say why: %q", l)
			}
		})
	}
}

// failingListener accepts nothing: its Accept fails at once.
type failingListener struct{ net.Listener }

func (l failingListener) Accept() (net.Conn, error) {
	return nil, errors.New("the socket broke")
}

// TestRunControlSocketStops: a control socket that stops serving on its own
// stops serve with its error, logged once.
func TestRunControlSocketStops(t *testing.T) {
	r := newServeRig(t, func(_ *Config, d *deps) {
		d.listen = func(path string) (net.Listener, error) {
			l, err := ListenControl(path)
			if err != nil {
				return nil, err
			}
			return failingListener{l}, nil
		}
	})
	err := r.srv.Run(context.Background())
	if err == nil || err.Error() != "serve: the control socket: the socket broke" {
		t.Fatalf("Run = %v", err)
	}
	if l := r.logs.lines("the socket broke"); len(l) != 1 {
		t.Fatalf("logged %d times:\n%s", len(l), r.logs)
	}
	if _, err := os.Lstat(r.cfg.Control.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket outlived serve: %v", err)
	}
}

// TestRunLedgerRead: the first turn read is logged, with whether its ledger
// row was seen, and health reports it; later reads are not.
func TestRunLedgerRead(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprint(first), func(t *testing.T) {
			r := newServeRig(t, nil)
			r.start()
			h, err := r.c.Health(context.Background())
			if err != nil || h.Gateway.FirstRead != nil {
				t.Fatalf("health before any read: %+v, %v", h, err)
			}
			r.gw.o.OnLedgerRead("r_a:build:1", first)
			r.gw.o.OnLedgerRead("r_b:build:1", !first)
			seen := r.logs.lines("ledger row seen for")
			unknown := r.logs.lines("no ledger row for")
			if first {
				if len(seen) != 1 || !strings.Contains(seen[0], "ledger row seen for r_a:build:1") || len(unknown) != 0 {
					t.Fatalf("seen %q, unknown %q", seen, unknown)
				}
			} else {
				if len(unknown) != 1 || !strings.Contains(unknown[0], "no ledger row for r_a:build:1: the read was unknown") || len(seen) != 0 {
					t.Fatalf("seen %q, unknown %q", seen, unknown)
				}
			}
			if strings.Contains(r.logs.String(), "r_b") {
				t.Fatalf("a later read was logged:\n%s", r.logs)
			}
			h, err = r.c.Health(context.Background())
			if err != nil || h.Gateway.FirstRead == nil || *h.Gateway.FirstRead != (LedgerRead{IdempotencyKey: "r_a:build:1", LedgerRow: first}) {
				t.Fatalf("health %+v, %v", h.Gateway.FirstRead, err)
			}
		})
	}
}

// TestRunLedgerReadSeenLater: a first read that was unknown flips to seen,
// logged once, when a later read of the same turn carries its row; a seen
// first read stays seen, and other turns change nothing.
func TestRunLedgerReadSeenLater(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reads []bool
		seen  int
		row   bool
	}{
		{"unknown then seen", []bool{false, true, true, false}, 1, true},
		{"seen then unknown", []bool{true, false, true}, 1, true},
		{"unknown only", []bool{false, false}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newServeRig(t, nil)
			r.start()
			for i, row := range tc.reads {
				r.gw.o.OnLedgerRead("r_a:build:1", row)
				if i == 0 {
					r.gw.o.OnLedgerRead("r_b:build:1", true)
				}
			}
			seen := r.logs.lines("ledger row seen for")
			if len(seen) != tc.seen || (tc.seen == 1 && !strings.Contains(seen[0], "ledger row seen for r_a:build:1")) {
				t.Fatalf("seen %q:\n%s", seen, r.logs)
			}
			if strings.Contains(r.logs.String(), "r_b") {
				t.Fatalf("another turn was logged:\n%s", r.logs)
			}
			h, err := r.c.Health(context.Background())
			if err != nil || h.Gateway.FirstRead == nil || *h.Gateway.FirstRead != (LedgerRead{IdempotencyKey: "r_a:build:1", LedgerRow: tc.row}) {
				t.Fatalf("health %+v, %v", h.Gateway.FirstRead, err)
			}
		})
	}
}

func TestRunHealth(t *testing.T) {
	r := newServeRig(t, nil)
	r.gw.state = openclaw.State{Connected: false, Paired: false, PairingRequest: "req-1"}
	r.start()
	waitFor(t, "a pass", func() bool {
		h, err := r.c.Health(context.Background())
		return err == nil && h.TickAgeMS >= 0
	})
	h, err := r.c.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !h.Store.OK || h.Store.Error != "" || h.Gateway != (GatewayHealth{PairingRequest: "req-1"}) || h.TickAgeMS > 5000 {
		t.Fatalf("health %+v", h)
	}
	r.st.fail(fmt.Errorf("failed to connect to `user=demo_owner database=demo`: %s is down", sentinelDSN))
	h, err = r.c.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if h.Store.OK || h.Store.Error != "the store does not answer; see serve's log" {
		t.Fatalf("store health %+v", h.Store)
	}
	l := r.logs.lines("health: the store does not answer")
	if len(l) != 1 || !strings.Contains(l[0], "failed to connect to the database: the connection string is down") {
		t.Fatalf("health log %q", l)
	}
	assertClean(t, "the log", r.logs.String())
}

// TestRunReloadLogs: a reload by SIGHUP or by the control call is logged
// with its actor and the pipelines, with the errors of a refused one.
func TestRunReloadLogs(t *testing.T) {
	r := newServeRig(t, nil)
	r.srv.Reload() // before the folder is loaded
	if l := r.logs.lines("reload by sighup: the pipelines are not loaded yet"); len(l) != 1 {
		t.Fatalf("early reload: %q", r.logs)
	}
	r.start()
	write(t, filepath.Join(r.cfg.PipelinesDir, "gated", "pipeline.yaml"), strings.Replace(gatedPipeline, `"Go?"`, `"Go now?"`, 1))
	r.srv.Reload()
	if l := r.logs.lines("reload by sighup: approval v1 ready, demo v1 ready, gated v2 ready"); len(l) != 1 {
		t.Fatalf("SIGHUP reload:\n%s", r.logs)
	}
	write(t, filepath.Join(r.cfg.PipelinesDir, "gated", "pipeline.yaml"), "format: 1\nid: gated\n")
	if _, err := r.c.Reload(context.Background(), "operator"); err != nil {
		t.Fatal(err)
	}
	if l := r.logs.lines("reload by operator: approval v1 ready, demo v1 ready, gated v2 ready"); len(l) != 1 {
		t.Fatalf("control reload:\n%s", r.logs)
	}
	if l := r.logs.lines("pipeline gated: a newer version was refused; version 2 stays in place"); len(l) != 1 {
		t.Fatalf("no line of the refused version:\n%s", r.logs)
	}
}

// TestRunControlErrorsLogged: a store error a control call met is logged
// as control <op>, without the connection string, and the reply holds
// neither.
func TestRunControlErrorsLogged(t *testing.T) {
	r := newServeRig(t, nil)
	r.start()
	r.st.fail(fmt.Errorf("query on %s failed", sentinelDSN))
	_, err := r.c.Run(context.Background(), "r_x")
	var ce *ControlError
	if !errors.As(err, &ce) || ce.Message != unavailable {
		t.Fatalf("Run = %v", err)
	}
	if l := r.logs.lines("control run: query on the connection string failed"); len(l) != 1 {
		t.Fatalf("no control line:\n%s", r.logs)
	}
	assertClean(t, "the log", r.logs.String())
}

// TestRunNotifies: with notify set, the engine's events reach the
// command.
func TestRunNotifies(t *testing.T) {
	work := t.TempDir()
	seen := filepath.Join(work, "seen")
	r := newServeRig(t, func(cfg *Config, _ *deps) {
		cfg.Notify = &NotifyConfig{Command: script(t, work, "cat >> "+seen+"\necho >> "+seen+"\n"), Timeout: 5 * time.Second}
	})
	r.start()
	id, err := r.c.Start(context.Background(), StartRequest{Pipeline: "gated", Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "gate_opened", func() bool { return len(seenEvents(t, seen)) == 1 })
	if ev := seenEvents(t, seen)[0]; ev["event"] != "gate_opened" || ev["run"] != id || ev["prompt"] != "Go?" {
		t.Fatalf("event %v", ev)
	}
}

// TestRunEngineLogs: what the engine and the adapter report is logged,
// without the connection string, in the message as in the error: the
// engine reports a failed tick with the error's own text as the message.
func TestRunEngineLogs(t *testing.T) {
	r := newServeRig(t, nil)
	r.start()
	gone := fmt.Errorf("the store at %s is gone", sentinelDSN)
	r.engine.OnError("a tick failed", gone)
	r.engine.OnError(gone.Error(), gone)
	r.engine.OnError("reading turn t1: "+gone.Error(), nil)
	r.engine.OnError("a listener panicked", nil)
	r.gw.o.OnError("could not connect to the gateway", errors.New("dial refused"))
	r.gw.o.OnError("lost "+gone.Error(), nil)
	r.gw.o.OnError("the pairing waits for approval", nil)
	for _, want := range []string{
		`msg="a tick failed" err="the store at the connection string is gone"`,
		`msg="the store at the connection string is gone" err="the store at the connection string is gone"`,
		`msg="reading turn t1: the store at the connection string is gone"`,
		`msg="openclaw: lost the store at the connection string is gone"`,
		`msg="a listener panicked"`,
		`msg="openclaw: could not connect to the gateway" err="dial refused"`,
		`msg="openclaw: the pairing waits for approval"`,
	} {
		if !strings.Contains(r.logs.String(), want) {
			t.Errorf("no %s in\n%s", want, r.logs)
		}
	}
	assertClean(t, "the log", r.logs.String())
}

// TestOpenPostgresKeepsTheDSNOut: the store's errors at start carry no
// part of the connection string. Neither case reaches a server.
func TestOpenPostgresKeepsTheDSNOut(t *testing.T) {
	for _, tc := range []struct{ name, dsn, want string }{
		{"unparsable", "host=/run/demo port=notaport dbname=demo user=demo_owner application_name=sentinel-dsn-7f3a",
			"serve: open the store: store.dsn cannot be read as a connection string"},
		{"no server", "host=" + t.TempDir() + " dbname=demo user=demo_owner application_name=sentinel-dsn-7f3a connect_timeout=2",
			"serve: open the store: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Store.DSN = tc.dsn
			var logs syncBuffer
			err := Run(context.Background(), cfg, &logs)
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("Run = %v", err)
			}
			for _, part := range []string{"sentinel-dsn", "demo_owner", tc.dsn} {
				if strings.Contains(err.Error(), part) {
					t.Errorf("the error holds %q: %v", part, err)
				}
			}
			assertClean(t, "the log", logs.String())
		})
	}
}

// hookedPipeline runs a check, an action and a poll gate, each a hook.
const hookedPipeline = `format: 1
id: hooked
version: 1
inputs: { type: object }
start: check
stages:
  check: { type: check, check: ci.green, outcomes: { "yes": publish, "no": failed } }
  publish: { type: action, action: demo.publish, next: merged, retry: { max: 3 } }
  merged:
    type: gate
    poll: { fact: pr.merged, every: 1s }
    timeout: 1h
    outcomes: { merged: { next: done } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

// TestRunHooks: the hooks reach both the pipelines folder, which loads a
// pipeline that names them, and the engine, which calls them.
func TestRunHooks(t *testing.T) {
	work := t.TempDir()
	hook := func(name, body string) HookConfig {
		return HookConfig{Command: script(t, filepath.Join(work, name), body)}
	}
	for _, d := range []string{"check", "action", "fact"} {
		if err := os.MkdirAll(filepath.Join(work, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r := newServeRig(t, func(cfg *Config, _ *deps) {
		write(t, filepath.Join(cfg.PipelinesDir, "hooked", "pipeline.yaml"), hookedPipeline)
		cfg.Hooks = &HooksConfig{
			Checks: map[string]HookConfig{"ci.green": hook("check", `cat > /dev/null; echo '{"outcome":"yes"}'`)},
			// The first call fails; the retry succeeds.
			Actions: map[string]HookConfig{"demo.publish": hook("action", `cat > /dev/null
if [ ! -e `+work+`/published ]; then : > `+work+`/published; echo 'not yet' >&2; exit 1; fi`)},
			Facts: map[string]HookConfig{"pr.merged": hook("fact", `cat > /dev/null; echo '{"holds":true}'`)},
		}
	})
	r.start()
	ps, err := r.c.Pipelines(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.ID == "hooked" && p.State != "ready" {
			t.Fatalf("hooked: %+v", p)
		}
	}
	id, err := r.c.Start(context.Background(), StartRequest{Pipeline: "hooked", Inputs: map[string]any{}, Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	var v RunView
	waitFor(t, "the run to end", func() bool {
		v, err = r.c.Run(context.Background(), id)
		return err == nil && v.Run.Status != "working" && v.Run.Status != "submitted"
	})
	if v.Run.Status != "completed" || v.Run.Stage != "done" {
		t.Fatalf("run %+v\n%s", v.Run, r.logs)
	}
	if l := r.logs.lines("hook failed"); len(l) != 1 || !strings.Contains(l[0], "exit status 1: not yet") {
		t.Fatalf("hook log %q", l)
	}
}
