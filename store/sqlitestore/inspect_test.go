package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

func TestInspectValidationAndRefusals(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.db")

	if _, err := Inspect(ctx, ":memory:", Options{}); err == nil {
		t.Fatal("expected Inspect(:memory:) to fail")
	}
	if _, err := Inspect(ctx, missing, Options{}); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected missing file error, got: %v", err)
	}

	path := filepath.Join(dir, "state.db")
	s, err := Open(ctx, path, Options{Harness: "owner-harness"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = s.Close()

	// Inspect ignores Harness (both empty and different).
	ins, err := Inspect(ctx, path, Options{Harness: "ignored-harness"})
	if err != nil {
		t.Fatalf("Inspect with different harness: %v", err)
	}
	_ = ins.Close()

	// Newer schema refused.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := raw.ExecContext(ctx, `UPDATE meta SET value = '99' WHERE key = 'schema_version'`); err != nil {
		_ = raw.Close()
		t.Fatalf("bump schema_version: %v", err)
	}
	_ = raw.Close()

	if _, err := Inspect(ctx, path, Options{}); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("expected newer schema error, got: %v", err)
	}
}

func TestInspectSnapshotIsolationAndReadOnly(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")

	owner, err := Open(ctx, path, Options{Harness: "h"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = owner.Close() }()

	now := time.UnixMilli(5000).UTC()
	if err := owner.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertRun(ctx, store.Run{
			ID: "r1", PipelineID: "p", DefHash: "h",
			Status: store.RunWorking, CreatedAt: now, UpdatedAt: now,
		})
		return err
	}); err != nil {
		t.Fatalf("seed r1: %v", err)
	}

	ins, err := Inspect(ctx, path, Options{})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	defer func() { _ = ins.Close() }()

	// Snapshot isolation: read r1, commit r2 from owner mid-tx, verify ins still sees only r1.
	if err := ins.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		runs, err := tx.ListRuns(ctx, store.RunFilter{Limit: 10})
		if err != nil {
			return err
		}
		if len(runs) != 1 || runs[0].ID != "r1" {
			t.Fatalf("initial snapshot = %+v, want [r1]", runs)
		}

		// Commit r2 from owner while ins holds its DEFERRED read snapshot.
		if err := owner.InTx(context.Background(), func(ctx context.Context, wtx store.Tx) error {
			_, err := wtx.InsertRun(ctx, store.Run{
				ID: "r2", PipelineID: "p", DefHash: "h",
				Status: store.RunWorking, CreatedAt: now, UpdatedAt: now,
			})
			return err
		}); err != nil {
			return err
		}

		runs2, err := tx.ListRuns(ctx, store.RunFilter{Limit: 10})
		if err != nil {
			return err
		}
		if len(runs2) != 1 || runs2[0].ID != "r1" {
			t.Fatalf("snapshot saw concurrent commit: %+v", runs2)
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect snapshot tx: %v", err)
	}

	// Next Inspect tx sees r2.
	if err := ins.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		runs, err := tx.ListRuns(ctx, store.RunFilter{Limit: 10})
		if err != nil {
			return err
		}
		if len(runs) != 2 {
			t.Fatalf("next snapshot = %d runs, want 2", len(runs))
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect second tx: %v", err)
	}

	// Writes must fail with a read-only error.
	writeErr := ins.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertRun(ctx, store.Run{
			ID: "r3", PipelineID: "p", DefHash: "h",
			Status: store.RunWorking, CreatedAt: now, UpdatedAt: now,
		})
		return err
	})
	if writeErr == nil || !strings.Contains(strings.ToLower(writeErr.Error()), "readonly") {
		t.Fatalf("expected readonly error on Inspect write, got: %v", writeErr)
	}
}

// Harness is the name the file is bound to, however it was opened.
func TestHarness(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(ctx, path, Options{Harness: "demo@host-a"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	a, err := Attach(ctx, path, Options{Harness: "demo@host-a"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	ins, err := Inspect(ctx, path, Options{Harness: "ignored"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ins.Close() })
	for name, st := range map[string]*Store{"Open": s, "Attach": a, "Inspect": ins} {
		if got := st.Harness(); got != "demo@host-a" {
			t.Errorf("%s: Harness() = %q", name, got)
		}
	}
}

// A file that is not there, or holds no sekaisen tables, is ErrNotCreated to
// Attach and Inspect, with the words it always had.
func TestNotCreated(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.db")
	empty := filepath.Join(dir, "empty.db")
	db, err := sql.Open("sqlite", empty)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE other (x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if err := os.Chmod(empty, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{missing, empty} {
		for name, open := range map[string]func() (*Store, error){
			"Inspect": func() (*Store, error) { return Inspect(ctx, path, Options{}) },
			"Attach":  func() (*Store, error) { return Attach(ctx, path, Options{Harness: "h"}) },
		} {
			_, err := open()
			if !errors.Is(err, ErrNotCreated) || !strings.HasPrefix(err.Error(), "sqlitestore: "+path+" ") {
				t.Errorf("%s %s: %v", name, filepath.Base(path), err)
			}
		}
	}
	created := filepath.Join(dir, "created.db")
	s, err := Open(ctx, created, Options{Harness: "h"})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err := Inspect(ctx, created, Options{Harness: "other"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Attach(ctx, created, Options{Harness: "other"}); err == nil || errors.Is(err, ErrNotCreated) {
		t.Errorf("another harness: %v", err)
	}
}
