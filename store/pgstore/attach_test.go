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

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// agentWritten are the tables a process that attaches to a schema writes:
// a completion records the stage run's outcome, the transition and the
// run's next step, and nothing else.
var agentWritten = []string{"stage_runs", "runs", "transitions"}

// agentGrants are all a process that attaches to the schema is given: usage
// of the schema, SELECT on its tables, and INSERT and UPDATE on
// agentWritten only. No sequence, no DELETE, no CREATE.
func agentGrants(schema, role string) []string {
	q := pgx.Identifier{schema}.Sanitize()
	written := make([]string, len(agentWritten))
	for i, table := range agentWritten {
		written[i] = pgx.Identifier{schema, table}.Sanitize()
	}
	return []string{
		"GRANT USAGE ON SCHEMA " + q + " TO " + role,
		"GRANT SELECT ON ALL TABLES IN SCHEMA " + q + " TO " + role,
		"GRANT INSERT, UPDATE ON " + strings.Join(written, ", ") + " TO " + role,
	}
}

// dmlRole creates a login role with no right but connecting, and returns a
// pool in the mode that connects as it. grant gives it agentGrants on the
// schema; the role and its grants go when the test ends.
func dmlRole(t *testing.T, mode pgx.QueryExecMode, schema string, grant bool) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	admin := pgPool(t)
	role := randomName(t, "dml_")
	quoted := pgx.Identifier{role}.Sanitize()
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
		stmts := agentGrants(schema, quoted)
		if !hasTables(t, schema) {
			stmts = stmts[:2] // the writes are granted table by table
		}
		for _, stmt := range stmts {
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

// With only agentGrants, a completion-only engine walks a whole run: a
// note and an outcome on each agent stage, into the gate and on to the
// end. The gate is the owner's to answer: the agent's role is refused.
func TestAttachNarrowGrantWalks(t *testing.T) {
	ctx := testCtx(t)
	schema := newSchema(t)
	owned := open(t, schema, harnessA)
	h := fakeharness.New()
	full := restartEngine(t, owned, h, loadRestart(t), &reports{}, nil)
	id, err := full.StartRun(ctx, "restart", restartInputs, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st, err := attach(dmlRole(t, pgx.QueryExecModeCacheStatement, schema, true), schema, harnessA, adminRole())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c, err := engine.New(engine.Options{Store: st, CompletionOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	finish := func(stage string) {
		t.Helper()
		if err := full.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		sr := onlyWorking(ctx, t, full, id)
		if sr.Stage != stage {
			t.Fatalf("working on %s, want %s", sr.Stage, stage)
		}
		tok := token.Derive(restartSecret, sr.IdempotencyKey)
		if res, err := c.Progress(ctx, engine.ProgressParams{Token: tok, Note: "half"}); err != nil || !res.OK {
			t.Fatalf("Progress on %s: %+v, %v", stage, res, err)
		}
		if res, err := c.Complete(ctx, engine.CompleteParams{Token: tok, Outcome: stageOutcomes[stage]}); err != nil || !res.OK {
			t.Fatalf("Complete on %s: %+v, %v", stage, res, err)
		}
		h.SetOutcome(sr.AdapterRunID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
		if err := full.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	finish("draft")
	v, err := full.Status(ctx, id)
	if err != nil || v.Live == nil || v.Live.Stage != "review" {
		t.Fatalf("at the gate: %+v, %v", v.Live, err)
	}
	err = c.ResolveGate(ctx, engine.GateAnswer{StageRunID: v.Live.ID, Outcome: "approve", By: "an-agent"})
	if !permissionDenied(err) {
		t.Fatalf("the agent's role answered the gate: %v", err)
	}
	if err := full.ResolveGate(ctx, engine.GateAnswer{StageRunID: v.Live.ID, Outcome: "approve", By: "operator"}); err != nil {
		t.Fatal(err)
	}
	finish("publish")
	hist := readHistory(t, owned, id)
	if hist.run.Status != store.RunCompleted {
		t.Fatalf("run %s", hist.run.Status)
	}
}

// The agent's role cannot write the tables a completion never writes: no
// gate answer, no limit, no definition, no brief, no schema version. It
// deletes nothing anywhere.
func TestAttachRoleCannotWrite(t *testing.T) {
	ctx := testCtx(t)
	schema := newSchema(t)
	open(t, schema, harnessA)
	pool := dmlRole(t, pgx.QueryExecModeCacheStatement, schema, true)
	column := map[string]string{"gates": "kind", "meta": "value", "definitions": "version", "briefs": "bytes", "limits": "reason"}
	for table, col := range column {
		q := pgx.Identifier{schema, table}.Sanitize()
		c := pgx.Identifier{col}.Sanitize()
		for _, stmt := range []string{
			"INSERT INTO " + q + " DEFAULT VALUES",
			"UPDATE " + q + " SET " + c + " = " + c,
		} {
			if _, err := pool.Exec(ctx, stmt); !permissionDenied(err) {
				t.Errorf("%s: %v, want permission denied", stmt, err)
			}
		}
	}
	for _, table := range append([]string{"gates", "meta", "definitions", "briefs", "limits"}, agentWritten...) {
		stmt := "DELETE FROM " + pgx.Identifier{schema, table}.Sanitize()
		if _, err := pool.Exec(ctx, stmt); !permissionDenied(err) {
			t.Errorf("%s: %v, want permission denied", stmt, err)
		}
	}
	if got := metaValue(t, schema, "schema_version"); got == "" {
		t.Fatal("no schema version")
	}
}

// permissionDenied reports whether err is PostgreSQL's insufficient
// privilege.
func permissionDenied(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42501"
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

// hasTables reports whether the schema holds sekaisen's tables.
func hasTables(t *testing.T, schema string) bool {
	t.Helper()
	var ok bool
	if err := pgPool(t).QueryRow(context.Background(), `SELECT to_regclass($1) IS NOT NULL`, pgx.Identifier{schema, "stage_runs"}.Sanitize()).Scan(&ok); err != nil {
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

// Attach waits for an Open that holds the schema's lock, and reads the
// version that Open committed.
func TestAttachWaitsForOpen(t *testing.T) {
	ctx := testCtx(t)
	schema := newSchema(t)
	open(t, schema, harnessA)
	tx, err := pgPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// As a migrating Open: the schema's lock, then a version it writes.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('sekaisen:' || $1::text, 0))`, schema); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "UPDATE "+pgx.Identifier{schema, "meta"}.Sanitize()+" SET value = '99' WHERE key = 'schema_version'"); err != nil {
		t.Fatal(err)
	}
	pool := dmlRole(t, pgx.QueryExecModeCacheStatement, schema, true)
	done := make(chan error, 1)
	go func() {
		_, err := attach(pool, schema, harnessA, adminRole())
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Attach did not wait for the lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "newer sekaisen") {
		t.Fatalf("Attach after the migration = %v", err)
	}
}
