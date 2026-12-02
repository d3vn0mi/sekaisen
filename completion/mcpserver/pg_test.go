package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/d3vn0mi/sekaisen/completion"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// pgImage is the image the store's own tests pin.
const pgImage = "postgres:19-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f"

// pgPool starts a throwaway PostgreSQL server for the test and returns a
// pool on it as its superuser; both go when the test ends. Without Docker
// the test is skipped, unless SEKAISEN_PG_REQUIRED=1.
func pgPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	unavailable := func(why string, err error) {
		t.Helper()
		if os.Getenv("SEKAISEN_PG_REQUIRED") == "1" {
			t.Fatalf("SEKAISEN_PG_REQUIRED=1 and PostgreSQL is not available: %s: %v", why, err)
		}
		t.Skipf("PostgreSQL is not available: %s: %v", why, err)
	}
	provider, err := testcontainers.NewDockerProvider()
	if err != nil {
		unavailable("no Docker", err)
	}
	healthy := provider.Health(ctx)
	_ = provider.Close() // only the probe client
	if healthy != nil {
		unavailable("Docker is not healthy", healthy)
	}
	image := os.Getenv("SEKAISEN_PG_IMAGE")
	if image == "" {
		image = pgImage
	}
	c, err := postgres.Run(ctx, image, postgres.BasicWaitStrategies())
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := testcontainers.TerminateContainer(c, testcontainers.StopContext(stopCtx)); err != nil {
			t.Errorf("terminate container: %v", err)
		}
	})
	if err != nil {
		unavailable("start "+image, err)
	}
	dsn, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// A call that outlives its deadline while PostgreSQL holds it on a row lock
// is answered with the engine's failure and commits nothing; once the lock
// goes, the same call records afresh.
func TestDeadlineCommitsNothingOnPostgreSQL(t *testing.T) {
	old := callTimeout
	callTimeout = 300 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
	ctx := context.Background()
	pool := pgPool(t)
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	o := pgstore.Options{Schema: "t_" + hex.EncodeToString(b), Harness: "fake@test", Owner: pool.Config().ConnConfig.User}
	owned, err := pgstore.Open(ctx, pool, o)
	if err != nil {
		t.Fatal(err)
	}
	attached, err := pgstore.Attach(ctx, pool, o)
	if err != nil {
		t.Fatal(err)
	}
	r := newRigOn(t, owned, attached)
	w := serve(t, completion.Tools(r.completing), completion.Caller{Agent: "drafter"})
	w.initialize()
	live := r.live(t)

	// Another transaction holds the stage run's row.
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	if _, err := holder.Exec(ctx, "SELECT 1 FROM "+pgx.Identifier{o.Schema, "stage_runs"}.Sanitize()+" WHERE id = $1 FOR UPDATE", live.ID); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"token": r.token, "outcome": "drafted", "fields": map[string]any{"pr": "u"}}
	start := time.Now()
	w.send(callMsg(1, "stage_complete", args))
	tr := w.next().tool(t)
	if waited := time.Since(start); waited < callTimeout {
		t.Fatalf("answered in %v, before the deadline: %+v", waited, tr)
	}
	if !*tr.IsError || !strings.HasPrefix(tr.Content[0].Text, "the pipeline engine failed: ") {
		t.Fatalf("past the deadline: %+v", tr)
	}
	t.Logf("past the deadline: %s", tr.Content[0].Text)
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if st := r.live(t); st == nil || st.ID != live.ID || st.State != store.StateWorking || st.Outcome != "" {
		t.Fatalf("live = %+v", st)
	}
	// Nothing was recorded: the same call now records the outcome afresh.
	w.send(callMsg(2, "stage_complete", args))
	if tr := w.next().tool(t); *tr.IsError || !strings.HasPrefix(tr.Content[0].Text, "Recorded outcome drafted.") {
		t.Fatalf("again: %+v", tr)
	}
}
