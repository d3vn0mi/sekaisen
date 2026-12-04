package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// pgImage is the image the PostgreSQL tests run against, as the store
// package pins it.
const pgImage = "postgres:19-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f"

// The container is started by the first test that needs it and stopped
// once every test has run.
var (
	pgOnce      sync.Once
	pgSkip      string // why PostgreSQL is not available; empty when it is
	pgAdminCfg  *pgxpool.Config
	pgAdmin     *pgxpool.Pool
	pgContainer *postgres.PostgresContainer
)

func TestMain(m *testing.M) {
	code := m.Run()
	stopPostgres()
	os.Exit(code)
}

func startPostgres(ctx context.Context) string {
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
		image = pgImage
	}
	pgContainer, err = postgres.Run(ctx, image, postgres.BasicWaitStrategies())
	if err != nil {
		return "start " + image + ": " + err.Error()
	}
	conn, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "connection string: " + err.Error()
	}
	if pgAdminCfg, err = pgxpool.ParseConfig(conn); err != nil {
		return "parse connection string: " + err.Error()
	}
	if pgAdmin, err = pgxpool.NewWithConfig(ctx, pgAdminCfg); err != nil {
		return "connect: " + err.Error()
	}
	return ""
}

func stopPostgres() {
	if pgAdmin != nil {
		pgAdmin.Close()
	}
	if pgContainer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := testcontainers.TerminateContainer(pgContainer, testcontainers.StopContext(ctx)); err != nil {
			fmt.Fprintln(os.Stderr, "terminate container:", err)
		}
	}
}

// pg is the administrator's pool on the test container. Without Docker the
// test is skipped, or fails when SEKAISEN_PG_REQUIRED=1.
func pg(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pgOnce.Do(func() { pgSkip = startPostgres(context.Background()) })
	if pgSkip != "" {
		if os.Getenv("SEKAISEN_PG_REQUIRED") == "1" {
			t.Fatal("SEKAISEN_PG_REQUIRED=1 and PostgreSQL is not available: " + pgSkip)
		}
		t.Skip(pgSkip)
	}
	return pgAdmin
}

// randomName is prefix and 16 hex digits. No prefix may be r_ or s_, which
// the id numbering reads as run and stage ids.
func randomName(t *testing.T, prefix string) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return prefix + hex.EncodeToString(b)
}

// pgRig is the store scenario played by a dispatching engine on one schema,
// its control-character variant on another, and a role that may only read
// them, which logs in through a passfile.
type pgRig struct {
	fx, control  storeFixture
	main, ctrl   string // the two schemas
	owner        string // the role that owns them
	role         string // the reader
	password     string // the reader's
	passfile     string
	host, port   string
	databaseName string
}

func newPGRig(t *testing.T) *pgRig {
	t.Helper()
	admin := pg(t)
	ctx := context.Background()
	cc := pgAdminCfg.ConnConfig
	r := &pgRig{
		main: randomName(t, "t_"), ctrl: randomName(t, "t_"), owner: cc.User,
		role: randomName(t, "reader_"), password: randomName(t, "pw"),
		host: cc.Host, port: fmt.Sprint(cc.Port), databaseName: cc.Database,
	}
	qr := pgx.Identifier{r.role}.Sanitize()
	t.Cleanup(func() {
		stmts := []string{
			"DROP SCHEMA IF EXISTS " + pgx.Identifier{r.main}.Sanitize() + " CASCADE",
			"DROP SCHEMA IF EXISTS " + pgx.Identifier{r.ctrl}.Sanitize() + " CASCADE",
			"DROP OWNED BY " + qr, "DROP ROLE IF EXISTS " + qr,
		}
		for _, stmt := range stmts {
			if _, err := admin.Exec(context.Background(), stmt); err != nil && !strings.Contains(err.Error(), "does not exist") {
				t.Errorf("%s: %v", stmt, err)
			}
		}
	})
	open := func(schema string) *pgstore.Store {
		st, err := pgstore.Open(ctx, admin, pgstore.Options{Schema: schema, Harness: "fake@test"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}
	r.fx = makeStoreOn(t, open(r.main), fixtureOptions{})
	r.control = makeControlStoreOn(t, open(r.ctrl))

	// The reader: usage of the schemas and SELECT on their tables, nothing
	// more. It is no member of the owner, so --owner names the owner.
	stmts := []string{"CREATE ROLE " + qr + " LOGIN PASSWORD '" + r.password + "'"}
	for _, s := range []string{r.main, r.ctrl} {
		qs := pgx.Identifier{s}.Sanitize()
		stmts = append(stmts, "GRANT USAGE ON SCHEMA "+qs+" TO "+qr, "GRANT SELECT ON ALL TABLES IN SCHEMA "+qs+" TO "+qr)
	}
	for _, stmt := range stmts {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	r.passfile = filepath.Join(t.TempDir(), "pgpass")
	line := fmt.Sprintf("%s:%s:%s:%s:%s\n", r.host, r.port, r.databaseName, r.role, r.password)
	if err := os.WriteFile(r.passfile, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return r
}

// dsn is the reader's connection string, without a password.
func (r *pgRig) dsn() string {
	return fmt.Sprintf("host=%s port=%s dbname=%s user=%s sslmode=disable", r.host, r.port, r.databaseName, r.role)
}

// connections counts the reader's sessions on the server, waiting up to
// five seconds for it to reach zero: a closed pool's backends end shortly
// after the client goes.
func (r *pgRig) connections(t *testing.T) int {
	t.Helper()
	var n int
	for deadline := time.Now().Add(5 * time.Second); ; {
		if err := pgAdmin.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE usename = $1`, r.role).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 || time.Now().After(deadline) {
			return n
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// sekaisenBinary builds cmd/sekaisen into the test's folder, once per test.
func sekaisenBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "sekaisen")
	out, err := exec.Command("go", "build", "-o", bin, "github.com/d3vn0mi/sekaisen/cmd/sekaisen").CombinedOutput() //nolint:gosec // the go tool building this module's command into the test's folder
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// runBinary runs the binary with argv and no environment but env, and
// returns what it printed.
func runBinary(t *testing.T, bin string, env []string, argv []string) goldenCall {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, argv...) //nolint:gosec // the binary this test built, with the test's own arguments
	cmd.Env = env
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return goldenCall{Argv: argv, Code: code, Stdout: out.String(), Stderr: errOut.String()}
}

// noSecret fails when the call printed the connection string or a
// password.
func noSecret(t *testing.T, c goldenCall, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if strings.Contains(c.Stdout, s) || strings.Contains(c.Stderr, s) {
			t.Errorf("%q printed %q:\nstdout %q\nstderr %q", c.Argv, s, c.Stdout, c.Stderr)
		}
	}
}

// The ways a call is run: Main in process with the binary's Options{}, and
// the built binary as a child.
type pgWay struct {
	name string
	run  func(t *testing.T, env, argv []string) goldenCall
}

func pgWays(t *testing.T) []pgWay {
	t.Helper()
	bin := sekaisenBinary(t)
	return []pgWay{
		{"in process", func(t *testing.T, env, argv []string) goldenCall {
			t.Helper()
			for _, kv := range env {
				k, v, _ := strings.Cut(kv, "=")
				t.Setenv(k, v)
			}
			return runCLI(t, argv, Options{})
		}},
		{"the binary", func(t *testing.T, env, argv []string) goldenCall {
			t.Helper()
			return runBinary(t, bin, env, argv)
		}},
	}
}

// TestPostgresEndToEnd: runs and status, with the default opener, read the
// schemas a dispatching engine wrote, as a role that may only read them, and
// print what the reference printed on its store, call for call. No output
// holds the connection string or the password, and no connection is left
// open.
func TestPostgresEndToEnd(t *testing.T) {
	r := newPGRig(t)
	ways := pgWays(t)
	toRoot(t)
	for _, w := range ways {
		t.Run(w.name, func(t *testing.T) {
			env := []string{"PGPASSFILE=" + r.passfile}
			caller := func(schema string) storeCaller {
				return storeCaller{dsn: r.dsn(), extra: []string{"--schema", schema, "--owner", r.owner}, run: func(t *testing.T, argv []string) goldenCall {
					t.Helper()
					c := w.run(t, env, argv)
					noSecret(t, c, r.dsn(), r.password)
					return c
				}}
			}
			seen := map[string]bool{}
			if n := replayStoreWith(t, r.fx, caller(r.main), seen, "store/runs.json", "store/status.json"); n != 7+9 {
				t.Errorf("compared %d calls on the scenario's schema, want %d", n, 7+9)
			}
			if n := replayStoreWith(t, r.control, caller(r.ctrl), seen, "store/control-chars.json"); n != 4 {
				t.Errorf("compared %d calls on the control-character schema, want 4", n)
			}
			checkDifferencesSeen(t, "store/", seen)
			if n := r.connections(t); n != 0 {
				t.Errorf("%d connections of the reader left open", n)
			}
		})
	}
	// PGPASSWORD is an operator's choice the command allows.
	t.Run("PGPASSWORD", func(t *testing.T) {
		for _, w := range ways {
			c := w.run(t, []string{"PGPASSWORD=" + r.password, "PGPASSFILE=" + filepath.Join(t.TempDir(), "none")},
				[]string{"runs", "--store", r.dsn(), "--schema", r.main, "--owner", r.owner, "--limit", "1"})
			if c.Code != 0 || strings.Count(c.Stdout, "\n") != 1 || c.Stderr != "" {
				t.Errorf("%s: %+v", w.name, c)
			}
			noSecret(t, c, r.dsn(), r.password)
		}
	})
}

// TestPostgresRefusals: every way the default opener cannot read the store
// is `<schema>: error store …`, exit 1, and a password in --store is a usage
// error, exit 2; none prints the connection string or a password, and none
// leaves a connection open. A connect error may name the host, the user and
// the database.
func TestPostgresRefusals(t *testing.T) {
	r := newPGRig(t)
	ways := pgWays(t)
	dsn := r.dsn()
	closedPort := fmt.Sprintf("host=127.0.0.1 port=%d dbname=%s user=%s sslmode=disable connect_timeout=5", closedPortNumber(t), r.databaseName, r.role)
	withPassword := dsn + " password=" + r.password
	poolKey := dsn + " pool_max_conns=abc"
	withSSLPassword := dsn + " sslkey=/k sslcert=/c sslpassword=" + r.password
	missing := randomName(t, "t_")
	for _, c := range []struct {
		name   string
		argv   []string
		code   int
		stderr string // the start of stderr; for exit 2, all of it
	}{
		{"a closed port", []string{"runs", "--store", closedPort, "--schema", r.main, "--owner", r.owner}, 1,
			r.main + ": error store pgstore: inspect: begin: "},
		{"a schema that does not exist", []string{"status", "r_1", "--store", dsn, "--schema", missing, "--owner", r.owner}, 1,
			missing + ": error store pgstore: "},
		{"another owner", []string{"runs", "--store", dsn, "--schema", r.main, "--owner", "someone_else"}, 1,
			r.main + ": error store pgstore: "},
		{"no owner, the reader no member of it", []string{"status", r.fx.done, "--store", dsn, "--schema", r.main}, 1,
			r.main + ": error store pgstore: "},
		{"the default schema, absent", []string{"runs", "--store", dsn, "--owner", r.owner}, 1,
			"sekaisen: error store pgstore: "},
		{"a password in --store", []string{"runs", "--store", withPassword, "--schema", r.main, "--owner", r.owner}, 2,
			refusedStoreLine + "\nusage: " + runsUsage + "\n"},
		{"a password in a URL", []string{"status", r.fx.done, "--store", "postgres://" + r.role + ":" + r.password + "@" + r.host + ":" + r.port + "/" + r.databaseName, "--schema", r.main}, 2,
			refusedStoreLine + "\nusage: " + statusUsage + "\n"},
		{"a client key's passphrase in --store", []string{"runs", "--store", withSSLPassword, "--schema", r.main, "--owner", r.owner}, 2,
			refusedStoreLine + "\nusage: " + runsUsage + "\n"},
		{"a client key's passphrase in a URL", []string{"status", r.fx.done, "--store", "postgres://" + r.role + "@" + r.host + ":" + r.port + "/" + r.databaseName + "?sslpassword=" + r.password, "--schema", r.main}, 2,
			refusedStoreLine + "\nusage: " + statusUsage + "\n"},
		{"a key the pool cannot read", []string{"runs", "--store", poolKey, "--schema", r.main, "--owner", r.owner}, 1,
			r.main + ": error store the connection string cannot be read\n"},
		{"an unterminated quote", []string{"status", r.fx.done, "--store", dsn + " options='", "--schema", r.main}, 1,
			r.main + ": error store the connection string cannot be read\n"},
	} {
		for _, w := range ways {
			got := w.run(t, []string{"PGPASSFILE=" + r.passfile}, c.argv)
			full := c.code == 2 || strings.HasSuffix(c.stderr, "\n")
			okErr := got.Stderr == c.stderr || (!full && strings.HasPrefix(got.Stderr, c.stderr) && strings.Count(got.Stderr, "\n") == 1 && strings.HasSuffix(got.Stderr, "\n"))
			if got.Code != c.code || got.Stdout != "" || !okErr {
				t.Errorf("%s, %s: got %d\nstdout %q\nstderr %q\nwant %d, stderr %q", c.name, w.name, got.Code, got.Stdout, got.Stderr, c.code, c.stderr)
			}
			noSecret(t, got, c.argv[slices.Index(c.argv, "--store")+1], dsn, closedPort, r.password)
			if c.code == 2 {
				// No part of the string: none of its words.
				for _, word := range strings.Fields(withPassword) {
					noSecret(t, got, word)
				}
				for _, word := range strings.Fields(withSSLPassword) {
					noSecret(t, got, word)
				}
			}
		}
	}
	if n := r.connections(t); n != 0 {
		t.Errorf("%d connections of the reader left open", n)
	}
}

// closedPortNumber is a local TCP port nothing listens on.
func closedPortNumber(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// The default opener's pool holds one connection; a string the pool's
// parser refuses comes back as the parser's error, which openError words.
func TestPoolConfig(t *testing.T) {
	cfg, err := poolConfig("host=/nonexistent dbname=demo")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxConns != 1 || cfg.MinConns != 0 {
		t.Errorf("MaxConns %d, MinConns %d", cfg.MaxConns, cfg.MinConns)
	}
	_, err = poolConfig("host=/nonexistent pool_max_conns=abc")
	var pe *pgconn.ParseConfigError
	if !errors.As(err, &pe) {
		t.Errorf("a key the pool cannot read: %v", err)
	}
}

// Without Docker: the default opener refuses a string the pool cannot read
// in fixed words, and reports a closed port as a store error naming no part
// of the string.
func TestDefaultOpener(t *testing.T) {
	const poolKey = "host=/nonexistent dbname=demo user=reader pool_max_conns=abc"
	r := cliWith(t, Options{}, "runs", "--store", poolKey)
	if r.code != 1 || r.out != "" || r.err != "sekaisen: error store the connection string cannot be read\n" {
		t.Errorf("a key the pool cannot read: %+v", r)
	}
	closed := fmt.Sprintf("host=127.0.0.1 port=%d dbname=demo user=reader sslmode=disable connect_timeout=5", closedPortNumber(t))
	r = cliWith(t, Options{}, "status", "r_1", "--store", closed, "--schema", "demo")
	if r.code != 1 || r.out != "" || !strings.HasPrefix(r.err, "demo: error store pgstore: inspect: begin: ") || strings.Contains(r.err, closed) {
		t.Errorf("a closed port: %+v", r)
	}
}

// Connecting is bounded: a server that accepts and never answers ends the
// open when openTimeout runs out.
func TestDefaultOpenerTimesOut(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var held []net.Conn
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close() // ends the accept loop
		<-done
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			_ = c.Close() // the test's own end of a held connection
		}
	})
	saved := openTimeout
	openTimeout = 300 * time.Millisecond
	t.Cleanup(func() { openTimeout = saved })

	dsn := fmt.Sprintf("host=127.0.0.1 port=%d dbname=demo user=reader sslmode=disable", l.Addr().(*net.TCPAddr).Port)
	got := make(chan result, 1)
	go func() {
		var out, errOut bytes.Buffer
		code := Main(context.Background(), []string{"runs", "--store", dsn}, IO{Out: &out, Err: &errOut}, Options{})
		got <- result{code, out.String(), errOut.String()}
	}()
	var r result
	select {
	case r = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the open is still waiting after 10 s")
	}
	if r.code != 1 || r.out != "" || !strings.HasPrefix(r.err, "sekaisen: error store pgstore: inspect: begin: ") || strings.Contains(r.err, dsn) {
		t.Errorf("got %+v", r)
	}
}
