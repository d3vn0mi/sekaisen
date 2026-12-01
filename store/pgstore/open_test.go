package pgstore_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

const harnessA = "demo@host-a"

func open(t *testing.T, schema, harness string) *pgstore.Store {
	t.Helper()
	s, err := pgstore.Open(context.Background(), pgPool(t), pgstore.Options{Schema: schema, Harness: harness})
	if err != nil {
		t.Fatalf("Open(%q, %q): %v", schema, harness, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenAppliesSchema(t *testing.T) {
	schema := newSchema(t)
	s := open(t, schema, harnessA)
	if got, want := s.Channel(), schema+"_transitions"; got != want {
		t.Fatalf("Channel = %q, want %q", got, want)
	}
	ctx := context.Background()
	pool := pgPool(t)
	var tables int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema = $1`, schema).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 8 {
		t.Fatalf("%d tables, want 8 (meta, definitions, briefs, runs, stage_runs, transitions, gates, limits)", tables)
	}
	meta := map[string]string{}
	rows, err := pool.Query(ctx, `SELECT key, value FROM `+pgx.Identifier{schema, "meta"}.Sanitize())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		meta[k] = v
	}
	if meta["schema_version"] != "1" || meta["harness"] != harnessA || meta["engine_version"] == "" {
		t.Fatalf("meta = %v", meta)
	}
}

func TestOpenAgain(t *testing.T) {
	schema := newSchema(t)
	first := open(t, schema, harnessA)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// Close leaves the pool alone, so the same schema opens again.
	open(t, schema, harnessA)
}

func TestOpenDefaultSchema(t *testing.T) {
	pool := pgPool(t)
	dropSchemaAtEnd(t, pool, "sekaisen")
	s := open(t, "", harnessA)
	if s.Channel() != "sekaisen_transitions" {
		t.Fatalf("Channel = %q", s.Channel())
	}
}

func TestOpenLongestSchemaNotifies(t *testing.T) {
	pool := pgPool(t)
	schema := randomName(t, strings.Repeat("s", 51-16))
	if len(schema) != 51 {
		t.Fatalf("schema is %d characters", len(schema))
	}
	dropSchemaAtEnd(t, pool, schema)
	s := open(t, schema, harnessA)
	if len(s.Channel()) != 63 {
		t.Fatalf("channel is %d bytes, want 63", len(s.Channel()))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listener, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Release()
	if _, err := listener.Exec(ctx, "LISTEN "+pgx.Identifier{s.Channel()}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	// The largest payload a transition sends: its id, a colon, and a run id
	// of 7,000 bytes.
	payload := "9223372036854775807:" + strings.Repeat("r", 7000)
	if _, err := pool.Exec(ctx, `SELECT pg_notify($1, $2)`, s.Channel(), payload); err != nil {
		t.Fatalf("pg_notify: %v", err)
	}
	n, err := listener.Conn().WaitForNotification(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n.Channel != s.Channel() || n.Payload != payload {
		t.Fatalf("notification on %q with %d bytes", n.Channel, len(n.Payload))
	}
}

func TestOpenRefusesBadNames(t *testing.T) {
	pool := pgPool(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		schema  string
		harness string
	}{
		{"schema of 52 characters", strings.Repeat("a", 52), harnessA},
		{"schema with capitals", "Sekaisen", harnessA},
		{"schema starting with a digit", "1abc", harnessA},
		{"schema with a hyphen", "a-b", harnessA},
		{"schema with a quote", `a"b`, harnessA},
		{"empty harness", "ok_schema", ""},
		{"harness of 65 characters", "ok_schema", strings.Repeat("h", 65)},
		{"harness with a space", "ok_schema", "demo host"},
		{"harness with a slash", "ok_schema", "demo/host"},
		{"harness with a newline", "ok_schema", "demo\nhost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if s, err := pgstore.Open(ctx, pool, pgstore.Options{Schema: tc.schema, Harness: tc.harness}); err == nil {
				_ = s.Close()
				t.Fatal("Open succeeded")
			}
		})
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'ok_schema')`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("a refused Open created a schema")
	}
}

func TestOpenAcceptsLongestHarness(t *testing.T) {
	open(t, newSchema(t), strings.Repeat("h", 63)+"@")
}

func TestOpenNeedsPool(t *testing.T) {
	if _, err := pgstore.Open(context.Background(), nil, pgstore.Options{Harness: harnessA}); err == nil {
		t.Fatal("Open succeeded without a pool")
	}
}

func TestOpenConcurrent(t *testing.T) {
	pool := pgPool(t)
	schema := newSchema(t)
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := pgstore.Open(context.Background(), pool, pgstore.Options{Schema: schema, Harness: harnessA})
			if err == nil {
				err = s.Close()
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("Open %d: %v", i, err)
		}
	}
	// Applying the file twice would fail on the second CREATE TABLE, so all
	// eight succeeding means it ran once; the record agrees.
	var version string
	if err := pool.QueryRow(context.Background(), `SELECT value FROM `+pgx.Identifier{schema, "meta"}.Sanitize()+` WHERE key = 'schema_version'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != "1" {
		t.Fatalf("schema_version = %s", version)
	}
}

func TestOpenRefusesNewerSchema(t *testing.T) {
	pool := pgPool(t)
	schema := newSchema(t)
	open(t, schema, harnessA)
	if _, err := pool.Exec(context.Background(), `UPDATE `+pgx.Identifier{schema, "meta"}.Sanitize()+` SET value = '2' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	_, err := pgstore.Open(context.Background(), pool, pgstore.Options{Schema: schema, Harness: harnessA})
	if err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("Open = %v, want a refusal naming a newer sekaisen", err)
	}
	var version string
	if err := pool.QueryRow(context.Background(), `SELECT value FROM `+pgx.Identifier{schema, "meta"}.Sanitize()+` WHERE key = 'schema_version'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != "2" {
		t.Fatalf("the refused Open changed schema_version to %s", version)
	}
}

func TestOpenRefusesOtherHarness(t *testing.T) {
	schema := newSchema(t)
	open(t, schema, harnessA)
	_, err := pgstore.Open(context.Background(), pgPool(t), pgstore.Options{Schema: schema, Harness: "demo@host-b"})
	if err == nil {
		t.Fatal("Open with another harness succeeded")
	}
	for _, name := range []string{harnessA, "demo@host-b"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %q", err, name)
		}
	}
}

func TestOpenRefusesSQLASCII(t *testing.T) {
	pool := newDatabase(t, "SQL_ASCII")
	_, err := pgstore.Open(context.Background(), pool, pgstore.Options{Harness: harnessA})
	if err == nil || !strings.Contains(err.Error(), "SQL_ASCII") {
		t.Fatalf("Open = %v, want a refusal naming SQL_ASCII", err)
	}
}

func TestOpenAcceptsUTF8Database(t *testing.T) {
	pool := newDatabase(t, "UTF8")
	s, err := pgstore.Open(context.Background(), pool, pgstore.Options{Harness: harnessA})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
}

func TestOpenCanceled(t *testing.T) {
	pool := pgPool(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s, err := pgstore.Open(ctx, pool, pgstore.Options{Schema: newSchema(t), Harness: harnessA}); err == nil {
		_ = s.Close()
		t.Fatal("Open with a done context succeeded")
	}
}

func TestOpenClosedPool(t *testing.T) {
	admin := pgPool(t)
	pool, err := pgxpool.NewWithConfig(context.Background(), admin.Config())
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	if s, err := pgstore.Open(context.Background(), pool, pgstore.Options{Schema: newSchema(t), Harness: harnessA}); err == nil {
		_ = s.Close()
		t.Fatal("Open on a closed pool succeeded")
	}
}

func TestOpenRefusesUnreadableVersion(t *testing.T) {
	pool := pgPool(t)
	schema := newSchema(t)
	open(t, schema, harnessA)
	if _, err := pool.Exec(context.Background(), `UPDATE `+pgx.Identifier{schema, "meta"}.Sanitize()+` SET value = 'two' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	if s, err := pgstore.Open(context.Background(), pool, pgstore.Options{Schema: schema, Harness: harnessA}); err == nil {
		_ = s.Close()
		t.Fatal("Open succeeded with a version that is not a number")
	}
}

// A role that may connect but not create a schema gets an error naming what
// failed, and nothing is left behind.
func TestOpenWithoutPrivileges(t *testing.T) {
	admin := pgPool(t)
	ctx := context.Background()
	role := randomName(t, "r_")
	quotedRole := pgx.Identifier{role}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE ROLE "+quotedRole+" LOGIN PASSWORD 'pw'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP ROLE IF EXISTS "+quotedRole); err != nil {
			t.Errorf("drop role: %v", err)
		}
	})
	// PostgreSQL 15 withdrew CREATE on public from everyone, so a new role
	// cannot create a schema in the database.
	cfg := admin.Config()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = role, "pw"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	schema := newSchema(t)
	_, err = pgstore.Open(ctx, pool, pgstore.Options{Schema: schema, Harness: harnessA})
	if err == nil || !strings.Contains(err.Error(), "create schema") {
		t.Fatalf("Open = %v, want a refusal naming create schema", err)
	}
}
