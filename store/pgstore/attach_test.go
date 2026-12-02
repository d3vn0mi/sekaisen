package pgstore_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// dmlGrants are all a process that attaches to a schema is given: usage of
// the schema and DML on its tables, no sequence, no DELETE, no CREATE.
const dmlGrants = `SELECT, INSERT, UPDATE`

// dmlRole creates a login role with no right but connecting, and returns a
// pool in the mode that connects as it. grant gives it the usage of the
// schema and dmlGrants on its tables; the role and its grants go when the
// test ends.
func dmlRole(t *testing.T, mode pgx.QueryExecMode, schema string, grant bool) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	admin := pgPool(t)
	role := randomName(t, "dml_")
	quoted, q := pgx.Identifier{role}.Sanitize(), pgx.Identifier{schema}.Sanitize()
	const password = "dml-test-password"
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
	if grant {
		for _, stmt := range []string{
			"GRANT USAGE ON SCHEMA " + q + " TO " + quoted,
			"GRANT " + dmlGrants + " ON ALL TABLES IN SCHEMA " + q + " TO " + quoted,
		} {
			if _, err := admin.Exec(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
	}
	cfg := adminConfig.Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = role, password
	cfg.ConnConfig.DefaultQueryExecMode = mode
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func adminRole() string { return adminConfig.ConnConfig.User }

func attach(pool *pgxpool.Pool, schema, harness, owner string) (*pgstore.Store, error) {
	return pgstore.Attach(context.Background(), pool, pgstore.Options{Schema: schema, Harness: harness, Owner: owner})
}

// A completion-only engine on an attached store, connected as a role that
// can only read and write rows, completes the stage its agent is working.
func TestAttachCompletes(t *testing.T) {
	for _, m := range execModes {
		t.Run(m.name, func(t *testing.T) {
			ctx := testCtx(t)
			schema := newSchema(t)
			owned := open(t, schema, harnessA)
			h := fakeharness.New()
			full := restartEngine(t, owned, h, loadRestart(t), &reports{}, nil)
			id, err := full.StartRun(ctx, "restart", restartInputs, engine.StartOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := full.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			sr := onlyWorking(ctx, t, full, id)

			st, err := attach(dmlRole(t, m.mode, schema, true), schema, harnessA, adminRole())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			if st.Channel() != schema+"_transitions" {
				t.Fatalf("Channel = %q", st.Channel())
			}
			c, err := engine.New(engine.Options{Store: st, CompletionOnly: true, TokenSecret: restartSecret})
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.Complete(ctx, engine.CompleteParams{
				Token:       token.Derive(restartSecret, sr.IdempotencyKey),
				Outcome:     stageOutcomes[sr.Stage],
				CallerAgent: stageAgents[sr.Stage],
			})
			if err != nil || !res.OK {
				t.Fatalf("Complete: %+v, %v", res, err)
			}
			// The owner's engine sees the completion and goes on.
			h.SetOutcome(sr.AdapterRunID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
			if err := full.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			hist := readHistory(t, owned, id)
			if hist.srs[0].State != store.StateCompleted || len(hist.srs) < 2 {
				t.Fatalf("after the completion: %s, %d stage runs", hist.srs[0].State, len(hist.srs))
			}
			// The attached store reads too.
			if _, err := c.Status(ctx, id); err != nil {
				t.Fatalf("Status: %v", err)
			}
		})
	}
}

func onlyWorking(ctx context.Context, t *testing.T, e *engine.Engine, id string) store.StageRun {
	t.Helper()
	v, err := e.Status(ctx, id)
	if err != nil || v.Live == nil || v.Live.State != store.StateWorking || v.Live.AdapterRunID == "" {
		t.Fatalf("Status: %+v, %v", v, err)
	}
	return *v.Live
}

func TestAttachRefuses(t *testing.T) {
	// refuse runs Attach on every query mode: the refusal is the same.
	refuse := func(t *testing.T, schema, harness, owner, want string) {
		t.Helper()
		for _, m := range execModes {
			_, err := attach(dmlRole(t, m.mode, schema, schemaExists(t, schema)), schema, harness, owner)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: Attach = %v, want an error naming %q", m.name, err, want)
			}
		}
	}

	t.Run("a missing schema, and nothing is created", func(t *testing.T) {
		schema := newSchema(t)
		refuse(t, schema, harnessA, adminRole(), "does not exist")
		if schemaExists(t, schema) {
			t.Fatal("Attach created the schema")
		}
	})
	t.Run("a schema without tables", func(t *testing.T) {
		schema := newSchema(t)
		if _, err := pgPool(t).Exec(context.Background(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
			t.Fatal(err)
		}
		refuse(t, schema, harnessA, adminRole(), "holds no sekaisen tables")
	})
	t.Run("an older version", func(t *testing.T) {
		schema := newSchema(t)
		s, err := pgstore.OpenKnowing(context.Background(), pgPool(t), pgstore.Options{Schema: schema, Harness: harnessA}, 1)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		refuse(t, schema, harnessA, adminRole(), "older than this sekaisen")
		if got := metaValue(t, schema, "schema_version"); got != "1" {
			t.Fatalf("Attach changed the version to %s", got)
		}
	})
	t.Run("a newer version", func(t *testing.T) {
		schema := newSchema(t)
		open(t, schema, harnessA)
		if _, err := pgPool(t).Exec(context.Background(),
			"UPDATE "+pgx.Identifier{schema, "meta"}.Sanitize()+" SET value = '99' WHERE key = 'schema_version'"); err != nil {
			t.Fatal(err)
		}
		refuse(t, schema, harnessA, adminRole(), "newer sekaisen")
	})
	t.Run("another harness", func(t *testing.T) {
		schema := newSchema(t)
		open(t, schema, harnessA)
		refuse(t, schema, "demo@host-b", adminRole(), "bound to harness")
	})
	t.Run("another owner", func(t *testing.T) {
		schema := newSchema(t)
		open(t, schema, harnessA)
		refuse(t, schema, harnessA, "someone_else", "is owned by role")
	})
	t.Run("a table owned by another role", func(t *testing.T) {
		schema := newSchema(t)
		open(t, schema, harnessA)
		other := randomName(t, "other_")
		ctx := context.Background()
		if _, err := pgPool(t).Exec(ctx, "CREATE ROLE "+other); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			// The table it owns goes with it; the schema's own drop then finds none.
			if _, err := pgPool(t).Exec(context.Background(), "DROP OWNED BY "+other+"; DROP ROLE "+other); err != nil {
				t.Errorf("drop role %s: %v", other, err)
			}
		})
		if _, err := pgPool(t).Exec(ctx, "ALTER TABLE "+pgx.Identifier{schema, "limits"}.Sanitize()+" OWNER TO "+other); err != nil {
			t.Fatal(err)
		}
		refuse(t, schema, harnessA, adminRole(), "table "+schema+".limits is owned by role")
	})
	t.Run("an Owner it was not given", func(t *testing.T) {
		schema := newSchema(t)
		open(t, schema, harnessA)
		if _, err := pgstore.Attach(context.Background(), pgPool(t), pgstore.Options{Schema: schema, Harness: harnessA}); err == nil || !strings.Contains(err.Error(), "Owner") {
			t.Fatalf("Attach without an Owner = %v", err)
		}
	})
	t.Run("a schema name PostgreSQL reserves, a bad harness, no pool", func(t *testing.T) {
		pool := pgPool(t)
		for _, o := range []pgstore.Options{
			{Schema: "pg_x", Harness: harnessA, Owner: "o"},
			{Schema: "Bad", Harness: harnessA, Owner: "o"},
			{Schema: "ok", Harness: "no spaces", Owner: "o"},
		} {
			if _, err := pgstore.Attach(context.Background(), pool, o); err == nil {
				t.Errorf("Attach(%+v) succeeded", o)
			}
		}
		if _, err := pgstore.Attach(context.Background(), nil, pgstore.Options{Harness: harnessA, Owner: "o"}); err == nil {
			t.Error("Attach without a pool succeeded")
		}
	})
}

func schemaExists(t *testing.T, schema string) bool {
	t.Helper()
	var ok bool
	if err := pgPool(t).QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func metaValue(t *testing.T, schema, key string) string {
	t.Helper()
	var v string
	if err := pgPool(t).QueryRow(context.Background(), "SELECT value FROM "+pgx.Identifier{schema, "meta"}.Sanitize()+" WHERE key = $1", key).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}
