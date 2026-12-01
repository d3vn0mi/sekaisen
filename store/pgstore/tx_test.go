package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

func seedRun(t *testing.T, s store.Store, id string) {
	t.Helper()
	err := s.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertRun(ctx, store.Run{
			ID: id, PipelineID: "demo", DefHash: "h1", Status: store.RunWorking,
			CreatedAt: time.UnixMilli(1).UTC(), UpdatedAt: time.UnixMilli(1).UTC(),
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestInTxClosedStore(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	ran := false
	err := s.InTx(context.Background(), func(context.Context, store.Tx) error { ran = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "closed") || ran {
		t.Fatalf("InTx on a closed store = %v (body ran: %v), want a refusal", err, ran)
	}
}

func TestInTxDoneContext(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ran := false
	err := s.InTx(ctx, func(context.Context, store.Tx) error { ran = true; return nil })
	if !errors.Is(err, context.Canceled) || ran {
		t.Fatalf("InTx with a done ctx = %v (body ran: %v), want context.Canceled", err, ran)
	}
}

// A ctx that ends while the body runs makes the next statement return ctx's
// error, and InTx returns it after the rollback.
func TestInTxContextEndsInBody(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	ctx, cancel := context.WithCancel(context.Background())
	err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		cancel()
		_, _, err := tx.Run(ctx, "r1")
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run with a done ctx = %v, want context.Canceled", err)
		}
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("InTx = %v, want context.Canceled", err)
	}
	// The connection went back to the pool usable, or was discarded.
	seedRun(t, s, "r1")
}

func TestInTxBeginFails(t *testing.T) {
	schema := newSchema(t)
	open(t, schema, harnessA)
	pool, err := pgxpool.NewWithConfig(context.Background(), pgPool(t).Config())
	if err != nil {
		t.Fatal(err)
	}
	s, err := pgstore.Open(context.Background(), pool, pgstore.Options{Schema: schema, Harness: harnessA})
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	err = s.InTx(context.Background(), func(context.Context, store.Tx) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "begin") {
		t.Fatalf("InTx on a closed pool = %v, want an error naming begin", err)
	}
}

// A body that ignores a refused statement and returns nil cannot commit: the
// transaction was already aborted, and nothing it wrote lands.
func TestInTxCommitOfAbortedTransaction(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	seedRun(t, s, "r1")
	err := s.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		r := store.Run{ID: "r2", PipelineID: "demo", DefHash: "h1", Status: store.RunWorking,
			CreatedAt: time.UnixMilli(1).UTC(), UpdatedAt: time.UnixMilli(1).UTC()}
		if _, err := tx.InsertRun(ctx, r); err != nil {
			return err
		}
		r.ID = "r1"
		if _, err := tx.InsertRun(ctx, r); !errors.Is(err, store.ErrDuplicate) {
			t.Errorf("second r1 = %v, want ErrDuplicate", err)
		}
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "commit") {
		t.Fatalf("InTx = %v, want a commit error", err)
	}
	err = s.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		if _, ok, err := tx.Run(ctx, "r2"); err != nil || ok {
			return fmt.Errorf("r2 after the failed commit: found %v, err %w", ok, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A body's own store.ErrConflict comes back as it is, and any other error of
// the body comes back unchanged.
func TestInTxBodyErrors(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	lost := fmt.Errorf("run r1 changed: %w", store.ErrConflict)
	if err := s.InTx(context.Background(), func(context.Context, store.Tx) error { return lost }); err != lost { //nolint:errorlint // the very error value must come back
		t.Fatalf("InTx = %v, want the body's conflict unchanged", err)
	}
	boom := errors.New("boom")
	if err := s.InTx(context.Background(), func(context.Context, store.Tx) error { return boom }); err != boom { //nolint:errorlint // the very error value must come back
		t.Fatalf("InTx = %v, want the body's error unchanged", err)
	}
}

// A statement the server refuses for another reason is wrapped with the
// operation's name.
func TestTxOtherError(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	err := s.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		// A zero time is NULL, and a run's created_at is NOT NULL.
		_, err := tx.InsertRun(ctx, store.Run{ID: "r1", PipelineID: "demo", DefHash: "h1"})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "pgstore: insert run") || errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("InTx = %v, want an error naming insert run", err)
	}
}

// A failed statement ends the PostgreSQL transaction. A body that goes on
// gets an error saying so, naming the call it made, not a bare server error.
func TestTxAfterFailedStatement(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	err := s.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		// A zero time is NULL, and a run's created_at is NOT NULL.
		if _, err := tx.InsertRun(ctx, store.Run{ID: "r1", PipelineID: "demo", DefHash: "h1"}); err == nil {
			t.Fatal("InsertRun without times succeeded")
		}
		_, _, err := tx.Run(ctx, "r1")
		if err == nil || !strings.Contains(err.Error(), "read run") || !strings.Contains(err.Error(), "an earlier statement of the transaction failed") {
			t.Errorf("Run after a failed statement = %v, want an error naming read run and the earlier failure", err)
		}
		return err
	})
	if err == nil {
		t.Fatal("InTx committed")
	}
}
