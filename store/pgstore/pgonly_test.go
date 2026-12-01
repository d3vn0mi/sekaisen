package pgstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/d3vn0mi/sekaisen/store"
)

// testCtx is a context that ends well before the test binary's own timeout,
// so a test that waits on another transaction fails with a message instead
// of hanging.
func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func ms(n int64) time.Time { return time.UnixMilli(n).UTC() }

// seedStageRuns commits the demo definition, run r1 and one submitted stage
// run per id (stage "st-<id>"), all with version 1.
func seedStageRuns(t *testing.T, s store.Store, ids ...string) {
	t.Helper()
	err := s.InTx(testCtx(t), func(ctx context.Context, tx store.Tx) error {
		if err := tx.PutDefinition(ctx, store.Definition{PipelineID: "demo", Hash: "h1", Version: 1,
			Source: []byte("format: 1\n"), LoadedAt: ms(1)}); err != nil {
			return err
		}
		if _, err := tx.InsertRun(ctx, store.Run{ID: "r1", PipelineID: "demo", DefHash: "h1",
			Status: store.RunWorking, CreatedAt: ms(1000), UpdatedAt: ms(1000)}); err != nil {
			return err
		}
		for i, id := range ids {
			if _, err := tx.InsertStageRun(ctx, store.StageRun{ID: id, RunID: "r1", Stage: "st-" + id,
				Attempt: 1, Visit: 1, State: store.StateSubmitted, CreatedAt: ms(1000 + int64(i))}, store.InsertOptions{}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// waitBlocked returns once n backends of the test schema wait on a lock held
// by another transaction. It polls the server, so the test learns the second
// transaction really is blocked rather than guessing with a sleep.
func waitBlocked(ctx context.Context, t *testing.T, schema string, n int) {
	t.Helper()
	pool := pgPool(t)
	for {
		var got int
		err := pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%'`,
			schema).Scan(&got)
		if err != nil {
			t.Fatalf("poll pg_stat_activity: %v", err)
		}
		if got >= n {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no transaction of %s became blocked on a lock: %v", schema, ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// listen opens a connection of its own that listens on channel.
func listen(ctx context.Context, t *testing.T, channel string) *pgx.Conn {
	t.Helper()
	pgPool(t)
	conn, err := pgx.ConnectConfig(ctx, adminConfig.ConnConfig)
	if err != nil {
		t.Fatalf("listen connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(ctx)) })
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
		t.Fatalf("LISTEN %s: %v", channel, err)
	}
	return conn
}

// receive returns the payloads of the next n notifications.
func receive(ctx context.Context, t *testing.T, conn *pgx.Conn, n int) []string {
	t.Helper()
	var got []string
	for len(got) < n {
		nt, err := conn.WaitForNotification(ctx)
		if err != nil {
			t.Fatalf("after %d of %d notifications: %v", len(got), n, err)
		}
		got = append(got, nt.Payload)
	}
	return got
}
