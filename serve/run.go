package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/adapter/command"
	"github.com/d3vn0mi/sekaisen/adapter/openclaw"
	"github.com/d3vn0mi/sekaisen/adapter/route"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/internal/storedsn"
	"github.com/d3vn0mi/sekaisen/scheduler"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

// The control server's timeouts. A call answers within the engine's
// store calls, so a minute is far past any.
const (
	controlReadHeaderTimeout = 5 * time.Second
	controlReadTimeout       = 30 * time.Second
	controlWriteTimeout      = time.Minute
	controlIdleTimeout       = 2 * time.Minute
	// controlShutdown is how long the calls in flight may take to end
	// once serve stops.
	controlShutdown = 10 * time.Second
	// healthStoreTimeout bounds the store's answer to a health call.
	healthStoreTimeout = 2 * time.Second
)

// SighupActor is the actor a reload by SIGHUP is logged with.
const SighupActor = "sighup"

// gateway is what serve needs of the OpenClaw adapter.
type gateway interface {
	adapter.Harness
	Run(ctx context.Context) error
	Reconnected() <-chan struct{}
	State() openclaw.State
}

// deps are serve's ways to the outside world; tests replace them.
type deps struct {
	openStore  func(ctx context.Context, cfg *Config) (store.Store, func(), error)
	newGateway func(o openclaw.Options) (gateway, error)
	listen     func(path string) (net.Listener, error)
	// listenShared opens the shared socket: ListenShared when nil.
	listenShared func(path string, gid int) (net.Listener, error)
	// engine changes the engine's options before the engine is built.
	engine func(o *engine.Options)
	// step is told each step of the start-up as it begins.
	step func(name string)
	// scheduleNow and scheduleSleep are the schedules' clock: time.Now and
	// sleepCtx when nil.
	scheduleNow   func() time.Time
	scheduleSleep func(ctx context.Context, d time.Duration) bool
}

func defaultDeps() deps {
	return deps{
		openStore: openStore,
		newGateway: func(o openclaw.Options) (gateway, error) {
			a, err := openclaw.New(o)
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		listen: ListenControl,
	}
}

// openSQLite opens the store file, creating or migrating it and binding it
// to the harness.
func openSQLite(ctx context.Context, path string, cfg *Config) (store.Store, func(), error) {
	st, err := sqlitestore.Open(ctx, path, sqlitestore.Options{Harness: cfg.Store.Harness})
	if err != nil {
		return nil, nil, err
	}
	return st, func() { _ = st.Close() }, nil // every commit is already on disk (synchronous=FULL)
}

// openStore opens the store the DSN names: a sqlite: DSN opens the SQLite
// file, anything else the PostgreSQL pool and store as the schema's owner.
// Either Open creates or migrates the store and binds it to the harness.
func openStore(ctx context.Context, cfg *Config) (store.Store, func(), error) {
	if path, isSQLite, _ := storedsn.ParseSQLite(cfg.Store.DSN); isSQLite {
		return openSQLite(ctx, path, cfg)
	}
	pool, err := pgxpool.New(ctx, cfg.Store.DSN)
	if err != nil {
		return nil, nil, err
	}
	st, err := pgstore.Open(ctx, pool, pgstore.Options{Schema: cfg.Store.Schema, Harness: cfg.Store.Harness})
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	return st, func() {
		_ = st.Close() // Close only marks the store closed; it cannot fail
		pool.Close()
	}, nil
}

// LedgerRead is the first turn serve read from the gateway after it
// started: its idempotency key, and whether a task-ledger row carried it,
// in that read or a later read of the same turn. It is the evidence for setting gateway.resettle_on_reconnect.
type LedgerRead struct {
	IdempotencyKey string `json:"idempotency_key"`
	LedgerRow      bool   `json:"ledger_row"`
}

// Server is serve running: the store, the adapter, the engine, the
// pipelines folder and the control socket, as the configuration sets them.
type Server struct {
	cfg  *Config
	logw io.Writer
	log  *slog.Logger
	deps deps

	folder atomic.Pointer[Folder]
	first  atomic.Pointer[LedgerRead]

	// Set while Run starts, before the control socket opens.
	reg *host.Registry // the hooks, filled once and never changed
	st  store.Store
	gw  gateway
	eng *engine.Engine
}

// Run serves cfg until ctx ends, then returns nil; logs go to logw. See
// Server.Run.
func Run(ctx context.Context, cfg *Config, logw io.Writer) error {
	return New(cfg, logw).Run(ctx)
}

// New returns a Server for cfg, a configuration LoadConfig accepted. It
// does nothing until Run.
func New(cfg *Config, logw io.Writer) *Server {
	return newServer(cfg, logw, defaultDeps())
}

func newServer(cfg *Config, logw io.Writer, d deps) *Server {
	lw := lockWriter(logw)
	return &Server{cfg: cfg, logw: lw, log: newLogger(lw), deps: d}
}

// Run starts in order: it opens the store (creating or migrating the
// schema), loads the pipelines folder, builds the adapter and the engine,
// reconciles, and opens the control socket; then it runs the engine and
// serves the socket until ctx ends, and returns nil. The adapter connects
// before the engine reconciles, so the turns in flight are read from the
// gateway rather than waited on. A step that fails stops the start and is
// returned, as is an adapter that meets what reconnecting cannot mend.
//
// On each reconnect of the adapter, the turns in flight are settled again
// when gateway.resettle_on_reconnect is set; otherwise serve logs that it
// did not. The first turn read after start is logged with whether its
// ledger row was seen.
//
// No credential and no connection string reaches the log or the error.
func (s *Server) Run(ctx context.Context) error {
	err := s.run(ctx)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (s *Server) step(name string) {
	if s.deps.step != nil {
		s.deps.step(name)
	}
}

func (s *Server) run(ctx context.Context) error {
	cfg := s.cfg
	secret, err := os.ReadFile(cfg.TokenSecretFile)
	if err != nil {
		return fmt.Errorf("serve: read the token secret: %w", err)
	}

	reg, hooks, jobs, err := newHooks(cfg.Hooks, s.logw)
	if err != nil {
		return fmt.Errorf("serve: the hooks: %w", err)
	}
	// Deferred first, so it runs last: once the engine stops, a hook call
	// it abandoned is killed with its process group, and serve waits for it.
	defer hooks.wait()
	s.reg = reg

	s.step("store")
	st, closeStore, err := s.deps.openStore(ctx, cfg)
	if err != nil {
		return fmt.Errorf("serve: open the store: %s", s.clean(err))
	}
	defer closeStore()
	s.st = st

	gw, err := s.deps.newGateway(s.gatewayOptions())
	if err != nil {
		return fmt.Errorf("serve: the gateway: %w", err)
	}
	s.gw = gw
	harness, cmds, err := s.harness(gw)
	if err != nil {
		return err
	}
	// Every turn is killed and recorded before the store closes: deferred
	// after it, this runs before it.
	defer func() {
		for _, h := range cmds {
			h.Close()
		}
	}()
	caps, err := harness.Capabilities(ctx)
	if err != nil {
		return fmt.Errorf("serve: the gateway's capabilities: %w", err)
	}

	s.step("pipelines")
	f, err := OpenFolder(cfg.PipelinesDir, reg, caps)
	if err != nil {
		return err
	}
	s.folder.Store(f)
	s.logStates("pipelines loaded", f.States())

	// Everything below stops when serve does: cancel first, then wait.
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	s.step("gateway")
	gwErr := make(chan error, 1)
	wg.Go(func() {
		err := gw.Run(ctx)
		if err != nil {
			s.log.Error("the gateway adapter stopped", "err", err.Error())
		}
		gwErr <- err
		cancel()
	})

	s.step("engine")
	o, err := s.engineOptions(st, harness, f, secret)
	if err != nil {
		return err
	}
	eng, err := engine.New(o)
	if err != nil {
		return fmt.Errorf("serve: the engine: %w", err)
	}
	s.eng = eng
	for _, h := range cmds {
		h.SetCompleter(completer(eng.Complete))
	}
	var notifier *Notifier
	if n := cfg.Notify; n != nil {
		notifier = NewNotifier(n.Command, n.Timeout, s.logw)
		defer notifier.Close()
		b := &notifyBridge{n: notifier, st: st}
		defer eng.Subscribe(b.listen)()
	}

	s.step("reconcile")
	if err := eng.Reconcile(ctx); err != nil {
		return s.stopped(gwErr, fmt.Errorf("serve: reconcile: %s", s.clean(err)))
	}

	s.step("control")
	ln, err := s.deps.listen(cfg.Control.Socket)
	if err != nil {
		return s.stopped(gwErr, err)
	}
	// Both sockets are open before either answers, so a client that finds
	// the control socket ready finds the shared one ready too.
	var sln net.Listener
	if sh := cfg.Control.Shared; sh != nil {
		listenShared := s.deps.listenShared
		if listenShared == nil {
			listenShared = ListenShared
		}
		if sln, err = listenShared(sh.Socket, sh.GID); err != nil {
			_ = ln.Close() // the shared socket's error is the one to report
			return s.stopped(gwErr, err)
		}
	}
	served, stopControl := s.serveSocket(ln, newControlHandler(eng, f, s.health, s.controlError, s.reload), "control socket")
	defer stopControl()
	var sharedServed chan error
	if sln != nil {
		var stopShared func()
		sharedServed, stopShared = s.serveSocket(sln,
			newSharedHandler(eng, f, s.health, s.controlError, s.reload, cfg.Control.Shared.Calls, s.log), "shared socket")
		defer stopShared()
	}

	s.step("serve")
	wg.Go(func() { s.watchReconnects(ctx) })
	if jobs != nil {
		wg.Go(func() { s.sweepJobs(ctx, jobs) })
	}
	if sh := cfg.Control.Shared; sh != nil {
		s.log.Info("serving", "control", cfg.Control.Socket, "shared", sh.Socket, "calls", strings.Join(sh.Calls, ","))
	} else {
		s.log.Info("serving", "control", cfg.Control.Socket)
	}
	engErr := make(chan error, 1)
	go func() { engErr <- eng.Run(ctx) }()
	s.runSchedules(ctx, &wg)
	var socketErr error
	socketName := "control socket"
	select {
	case err = <-engErr:
		cancel()
	case socketErr = <-served:
		// The socket stopped serving on its own: serve stops with it. The
		// deferred shutdown logs its error, once.
		served <- socketErr
		cancel()
		err = <-engErr
	case socketErr = <-sharedServed: // never ready when there is no shared socket
		sharedServed <- socketErr
		socketName = "shared socket"
		cancel()
		err = <-engErr
	case <-ctx.Done():
		err = <-engErr
	}
	if gerr := s.stopped(gwErr, nil); gerr != nil {
		return gerr
	}
	if socketErr != nil {
		return fmt.Errorf("serve: the %s: %w", socketName, socketErr)
	}
	if err != nil {
		return fmt.Errorf("serve: the engine: %s", s.clean(err))
	}
	s.log.Info("stopped")
	return nil
}

// stopped is err, unless the adapter has already stopped on an error of
// its own, which is the cause.
func (s *Server) stopped(gwErr chan error, err error) error {
	select {
	case gerr := <-gwErr:
		gwErr <- gerr // later callers see it too
		if gerr != nil {
			return fmt.Errorf("serve: the gateway: %w", gerr)
		}
	default:
	}
	return err
}

// watchReconnects settles the turns in flight again on each reconnect of
// the adapter when the configuration says so, and otherwise logs each
// reconnect it did not.
func (s *Server) watchReconnects(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.gw.Reconnected():
		}
		if !s.cfg.Gateway.ResettleOnReconnect {
			s.log.Info("reconnected to the gateway; the turns in flight were not settled again",
				"why", "gateway.resettle_on_reconnect is false: set it once a live turn has shown its ledger row (see the ledger row line)")
			continue
		}
		s.log.Info("reconnected to the gateway; settling the turns in flight again")
		if err := s.eng.Resettle(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("settling the turns in flight again failed", "err", s.clean(err))
		}
	}
}

// gatewayOptions are the adapter's options from the configuration.
func (s *Server) gatewayOptions() openclaw.Options {
	g := s.cfg.Gateway
	return openclaw.Options{
		URL:            g.URL,
		Identity:       g.Identity,
		DeviceToken:    g.DeviceToken,
		BootstrapToken: g.BootstrapToken,
		Agents:         g.Agents,
		TurnCap:        g.TurnCap,
		OnError: func(msg string, err error) {
			msg = s.cleanText(msg)
			if err != nil {
				s.log.Warn("openclaw: "+msg, "err", s.clean(err))
				return
			}
			s.log.Warn("openclaw: " + msg)
		},
		OnLedgerRead: s.ledgerRead,
	}
}

// harness is what the engine drives: the gateway alone, or, with
// harnesses configured, a router that runs their agents' turns as their
// commands and every other agent's through the gateway. It returns the
// command harnesses too, which serve closes when it stops.
func (s *Server) harness(gw gateway) (adapter.Harness, []*command.Harness, error) {
	if len(s.cfg.Harnesses) == 0 {
		return gw, nil, nil
	}
	o := route.Options{Default: gw, Backends: map[string]adapter.Harness{}, Agents: map[string]string{}}
	var cmds []*command.Harness
	for _, name := range slices.Sorted(maps.Keys(s.cfg.Harnesses)) {
		hc := s.cfg.Harnesses[name]
		h, err := command.New(command.Options{
			Command: hc.Command, Dir: hc.Dir, PassEnv: hc.PassEnv, TurnCap: hc.TurnCap,
			MaxConcurrent: hc.MaxConcurrent, Stdout: hc.Stdout, OnTurnEnd: s.turnEnded(name),
		})
		if err != nil {
			for _, c := range cmds {
				c.Close()
			}
			return nil, nil, fmt.Errorf("serve: harnesses.%s: %w", name, err)
		}
		cmds = append(cmds, h)
		o.Backends[name] = h
		for _, a := range hc.Agents {
			o.Agents[a] = name
		}
	}
	r, err := route.New(o)
	if err != nil {
		for _, c := range cmds {
			c.Close()
		}
		return nil, nil, fmt.Errorf("serve: harnesses: %w", err)
	}
	return r, cmds, nil
}

// turnEnded logs how a turn of the command harness name ended. Nothing the
// command printed is logged.
func (s *Server) turnEnded(name string) func(command.TurnEnd) {
	return func(e command.TurnEnd) {
		if e.Ending == adapter.EndingOK {
			s.log.Info("command turn ended", "harness", name, "turn", e.Key, "ending", string(e.Ending))
			return
		}
		s.log.Warn("command turn ended", "harness", name, "turn", e.Key, "ending", string(e.Ending), "err", e.Error)
	}
}

// completer records a result a command printed, as stage_complete does,
// the turn's agent as the caller. A completion that lost a race to another
// transaction, as when the engine records the turn's start while the
// command has already finished, is made again until ctx ends.
func completer(complete func(context.Context, engine.CompleteParams) (engine.Result, error)) command.Completer {
	return func(ctx context.Context, r command.Result) (string, error) {
		p := engine.CompleteParams{
			Token: r.Token, Outcome: r.Outcome, CallerAgent: r.Agent, Fields: r.Fields, Artifacts: r.Artifacts,
		}
		wait := 20 * time.Millisecond
		for {
			res, err := complete(ctx, p)
			switch {
			case err != nil:
				return "", err
			case res.OK:
				return "", nil
			case !res.Retry:
				return res.Error, nil
			}
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("%s, until %w", res.Error, ctx.Err())
			case <-time.After(wait):
			}
			wait = min(2*wait, time.Second)
		}
	}
}

// engineOptions are the engine's options from the configuration.
func (s *Server) engineOptions(st store.Store, harness adapter.Harness, f *Folder, secret []byte) (engine.Options, error) {
	sched, err := scheduler.New(scheduler.Options{WIP: s.cfg.Scheduler.WIP})
	if err != nil {
		return engine.Options{}, fmt.Errorf("serve: scheduler.wip: %w", err)
	}
	o := engine.Options{
		Store:           st,
		Harness:         harness,
		Definitions:     f,
		TokenSecret:     secret,
		Scheduler:       sched,
		Registry:        s.reg,
		CompletionTools: s.cfg.CompletionTools(),
		OnError: func(msg string, err error) {
			// The message can carry an error's text: a failed tick is
			// reported with the error's own text as its message.
			msg = s.cleanText(msg)
			if err != nil {
				s.log.Warn(msg, "err", s.clean(err))
				return
			}
			s.log.Warn(msg)
		},
	}
	if s.deps.engine != nil {
		s.deps.engine(&o)
	}
	return o, nil
}

// ledgerRead logs the first turn read after start. When that read was
// unknown, a later read of the same turn that carries its row flips it to
// seen, logged once: a harness may not list a turn it accepted a moment
// ago. Reads of other turns are not logged.
func (s *Server) ledgerRead(key string, fromLedger bool) {
	if !s.first.CompareAndSwap(nil, &LedgerRead{IdempotencyKey: key, LedgerRow: fromLedger}) {
		old := s.first.Load()
		if fromLedger && !old.LedgerRow && old.IdempotencyKey == key &&
			s.first.CompareAndSwap(old, &LedgerRead{IdempotencyKey: key, LedgerRow: true}) {
			s.log.Info("ledger row seen for " + key)
		}
		return
	}
	if fromLedger {
		s.log.Info("ledger row seen for " + key)
		return
	}
	s.log.Warn("no ledger row for "+key+": the read was unknown",
		"why", "keep gateway.resettle_on_reconnect false until a live turn shows its ledger row")
}

// Reload reads the pipelines folder again, as SIGHUP asks, and logs what
// it found. Before Run has loaded the folder it does nothing.
func (s *Server) Reload() {
	if s.folder.Load() == nil {
		s.log.Info("reload by " + SighupActor + ": the pipelines are not loaded yet")
		return
	}
	s.reload(SighupActor)
}

// reload reloads the folder for actor and logs the result: reload writes
// no transition, so the log is its only record.
func (s *Server) reload(actor string) []PipelineState {
	states := s.folder.Load().Reload()
	s.logStates("reload by "+actor, states)
	return states
}

// logStates logs the pipelines in one line, then the errors of each
// pipeline with any.
func (s *Server) logStates(prefix string, states []PipelineState) {
	parts := make([]string, 0, len(states))
	for _, st := range states {
		switch {
		case st.Ready:
			parts = append(parts, fmt.Sprintf("%s v%d ready", st.ID, st.Version))
		default:
			parts = append(parts, st.ID+" refused")
		}
	}
	if len(parts) == 0 {
		parts = append(parts, "no pipelines")
	}
	s.log.Info(prefix + ": " + strings.Join(parts, ", "))
	for _, st := range states {
		if diag.HasErrors(st.Findings) {
			s.log.Warn("pipeline "+st.ID+": "+errorsOf(st.Findings), "ready", st.Ready)
		}
	}
}

// serveSocket serves h on ln. The channel gets the server's end; the
// function shuts it down, giving the calls in flight controlShutdown, and
// logs how it stopped.
func (s *Server) serveSocket(ln net.Listener, h http.Handler, name string) (chan error, func()) {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: controlReadHeaderTimeout,
		ReadTimeout:       controlReadTimeout,
		WriteTimeout:      controlWriteTimeout,
		IdleTimeout:       controlIdleTimeout,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	return served, func() {
		sctx, scancel := context.WithTimeout(context.Background(), controlShutdown)
		defer scancel()
		if err := srv.Shutdown(sctx); err != nil {
			s.log.Warn("the "+name+" did not close in time", "err", err.Error())
			_ = srv.Close() // the calls still open are cut
		}
		if err := <-served; err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Warn("the "+name+" stopped", "err", err.Error())
		}
	}
}

// controlError logs an error a control call met and answered with a fixed
// message.
func (s *Server) controlError(op string, err error) {
	s.log.Warn("control " + op + ": " + s.clean(err))
}

// health reports the store, the gateway and the engine's tick. The store's
// error is logged, never answered: its text can name the database.
func (s *Server) health() Health {
	h := Health{TickAgeMS: -1}
	ctx, cancel := context.WithTimeout(context.Background(), healthStoreTimeout)
	defer cancel()
	if err := s.st.InTx(ctx, func(context.Context, store.Tx) error { return nil }); err != nil {
		h.Store.Error = "the store does not answer; see serve's log"
		s.log.Warn("health: the store does not answer", "err", s.clean(err))
	} else {
		h.Store.OK = true
	}
	g := s.gw.State()
	h.Gateway = GatewayHealth{Connected: g.Connected, Paired: g.Paired, PairingRequest: g.PairingRequest, FirstRead: s.first.Load()}
	if age, ok := s.eng.TickAge(); ok {
		h.TickAgeMS = age.Milliseconds()
	}
	return h
}

// sweepJobs removes the jobs' state of the runs that ended more than a day
// ago, an hour after start and then daily, until ctx ends.
func (s *Server) sweepJobs(ctx context.Context, jobs *jobStore) {
	t := time.NewTimer(jobSweepDelay)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		jobs.sweep(ctx, s.runEnded, time.Now().Add(-jobSweepAge), s.log)
		t.Reset(jobSweepEvery)
	}
}

// runEnded reports when the store's run ended; false while it has not, or
// when the store does not know it.
func (s *Server) runEnded(ctx context.Context, id string) (time.Time, bool, error) {
	var r store.Run
	var ok bool
	err := s.st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		r, ok, err = tx.Run(ctx, id)
		return err
	})
	if err != nil {
		return time.Time{}, false, errors.New(s.clean(err))
	}
	if !ok {
		return time.Time{}, false, nil
	}
	switch r.Status {
	case store.RunCompleted, store.RunFailed, store.RunCanceled:
		return r.EndedAt, true, nil
	}
	return time.Time{}, false, nil
}

// quotedConn is the part of a driver error that quotes connection
// settings.
var quotedConn = regexp.MustCompile("(failed to connect to|cannot parse) `[^`]*`")

// clean is err's text without the connection string or any part of it the
// driver quotes.
func (s *Server) clean(err error) string {
	var pe *pgconn.ParseConfigError
	if errors.As(err, &pe) {
		return "store.dsn cannot be read as a connection string"
	}
	return s.cleanText(err.Error())
}

// cleanText is text without the connection string or any part of it the
// driver quotes.
func (s *Server) cleanText(text string) string {
	if dsn := s.cfg.Store.DSN; dsn != "" {
		text = strings.ReplaceAll(text, dsn, "the connection string")
	}
	return quotedConn.ReplaceAllString(text, "$1 the database")
}

// lockedWriter serializes the writes of every logger that shares it.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// lockWriter is w behind a lock, once.
func lockWriter(w io.Writer) io.Writer {
	if _, ok := w.(*lockedWriter); ok {
		return w
	}
	return &lockedWriter{w: w}
}

// newLogger writes one line per record to w: the time, the level and the
// message, then key=value pairs.
func newLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(lockWriter(w), nil))
}
