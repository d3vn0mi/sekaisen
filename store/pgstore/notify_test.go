package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/store"
)

func appendTransition(ctx context.Context, tx store.Tx, runID, event string) (int64, error) {
	return tx.AppendTransition(ctx, store.Transition{RunID: runID, To: "working", Event: event, Actor: "engine", At: ms(5)})
}

// A transition sends one notification, "<id>:<run id>", on the schema's
// channel once its transaction commits: two transitions give two, and a
// rolled back transaction gives none.
func TestNotify(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	ctx := testCtx(t)
	conn := listen(ctx, t, s.Channel())

	// commitSentinel commits one transition of its own, on a connection the
	// transaction under test does not hold.
	commitSentinel := func(event string) int64 {
		t.Helper()
		var id int64
		err := s.InTx(testCtx(t), func(ctx context.Context, tx store.Tx) (err error) {
			id, err = appendTransition(ctx, tx, "sentinel", event)
			return err
		})
		if err != nil {
			t.Fatalf("sentinel: %v", err)
		}
		return id
	}

	t.Run("two transitions, two notifications after commit", func(t *testing.T) {
		var first, second int64
		var before int64
		err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) (err error) {
			if first, err = appendTransition(ctx, tx, "r1", "a"); err != nil {
				return err
			}
			if second, err = appendTransition(ctx, tx, "r1", "b"); err != nil {
				return err
			}
			// A transaction that commits now is delivered first: nothing of
			// this one has been sent yet.
			before = commitSentinel("before")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{fmt.Sprintf("%d:sentinel", before), fmt.Sprintf("%d:r1", first), fmt.Sprintf("%d:r1", second)}
		if got := receive(ctx, t, conn, 3); !slices.Equal(got, want) {
			t.Fatalf("notifications = %q, want %q", got, want)
		}
		if second != first+1 {
			t.Errorf("ids %d and %d are not consecutive", first, second)
		}
	})

	t.Run("none after a rollback", func(t *testing.T) {
		boom := errors.New("boom")
		err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			if _, err := appendTransition(ctx, tx, "r1", "lost"); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("InTx = %v, want boom", err)
		}
		// The next delivery is the sentinel's: the rolled-back one never was.
		id := commitSentinel("after")
		if got, want := receive(ctx, t, conn, 1), []string{fmt.Sprintf("%d:sentinel", id)}; !slices.Equal(got, want) {
			t.Fatalf("notifications = %q, want only %q", got, want)
		}
	})
}

// The limit of Transitions is a parameter, so every limit runs the one
// prepared statement rather than adding one per value to the connection's
// cache.
func TestTransitionsLimitIsParameter(t *testing.T) {
	cfg := pgPool(t).Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s := openOn(t, pool, newSchema(t), harnessA)
	ctx := testCtx(t)
	for limit := 1; limit <= 3; limit++ {
		err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			if _, err := appendTransition(ctx, tx, "r1", "e"); err != nil {
				return err
			}
			got, err := tx.Transitions(ctx, "r1", limit)
			if err == nil && len(got) != limit {
				t.Errorf("Transitions(%d) gave %d rows", limit, len(got))
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_prepared_statements WHERE statement LIKE '%.transitions WHERE run_id = $1 ORDER BY id DESC LIMIT%' AND statement NOT LIKE '%pg_prepared_statements%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("%d prepared statements for the limited listing, want 1", n)
	}
}
