package pgstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// readerRole creates a login role holding only USAGE on the schema and SELECT
// on its tables, and returns a pool that connects as it, with maxConns
// connections when it is above zero. The role and its grants go when the test
// ends.
func readerRole(t *testing.T, schema string, maxConns int32) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	admin := pgPool(t)
	role := randomName(t, "reader_")
	quoted := pgx.Identifier{role}.Sanitize()
	password := randomName(t, "pw_")
	if _, err := admin.Exec(ctx, "CREATE ROLE "+quoted+" LOGIN PASSWORD '"+password+"'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP OWNED BY "+quoted); err != nil {
			t.Errorf("drop owned by %s: %v", role, err)
		}
		if _, err := admin.Exec(context.Background(), "DROP ROLE "+quoted); err != nil {
			t.Errorf("drop role %s: %v", role, err)
		}
	})
	q := pgx.Identifier{schema}.Sanitize()
	for _, stmt := range []string{
		"GRANT USAGE ON SCHEMA " + q + " TO " + quoted,
		"GRANT SELECT ON ALL TABLES IN SCHEMA " + q + " TO " + quoted,
	} {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	cfg := adminConfig.Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = role, password
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func inspect(pool *pgxpool.Pool, schema, owner string) (*pgstore.Store, error) {
	return pgstore.Inspect(context.Background(), pool, pgstore.Options{Schema: schema, Owner: owner})
}

// writeFailsReadOnly reports whether err is PostgreSQL's read-only
// transaction refusal.
func writeFailsReadOnly(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "25006"
}

// A role that holds only USAGE and SELECT reads a schema a dispatching engine
// opened and is running.
func TestInspectReadsWithSelectOnly(t *testing.T) {
	for _, m := range execModes {
		t.Run(m.name, func(t *testing.T) {
			ctx := testCtx(t)
			schema := newSchema(t)
			owned := open(t, schema, harnessA)
			full := restartEngine(t, owned, fakeharness.New(), loadRestart(t), &reports{}, nil)
			id, err := full.StartRun(ctx, "restart", restartInputs, engine.StartOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := full.Tick(ctx); err != nil {
				t.Fatal(err)
			}

			pool := readerRole(t, schema, 0)
			cfg := pool.Config()
			cfg.ConnConfig.DefaultQueryExecMode = m.mode
			mp, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(mp.Close)
			st, err := inspect(mp, schema, adminRole())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			if st.Channel() != schema+"_transitions" {
				t.Fatalf("Channel = %q", st.Channel())
			}
			want, got := readHistory(t, owned, id), readHistory(t, st, id)
			if got.run.ID != id || got.run.Status != want.run.Status || len(got.srs) != len(want.srs) || len(got.trans) != len(want.trans) {
				t.Fatalf("read %+v, the owner reads %+v", got, want)
			}
			// The engine's own read path works on it.
			c, err := engine.New(engine.Options{Store: st, CompletionOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Status(ctx, id); err != nil {
				t.Fatalf("Status: %v", err)
			}
		})
	}
}

// Every transaction of an inspected store is read-only, even for a role that
// could write: the refusal is the transaction's, not the grants'.
func TestInspectWriteFails(t *testing.T) {
	for _, m := range execModes {
		t.Run(m.name, func(t *testing.T) {
			ctx := testCtx(t)
			schema := newSchema(t)
			open(t, schema, harnessA)
			for name, pool := range map[string]*pgxpool.Pool{
				"a role that can write": poolInMode(t, m.mode),
				"a reader":              inMode(t, readerRole(t, schema, 0), m.mode),
			} {
				st, err := inspect(pool, schema, adminRole())
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				err = st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
					_, err := tx.AppendTransition(ctx, store.Transition{RunID: "r1", To: "working", Event: "x", Actor: "a", At: ms(5)})
					return err
				})
				if name == "a role that can write" && !writeFailsReadOnly(err) {
					t.Errorf("%s: write = %v, want SQLSTATE 25006", name, err)
				}
				if err == nil {
					t.Errorf("%s: the write succeeded", name)
				}
				_ = st.Close()
			}
			var n int
			if err := pgPool(t).QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{schema, "transitions"}.Sanitize()).Scan(&n); err != nil || n != 0 {
				t.Fatalf("transitions: %d, %v", n, err)
			}
		})
	}
}

// inMode returns a pool with the same login as pool whose statements run in
// the mode, closed when the test ends.
func inMode(t *testing.T, pool *pgxpool.Pool, mode pgx.QueryExecMode) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	cfg.ConnConfig.DefaultQueryExecMode = mode
	mp, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mp.Close)
	return mp
}

// One InTx reads one snapshot: a transition another connection commits
// between two reads is not seen by the second.
func TestInspectOneSnapshot(t *testing.T) {
	for _, m := range execModes {
		t.Run(m.name, func(t *testing.T) {
			inspectOneSnapshot(t, m.mode)
		})
	}
}

func inspectOneSnapshot(t *testing.T, mode pgx.QueryExecMode) {
	ctx := testCtx(t)
	schema := newSchema(t)
	owned := open(t, schema, harnessA)
	seedStageRuns(t, owned, "s1")
	st, err := inspect(poolInMode(t, mode), schema, adminRole())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	count := func(ctx context.Context, tx store.Tx) int {
		t.Helper()
		trs, err := tx.Transitions(ctx, "r1", 0)
		if err != nil {
			t.Fatal(err)
		}
		return len(trs)
	}
	var first, second int
	err = st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		first = count(ctx, tx)
		err := owned.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
			_, err := tx.AppendTransition(ctx, store.Transition{RunID: "r1", To: "working", Event: "x", Actor: "a", At: ms(5)})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		second = count(ctx, tx)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if first != 0 || second != 0 {
		t.Fatalf("one transaction read %d then %d transitions, want 0 and 0", first, second)
	}
	err = st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		if n := count(ctx, tx); n != 1 {
			t.Errorf("a later transaction reads %d transitions, want 1", n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Opening and reading need one connection, not two.
func TestInspectWorksWithOneConnection(t *testing.T) {
	ctx := testCtx(t)
	schema := newSchema(t)
	owned := open(t, schema, harnessA)
	seedStageRuns(t, owned, "s1")
	pool := readerRole(t, schema, 1)
	st, err := inspect(pool, schema, adminRole())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for range 3 {
		if got := readHistory(t, st, "r1"); got.run.ID != "r1" || len(got.srs) != 1 {
			t.Fatalf("read %+v", got)
		}
	}
	if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.ListRuns(ctx, store.RunFilter{Limit: 10})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestInspectRefuses(t *testing.T) {
	refuse := func(t *testing.T, schema, owner, want string) {
		t.Helper()
		_, err := inspect(readerRoleFor(t, schema), schema, owner)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Inspect = %v, want an error naming %q", err, want)
		}
	}

	t.Run("a missing schema, and nothing is created", func(t *testing.T) {
		schema := newSchema(t)
		refuse(t, schema, adminRole(), "does not exist")
		if schemaExists(t, schema) {
			t.Fatal("Inspect created the schema")
		}
	})
	t.Run("a schema without tables", func(t *testing.T) {
		schema := newSchema(t)
		if _, err := pgPool(t).Exec(context.Background(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
			t.Fatal(err)
		}
		refuse(t, schema, adminRole(), "holds no sekaisen tables")
	})
	t.Run("an older version", func(t *testing.T) {
		schema := newSchema(t)
		s, err := pgstore.OpenKnowing(context.Background(), pgPool(t), pgstore.Options{Schema: schema, Harness: harnessA}, 1)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		refuse(t, schema, adminRole(), "older than this sekaisen")
		if got := metaValue(t, schema, "schema_version"); got != "1" {
			t.Fatalf("Inspect changed the version to %s", got)
		}
	})
	t.Run("a newer version", func(t *testing.T) {
		schema := newSchema(t)
		open(t, schema, harnessA)
		if _, err := pgPool(t).Exec(context.Background(),
			"UPDATE "+pgx.Identifier{schema, "meta"}.Sanitize()+" SET value = '99' WHERE key = 'schema_version'"); err != nil {
			t.Fatal(err)
		}
		refuse(t, schema, adminRole(), "newer sekaisen")
	})
	t.Run("a schema owned by another role than Owner", func(t *testing.T) {
		schema := newSchema(t)
		open(t, schema, harnessA)
		refuse(t, schema, "someone_else", "is owned by role")
	})
	t.Run("without Owner, a schema owned by a role the user is not a member of", func(t *testing.T) {
		schema := newSchema(t)
		open(t, schema, harnessA)
		// The reader is no member of the admin role that owns the schema.
		refuse(t, schema, "", "which the current user is not a member of")
	})
	t.Run("a schema name PostgreSQL reserves, no pool", func(t *testing.T) {
		pool := pgPool(t)
		for _, o := range []pgstore.Options{{Schema: "pg_x"}, {Schema: "Bad"}} {
			if _, err := pgstore.Inspect(context.Background(), pool, o); err == nil {
				t.Errorf("Inspect(%+v) succeeded", o)
			}
		}
		if _, err := pgstore.Inspect(context.Background(), nil, pgstore.Options{}); err == nil {
			t.Error("Inspect without a pool succeeded")
		}
	})
}

// readerRoleFor is a reader pool for a schema that may not exist yet: the
// grants are skipped then, since there is nothing to grant on.
func readerRoleFor(t *testing.T, schema string) *pgxpool.Pool {
	t.Helper()
	if schemaExists(t, schema) && hasTables(t, schema) {
		return readerRole(t, schema, 0)
	}
	return pgPool(t)
}

// Without Owner the owner is checked as Open checks it: a role that is a
// member of the owner passes.
func TestInspectWithoutOwnerAcceptsAMemberRole(t *testing.T) {
	schema := newSchema(t)
	open(t, schema, harnessA)
	st, err := inspect(pgPool(t), schema, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
}

// The harness name an Open recorded is neither needed nor compared.
func TestInspectIgnoresTheHarness(t *testing.T) {
	schema := newSchema(t)
	open(t, schema, harnessA)
	for _, h := range []string{"", "demo@host-b", "not a valid name"} {
		st, err := pgstore.Inspect(context.Background(), pgPool(t), pgstore.Options{Schema: schema, Harness: h, Owner: adminRole()})
		if err != nil {
			t.Errorf("Inspect with harness %q: %v", h, err)
			continue
		}
		_ = st.Close()
	}
}

// Inspect waits for an Open that holds the schema's lock, and reads the
// version that Open committed.
func TestInspectWaitsForOpen(t *testing.T) {
	ctx := testCtx(t)
	schema := newSchema(t)
	open(t, schema, harnessA)
	tx, err := pgPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('sekaisen:' || $1::text, 0))`, schema); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "UPDATE "+pgx.Identifier{schema, "meta"}.Sanitize()+" SET value = '99' WHERE key = 'schema_version'"); err != nil {
		t.Fatal(err)
	}
	pool := readerRole(t, schema, 0)
	done := make(chan error, 1)
	go func() {
		_, err := inspect(pool, schema, adminRole())
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Inspect did not wait for the lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "newer sekaisen") {
		t.Fatalf("Inspect after the migration = %v", err)
	}
}

// Open and Attach keep READ COMMITTED transactions; only Inspect changes them.
func TestStoreIsolationLevels(t *testing.T) {
	schema := newSchema(t)
	owned := open(t, schema, harnessA)
	attached, err := attach(pgPool(t), schema, harnessA, adminRole())
	if err != nil {
		t.Fatal(err)
	}
	insp, err := inspect(pgPool(t), schema, adminRole())
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		st      store.Store
		iso, ro string
	}{
		"Open":    {owned, "read committed", "off"},
		"Attach":  {attached, "read committed", "off"},
		"Inspect": {insp, "repeatable read", "on"},
	} {
		iso, ro := level(t, c.st)
		if iso != c.iso || ro != c.ro {
			t.Errorf("%s: %s, read only %s; want %s, %s", name, iso, ro, c.iso, c.ro)
		}
	}
}

// level is the isolation level and read-only setting a transaction of the
// store runs with.
func level(t *testing.T, st store.Store) (iso, readOnly string) {
	t.Helper()
	err := st.InTx(testCtx(t), func(ctx context.Context, tx store.Tx) error {
		return pgstore.RawTx(tx).QueryRow(ctx,
			`SELECT current_setting('transaction_isolation'), current_setting('transaction_read_only')`).Scan(&iso, &readOnly)
	})
	if err != nil {
		t.Fatal(err)
	}
	return iso, readOnly
}

// Without a schema name Inspect reads the default schema.
func TestInspectDefaultSchema(t *testing.T) {
	pool := newDatabase(t, "UTF8")
	if _, err := pgstore.Open(context.Background(), pool, pgstore.Options{Harness: harnessA}); err != nil {
		t.Fatal(err)
	}
	st, err := pgstore.Inspect(context.Background(), pool, pgstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if st.Channel() != "sekaisen_transitions" {
		t.Fatalf("Channel = %q", st.Channel())
	}
}

// Attach checks the schema name before the harness and the owner, so a
// reserved name is named as such whatever else is missing.
func TestAttachChecksTheSchemaNameFirst(t *testing.T) {
	_, err := pgstore.Attach(context.Background(), pgPool(t), pgstore.Options{Schema: "pg_x"})
	if err == nil || !strings.Contains(err.Error(), "reserves") {
		t.Fatalf("Attach = %v, want the reserved-name error", err)
	}
}

// Harness is the name the schema is bound to, however it was opened.
func TestHarness(t *testing.T) {
	schema := newSchema(t)
	owned := open(t, schema, harnessA)
	a, err := attach(pgPool(t), schema, harnessA, adminRole())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	ins, err := inspect(pgPool(t), schema, adminRole())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ins.Close() })
	for name, st := range map[string]*pgstore.Store{"Open": owned, "Attach": a, "Inspect": ins} {
		if got := st.Harness(); got != harnessA {
			t.Errorf("%s: Harness() = %q", name, got)
		}
	}
}

// A schema that is not there, or holds no sekaisen tables, is ErrNotCreated
// to Inspect, with the words it always had.
func TestNotCreated(t *testing.T) {
	ctx := testCtx(t)
	missing := randomName(t, "t_")
	if _, err := inspect(pgPool(t), missing, ""); !errors.Is(err, pgstore.ErrNotCreated) ||
		err.Error() != "pgstore: schema "+missing+" does not exist; the program that owns it must Open it first" {
		t.Errorf("a missing schema: %v", err)
	}
	empty := newSchema(t)
	if _, err := pgPool(t).Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{empty}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	if _, err := inspect(pgPool(t), empty, ""); !errors.Is(err, pgstore.ErrNotCreated) ||
		err.Error() != "pgstore: schema "+empty+" holds no sekaisen tables; the program that owns it must Open it first" {
		t.Errorf("an empty schema: %v", err)
	}
	open(t, empty, harnessA)
	if _, err := attach(pgPool(t), empty, "other@host", adminRole()); err == nil || errors.Is(err, pgstore.ErrNotCreated) {
		t.Errorf("another harness: %v", err)
	}
}
