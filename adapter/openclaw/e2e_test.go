package openclaw_test

// End to end: the engine on PostgreSQL drives the fake gateway through the
// adapter, and each turn completes through the built sekaisen-mcp, as an
// agent would call it. The host calls Resettle on every reconnect, as an
// out-of-process host must. This is a test of its own package, so the
// adapter itself never imports the engine.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/d3vn0mi/sekaisen/adapter/openclaw"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// The image the store tests run against, as the store package pins it.
const defaultImage = "postgres:19-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f"

const (
	harnessName = "openclaw@e2e"
	// callTimeout bounds every harness call; the reservation lease is
	// three of them.
	callTimeout    = time.Second
	requestTimeout = 400 * time.Millisecond
	waitAtMost     = 60 * time.Second
	pollEvery      = 20 * time.Millisecond
)

// pg is the PostgreSQL the end-to-end tests share, started by the first
// that needs it and stopped by TestMain.
var pg struct {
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
	stopPG()
	os.Exit(code)
}

func stopPG() {
	if pg.pool != nil {
		pg.pool.Close()
	}
	if pg.container != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := testcontainers.TerminateContainer(pg.container, testcontainers.StopContext(ctx)); err != nil {
			fmt.Fprintln(os.Stderr, "terminate container:", err)
		}
	}
	if pg.binDir != "" {
		_ = os.RemoveAll(pg.binDir) // the built binary only
	}
}

func startPG() string {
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
		image = defaultImage
	}
	if pg.container, err = postgres.Run(ctx, image, postgres.BasicWaitStrategies()); err != nil {
		return "start " + image + ": " + err.Error()
	}
	conn, err := pg.container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "connection string: " + err.Error()
	}
	if pg.cfg, err = pgxpool.ParseConfig(conn); err != nil {
		return "parse connection string: " + err.Error()
	}
	if pg.pool, err = pgxpool.NewWithConfig(ctx, pg.cfg); err != nil {
		return "connect: " + err.Error()
	}
	return ""
}

// needPG returns the shared pool and the built sekaisen-mcp, skipping the
// test when PostgreSQL cannot run, unless SEKAISEN_PG_REQUIRED=1.
func needPG(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	pg.once.Do(func() {
		if pg.skip = startPG(); pg.skip != "" {
			return
		}
		dir, err := os.MkdirTemp("", "sekaisen-mcp-e2e-")
		if err != nil {
			pg.buildErr = err.Error()
			return
		}
		pg.binDir, pg.bin = dir, filepath.Join(dir, "sekaisen-mcp")
		out, err := exec.Command("go", "build", "-o", pg.bin, "github.com/d3vn0mi/sekaisen/cmd/sekaisen-mcp").CombinedOutput() //nolint:gosec // the go tool building this module's binary into the test's folder
		if err != nil {
			pg.buildErr = fmt.Sprintf("go build: %v\n%s", err, out)
		}
	})
	if pg.skip != "" {
		if os.Getenv("SEKAISEN_PG_REQUIRED") == "1" {
			t.Fatalf("SEKAISEN_PG_REQUIRED=1 and PostgreSQL is not available: %s", pg.skip)
		}
		t.Skip(pg.skip)
	}
	if pg.buildErr != "" {
		t.Fatal(pg.buildErr)
	}
	return pg.pool, pg.bin
}

func randomName(t *testing.T, prefix string) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return prefix + hex.EncodeToString(b)
}

type definitions map[string]*format.Loaded

func (d definitions) Current(id string) (*format.Loaded, bool) { l, ok := d[id]; return l, ok }

// e2e is one engine on a fresh schema driving a fake gateway, with the
// host's loop calling Resettle on each reconnect.
type e2e struct {
	t        *testing.T
	ledger   *openclaw.FakeLedger
	adapter  *openclaw.Adapter
	engine   *engine.Engine
	store    store.Store
	bin      string
	schema   string
	role     string
	passfile string
	run      string

	mu        sync.Mutex
	errs      []string
	resettles int

	turns sync.WaitGroup // sekaisen-mcp children
}

// secret is the engine's token secret.
var secret = bytes.Repeat([]byte{7}, 32)

func newE2E(t *testing.T) *e2e {
	t.Helper()
	admin, bin := needPG(t)
	ctx := context.Background()
	x := &e2e{t: t, bin: bin, schema: randomName(t, "e2e_"), role: randomName(t, "dml_")}
	qs, qr := pgx.Identifier{x.schema}.Sanitize(), pgx.Identifier{x.role}.Sanitize()
	t.Cleanup(func() {
		for _, stmt := range []string{"DROP SCHEMA IF EXISTS " + qs + " CASCADE", "DROP OWNED BY " + qr, "DROP ROLE IF EXISTS " + qr} {
			if _, err := admin.Exec(context.Background(), stmt); err != nil && !strings.Contains(err.Error(), "does not exist") {
				t.Errorf("%s: %v", stmt, err)
			}
		}
	})
	st, err := pgstore.Open(ctx, admin, pgstore.Options{Schema: x.schema, Harness: harnessName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	x.store = st

	// The agent-facing role sekaisen-mcp attaches as: usage of the schema,
	// SELECT on its tables, INSERT and UPDATE on the three a completion
	// writes, and its password in a passfile.
	pw := randomName(t, "pw")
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
	cc := pg.cfg.ConnConfig
	x.passfile = filepath.Join(t.TempDir(), "pgpass")
	if err := os.WriteFile(x.passfile, fmt.Appendf(nil, "%s:%d:%s:%s:%s\n", cc.Host, cc.Port, cc.Database, x.role, pw), 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := format.Load(filepath.Join("..", "..", "conformance", "cases", "happy", "pipeline.yaml"))
	if err != nil || len(loaded.Problems) > 0 {
		t.Fatalf("load the happy pipeline: %v %q", err, loaded.Problems)
	}
	reg := host.NewRegistry()
	if err := reg.RegisterCheck("demo.ready", func(context.Context, host.StageCtx) (string, error) { return "ready", nil }); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterAction("demo.notify", func(context.Context, host.StageCtx, string) error { return nil }); err != nil {
		t.Fatal(err)
	}

	x.ledger = openclaw.NewFakeLedger(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gateway-token"), []byte("OPENCLAW_GATEWAY_TOKEN="+x.ledger.SharedToken()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	x.adapter, err = openclaw.New(openclaw.Options{
		URL: x.ledger.URL(), Identity: filepath.Join(dir, "identity.json"), DeviceToken: filepath.Join(dir, "device-token.json"),
		BootstrapToken: filepath.Join(dir, "gateway-token"), Agents: []string{"drafter", "publisher"},
		RequestTimeout: requestTimeout, OnError: x.report,
	})
	if err != nil {
		t.Fatal(err)
	}
	openclaw.SetBackoff(x.adapter, 20*time.Millisecond, 100*time.Millisecond)
	x.engine, err = engine.New(engine.Options{
		Store: st, Harness: x.adapter, Registry: reg, Definitions: definitions{"happy": loaded},
		TokenSecret: secret, CallTimeout: callTimeout, TickInterval: 50 * time.Millisecond, OnError: x.report,
	})
	if err != nil {
		t.Fatal(err)
	}
	x.ledger.OnAgent(x.complete)
	return x
}

func (x *e2e) report(msg string, err error) {
	if err != nil {
		msg += ": " + err.Error()
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.errs = append(x.errs, msg)
}

// start runs the adapter, the engine and the host's loop until the test
// ends, and starts a run of the happy pipeline. Every child and goroutine
// is gone when the test's cleanup returns.
func (x *e2e) start() {
	t := x.t
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := x.adapter.Run(ctx); err != nil {
			t.Errorf("adapter: %v", err)
		}
	})
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-x.adapter.Reconnected():
				if err := x.engine.Resettle(ctx); err != nil && ctx.Err() == nil {
					t.Errorf("resettle: %v", err)
				}
				x.mu.Lock()
				x.resettles++
				x.mu.Unlock()
			}
		}
	})
	var err error
	if x.run, err = x.engine.StartRun(ctx, "happy", map[string]any{"topic": "release"}, engine.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	wg.Go(func() {
		if err := x.engine.Run(ctx); err != nil {
			t.Errorf("engine: %v", err)
		}
	})
	wg.Go(func() { x.answerGate(ctx) })
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		x.turns.Wait()
		if t.Failed() {
			x.mu.Lock()
			t.Logf("engine and adapter reports:\n%s", strings.Join(x.errs, "\n"))
			x.mu.Unlock()
		}
	})
}

// answerGate approves the review gate once it opens.
func (x *e2e) answerGate(ctx context.Context) {
	for ctx.Err() == nil {
		v, err := x.engine.Status(ctx, x.run)
		if err == nil && v.Gate != nil && v.Live != nil && v.Live.Stage == "review" {
			if err := x.engine.ResolveGate(ctx, engine.GateAnswer{StageRunID: v.Live.ID, Outcome: "approve", By: "operator"}); err != nil && ctx.Err() == nil {
				x.t.Errorf("resolve the gate: %v", err)
			}
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(pollEvery):
		}
	}
}

// complete is the default turn: the gateway accepts it, the agent calls
// stage_complete through sekaisen-mcp, and the turn ends ok.
func (x *e2e) complete(r *openclaw.AgentReq) {
	r.Accept()
	x.finishTurn(*r)
}

// finishTurn completes an accepted turn in the background, as its agent
// does: stage_complete through sekaisen-mcp with the token its brief
// carries, then the ledger row ends.
func (x *e2e) finishTurn(r openclaw.AgentReq) {
	x.turns.Go(func() {
		if err := x.callComplete(r); err != nil {
			x.t.Errorf("turn %s: %v", r.Key, err)
			return
		}
		x.ledger.Finish(r.Key, "succeeded", "", "Done.")
	})
}

// outcomes are what each agent of the happy pipeline reports.
var outcomes = map[string]map[string]any{
	"drafter":   {"outcome": "drafted", "fields": map[string]any{"summary": "A short draft."}},
	"publisher": {"outcome": "published", "fields": map[string]any{"url": "notes/release"}},
}

// callComplete runs sekaisen-mcp as the agent's MCP server and calls
// stage_complete once.
func (x *e2e) callComplete(r openclaw.AgentReq) error {
	tok, ok := brief.TokenFromMessage(r.Message)
	if !ok {
		return fmt.Errorf("the brief carries no token")
	}
	args := map[string]any{"token": tok}
	for k, v := range outcomes[r.Agent] {
		args[k] = v
	}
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
	cc := pg.cfg.ConnConfig
	ctx, cancel := context.WithTimeout(context.Background(), waitAtMost)
	defer cancel()
	cmd := exec.CommandContext(ctx, x.bin, "--store", //nolint:gosec // the binary this test built, with the test's own arguments
		fmt.Sprintf("host=%s port=%d dbname=%s user=%s sslmode=disable", cc.Host, cc.Port, cc.Database, x.role),
		"--schema", x.schema, "--harness", harnessName, "--owner", cc.User, "--agent", r.Agent)
	cmd.Env = []string{"PGPASSFILE=" + x.passfile}
	cmd.Stdin = &in
	var out, errw bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errw
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sekaisen-mcp: %w: %s", err, errw.String())
	}
	if !strings.Contains(out.String(), "Recorded outcome "+outcomes[r.Agent]["outcome"].(string)) {
		return fmt.Errorf("sekaisen-mcp answered %s", out.String())
	}
	return nil
}

// waitFor polls cond until it holds.
func (x *e2e) waitFor(what string, cond func() bool) {
	x.t.Helper()
	deadline := time.Now().Add(waitAtMost)
	for !cond() {
		if time.Now().After(deadline) {
			x.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(pollEvery)
	}
}

func (x *e2e) stageRuns() []store.StageRun {
	x.t.Helper()
	var srs []store.StageRun
	err := x.store.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		srs, err = tx.ListStageRuns(ctx, store.StageRunFilter{RunID: x.run, Limit: 100})
		return err
	})
	if err != nil {
		x.t.Fatal(err)
	}
	slices.SortFunc(srs, func(a, b store.StageRun) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return srs
}

// attempt is the stage run of stage's nth attempt, or nil.
func (x *e2e) attempt(stage string, n int) *store.StageRun {
	for _, sr := range x.stageRuns() {
		if sr.Stage == stage && sr.Attempt == n {
			return &sr
		}
	}
	return nil
}

func (x *e2e) completed() bool {
	v, err := x.engine.Status(context.Background(), x.run)
	return err == nil && v.Run.Status == store.RunCompleted
}

// requestsFor counts the agent requests sent for key.
func (x *e2e) requestsFor(key string) int {
	n := 0
	for _, r := range x.ledger.Requests() {
		if r.Key == key {
			n++
		}
	}
	return n
}

// endings are the agent attempts as "stage#attempt state ending".
func (x *e2e) endings() []string {
	var out []string
	for _, sr := range x.stageRuns() {
		if sr.Stage == "draft" || sr.Stage == "publish" {
			out = append(out, fmt.Sprintf("%s#%d %s %s", sr.Stage, sr.Attempt, sr.State, sr.Ending))
		}
	}
	return out
}

func (x *e2e) wantEndings(want ...string) {
	x.t.Helper()
	if got := x.endings(); !slices.Equal(got, want) {
		x.t.Fatalf("agent attempts %q, want %q", got, want)
	}
}

// lostBy is the actor of the transition that ended stage run id lost.
func (x *e2e) lostBy(id string) string {
	x.t.Helper()
	var trs []store.Transition
	err := x.store.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		trs, err = tx.Transitions(ctx, x.run, 500)
		return err
	})
	if err != nil {
		x.t.Fatal(err)
	}
	for _, tr := range trs {
		if tr.StageRunID == id && tr.Event == "lost" {
			return tr.Actor
		}
	}
	for _, tr := range trs {
		if tr.StageRunID == id {
			x.t.Logf("%s %s>%s %s %s %s", tr.Event, tr.From, tr.To, tr.Outcome, tr.Actor, tr.Detail)
		}
	}
	return ""
}

// The conformance happy pipeline completes: each turn is started through
// the gateway and completed through sekaisen-mcp.
func TestOpenClawEndToEndHappy(t *testing.T) {
	x := newE2E(t)
	x.start()
	x.waitFor("the run to complete", x.completed)
	x.wantEndings("draft#1 completed ", "publish#1 completed ")
	if n := len(x.ledger.Requests()); n != 2 {
		t.Fatalf("%d agent requests, want one per turn", n)
	}
}

// A gateway restart mid-turn cuts the turn: the attempt ends lost and the
// retry completes.
func TestOpenClawEndToEndRestartMidTurn(t *testing.T) {
	x := newE2E(t)
	held := make(chan openclaw.AgentReq, 1)
	x.ledger.OnAgent(func(r *openclaw.AgentReq) {
		if r.Agent == "drafter" && len(held) == 0 && x.requestsFor(r.Key) == 1 && strings.HasSuffix(r.Key, ":draft:1") {
			r.Accept()
			held <- *r
			return
		}
		x.complete(r)
	})
	x.start()
	first := <-held
	x.waitFor("the turn to be recorded", func() bool {
		sr := x.attempt("draft", 1)
		return sr != nil && sr.AdapterRunID != ""
	})
	x.ledger.Restart(true)
	x.waitFor("the run to complete", x.completed)
	x.wantEndings("draft#1 failed lost", "draft#2 completed ", "publish#1 completed ")
	if row := x.ledger.Row(first.Key); row == nil || row.Error != "agent run aborted for restart" {
		t.Fatalf("the cut row: %v", row)
	}
	if n := x.requestsFor(first.Key); n != 1 {
		t.Fatalf("the cut key was sent %d times", n)
	}
}

// A gateway restart between the dispatch's first commit and its record:
// the gateway wrote the turn, then cut it, before its acceptance came
// back. The start may have happened, so the reservation keeps its lease;
// the resend finds the cut row and sends nothing; the attempt ends lost
// and the retry completes.
func TestOpenClawEndToEndRestartBeforeRecord(t *testing.T) {
	x := newE2E(t)
	var once sync.Once
	cut := make(chan string, 1)
	x.ledger.OnAgent(func(r *openclaw.AgentReq) {
		hit := false
		once.Do(func() { hit = r.Agent == "drafter" })
		if hit {
			r.Record()
			x.ledger.Restart(true)
			cut <- r.Key
			return
		}
		x.complete(r)
	})
	x.start()
	key := <-cut
	x.waitFor("the ambiguous start to be recorded", func() bool {
		sr := x.attempt("draft", 1)
		return sr != nil && strings.Contains(sr.StartError, "may have started")
	})
	sr := x.attempt("draft", 1)
	if sr.AdapterRunID != "" || !sr.ReservedUntil.After(time.Now()) {
		t.Fatalf("the start should keep its lease: run id %q, reserved until %v", sr.AdapterRunID, sr.ReservedUntil)
	}
	x.waitFor("the run to complete", x.completed)
	x.wantEndings("draft#1 failed lost", "draft#2 completed ", "publish#1 completed ")
	if n := x.requestsFor(key); n != 1 {
		t.Fatalf("the cut key was sent %d times", n)
	}
	if sr := x.attempt("draft", 1); sr.AdapterRunID == "" {
		t.Fatal("the resend did not record the run")
	}
}

// A turn the gateway accepted but never wrote to its ledger reads unknown,
// which a tick leaves to its deadline; after the gateway restarts, the
// host's Resettle ends it lost (past the fresh-turn grace), and the retry
// completes.
func TestOpenClawEndToEndAcceptedWithoutRow(t *testing.T) {
	x := newE2E(t)
	var once sync.Once
	accepted := make(chan string, 1)
	x.ledger.OnAgent(func(r *openclaw.AgentReq) {
		hit := false
		once.Do(func() { hit = r.Agent == "drafter" })
		if hit {
			r.AcceptWithoutRow()
			accepted <- r.Key
			return
		}
		x.complete(r)
	})
	x.start()
	<-accepted
	x.waitFor("the turn to be recorded past the grace", func() bool {
		sr := x.attempt("draft", 1)
		return sr != nil && sr.AdapterRunID != "" && time.Since(sr.DispatchedAt) > 2*callTimeout
	})
	if sr := x.attempt("draft", 1); sr.State != store.StateWorking {
		t.Fatalf("an unknown turn was settled before the restart: %+v", sr)
	}
	x.ledger.Restart(false)
	x.waitFor("the run to complete", x.completed)
	x.wantEndings("draft#1 failed lost", "draft#2 completed ", "publish#1 completed ")
	if by := x.lostBy(x.attempt("draft", 1).ID); by != "engine:reconcile" {
		t.Fatalf("the unknown turn was ended lost by %q, want engine:reconcile", by)
	}
	x.mu.Lock()
	n := x.resettles
	x.mu.Unlock()
	if n == 0 {
		t.Fatal("no Resettle after the reconnect")
	}
}

// A connection that drops after the request and before its acceptance
// keeps the lease: nothing is sent again while it holds; the resend then
// finds the turn the gateway did start, and that one turn completes.
func TestOpenClawEndToEndDropBeforeAcceptance(t *testing.T) {
	x := newE2E(t)
	var once sync.Once
	dropped := make(chan openclaw.AgentReq, 1)
	x.ledger.OnAgent(func(r *openclaw.AgentReq) {
		hit := false
		once.Do(func() { hit = r.Agent == "drafter" })
		if hit {
			r.Record()
			r.Drop()
			dropped <- *r
			return
		}
		x.complete(r)
	})
	x.start()
	r := <-dropped
	x.waitFor("the ambiguous start to be recorded", func() bool {
		sr := x.attempt("draft", 1)
		return sr != nil && strings.Contains(sr.StartError, "may have started")
	})
	sr := x.attempt("draft", 1)
	if sr.AdapterRunID != "" || !sr.ReservedUntil.After(time.Now()) {
		t.Fatalf("the start should keep its lease: run id %q, reserved until %v", sr.AdapterRunID, sr.ReservedUntil)
	}
	lease := sr.ReservedUntil
	for time.Now().Before(lease.Add(-callTimeout / 2)) {
		if n := len(x.ledger.Requests()); n != 1 {
			t.Fatalf("%d agent requests while the lease holds", n)
		}
		time.Sleep(pollEvery)
	}
	x.waitFor("the resend to record the turn", func() bool {
		sr := x.attempt("draft", 1)
		return sr != nil && sr.AdapterRunID != ""
	})
	x.finishTurn(r)
	x.waitFor("the run to complete", x.completed)
	x.wantEndings("draft#1 completed ", "publish#1 completed ")
	if n := x.requestsFor(r.Key); n != 1 {
		t.Fatalf("the key was sent %d times", n)
	}
}
