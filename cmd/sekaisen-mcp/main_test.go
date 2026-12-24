package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// The image the store tests run against, as the store package pins it.
const defaultImage = "postgres:19-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f"

var (
	// skipReason is why the PostgreSQL tests cannot run; empty when they can.
	skipReason string
	adminCfg   *pgxpool.Config
	adminPool  *pgxpool.Pool
	container  *postgres.PostgresContainer
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	ctx := context.Background()
	if reason := startContainer(ctx); reason != "" {
		if os.Getenv("SEKAISEN_PG_REQUIRED") == "1" {
			fmt.Fprintln(os.Stderr, "SEKAISEN_PG_REQUIRED=1 and PostgreSQL is not available:", reason)
			stopContainer(ctx)
			return 1
		}
		skipReason = reason
	}
	code := m.Run()
	stopContainer(ctx)
	return code
}

func startContainer(ctx context.Context) string {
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
	container, err = postgres.Run(ctx, image, postgres.BasicWaitStrategies())
	if err != nil {
		return "start " + image + ": " + err.Error()
	}
	conn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "connection string: " + err.Error()
	}
	if adminCfg, err = pgxpool.ParseConfig(conn); err != nil {
		return "parse connection string: " + err.Error()
	}
	if adminPool, err = pgxpool.NewWithConfig(ctx, adminCfg); err != nil {
		return "connect: " + err.Error()
	}
	return ""
}

func stopContainer(ctx context.Context) {
	if adminPool != nil {
		adminPool.Close()
	}
	if container != nil {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := testcontainers.TerminateContainer(container, testcontainers.StopContext(stopCtx)); err != nil {
			fmt.Fprintln(os.Stderr, "terminate container:", err)
		}
	}
}

func pg(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if skipReason != "" {
		t.Skip(skipReason)
	}
	return adminPool
}

func randomName(t *testing.T, prefix string) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return prefix + hex.EncodeToString(b)
}

// --- flags --------------------------------------------------------------------------

func runCmd(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var errw bytes.Buffer
	code := run(context.Background(), args, strings.NewReader(""), io.Discard, &errw)
	return code, errw.String()
}

func TestBadFlags(t *testing.T) {
	full := []string{"--store", "host=/nowhere", "--schema", "s", "--harness", "h", "--owner", "o"}
	for _, args := range [][]string{
		nil,
		{"--bogus"},
		append(append([]string(nil), full...), "--token-secret", "x"),
		append(append([]string(nil), full...), "--token-secret-file", "x"),
		append(append([]string(nil), full...), "--definitions", "x"),
		append(append([]string(nil), full...), "extra"),
		full[:6], // no --owner
		{"--store", "host=/nowhere", "--owner", "o", "--harness", "h"},
	} {
		code, errs := runCmd(t, args...)
		if code != 2 || !strings.Contains(errs, usage) {
			t.Errorf("%q: exit %d, %q", args, code, errs)
		}
	}
	if code, errs := runCmd(t, "--help"); code != 0 || !strings.Contains(errs, usage) {
		t.Errorf("--help: exit %d, %q", code, errs)
	}
}

func TestPasswordRefused(t *testing.T) {
	const secret = "s3cr3t-value"
	for _, dsn := range []string{
		"postgres://agent:" + secret + "@db.example.test/app",
		"postgres://agent@db.example.test/app?sslmode=disable&password=" + secret,
		"postgres://agent@db.example.test/app?pass%77ord=" + secret,
		"postgresql://agent@h1,h2/app?password=" + secret,
		"host=db.example.test password=" + secret,
		"host=db.example.test password = '" + secret + " x'",
		"host='a b' dbname=app\tpassword=" + secret,
		"host=db.example.test\vpassword=" + secret + " dbname=app",
		"host=db.example.test\fpassword=" + secret + " dbname=app",
		"\vpassword=" + secret + " host=db.example.test",
		"user=agent password=",
		"host=db.example.test sslkey=/k sslcert=/c sslpassword=" + secret,
		"postgres://agent@db.example.test/app?sslkey=/k&sslpassword=" + secret,
	} {
		code, errs := runCmd(t, "--store", dsn, "--schema", "s", "--harness", "h", "--owner", "o")
		if code != 2 || !strings.Contains(errs, "--store carries a password") {
			t.Errorf("%q: exit %d, %q", dsn, code, errs)
		}
		if strings.Contains(errs, secret) {
			t.Errorf("%q: the error repeats the password: %q", dsn, errs)
		}
	}
}

// A password in the environment is refused before anything is parsed or
// opened, and never repeated.
func TestPGPASSWORDRefused(t *testing.T) {
	const secret = "env-s3cr3t"
	args := []string{"--store", "host=/nowhere user=agent", "--schema", "s", "--harness", "h", "--owner", "o"}
	t.Run("in process", func(t *testing.T) {
		t.Setenv("PGPASSWORD", secret)
		code, errs := runCmd(t, args...)
		if code != 2 || !strings.Contains(errs, "PGPASSWORD is set") || strings.Contains(errs, secret) {
			t.Fatalf("exit %d, %q", code, errs)
		}
	})
	t.Run("the binary", func(t *testing.T) {
		bin := build(t)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // the binary this test built, with the test's own arguments
		cmd.Env = []string{"PGPASSWORD=" + secret}
		var out, errw bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errw
		err := cmd.Run()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 2 || out.Len() != 0 {
			t.Fatalf("exit %v, stdout %q", err, out.String())
		}
		if !strings.Contains(errw.String(), "PGPASSWORD is set") || strings.Contains(errw.String(), secret) {
			t.Fatalf("stderr %q", errw.String())
		}
	})
}

// A string pgx cannot parse is a bad flag, and is never repeated.
func TestStoreUnreadable(t *testing.T) {
	const secret = "s3cr3t-value"
	for _, dsn := range []string{
		"postgres://a@[::1",
		"postgres://%zz:" + secret + "@x/password",
		"host=x sslmode=" + secret,
		"host='" + secret,
	} {
		code, errs := runCmd(t, "--store", dsn, "--schema", "s", "--harness", "h", "--owner", "o")
		if code != 2 || !strings.Contains(errs, "--store cannot be read as a connection string") || !strings.Contains(errs, usage) || strings.Contains(errs, secret) {
			t.Errorf("%q: exit %d, %q", dsn, code, errs)
		}
	}
}

func TestStoreNotOpened(t *testing.T) {
	const secret = "s3cr3t-value"
	for _, dsn := range []string{
		"host=127.0.0.1 port=1 user=a dbname=b connect_timeout=2 sslmode=disable",
	} {
		code, errs := runCmd(t, "--store", dsn, "--schema", "s", "--harness", "h", "--owner", "o")
		if code != 1 || !strings.HasPrefix(errs, "sekaisen-mcp: cannot open the store: ") || strings.Contains(errs, secret) {
			t.Errorf("%q: exit %d, %q", dsn, code, errs)
		}
	}
}

// --- on PostgreSQL ------------------------------------------------------------------

const pipeline = "format: 1\nid: review\nversion: 1\ninputs: { type: object }\nstart: draft\nstages:\n" +
	"  draft:\n    type: agent\n    agent: drafter\n    brief: briefs/draft.md\n" +
	"    outcomes:\n      drafted: { fields: { pr: string }, next: check }\n" +
	"  check:\n    type: agent\n    agent: checker\n    brief: briefs/check.md\n" +
	"    outcomes:\n      approved: { next: done }\n" +
	"  done: { type: end, status: completed }\n"

const harnessName = "fake@test"

type definitions map[string]*format.Loaded

func (d definitions) Current(id string) (*format.Loaded, bool) { l, ok := d[id]; return l, ok }

// rig is a dispatching engine that owns a fresh schema, has started a run
// and sent its first turn, and a role that may only read and write the
// schema's rows, which logs in through a passfile.
type rig struct {
	schema   string
	engine   *engine.Engine
	harness  *fakeharness.Harness
	run      string
	token    string
	role     string
	passfile string
}

// secret is the dispatching engine's token secret.
var secret = bytes.Repeat([]byte{7}, token.MinSecretBytes)

func newRig(t *testing.T) *rig {
	t.Helper()
	admin := pg(t)
	ctx := context.Background()
	r := &rig{schema: randomName(t, "t_"), role: randomName(t, "dml_")}
	qs, qr := pgx.Identifier{r.schema}.Sanitize(), pgx.Identifier{r.role}.Sanitize()
	t.Cleanup(func() {
		for _, stmt := range []string{"DROP SCHEMA IF EXISTS " + qs + " CASCADE", "DROP OWNED BY " + qr, "DROP ROLE IF EXISTS " + qr} {
			if _, err := admin.Exec(context.Background(), stmt); err != nil && !strings.Contains(err.Error(), "does not exist") {
				t.Errorf("%s: %v", stmt, err)
			}
		}
	})
	st, err := pgstore.Open(ctx, admin, pgstore.Options{Schema: r.schema, Harness: harnessName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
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
	r.harness = fakeharness.New()
	r.engine, err = engine.New(engine.Options{Store: st, Harness: r.harness, Definitions: definitions{"review": loaded}, TokenSecret: secret})
	if err != nil {
		t.Fatal(err)
	}
	if r.run, err = r.engine.StartRun(ctx, "review", map[string]any{}, engine.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.engine.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	live := r.live(t)
	// The token is the one the test's secret derives for the attempt, and
	// the one the brief carries.
	r.token = token.Derive(secret, live.IdempotencyKey)
	if calls := r.harness.Calls(); len(calls) != 1 {
		t.Fatalf("%d turns", len(calls))
	} else if inBrief, _ := brief.TokenFromMessage(calls[0].Message); inBrief != r.token {
		t.Fatal("the brief carries another token")
	}

	// The agent-facing role: usage of the schema, SELECT on its tables, and
	// INSERT and UPDATE on the three a completion writes.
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
	cc := adminCfg.ConnConfig
	r.passfile = filepath.Join(t.TempDir(), "pgpass")
	line := fmt.Sprintf("%s:%d:%s:%s:%s\n", cc.Host, cc.Port, cc.Database, r.role, pw)
	if err := os.WriteFile(r.passfile, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) live(t *testing.T) *store.StageRun {
	t.Helper()
	v, err := r.engine.Status(context.Background(), r.run)
	if err != nil {
		t.Fatal(err)
	}
	return v.Live
}

// dsn is the role's connection string: no password, which the passfile
// gives.
func (r *rig) dsn() string {
	cc := adminCfg.ConnConfig
	return fmt.Sprintf("host=%s port=%d dbname=%s user=%s sslmode=disable", cc.Host, cc.Port, cc.Database, r.role)
}

func (r *rig) args(agent string) []string {
	a := []string{"--store", r.dsn(), "--schema", r.schema, "--harness", harnessName, "--owner", adminCfg.ConnConfig.User}
	if agent != "" {
		a = append(a, "--agent", agent)
	}
	return a
}

func lines(msgs ...any) string {
	var b strings.Builder
	for _, m := range msgs {
		j, _ := json.Marshal(m)
		b.Write(j)
		b.WriteByte('\n')
	}
	return b.String()
}

var initialize = map[string]any{"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": map[string]any{
	"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1"},
}}

func completeCall(id int, tok string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{
		"name": "stage_complete", "arguments": map[string]any{"token": tok, "outcome": "drafted", "fields": map[string]any{"pr": "u"}},
	}}
}

type toolAnswer struct {
	ID     int `json:"id"`
	Result struct {
		Content []struct{ Text string } `json:"content"`
		IsError bool                    `json:"isError"`
	} `json:"result"`
}

// answers reads the tools/call answers from the output, the initialize
// answer skipped.
func answers(t *testing.T, out string) []toolAnswer {
	t.Helper()
	var got []toolAnswer
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		var a toolAnswer
		if err := json.Unmarshal(sc.Bytes(), &a); err != nil {
			t.Fatalf("not JSON on stdout: %q", sc.Text())
		}
		if a.ID != 0 {
			got = append(got, a)
		}
	}
	return got
}

// The binary's own code, in process: it attaches as the role and completes.
func TestRunCompletes(t *testing.T) {
	r := newRig(t)
	t.Setenv("PGPASSFILE", r.passfile)
	var out, errw bytes.Buffer
	in := strings.NewReader(lines(initialize, completeCall(1, r.token)))
	if code := run(context.Background(), r.args("drafter"), in, &out, &errw); code != 0 || errw.Len() != 0 {
		t.Fatalf("exit %d, %q", code, errw.String())
	}
	got := answers(t, out.String())
	if len(got) != 1 || got[0].Result.IsError || !strings.HasPrefix(got[0].Result.Content[0].Text, "Recorded outcome drafted.") {
		t.Fatalf("answers %+v", got)
	}
	if live := r.live(t); live == nil || live.Stage != "check" {
		t.Fatalf("live = %+v", live)
	}
}

func TestRunRefusesTheSchema(t *testing.T) {
	r := newRig(t)
	t.Setenv("PGPASSFILE", r.passfile)
	args := r.args("")
	args[7] = "someone_else" // --owner
	var errw bytes.Buffer
	if code := run(context.Background(), args, strings.NewReader(""), io.Discard, &errw); code != 1 ||
		!strings.Contains(errw.String(), "cannot open the store") || !strings.Contains(errw.String(), "someone_else") {
		t.Fatalf("exit %d, %q", code, errw.String())
	}
}

// --- the binary, as a harness runs it ----------------------------------------------

// build builds sekaisen-mcp into the test's own folder.
func build(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "sekaisen-mcp")
	out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput() //nolint:gosec // the go tool building this package into the test's folder
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// child runs the binary over pipes, with no environment but the passfile's
// path, writes input, closes its stdin and returns its exit code, stdout
// and stderr.
func child(t *testing.T, bin string, r *rig, agent, input string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// The context kills a child that outlives it.
	cmd := exec.CommandContext(ctx, bin, r.args(agent)...) //nolint:gosec // the binary this test built, with the test's own arguments
	cmd.Env = []string{"PGPASSFILE=" + r.passfile}
	cmd.Stdin = strings.NewReader(input)
	var out, errw bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errw
	err := cmd.Run()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError) //nolint:errorlint // Run returns the *exec.ExitError itself
		if !ok {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return code, out.String(), errw.String()
}

func TestBinaryEndToEnd(t *testing.T) {
	pg(t)
	bin := build(t)
	for _, c := range []struct {
		name, agent string
	}{
		{"with its agent", "drafter"},
		{"without an agent", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			adapterRun := r.live(t).AdapterRunID
			if c.agent != "" {
				// Another agent's server is refused the stage, and records
				// nothing.
				code, out, errs := child(t, bin, r, "checker", lines(initialize, completeCall(1, r.token)))
				got := answers(t, out)
				if code != 0 || errs != "" || len(got) != 1 || !got[0].Result.IsError {
					t.Fatalf("another agent: exit %d, %q, %+v", code, errs, got)
				}
				if live := r.live(t); live.Stage != "draft" || live.State != store.StateWorking {
					t.Fatalf("after the refusal: %+v", live)
				}
			}
			code, out, errs := child(t, bin, r, c.agent, lines(initialize, completeCall(1, r.token), completeCall(2, r.token)))
			got := answers(t, out)
			if code != 0 || errs != "" || len(got) != 2 {
				t.Fatalf("exit %d, %q, %q", code, errs, out)
			}
			if got[0].Result.IsError || !strings.HasPrefix(got[0].Result.Content[0].Text, "Recorded outcome drafted.") ||
				!strings.HasPrefix(got[1].Result.Content[0].Text, "Already recorded: outcome drafted.") {
				t.Fatalf("answers %+v", got)
			}
			// The dispatching engine sees the completion and goes on.
			r.harness.SetOutcome(adapterRun, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
			if err := r.engine.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			calls := r.harness.Calls()
			if len(calls) != 2 || !strings.Contains(calls[1].Message, "Check the draft") {
				t.Fatalf("%d turns", len(calls))
			}
		})
	}
}

// A binary built for another schema version refuses to start, and leaves
// the schema as it was.
func TestBinaryRefusesAnotherVersion(t *testing.T) {
	r := newRig(t)
	bin := build(t)
	meta := pgx.Identifier{r.schema}.Sanitize() + ".meta"
	if _, err := pg(t).Exec(context.Background(), "UPDATE "+meta+" SET value = '999' WHERE key = 'schema_version'"); err != nil {
		t.Fatal(err)
	}
	code, out, errs := child(t, bin, r, "", lines(initialize))
	if code != 1 || out != "" || !strings.Contains(errs, "written by a newer sekaisen") {
		t.Fatalf("exit %d, %q, %q", code, out, errs)
	}
	var v string
	if err := pg(t).QueryRow(context.Background(), "SELECT value FROM "+meta+" WHERE key = 'schema_version'").Scan(&v); err != nil || v != "999" {
		t.Fatalf("schema_version = %q, %v", v, err)
	}
}

// A closed stdout ends the binary with 0, not a SIGPIPE death, and the call
// whose answer could not be written is the last thing it serves: the one
// after it records nothing.
func TestBinaryClosedStdout(t *testing.T) {
	r := newRig(t)
	bin := build(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, r.args("drafter")...) //nolint:gosec // the binary this test built, with the test's own arguments
	cmd.Env = []string{"PGPASSFILE=" + r.passfile}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = outW
	var errw bytes.Buffer
	cmd.Stderr = &errw
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Nobody reads the output: the first answer meets a broken pipe.
	_ = outW.Close()
	_ = outR.Close()
	if _, err := io.WriteString(in, lines(initialize, completeCall(1, r.token))); err != nil {
		t.Fatal(err)
	}
	_ = in.Close()
	err = cmd.Wait()
	if err != nil || cmd.ProcessState.ExitCode() != 0 {
		t.Fatalf("exit: %v (%s), stderr %q", err, cmd.ProcessState, errw.String())
	}
	if !strings.HasPrefix(errw.String(), "sekaisen-mcp: ") || !strings.Contains(errw.String(), "broken pipe") {
		t.Fatalf("stderr %q", errw.String())
	}
	if live := r.live(t); live.Stage != "draft" || live.State != store.StateWorking {
		t.Fatalf("after the failure: %+v", live)
	}
}

// --- --version ----------------------------------------------------------------------

func TestResolveVersion(t *testing.T) {
	info := func(v string) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) { return &debug.BuildInfo{Main: debug.Module{Version: v}}, true }
	}
	none := func() (*debug.BuildInfo, bool) { return nil, false }
	for _, c := range []struct {
		name, linked string
		read         func() (*debug.BuildInfo, bool)
		want         string
	}{
		{"linked", "v0.0.0-test", info("v0.1.0"), "v0.0.0-test"},
		{"build information", "", info("v0.1.0"), "v0.1.0"},
		{"empty build information version", "", info(""), "(devel)"},
		{"no build information", "", none, "(devel)"},
	} {
		if got := resolveVersion(c.linked, c.read); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// TestBinaryVersion: --version needs none of the required flags, and a
// binary built with a linked version prints it.
func TestBinaryVersion(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "sekaisen-mcp")
	out, err := exec.Command("go", "build", "-ldflags", "-X main.version=v0.0.0-test", "-o", bin, ".").CombinedOutput() //nolint:gosec // the go tool building this package into the test's folder
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for _, argv := range [][]string{{"--version"}, {"--version", "--store", "x"}} {
		got, err := exec.Command(bin, argv...).Output() //nolint:gosec // the binary this test built
		if err != nil || string(got) != "sekaisen-mcp v0.0.0-test\n" {
			t.Errorf("%q: %q, %v", argv, got, err)
		}
	}
}

func TestVersionNotFirst(t *testing.T) {
	if code, _ := runCmd(t, "--store", "x", "--version"); code != 2 {
		t.Errorf("exit %d", code)
	}
}

func TestRunVersion(t *testing.T) {
	var out, errw bytes.Buffer
	code := run(context.Background(), []string{"--version", "--store", "x"}, strings.NewReader(""), &out, &errw)
	if code != 0 || errw.Len() != 0 || !strings.HasPrefix(out.String(), "sekaisen-mcp ") || !strings.HasSuffix(out.String(), "\n") {
		t.Errorf("exit %d, out %q, err %q", code, out.String(), errw.String())
	}
}

// failingWriter refuses every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

// TestVersionWriteFailure: a version line that cannot be written is a
// failure, as it is for sekaisen.
func TestVersionWriteFailure(t *testing.T) {
	code := run(context.Background(), []string{"--version"}, strings.NewReader(""), failingWriter{}, failingWriter{})
	if code != 1 {
		t.Errorf("exit %d", code)
	}
}

// --- operator mode --------------------------------------------------------------------

func TestOperatorBadFlags(t *testing.T) {
	op := []string{"--operator", "--control", "/nowhere/c.sock", "--actor", "ops"}
	with := func(extra ...string) []string { return append(append([]string(nil), op...), extra...) }
	for name, args := range map[string][]string{
		"with --store":    with("--store", "host=/nowhere"),
		"with --schema":   with("--schema", "s"),
		"with --harness":  with("--harness", "h"),
		"with --owner":    with("--owner", "o"),
		"with --agent":    with("--agent", "a"),
		"no --control":    {"--operator", "--actor", "ops"},
		"no --actor":      {"--operator", "--control", "/nowhere/c.sock"},
		"blank --actor":   {"--operator", "--control", "/nowhere/c.sock", "--actor", " "},
		"extra argument":  with("extra"),
		"nothing else":    {"--operator"},
		"--control alone": {"--control", "/nowhere/c.sock"},
		"--actor alone":   {"--actor", "ops"},
		"--read-only alone": {"--read-only", "--store", "host=/nowhere", "--schema", "s", "--harness", "h",
			"--owner", "o"},
	} {
		code, errs := runCmd(t, args...)
		if code != 2 || !strings.Contains(errs, usage) {
			t.Errorf("%s: exit %d, %q", name, code, errs)
		}
	}
}

// operatorRun serves the operator tools over stdin lines and returns the
// replies, one JSON object per line.
func operatorRun(t *testing.T, args []string, lines ...string) []map[string]any {
	t.Helper()
	in := strings.NewReader(strings.Join(lines, "\n") + "\n")
	var out, errw bytes.Buffer
	if code := run(context.Background(), args, in, &out, &errw); code != 0 {
		t.Fatalf("exit %d: %s", code, errw.String())
	}
	var replies []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("reply %q: %v", l, err)
		}
		replies = append(replies, m)
	}
	return replies
}

const (
	initLine = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	readyLn  = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	listLine = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
)

func toolNames(t *testing.T, reply map[string]any) []string {
	t.Helper()
	res, _ := reply["result"].(map[string]any)
	list, _ := res["tools"].([]any)
	var names []string
	for _, it := range list {
		names = append(names, it.(map[string]any)["name"].(string))
	}
	return names
}

func TestOperatorToolsList(t *testing.T) {
	base := []string{"--operator", "--control", "/nowhere/c.sock", "--actor", "ops"}
	got := toolNames(t, operatorRun(t, base, initLine, readyLn, listLine)[1])
	if strings.Join(got, ",") != "gate_resolve,pipeline_cancel,pipeline_list,pipeline_reload,pipeline_start,pipeline_status,turn_answer" { // the SDK lists by name
		t.Errorf("tools = %v", got)
	}
	got = toolNames(t, operatorRun(t, append(base, "--read-only"), initLine, readyLn, listLine)[1])
	if strings.Join(got, ",") != "pipeline_list,pipeline_status" {
		t.Errorf("read-only tools = %v", got)
	}
}

// A call goes to the socket as the --actor, and a refusal of the control API
// is a tool error, not a protocol error.
func TestOperatorCallsTheSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "op")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "c.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var bodies []string
	var mu sync.Mutex
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, r.URL.Path+" "+string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			w.WriteHeader(409)
			_, _ = io.WriteString(w, `{"error":{"kind":"run_ended","message":"run r1 has ended"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"pipelines":[{"id":"demo","version":1,"state":"ready"}]}`)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })

	replies := operatorRun(t, []string{"--operator", "--control", sock, "--actor", "ops"}, initLine, readyLn,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"pipeline_list","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"pipeline_cancel","arguments":{"run_id":"r1","reason":"x"}}}`)
	ok, _ := replies[1]["result"].(map[string]any)
	if ok == nil || ok["isError"] == true || !strings.Contains(fmt.Sprint(ok["content"]), "demo") {
		t.Errorf("list = %v", replies[1])
	}
	if replies[2]["error"] != nil {
		t.Fatalf("a control error was a protocol error: %v", replies[2])
	}
	res, _ := replies[2]["result"].(map[string]any)
	if res["isError"] != true || !strings.Contains(fmt.Sprint(res["content"]), "run_ended: run r1 has ended") {
		t.Errorf("cancel = %v", replies[2])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 || !strings.Contains(bodies[1], `"actor":"ops"`) {
		t.Errorf("socket saw %q", bodies)
	}
}
