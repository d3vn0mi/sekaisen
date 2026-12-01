package pgstore_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// A schema at version 1 that holds rows moves to version 2 when a sekaisen
// that knows the lease opens it: every row survives, and the new column is
// NULL on each stage run. A sekaisen that knows only version 1 then refuses
// the schema and leaves it as it is.
func TestMigrateVersion1To2(t *testing.T) {
	ctx := testCtx(t)
	pool := pgPool(t)
	schema := newSchema(t)
	o := pgstore.Options{Schema: schema, Harness: harnessA}
	old, err := pgstore.OpenKnowing(ctx, pool, o, 1)
	if err != nil {
		t.Fatalf("open at version 1: %v", err)
	}
	if got := schemaVersion(ctx, t, schema); got != "1" {
		t.Fatalf("schema_version = %s, want 1", got)
	}
	// The rows a version-1 sekaisen writes. Its stage runs have no
	// reserved_until, so they go in as that sekaisen's statement would.
	q := pgx.Identifier{schema}.Sanitize()
	for _, stmt := range []string{
		`INSERT INTO ` + q + `.definitions (pipeline_id, hash, version, source, loaded_at) VALUES ('demo', 'h1', 1, 'format: 1', '2026-01-01T00:00:00Z')`,
		`INSERT INTO ` + q + `.runs (id, pipeline_id, def_hash, status, priority, created_at, updated_at, version) VALUES ('r1', 'demo', 'h1', 'working', 0, '2026-01-01T00:00:01Z', '2026-01-01T00:00:01Z', 1)`,
		`INSERT INTO ` + q + `.stage_runs (id, run_id, stage, attempt, visit, retry_index, idempotency_key, state, turns_used, dispatch_seq, token_hash, created_at, abort_attempts, version)
		 VALUES ('s1', 'r1', 'draft', 1, 1, 0, 'r1:draft:1:0', 'submitted', 0, 1, 'hash', '2026-01-01T00:00:02Z', 0, 3),
		        ('s2', 'r1', 'review', 1, 1, 0, 'r1:review:1:0', 'completed', 0, 0, NULL, '2026-01-01T00:00:03Z', 0, 1)`,
		`INSERT INTO ` + q + `.transitions (run_id, stage_run_id, to_state, event, actor, at) VALUES ('r1', 's1', 'submitted', 'stage_submitted', 'engine', '2026-01-01T00:00:02Z')`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	_ = old.Close()

	st := open(t, schema, harnessA)
	if got := schemaVersion(ctx, t, schema); got != "2" {
		t.Fatalf("schema_version = %s, want 2", got)
	}
	var nulls, rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE reserved_until IS NULL), count(*) FROM `+q+`.stage_runs`).Scan(&nulls, &rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || nulls != 2 {
		t.Fatalf("%d stage runs, %d with reserved_until NULL; want 2 and 2", rows, nulls)
	}
	err = st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		run, ok, err := tx.Run(ctx, "r1")
		if err != nil || !ok || run.Status != store.RunWorking || run.Version != 1 {
			t.Errorf("run r1: %+v, %v, %v", run, ok, err)
		}
		s1, ok, err := tx.StageRun(ctx, "s1")
		if err != nil || !ok || s1.State != store.StateSubmitted || s1.DispatchSeq != 1 || s1.TokenHash != "hash" ||
			s1.Version != 3 || !s1.ReservedUntil.IsZero() {
			t.Errorf("stage run s1: %+v, %v, %v", s1, ok, err)
		}
		reserved, err := tx.ListReserved(ctx)
		if err != nil || len(reserved) != 1 || reserved[0].ID != "s1" {
			t.Errorf("reserved %+v, %v", reserved, err)
		}
		trs, err := tx.Transitions(ctx, "r1", 0)
		if err != nil || len(trs) != 1 || trs[0].Event != "stage_submitted" {
			t.Errorf("transitions %+v, %v", trs, err)
		}
		// The migrated row takes a lease like any other.
		s1.ReservedUntil = ms(5000)
		if ok, err := tx.UpdateStageRun(ctx, &s1); err != nil || !ok {
			t.Errorf("write the lease: %v, %v", ok, err)
		}
		s1, _, err = tx.StageRun(ctx, "s1")
		if err != nil || !s1.ReservedUntil.Equal(ms(5000)) {
			t.Errorf("the lease read back: %v, %v", s1.ReservedUntil, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = pgstore.OpenKnowing(ctx, pool, o, 1)
	if err == nil || !strings.Contains(err.Error(), "newer") || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("open at version 2 knowing version 1 = %v, want a refusal naming a newer sekaisen", err)
	}
	if got := schemaVersion(ctx, t, schema); got != "2" {
		t.Fatalf("the refused Open changed schema_version to %s", got)
	}
}

func schemaVersion(ctx context.Context, t *testing.T, schema string) string {
	t.Helper()
	var v string
	if err := pgPool(t).QueryRow(ctx, `SELECT value FROM `+pgx.Identifier{schema, "meta"}.Sanitize()+` WHERE key = 'schema_version'`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}
