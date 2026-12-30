package serve

// End to end: serve on PostgreSQL, configured from a file, with its
// pipelines folder and control socket. The gateway is the fake harness
// behind serve's gateway seam; the stage turns complete through the built
// sekaisen-mcp, attached as the agent role, as an agent calls it; the
// operator answers gates over the control socket.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/adapter/openclaw"
	"github.com/d3vn0mi/sekaisen/checks"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// e2eImage is the image the PostgreSQL tests run against, as the store
// package pins it.
const e2eImage = "postgres:19-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f"

const (
	e2eHarness = "openclaw@demo"
	e2eWait    = 60 * time.Second
	e2ePoll    = 20 * time.Millisecond
	// e2eCall is the engine's call timeout: a turn the gateway does not
	// know is ended lost at start only once this long after its dispatch.
	e2eCall = time.Second
	// The names the host shows the completion tools under; sekaisen-mcp
	// serves them as stage_complete and stage_progress.
	e2eCompleteTool = "sekaisen__stage_complete"
	e2eProgressTool = "sekaisen__stage_progress"
)

// e2ePG is the PostgreSQL the end-to-end tests share and the sekaisen-mcp
// they build, made by the first test that needs them and removed by
// TestMain.
var e2ePG struct {
	once      sync.Once
	skip      string
	container *postgres.PostgresContainer
	cfg       *pgxpool.Config
	pool      *pgxpool.Pool
	binDir    string
	bin       string
	buildErr  string
}

func TestMain(m *testing.M) {
	code := m.Run()
	stopE2EPG()
	os.Exit(code)
}

func stopE2EPG() {
	if e2ePG.pool != nil {
		e2ePG.pool.Close()
	}
	if e2ePG.container != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := testcontainers.TerminateContainer(e2ePG.container, testcontainers.StopContext(ctx)); err != nil {
			fmt.Fprintln(os.Stderr, "terminate container:", err)
		}
	}
	if e2ePG.binDir != "" {
		_ = os.RemoveAll(e2ePG.binDir) // the built binary only
	}
}

func startE2EPG() string {
	ctx := context.Background()
	provider, err := testcontainers.NewDockerProvider()
	if err != nil {
		return "no Docker: " + err.Error()
	}
	defer func() { _ = provider.Close() }() // only the probe client
	if err := provider.Health(ctx); err != nil {
		return "Docker is not healthy: " + err.Error()
	}
	image := os.Getenv("SEKAISEN_PG_IMAGE")
	if image == "" {
		image = e2eImage
	}
	if e2ePG.container, err = postgres.Run(ctx, image, postgres.BasicWaitStrategies()); err != nil {
		return "start " + image + ": " + err.Error()
	}
	conn, err := e2ePG.container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "connection string: " + err.Error()
	}
	if e2ePG.cfg, err = pgxpool.ParseConfig(conn); err != nil {
		return "parse connection string: " + err.Error()
	}
	if e2ePG.pool, err = pgxpool.NewWithConfig(ctx, e2ePG.cfg); err != nil {
		return "connect: " + err.Error()
	}
	return ""
}

// needE2EPG returns the administrator's pool and the built sekaisen-mcp,
// skipping the test when PostgreSQL cannot run, unless
// SEKAISEN_PG_REQUIRED=1.
func needE2EPG(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	e2ePG.once.Do(func() {
		if e2ePG.skip = startE2EPG(); e2ePG.skip != "" {
			return
		}
		dir, err := os.MkdirTemp("", "sekaisen-mcp-serve-e2e-")
		if err != nil {
			e2ePG.buildErr = err.Error()
			return
		}
		e2ePG.binDir, e2ePG.bin = dir, filepath.Join(dir, "sekaisen-mcp")
		out, err := exec.Command("go", "build", "-o", e2ePG.bin, "github.com/d3vn0mi/sekaisen/cmd/sekaisen-mcp").CombinedOutput() //nolint:gosec // the go tool building this module's binary into the test's folder
		if err != nil {
			e2ePG.buildErr = fmt.Sprintf("go build: %v\n%s", err, out)
		}
	})
	if e2ePG.skip != "" {
		if os.Getenv("SEKAISEN_PG_REQUIRED") == "1" {
			t.Fatalf("SEKAISEN_PG_REQUIRED=1 and PostgreSQL is not available: %s", e2ePG.skip)
		}
		t.Skip(e2ePG.skip)
	}
	if e2ePG.buildErr != "" {
		t.Fatal(e2ePG.buildErr)
	}
	return e2ePG.pool, e2ePG.bin
}

// e2eName is prefix and 16 hex digits.
func e2eName(t *testing.T, prefix string) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return prefix + hex.EncodeToString(b)
}

// releasePipeline is built, then approved by a person. A blocked build
// goes to the supervisor, which sends it back with a note.
const releasePipeline = `format: 1
id: release
version: 1
supervisor: operate
start: work
stages:
  work:
    type: agent
    agent: builder
    brief: briefs/work.md
    deadline: 30m
    outcomes:
      done: { fields: { summary: string }, next: approve }
      blocked: { fields: { reason: string }, next: $supervisor }
  approve:
    type: gate
    who: operator
    prompt: "Ship {{work.summary}}?"
    timeout: 24h
    outcomes:
      approved: { next: done }
      rejected: { next: failed }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    deadline: 30m
    outcomes:
      retry: { fields: { note: string }, next: $resume }
      give_up: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

const (
	workBrief    = "Build the release of {{inputs.topic}}.\n"
	operateBrief = "Stage {{handoff.stage}} handed off with outcome {{handoff.outcome}}: {{handoff.reason}}\n"
)

// e2eTurn is one turn the gateway was asked to start.
type e2eTurn struct {
	p     adapter.StartTurn
	runID string
}

// e2e is serve on a fresh schema, the agent role sekaisen-mcp attaches
// as, and the fake gateway that outlives each serve.
type e2e struct {
	t        *testing.T
	bin      string
	cfgPath  string
	cfg      *Config
	schema   string
	role     string
	passfile string // the agent role's
	reader   store.Store
	h        *fakeharness.Harness
	turns    chan e2eTurn
	logs     *syncBuffer
	c        *Client
	// deps changes serve's deps before start runs it.
	deps func(d *deps)

	srv    *Server
	cancel context.CancelFunc
	done   chan error
}

func newE2E(t *testing.T) *e2e {
	t.Helper()
	admin, bin := needE2EPG(t)
	ctx := context.Background()
	x := &e2e{t: t, bin: bin, schema: e2eName(t, "e2e_"), role: e2eName(t, "agent_"), logs: &syncBuffer{}}
	qs, qr := pgx.Identifier{x.schema}.Sanitize(), pgx.Identifier{x.role}.Sanitize()
	// Registered first, so it runs last: serve and every agent's session
	// are gone by then.
	t.Cleanup(func() {
		for _, stmt := range []string{"DROP SCHEMA IF EXISTS " + qs + " CASCADE", "DROP OWNED BY " + qr, "DROP ROLE IF EXISTS " + qr} {
			if _, err := admin.Exec(context.Background(), stmt); err != nil && !strings.Contains(err.Error(), "does not exist") {
				t.Errorf("%s: %v", stmt, err)
			}
		}
	})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("serve's log:\n%s", x.logs)
		}
	})

	// The owner opens the schema first, so the agent role can be granted
	// its tables; serve opens it again, as the owner, from its own
	// configuration. The test reads the transition log through this one.
	st, err := pgstore.Open(ctx, admin, pgstore.Options{Schema: x.schema, Harness: e2eHarness})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	x.reader = st

	state := t.TempDir()
	cc := e2ePG.cfg.ConnConfig
	ownerPass := filepath.Join(state, "owner-pgpass")
	if err := os.WriteFile(ownerPass, fmt.Appendf(nil, "%s:%d:%s:%s:%s\n", cc.Host, cc.Port, cc.Database, cc.User, cc.Password), 0o600); err != nil {
		t.Fatal(err)
	}

	// The agent role: usage of the schema, SELECT on its tables, INSERT and
	// UPDATE on the three a completion writes, its password in a passfile.
	pw := e2eName(t, "pw")
	for _, stmt := range []string{
		"CREATE ROLE " + qr + " LOGIN PASSWORD '" + pw + "'",
		"GRANT USAGE ON SCHEMA " + qs + " TO " + qr,
		"GRANT SELECT ON ALL TABLES IN SCHEMA " + qs + " TO " + qr,
		"GRANT INSERT, UPDATE ON " + qs + ".stage_runs, " + qs + ".runs, " + qs + ".transitions TO " + qr,
	} {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	x.passfile = filepath.Join(state, "agent-pgpass")
	if err := os.WriteFile(x.passfile, fmt.Appendf(nil, "%s:%d:%s:%s:%s\n", cc.Host, cc.Port, cc.Database, x.role, pw), 0o600); err != nil {
		t.Fatal(err)
	}

	secret := filepath.Join(state, "token-secret")
	if err := os.WriteFile(secret, bytes.Repeat([]byte{7}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	pipelines := t.TempDir()
	write(t, filepath.Join(pipelines, "release", "pipeline.yaml"), releasePipeline)
	write(t, filepath.Join(pipelines, "release", "briefs", "work.md"), workBrief)
	write(t, filepath.Join(pipelines, "release", "briefs", "operate.md"), operateBrief)

	socket := filepath.Join(t.TempDir(), "run", "control.sock")
	x.cfgPath = filepath.Join(state, "serve.yaml")
	write(t, x.cfgPath, fmt.Sprintf(`store:
  dsn: "host=%s port=%d dbname=%s user=%s sslmode=disable passfile=%s"
  schema: %s
  harness: %s
token_secret_file: %s
pipelines_dir: %s
gateway:
  url: ws://127.0.0.1:18789
  identity: %s
  device_token: %s
  bootstrap_token: %s
  agents: [builder, operator]
  completion_tool: %s
  completion_progress_tool: %s
scheduler:
  wip: { builder: 2 }
control:
  socket: %s
`, cc.Host, cc.Port, cc.Database, cc.User, ownerPass, x.schema, e2eHarness, secret, pipelines,
		filepath.Join(state, "identity.json"), filepath.Join(state, "device-token.json"),
		filepath.Join(state, "gateway-token"), e2eCompleteTool, e2eProgressTool, socket))
	x.cfg, err = LoadConfig(x.cfgPath, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}

	x.h = fakeharness.New()
	x.h.SetCapabilities(testCaps)
	x.turns = make(chan e2eTurn, 64)
	x.h.AfterStart(func(_ context.Context, p adapter.StartTurn, runID string) error {
		x.turns <- e2eTurn{p: p, runID: runID}
		return nil
	})
	x.c = NewClient(x.cfg.Control.Socket)
	return x
}

// start runs serve, as `sekaisen serve` does with its configuration, over
// the fake gateway, and waits for its socket. The gateway outlives serve:
// a serve started again finds the turns it left.
func (x *e2e) start() {
	t := x.t
	t.Helper()
	d := defaultDeps()
	d.newGateway = func(openclaw.Options) (gateway, error) {
		return &fakeGateway{Harness: x.h, reconnected: make(chan struct{}, 1), running: make(chan struct{})}, nil
	}
	d.engine = func(o *engine.Options) {
		o.TickInterval = 50 * time.Millisecond
		o.CallTimeout = e2eCall
	}
	if x.deps != nil {
		x.deps(&d)
	}
	x.srv = newServer(x.cfg, x.logs, d)
	ctx, cancel := context.WithCancel(context.Background())
	x.cancel, x.done = cancel, make(chan error, 1)
	go func() { x.done <- x.srv.Run(ctx) }()
	t.Cleanup(func() {
		if err := x.stop(); err != nil {
			t.Error(err)
		}
	})
	x.waitFor("serve's control socket", func() bool {
		select {
		case err := <-x.done:
			x.done <- err
			t.Fatalf("serve stopped at start: %v", err)
		default:
		}
		h, err := x.c.Health(context.Background())
		return err == nil && h.Store.OK
	})
}

// stop cancels serve's context, as SIGTERM does, and returns what Run
// returned.
func (x *e2e) stop() error {
	if x.cancel == nil {
		return nil
	}
	x.cancel()
	x.cancel = nil
	select {
	case err := <-x.done:
		return err
	case <-time.After(30 * time.Second):
		return errors.New("serve did not stop")
	}
}

func (x *e2e) waitFor(what string, cond func() bool) {
	x.t.Helper()
	deadline := time.Now().Add(e2eWait)
	for !cond() {
		if time.Now().After(deadline) {
			x.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(e2ePoll)
	}
}

// startRun starts a run of the release pipeline over the socket.
func (x *e2e) startRun(topic string) string {
	x.t.Helper()
	id, err := x.c.Start(context.Background(), StartRequest{Pipeline: "release", Inputs: map[string]any{"topic": topic}, Actor: "operator"})
	if err != nil {
		x.t.Fatal(err)
	}
	return id
}

// turn is the next turn the gateway was asked to start, which must be
// agent's.
func (x *e2e) turn(agent string) e2eTurn {
	x.t.Helper()
	select {
	case tr := <-x.turns:
		if tr.p.Agent != agent {
			x.t.Fatalf("a turn of %s (%s), want one of %s", tr.p.Agent, tr.p.IdempotencyKey, agent)
		}
		if !slices.Equal(tr.p.Tools, []string{e2eCompleteTool, e2eProgressTool}) {
			x.t.Fatalf("the turn grants %q", tr.p.Tools)
		}
		if !strings.Contains(tr.p.Message, "call `"+e2eCompleteTool+"`") {
			x.t.Fatalf("the brief does not name the host's completion tool:\n%s", tr.p.Message)
		}
		return tr
	case <-time.After(e2eWait):
		x.t.Fatalf("no turn of %s was started", agent)
		return e2eTurn{}
	}
}

// noTurn fails when the gateway was asked for another turn.
func (x *e2e) noTurn() {
	x.t.Helper()
	select {
	case tr := <-x.turns:
		x.t.Fatalf("an unexpected turn: %s of %s", tr.p.IdempotencyKey, tr.p.Agent)
	default:
	}
}

// run is the run's view over the socket.
func (x *e2e) run(id string) RunView {
	x.t.Helper()
	v, err := x.c.Run(context.Background(), id)
	if err != nil {
		x.t.Fatal(err)
	}
	return v
}

// waitStatus waits until run id has status.
func (x *e2e) waitStatus(id, status string) RunView {
	x.t.Helper()
	var v RunView
	x.waitFor("run "+id+" to be "+status, func() bool {
		var err error
		v, err = x.c.Run(context.Background(), id)
		return err == nil && v.Run.Status == status
	})
	return v
}

// complete is the turn's agent finishing it, as an agent on the host does:
// stage_complete through sekaisen-mcp, attached as the agent role, with the
// token its brief carries; then its turn ends.
func (x *e2e) complete(tr e2eTurn, outcome string, fields map[string]any) {
	x.t.Helper()
	runID, rest, _ := strings.Cut(tr.p.IdempotencyKey, ":")
	stage, _, _ := strings.Cut(rest, ":")
	x.waitFor("the turn of "+tr.p.IdempotencyKey+" to be recorded", func() bool {
		v, err := x.c.Run(context.Background(), runID)
		return err == nil && v.Live != nil && v.Live.Stage == stage && v.Live.State == string(store.StateWorking)
	})
	tok, ok := brief.TokenFromMessage(tr.p.Message)
	if !ok {
		x.t.Fatalf("the brief carries no token:\n%s", tr.p.Message)
	}
	args := map[string]any{"token": tok, "outcome": outcome, "fields": fields}
	var in bytes.Buffer
	for _, m := range []any{
		map[string]any{"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": map[string]any{
			"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "agent", "version": "1"},
		}},
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "stage_complete", "arguments": args}},
	} {
		line, _ := json.Marshal(m) // plain maps always encode
		in.Write(append(line, '\n'))
	}
	cc := e2ePG.cfg.ConnConfig
	ctx, cancel := context.WithTimeout(context.Background(), e2eWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, x.bin, "--store", //nolint:gosec // the binary this test built, with the test's own arguments
		fmt.Sprintf("host=%s port=%d dbname=%s user=%s sslmode=disable", cc.Host, cc.Port, cc.Database, x.role),
		"--schema", x.schema, "--harness", e2eHarness, "--owner", cc.User, "--agent", tr.p.Agent)
	cmd.Env = []string{"PGPASSFILE=" + x.passfile}
	cmd.Stdin = &in
	var out, errw bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errw
	if err := cmd.Run(); err != nil {
		x.t.Fatalf("sekaisen-mcp: %v: %s", err, errw.String())
	}
	if !strings.Contains(out.String(), "Recorded outcome "+outcome+".") {
		x.t.Fatalf("sekaisen-mcp answered %s", out.String())
	}
	x.h.SetOutcome(tr.runID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
}

// gate answers run id's open gate over the socket.
func (x *e2e) gate(id, outcome string) {
	x.t.Helper()
	if err := x.c.Gate(context.Background(), id, outcome, "operator", nil); err != nil {
		x.t.Fatal(err)
	}
}

// transitions is run id's whole transition log.
func (x *e2e) transitions(id string) []store.Transition {
	x.t.Helper()
	var trs []store.Transition
	err := x.reader.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		trs, err = tx.Transitions(ctx, id, 500)
		return err
	})
	if err != nil {
		x.t.Fatal(err)
	}
	return trs
}

// events are run id's transitions as "stage event outcome actor", the
// stage read from the stage run.
func (x *e2e) events(id string) []string {
	x.t.Helper()
	stages := map[string]string{}
	err := x.reader.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		srs, err := tx.ListStageRuns(ctx, store.StageRunFilter{RunID: id, Limit: 100})
		for _, sr := range srs {
			stages[sr.ID] = sr.Stage
		}
		return err
	})
	if err != nil {
		x.t.Fatal(err)
	}
	var out []string
	for _, tr := range x.transitions(id) {
		stage := "run"
		if tr.StageRunID != "" {
			stage = stages[tr.StageRunID]
		}
		out = append(out, strings.TrimSpace(fmt.Sprintf("%s %s %s %s", stage, tr.Event, tr.Actor, tr.Outcome)))
	}
	return out
}

// TestServeEndToEnd: a run goes through the agent stage, completed with
// sekaisen-mcp, and the gate, answered over the socket. A reload mid-run
// takes the changed definition for later runs only; the run in flight
// keeps its pin. serve stops on its context, its socket gone.
func TestServeEndToEnd(t *testing.T) {
	x := newE2E(t)
	x.start()

	if ps, err := x.c.Pipelines(context.Background()); err != nil || len(ps) != 1 || ps[0].ID != "release" || ps[0].State != "ready" || ps[0].Version != 1 {
		t.Fatalf("pipelines %+v, %v", ps, err)
	}
	v1 := x.run(x.startRun("alpha")).Run
	first := x.turn("builder")
	if want := v1.ID + ":work:1"; first.p.IdempotencyKey != want {
		t.Fatalf("turn key %q, want %q", first.p.IdempotencyKey, want)
	}
	if !strings.HasPrefix(first.p.Message, "Build the release of alpha.\n\n---\n\n## Reporting your result\n") {
		t.Fatalf("the brief:\n%s", first.p.Message)
	}

	// The gate's prompt changes on disk while the run is in its agent
	// stage; a SIGHUP reloads the folder.
	dir := x.cfg.PipelinesDir
	write(t, filepath.Join(dir, "release", "pipeline.yaml"), strings.Replace(releasePipeline, `"Ship {{work.summary}}?"`, `"Ship {{work.summary}} now?"`, 1))
	x.srv.Reload()
	if l := x.logs.lines("reload by sighup: release v2 ready"); len(l) != 1 {
		t.Fatalf("no reload line:\n%s", x.logs)
	}
	ps, err := x.c.Pipelines(context.Background())
	if err != nil || len(ps) != 1 || ps[0].Version != 2 || ps[0].Hash == "" || ps[0].Hash == v1.DefHash {
		t.Fatalf("pipelines after the reload %+v, %v (run pinned to %s)", ps, err, v1.DefHash)
	}

	x.complete(first, "done", map[string]any{"summary": "alpha 1.0"})
	v := x.waitStatus(v1.ID, "input_required")
	if v.Run.DefHash != v1.DefHash || v.Gate == nil || v.Gate.Prompt == nil || *v.Gate.Prompt != "Ship alpha 1.0?" {
		t.Fatalf("the run in flight did not keep its pin: %+v, gate %+v", v.Run, v.Gate)
	}

	// A run started after the reload takes the new version.
	v2 := x.run(x.startRun("beta")).Run
	if v2.DefHash != ps[0].Hash {
		t.Fatalf("the new run is pinned to %s, want %s", v2.DefHash, ps[0].Hash)
	}
	x.complete(x.turn("builder"), "done", map[string]any{"summary": "beta 2.0"})
	if g := x.waitStatus(v2.ID, "input_required").Gate; g == nil || g.Prompt == nil || *g.Prompt != "Ship beta 2.0 now?" {
		t.Fatalf("the new run's gate %+v", g)
	}

	x.gate(v1.ID, "approved")
	x.gate(v2.ID, "approved")
	for _, id := range []string{v1.ID, v2.ID} {
		x.waitStatus(id, "completed")
	}
	// The agent's completion records the outcome and enters the gate in one
	// transaction; the turn's end and the gate's opening come from serve's
	// passes, in either order.
	got := x.events(v1.ID)
	head := []string{
		"run run_created operator",
		"work stage_submitted operator",
		"work turn_started engine",
		"work stage_completed agent:builder done",
		"approve stage_submitted engine",
	}
	tail := []string{"approve gate_resolved operator approved", "run run_ended engine"}
	middle := []string{"approve gate_opened engine", "work turn_ended engine"}
	if len(got) != len(head)+len(middle)+len(tail) || !slices.Equal(got[:len(head)], head) || !slices.Equal(got[len(got)-len(tail):], tail) ||
		!slices.Equal(slices.Sorted(slices.Values(got[len(head):len(head)+len(middle)])), middle) {
		t.Fatalf("run %s's log %q", v1.ID, got)
	}
	x.noTurn()

	// SIGTERM: serve stops on its context with nil, its socket gone.
	if err := x.stop(); err != nil {
		t.Fatalf("Run returned %v", err)
	}
	if _, err := os.Lstat(x.cfg.Control.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket outlived serve: %v", err)
	}
	if !strings.Contains(x.logs.String(), "msg=stopped") {
		t.Fatalf("no stop line:\n%s", x.logs)
	}
}

// TestServeEndToEndTurnAsks: the agent's turn asks a question; serve
// records the wait, the operator answers over the socket with the question
// it read, the gateway's turn is given the answer, and the run goes on to
// complete through the gate.
func TestServeEndToEndTurnAsks(t *testing.T) {
	x := newE2E(t)
	x.start()
	id := x.startRun("alpha")
	tr := x.turn("builder")
	x.waitFor("the turn to be recorded", func() bool {
		v := x.run(id)
		return v.Live != nil && v.Live.State == string(store.StateWorking)
	})
	x.h.SetOutcome(tr.runID, adapter.RunOutcome{State: adapter.StateInputRequired, Question: "Which branch?"})
	v := x.waitStatus(id, "input_required")
	if v.Question == nil || *v.Question != "Which branch?" || v.Gate != nil || v.Live == nil || v.Live.State != "input_required" {
		t.Fatalf("the waiting run: %+v, live %+v, question %v", v.Run, v.Live, v.Question)
	}
	ctx := context.Background()
	if err := x.c.Answer(ctx, id, AnswerRequest{Text: "main", Question: "Which?", Actor: "operator"}); kindOfErr(err) != KindTurn {
		t.Fatalf("an answer to another question: %v", err)
	}
	if err := x.c.Answer(ctx, id, AnswerRequest{Text: "main", Question: *v.Question, Actor: "operator"}); err != nil {
		t.Fatal(err)
	}
	if got := x.h.Answers(); len(got) != 1 || got[0].RunID != tr.runID || got[0].Text != "main" {
		t.Fatalf("the gateway was given %+v", got)
	}
	if v := x.run(id); v.Run.Status != "working" || v.Question != nil {
		t.Fatalf("after the answer: %+v, question %v", v.Run, v.Question)
	}
	x.complete(tr, "done", map[string]any{"summary": "alpha 1.0"})
	x.waitStatus(id, "input_required")
	x.gate(id, "approved")
	x.waitStatus(id, "completed")
	got := x.events(id)
	want := []string{
		"run run_created operator",
		"work stage_submitted operator",
		"work turn_started engine",
		"work turn_input_required engine",
		"work turn_input_given operator",
		"work stage_completed agent:builder done",
	}
	if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("run %s's log %q", id, got)
	}
	x.noTurn()
}

const splitPipeline = `format: 1
id: split
version: 1
start: work
stages:
  work:
    type: agent
    agent: builder
    brief: briefs/work.md
    deadline: 30m
    outcomes:
      done: { fields: { summary: string }, next: test }
  test:
    type: agent
    agent: checker
    brief: briefs/test.md
    deadline: 30m
    outcomes:
      passed: { fields: { verdict: string }, next: done }
      failed: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

// TestServeEndToEndCommandHarness: one run whose first agent stage goes
// through the gateway and whose second goes through a command harness, a
// script that prints its result; serve completes it, and the run ends.
func TestServeEndToEndCommandHarness(t *testing.T) {
	x := newE2E(t)
	dir := x.cfg.PipelinesDir
	write(t, filepath.Join(dir, "split", "pipeline.yaml"), splitPipeline)
	write(t, filepath.Join(dir, "split", "briefs", "work.md"), workBrief)
	write(t, filepath.Join(dir, "split", "briefs", "test.md"), "Test {{work.summary}}.\n")
	out := t.TempDir()
	sh := filepath.Join(out, "checker.sh")
	//nolint:gosec // the turn's command must be executable
	if err := os.WriteFile(sh, []byte("#!/bin/sh\ncat > "+out+"/in.json\nprintf '{\"outcome\":\"passed\",\"fields\":{\"verdict\":\"green\"}}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, err := os.OpenFile(x.cfgPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.WriteString("harnesses:\n  local:\n    command: [" + sh + "]\n    agents: [checker]\n    stdout: result\n"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Close(); err != nil {
		t.Fatal(err)
	}
	if x.cfg, err = LoadConfig(x.cfgPath, os.Getenv); err != nil {
		t.Fatal(err)
	}
	x.start()

	id, err := x.c.Start(context.Background(), StartRequest{Pipeline: "split", Inputs: map[string]any{"topic": "alpha"}, Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	x.complete(x.turn("builder"), "done", map[string]any{"summary": "alpha 1.0"})
	x.waitStatus(id, "completed")
	got := x.events(id)
	want := []string{
		"run run_created operator",
		"work stage_submitted operator",
		"work turn_started engine",
		"work stage_completed agent:builder done",
		"test stage_submitted engine",
	}
	if len(got) < len(want) || !slices.Equal(got[:len(want)], want) || !slices.Contains(got, "test stage_completed agent:checker passed") {
		t.Fatalf("run %s's log %q", id, got)
	}
	in, err := os.ReadFile(filepath.Join(out, "in.json")) //nolint:gosec // the test's own temporary file
	if err != nil {
		t.Fatal(err)
	}
	var turn struct {
		Agent, Message string
	}
	if err := json.Unmarshal(in, &turn); err != nil || turn.Agent != "checker" ||
		!strings.HasPrefix(turn.Message, "Test alpha 1.0.\n") || !strings.Contains(turn.Message, "Your completion token is: ") {
		t.Fatalf("the command read %s (%v)", in, err)
	}
	x.waitFor("the turn's end in the log", func() bool {
		return len(x.logs.lines(`msg="command turn ended" harness=local turn=`+id+`:test:1 ending=ok`)) == 1
	})
	x.noTurn()
}

// TestServeEndToEndSupervisor: the agent stage reports blocked, the run
// goes to the supervisor with the hand-off, the supervisor resumes the
// stage with a note, and the run completes through the gate.
func TestServeEndToEndSupervisor(t *testing.T) {
	x := newE2E(t)
	l, err := format.Load(filepath.Join(x.cfg.PipelinesDir, "release", "pipeline.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	findings, err := checks.Run(context.Background(), l, checks.Options{Capabilities: &testCaps})
	if err != nil || diag.HasErrors(findings) {
		t.Fatalf("the pipeline does not pass its checks: %v %+v", err, findings)
	}
	x.start()

	id := x.startRun("gamma")
	x.complete(x.turn("builder"), "blocked", map[string]any{"reason": "the build server is down"})
	op := x.turn("operator")
	if !strings.HasPrefix(op.p.Message, "Stage work handed off with outcome blocked: the build server is down\n") {
		t.Fatalf("the supervisor's brief:\n%s", op.p.Message)
	}
	x.complete(op, "retry", map[string]any{"note": "The build server is back."})

	again := x.turn("builder")
	if want := id + ":work:2"; again.p.IdempotencyKey != want {
		t.Fatalf("turn key %q, want %q", again.p.IdempotencyKey, want)
	}
	note := "The pipeline's supervisor sent this stage back with a note:\nThe build server is back."
	if i, j := strings.Index(again.p.Message, note), strings.Index(again.p.Message, "Build the release of gamma."); i < 0 || j < i {
		t.Fatalf("the resumed brief does not carry the note above the brief:\n%s", again.p.Message)
	}
	x.complete(again, "done", map[string]any{"summary": "gamma 1.0"})
	x.waitStatus(id, "input_required")
	x.gate(id, "approved")
	x.waitStatus(id, "completed")
	x.noTurn()

	// The hand-off and the resume are in the log, as the format records
	// them: one hand-off, naming work's first stage run.
	var firstWork string
	if err := x.reader.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		sr, ok, err := tx.FindStageRun(ctx, store.AttemptKey{RunID: id, Stage: "work", Visit: 1})
		if err == nil && !ok {
			err = errors.New("no first attempt of work")
		}
		firstWork = sr.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var handoffs, resumes []string
	for _, tr := range x.transitions(id) {
		var d struct {
			Handoff *struct {
				Stage    string  `json:"stage"`
				StageRun string  `json:"stage_run"`
				Ending   *string `json:"ending"`
				Outcome  *string `json:"outcome"`
			} `json:"handoff"`
			Resume bool `json:"resume"`
		}
		if len(tr.Detail) > 0 {
			if err := json.Unmarshal(tr.Detail, &d); err != nil {
				t.Fatal(err)
			}
		}
		if h := d.Handoff; h != nil {
			ok := tr.Event == "stage_completed" && tr.Outcome == "blocked" && tr.StageRunID == firstWork &&
				h.Stage == "work" && h.StageRun == firstWork && h.Ending == nil && h.Outcome != nil && *h.Outcome == "blocked"
			handoffs = append(handoffs, fmt.Sprintf("%s %s %s %s", tr.Event, tr.Outcome, tr.Detail, map[bool]string{true: "ok", false: "wrong"}[ok]))
		}
		if d.Resume {
			ok := tr.Event == "stage_completed" && tr.Outcome == "retry"
			resumes = append(resumes, fmt.Sprintf("%s %s %s %s", tr.Event, tr.Outcome, tr.Detail, map[bool]string{true: "ok", false: "wrong"}[ok]))
		}
	}
	if len(handoffs) != 1 || !strings.HasSuffix(handoffs[0], " ok") || len(resumes) != 1 || !strings.HasSuffix(resumes[0], " ok") {
		t.Fatalf("hand-offs %q, resumes %q (work's first stage run %s):\n%s", handoffs, resumes, firstWork, strings.Join(x.events(id), "\n"))
	}
}

// TestServeEndToEndRestart: serve stops while an agent's turn is in flight
// and starts again on the same configuration, and the run resumes. When
// the gateway kept the turn, the turn is not sent again and its agent
// finishes it; when the gateway forgot it, serve's reconciliation at start
// ends the attempt lost and the retry goes out. Either way the gate is
// answered over the new socket and the run completes.
func TestServeEndToEndRestart(t *testing.T) {
	for _, forgot := range []bool{false, true} {
		name := "the gateway kept the turn"
		if forgot {
			name = "the gateway forgot the turn"
		}
		t.Run(name, func(t *testing.T) {
			x := newE2E(t)
			x.start()
			id := x.startRun("delta")
			tr := x.turn("builder")
			var dispatched time.Time
			x.waitFor("the turn to be recorded", func() bool {
				var sr store.StageRun
				var ok bool
				err := x.reader.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
					var err error
					sr, ok, err = tx.FindStageRun(ctx, store.AttemptKey{RunID: id, Stage: "work", Visit: 1})
					return err
				})
				dispatched = sr.DispatchedAt
				return err == nil && ok && sr.State == store.StateWorking && sr.AdapterRunID == tr.runID
			})

			if err := x.stop(); err != nil {
				t.Fatalf("Run returned %v", err)
			}
			if _, err := os.Lstat(x.cfg.Control.Socket); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the socket outlived serve: %v", err)
			}
			if forgot {
				// A gateway that restarted too: the turn is gone. A turn
				// read unknown within a call timeout of its dispatch is
				// not lost yet, so serve starts again after that.
				x.h.SetOutcome(tr.runID, adapter.RunOutcome{State: adapter.StateUnknown})
				time.Sleep(time.Until(dispatched.Add(e2eCall + 100*time.Millisecond)))
			}
			x.start()

			if forgot {
				retry := x.turn("builder")
				if want := id + ":work:2"; retry.p.IdempotencyKey != want {
					t.Fatalf("turn key %q, want %q", retry.p.IdempotencyKey, want)
				}
				if got := x.events(id); !slices.Contains(got, "work lost engine:reconcile") {
					t.Fatalf("the forgotten turn was not ended lost at start: %q", got)
				}
				tr = retry
			} else if v := x.run(id); v.Run.Status != "working" || v.Live == nil || v.Live.Stage != "work" || v.Live.State != string(store.StateWorking) {
				t.Fatalf("after the restart: %+v, live %+v", v.Run, v.Live)
			}

			x.complete(tr, "done", map[string]any{"summary": "delta 1.0"})
			x.waitStatus(id, "input_required")
			x.gate(id, "approved")
			x.waitStatus(id, "completed")
			x.noTurn()
			sent := map[string]int{}
			for _, c := range x.h.Calls() {
				sent[c.IdempotencyKey]++
			}
			if sent[id+":work:1"] != 1 || (forgot && sent[id+":work:2"] != 1) || len(sent) != map[bool]int{false: 1, true: 2}[forgot] {
				t.Fatalf("turns sent %v", sent)
			}
			got := x.events(id)
			lost := slices.Contains(got, "work lost engine:reconcile")
			if lost != forgot || slices.ContainsFunc(got, func(e string) bool { return strings.HasPrefix(e, "work timeout") }) {
				t.Fatalf("the run's log after the restart: %q", got)
			}
		})
	}
}

// shippingPipeline is built by an agent, then checked and published by
// hooks.
const shippingPipeline = `format: 1
id: shipping
version: 1
inputs: { type: object }
start: work
stages:
  work:
    type: agent
    agent: builder
    brief: briefs/work.md
    deadline: 30m
    outcomes:
      done: { fields: { summary: string }, next: check }
  check: { type: check, check: summary.ok, outcomes: { "yes": publish, "no": failed } }
  publish: { type: action, action: demo.publish, next: merged, retry: { max: 2 }, on_exhausted: failed }
  merged:
    type: gate
    poll: { fact: pr.merged, every: 1s }
    timeout: 1h
    outcomes: { merged: { next: done } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

// TestServeEndToEndHooks: on PostgreSQL, a check hook reads what the agent
// reported, an action hook publishes, a poll gate waits on a fact hook that
// fails once, and an action that keeps failing retries and ends the run in
// its on_exhausted target.
func TestServeEndToEndHooks(t *testing.T) {
	x := newE2E(t)
	polled := filepath.Join(t.TempDir(), "polled")
	write(t, filepath.Join(x.cfg.PipelinesDir, "shipping", "pipeline.yaml"), shippingPipeline)
	write(t, filepath.Join(x.cfg.PipelinesDir, "shipping", "briefs", "work.md"), workBrief)
	x.cfg.Hooks = &HooksConfig{
		Checks: map[string]HookConfig{"summary.ok": {Command: script(t, t.TempDir(), `case "$(cat)" in
*'"stages":{"work":{"summary":"ship it"}}'*) echo '{"outcome":"yes"}' ;;
*) echo '{"outcome":"no"}' ;;
esac`)}},
		Actions: map[string]HookConfig{"demo.publish": {Command: script(t, t.TempDir(), `case "$(cat)" in
*'"topic":"doomed"'*) echo 'the registry refused it' >&2; exit 1 ;;
esac`)}},
		// The first poll fails; the next one holds.
		Facts: map[string]HookConfig{"pr.merged": {Command: script(t, t.TempDir(), `cat > /dev/null
if [ ! -e `+polled+` ]; then : > `+polled+`; echo 'the forge is down' >&2; exit 1; fi
echo '{"holds":true}'`)}},
	}
	x.start()
	start := func(topic string) string {
		id, err := x.c.Start(context.Background(), StartRequest{Pipeline: "shipping", Inputs: map[string]any{"topic": topic}, Actor: "operator"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	fine := start("fine")
	x.complete(x.turn("builder"), "done", map[string]any{"summary": "ship it"})
	if v := x.waitStatus(fine, "completed"); v.Run.Stage != "done" {
		t.Fatalf("fine: %+v", v.Run)
	}
	if ev := strings.Join(x.events(fine), " "); !strings.Contains(ev, "poll_error") || !strings.Contains(ev, "gate_passed") {
		t.Fatalf("fine's events: %s", ev)
	}

	doomed := start("doomed")
	x.complete(x.turn("builder"), "done", map[string]any{"summary": "ship it"})
	if v := x.waitStatus(doomed, "failed"); v.Run.Stage != "failed" {
		t.Fatalf("doomed: %+v", v.Run)
	}
	// retry.max counts retries: three attempts.
	if l := x.logs.lines("run=" + doomed); len(l) != 3 || !strings.Contains(l[0], "exit status 1: the registry refused it") {
		t.Fatalf("doomed's hook log %q", l)
	}
}

// deployPipeline starts a job, waits for it on a poll gate and reads its
// result; a canceled run cancels its jobs.
const deployPipeline = `format: 1
id: deploy
version: 1
inputs: { type: object }
start: deploy
on_cancel: cleanup
stages:
  deploy: { type: action, action: deploy.start, next: deployed }
  deployed:
    type: gate
    poll: { fact: deploy.done, every: 1s }
    timeout: 1h
    outcomes: { over: { next: result } }
  result: { type: check, check: deploy.result, outcomes: { succeeded: done, failed: failed } }
  cleanup: { type: action, action: jobs.cancel, next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

// TestServeEndToEndJobs: on PostgreSQL, a job started by an action runs
// past one poll, passes the gate and gives the check its outcome; a run
// canceled while its job runs cancels the job through on_cancel; and the
// sweep keeps the state of a run that ended a moment ago.
func TestServeEndToEndJobs(t *testing.T) {
	x := newE2E(t)
	d := t.TempDir()
	write(t, filepath.Join(x.cfg.PipelinesDir, "deploy", "pipeline.yaml"), deployPipeline)
	cmd := func(body string) HookConfig { return HookConfig{Command: script(t, t.TempDir(), "D="+d+"\n"+body)} }
	cancel := cmd(`cat > $D/cancel.in`)
	x.cfg.Hooks = &HooksConfig{
		StateDir: filepath.Join(t.TempDir(), "jobs"),
		Jobs: map[string]JobConfig{"deploy": {
			// The handle is the topic.
			Start: cmd(`sed -n 's/.*"topic":"\([a-z]*\)".*/{"handle":"\1"}/p'`),
			// fine is running at the first poll and succeeded at the next;
			// stuck runs until it is canceled.
			Poll: cmd(`h=$(sed -n 's/.*"handle":"\([a-z]*\)".*/\1/p')
echo x >> $D/$h.polls
if [ "$h" = fine ] && [ "$(wc -l < $D/$h.polls)" -ge 2 ]; then echo '{"done":true,"outcome":"succeeded"}'; else echo '{"done":false}'; fi`),
			Cancel: &cancel,
		}},
	}
	x.start()
	start := func(topic string) string {
		id, err := x.c.Start(context.Background(), StartRequest{Pipeline: "deploy", Inputs: map[string]any{"topic": topic}, Actor: "operator"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	fine := start("fine")
	if v := x.waitStatus(fine, "completed"); v.Run.Stage != "done" {
		t.Fatalf("fine: %+v", v.Run)
	}
	if n := strings.Count(readFile(t, filepath.Join(d, "fine.polls")), "\n"); n != 2 {
		t.Fatalf("fine was polled %d times", n)
	}

	stuck := start("stuck")
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(d, "stuck.polls")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stuck was never polled")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := x.c.Cancel(context.Background(), stuck, "operator", "no longer needed"); err != nil {
		t.Fatal(err)
	}
	x.waitStatus(stuck, "canceled")
	for !strings.Contains(strings.Join(x.events(stuck), " "), "cancel_action_completed") {
		if time.Now().After(deadline) {
			t.Fatalf("stuck's events: %q", x.events(stuck))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if in := readFile(t, filepath.Join(d, "cancel.in")); !strings.Contains(in, `"step":"cancel"`) || !strings.Contains(in, `"handle":"stuck"`) {
		t.Fatalf("cancel request %s", in)
	}

	// The store answers the sweep: both runs ended a moment ago, so a sweep
	// of what ended a day ago keeps their state and one of what ended by now
	// removes it.
	for _, id := range []string{fine, stuck} {
		at, ended, err := x.srv.runEnded(context.Background(), id)
		if err != nil || !ended || time.Since(at) > time.Minute {
			t.Fatalf("%s: ended %v at %v, err %v", id, ended, at, err)
		}
	}
	if _, ended, err := x.srv.runEnded(context.Background(), "run_unknown"); err != nil || ended {
		t.Fatalf("an unknown run: ended %v, err %v", ended, err)
	}
	jobs, err := openJobStore(x.cfg.Hooks.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	log := newLogger(io.Discard)
	jobs.sweep(context.Background(), x.srv.runEnded, time.Now().Add(-jobSweepAge), log)
	if st, ok, err := jobs.load(fine, "deploy"); err != nil || !ok || st.Outcome != "succeeded" {
		t.Fatalf("fine's state after a sweep: %+v, %v, %v", st, ok, err)
	}
	jobs.sweep(context.Background(), x.srv.runEnded, time.Now().Add(time.Minute), log)
	for _, id := range []string{fine, stuck} {
		if _, ok, err := jobs.load(id, "deploy"); err != nil || ok {
			t.Fatalf("%s's state after a sweep of ended runs: %v, %v", id, ok, err)
		}
	}
}

// TestServeEndToEndSchedule: a schedule starts a run under serve, recorded
// with the schedule as its actor, and its first stage goes out.
func TestServeEndToEndSchedule(t *testing.T) {
	x := newE2E(t)
	expr, err := parseCron("0 11 * * *")
	if err != nil {
		t.Fatal(err)
	}
	x.cfg.Schedules = map[string]ScheduleConfig{"nightly": {
		Pipeline: "release", Cron: "0 11 * * *", expr: expr, loc: time.UTC, inputs: []byte(`{"topic":"scheduled"}`),
	}}
	// The schedules' clock starts half a minute before 11:00, sleeps to it
	// once, then stops the loop.
	var mu sync.Mutex
	now, slept := utc("2026-12-23 10:59:30"), 0
	x.deps = func(d *deps) {
		d.scheduleNow = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		d.scheduleSleep = func(_ context.Context, d time.Duration) bool {
			mu.Lock()
			defer mu.Unlock()
			if slept++; slept > 1 {
				return false
			}
			now = now.Add(d)
			return true
		}
	}
	x.start()
	x.turn("builder") // the first stage went out
	var l []string
	x.waitFor("the scheduled start's log line", func() bool {
		l = x.logs.lines(`msg="schedule started a run" schedule=nightly pipeline=release run=`)
		return len(l) > 0
	})
	if len(l) != 1 {
		t.Fatalf("log: %s", x.logs)
	}
	id := l[0][strings.LastIndex(l[0], "run=")+len("run="):]
	if ev := strings.Join(x.events(id), " "); !strings.Contains(ev, "run run_created schedule:nightly") {
		t.Fatalf("events of %s: %s", id, ev)
	}
	if v := x.run(id); v.Run.Status != "working" {
		t.Fatalf("run: %+v", v.Run)
	}
}

// TestServeEndToEndShared: serve with a shared socket that answers every
// call but start and reload. The agent's stage is completed by
// sekaisen-mcp --socket over the shared socket, with no database role;
// the gate is answered over the shared socket; start and reload there are
// forbidden; the run completes.
func TestServeEndToEndShared(t *testing.T) {
	x := newE2E(t)
	sharedDir := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(sharedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sharedDir, 0o750); err != nil { //nolint:gosec // the shared socket's folder must be 0750
		t.Fatal(err)
	}
	g, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Fatal(err)
	}
	sharedSock := filepath.Join(sharedDir, "shared.sock")
	f, err := os.OpenFile(x.cfgPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, "  shared:\n    socket: %s\n    group: %s\n    calls: [read, complete, progress, gate, answer, cancel]\n", sharedSock, g.Name)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
	if x.cfg, err = LoadConfig(x.cfgPath, os.Getenv); err != nil {
		t.Fatal(err)
	}
	x.start()
	shared := NewClient(sharedSock)
	ctx := context.Background()

	if _, err := shared.Start(ctx, StartRequest{Pipeline: "release", Actor: "agent"}); kindOfErr(err) != KindForbidden {
		t.Fatalf("start on the shared socket: %v", err)
	}
	if _, err := shared.Reload(ctx, "agent"); kindOfErr(err) != KindForbidden {
		t.Fatalf("reload on the shared socket: %v", err)
	}
	id := x.startRun("gamma")
	tr := x.turn("builder")
	x.waitFor("the turn to be recorded", func() bool {
		v, err := shared.Run(ctx, id)
		return err == nil && v.Live != nil && v.Live.State == string(store.StateWorking)
	})
	tok, ok := brief.TokenFromMessage(tr.p.Message)
	if !ok {
		t.Fatalf("the brief carries no token:\n%s", tr.p.Message)
	}
	var in bytes.Buffer
	for _, m := range []any{
		map[string]any{"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": map[string]any{
			"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "agent", "version": "1"},
		}},
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "stage_progress",
			"arguments": map[string]any{"token": tok, "note": "half way"}}},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "stage_complete",
			"arguments": map[string]any{"token": tok, "outcome": "done", "fields": map[string]any{"summary": "gamma 3.0"}}}},
	} {
		line, _ := json.Marshal(m) // plain maps always encode
		in.Write(append(line, '\n'))
	}
	cctx, cancel := context.WithTimeout(ctx, e2eWait)
	defer cancel()
	cmd := exec.CommandContext(cctx, x.bin, "--socket", sharedSock, "--agent", "builder") //nolint:gosec // the binary this test built, with the test's own arguments
	cmd.Env = []string{}                                                                  // no database credential reaches it
	cmd.Stdin = &in
	var out, errw bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errw
	if err := cmd.Run(); err != nil {
		t.Fatalf("sekaisen-mcp: %v: %s", err, errw.String())
	}
	if !strings.Contains(out.String(), "Checkpoint saved.") || !strings.Contains(out.String(), "Recorded outcome done.") {
		t.Fatalf("sekaisen-mcp answered %s", out.String())
	}
	x.h.SetOutcome(tr.runID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})

	x.waitFor("the gate", func() bool {
		v, err := shared.Run(ctx, id)
		return err == nil && v.Gate != nil && v.Gate.Prompt != nil && *v.Gate.Prompt == "Ship gamma 3.0?"
	})
	if err := shared.Gate(ctx, id, "approved", "operator", nil); err != nil {
		t.Fatal(err)
	}
	x.waitStatus(id, "completed")
	got := x.events(id)
	for _, want := range []string{"work progress agent:builder", "work stage_completed agent:builder done", "approve gate_resolved operator approved"} {
		if !slices.Contains(got, want) {
			t.Errorf("run %s's log %q lacks %q", id, got, want)
		}
	}
	for _, want := range []string{"call=progress agent=builder", "call=complete agent=builder outcome=done", "call=gate run=" + id + " actor=operator outcome=approved"} {
		if l := x.logs.lines(want); len(l) != 1 {
			t.Errorf("serve logged %q %d times:\n%s", want, len(l), x.logs)
		}
	}
	x.noTurn()
	if err := x.stop(); err != nil {
		t.Fatalf("Run returned %v", err)
	}
	if _, err := os.Lstat(sharedSock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the shared socket outlived serve: %v", err)
	}
}
