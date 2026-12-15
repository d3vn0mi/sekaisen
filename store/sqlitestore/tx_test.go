package sqlitestore

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

func TestTxLifecycleAndErrors(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:", Options{Harness: "tx@test"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	t.Run("nested tx returns ErrNested", func(t *testing.T) {
		err := s.inTx(ctx, func(ctx context.Context, _ *sqliteTx) error {
			return s.inTx(ctx, func(context.Context, *sqliteTx) error {
				t.Fatal("inner fn must not run")
				return nil
			})
		})
		if !errors.Is(err, store.ErrNested) {
			t.Fatalf("got %v, want ErrNested", err)
		}
	})

	t.Run("panic rolls back and re-panics", func(t *testing.T) {
		base := time.UnixMilli(1000).UTC()
		func() {
			defer func() {
				if r := recover(); r != "boom" {
					t.Fatalf("recover = %v, want boom", r)
				}
			}()
			_ = s.inTx(ctx, func(ctx context.Context, tx *sqliteTx) error {
				_, err := tx.InsertRun(ctx, store.Run{
					ID: "r-panic", PipelineID: "p", DefHash: "h",
					Status: store.RunWorking, CreatedAt: base, UpdatedAt: base,
				})
				if err != nil {
					t.Fatalf("InsertRun: %v", err)
				}
				panic("boom")
			})
		}()

		err := s.inTx(ctx, func(ctx context.Context, tx *sqliteTx) error {
			_, ok, err := tx.Run(ctx, "r-panic")
			if err != nil {
				return err
			}
			if ok {
				t.Fatal("run from panicked tx must not persist")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("verify tx: %v", err)
		}
	})

	t.Run("escaped tx returns ErrTxDone", func(t *testing.T) {
		var leaked *sqliteTx
		if err := s.inTx(ctx, func(_ context.Context, tx *sqliteTx) error {
			leaked = tx
			return nil
		}); err != nil {
			t.Fatalf("inTx: %v", err)
		}
		if _, _, err := leaked.Run(ctx, "x"); !errors.Is(err, store.ErrTxDone) {
			t.Fatalf("got %v, want ErrTxDone", err)
		}
	})

	t.Run("tainted tx refuses subsequent calls", func(t *testing.T) {
		base := time.UnixMilli(2000).UTC()
		err := s.inTx(ctx, func(ctx context.Context, tx *sqliteTx) error {
			r := store.Run{
				ID: "r-dup", PipelineID: "p", DefHash: "h",
				Status: store.RunWorking, CreatedAt: base, UpdatedAt: base,
			}
			if _, err := tx.InsertRun(ctx, r); err != nil {
				return err
			}
			if _, err := tx.InsertRun(ctx, r); !errors.Is(err, store.ErrDuplicate) {
				t.Fatalf("duplicate InsertRun = %v, want ErrDuplicate", err)
			}
			// Subsequent call must be refused because earlier statement failed.
			if _, _, err := tx.Run(ctx, "r-dup"); err == nil || !strings.Contains(err.Error(), "earlier statement") {
				t.Fatalf("expected tainted tx refusal, got: %v", err)
			}
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "earlier statement") {
			t.Fatalf("expected commit refusal on tainted tx, got: %v", err)
		}
	})

	t.Run("closed store refuses inTx", func(t *testing.T) {
		s2, err := Open(ctx, ":memory:", Options{Harness: "closed@test"})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := s2.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := s2.inTx(ctx, func(context.Context, *sqliteTx) error { return nil }); !errors.Is(err, errClosed) {
			t.Fatalf("got %v, want errClosed", err)
		}
	})
}

// SQLite's busy handler is not fair, so InTx keeps asking for the lock past one
// BusyTimeout: a read beside busy engines must not come back as a conflict.
func TestInTxOutlastsOneBusyTimeout(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "held.db")
	const busy = 100 * time.Millisecond

	writer, err := Open(ctx, path, Options{Harness: "h"})
	if err != nil {
		t.Fatalf("Open writer: %v", err)
	}
	defer func() { _ = writer.Close() }()
	reader, err := Open(ctx, path, Options{Harness: "h", BusyTimeout: busy})
	if err != nil {
		t.Fatalf("Open reader: %v", err)
	}
	defer func() { _ = reader.Close() }()

	held, err := writer.db.BeginTx(ctx, nil) // _txlock=immediate
	if err != nil {
		t.Fatalf("hold the write lock: %v", err)
	}
	release := time.AfterFunc(3*busy, func() { _ = held.Rollback() })
	defer release.Stop()

	if err := reader.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, _, err := tx.Run(ctx, "r")
		return err
	}); err != nil {
		t.Fatalf("read while the lock was held for %s: %v", 3*busy, err)
	}
}

// A statement that reports SQLITE_BUSY turns whatever InTx returns into a
// conflict.
func TestTxBusyStatementIsConflict(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "mid.db")
	s, err := Open(ctx, path, Options{Harness: "h", BusyTimeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	held, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("hold the write lock: %v", err)
	}
	defer func() { _ = held.Rollback() }()
	other, err := Attach(ctx, path, Options{Harness: "h", BusyTimeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer func() { _ = other.Close() }()
	_, busy := other.db.BeginTx(ctx, nil)
	if !isBusyError(busy) {
		t.Fatalf("BeginTx = %v, want a busy error", busy)
	}

	tx := &sqliteTx{}
	if err := tx.fail(ctx, "op", busy); errors.Is(err, store.ErrConflict) {
		t.Fatalf("fail = %v; the conflict is InTx's to report", err)
	}
	if err := tx.bodyErr(errors.New("body")); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("bodyErr = %v, want ErrConflict", err)
	}
}

func TestTxBusyMapsToErrConflict(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "busy.db")

	s1, err := Open(ctx, path, Options{Harness: "h", BusyTimeout: 40 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open s1: %v", err)
	}
	defer func() { _ = s1.Close() }()

	s2, err := Open(ctx, path, Options{Harness: "h", BusyTimeout: 40 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open s2: %v", err)
	}
	defer func() { _ = s2.Close() }()

	err = s1.inTx(ctx, func(_ context.Context, _ *sqliteTx) error {
		return s2.inTx(ctx, func(context.Context, *sqliteTx) error {
			t.Fatal("s2 must not acquire write lock while s1 holds BEGIN IMMEDIATE")
			return nil
		})
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("got %v, want store.ErrConflict", err)
	}
}
