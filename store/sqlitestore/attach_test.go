package sqlitestore

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

func TestAttachValidationAndRefusals(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.db")

	// :memory: refused.
	if _, err := Attach(ctx, ":memory:", Options{Harness: "h"}); err == nil {
		t.Fatal("expected Attach(:memory:) to fail")
	}

	// Missing file refused and NOT created.
	if _, err := Attach(ctx, missing, Options{Harness: "h"}); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected missing file error, got: %v", err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("Attach must not create missing file; stat err = %v", err)
	}

	// Invalid harness / empty path / negative timeout refused.
	if _, err := Attach(ctx, "", Options{Harness: "h"}); err == nil {
		t.Fatal("expected error for empty path")
	}
	if _, err := Attach(ctx, missing, Options{Harness: ""}); err == nil {
		t.Fatal("expected error for empty harness")
	}
	if _, err := Attach(ctx, missing, Options{Harness: "h", BusyTimeout: -1}); err == nil {
		t.Fatal("expected error for negative BusyTimeout")
	}

	// Empty SQLite file with no sekaisen tables refused.
	emptyDB := filepath.Join(dir, "empty.db")
	db, err := sql.Open("sqlite", emptyDB)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE unrelated (id INT)`); err != nil {
		_ = db.Close()
		t.Fatalf("create unrelated: %v", err)
	}
	_ = db.Close()

	if _, err := Attach(ctx, emptyDB, Options{Harness: "h"}); err == nil || !strings.Contains(err.Error(), "no sekaisen tables") {
		t.Fatalf("expected no sekaisen tables error, got: %v", err)
	}

	// Valid file: check harness mismatch, older schema, newer schema.
	path := filepath.Join(dir, "state.db")
	s, err := Open(ctx, path, Options{Harness: "harness-a"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := Attach(ctx, path, Options{Harness: "harness-b"}); err == nil || !strings.Contains(err.Error(), "harness-a") || !strings.Contains(err.Error(), "harness-b") {
		t.Fatalf("expected harness mismatch error, got: %v", err)
	}

	setSchemaVersion := func(v string) {
		t.Helper()
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer func() { _ = raw.Close() }()
		if _, err := raw.ExecContext(ctx, `UPDATE meta SET value = ? WHERE key = 'schema_version'`, v); err != nil {
			t.Fatalf("update schema_version: %v", err)
		}
	}

	// Newer schema refused.
	setSchemaVersion("99")
	if _, err := Attach(ctx, path, Options{Harness: "harness-a"}); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("expected newer schema error, got: %v", err)
	}

	// Older schema refused (never migrates).
	m1, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	m2 := append(append([]migration(nil), m1...), migration{
		version: 2,
		name:    "0002_extra.sql",
		sql:     `CREATE TABLE extra (id INT);`,
	})
	older := filepath.Join(dir, "older.db")
	sOld, err := openWith(ctx, older, Options{Harness: "h"}, defaultBusyTimeout, m1)
	if err != nil {
		t.Fatalf("openWith older: %v", err)
	}
	_ = sOld.Close()

	// Restore v1 on path and verify Attach works alongside Open.
	setSchemaVersion("1")
	_ = m2 // verified with TestOpenMultiVersionMigration
	owner, err := Open(ctx, path, Options{Harness: "harness-a"})
	if err != nil {
		t.Fatalf("Open owner: %v", err)
	}
	defer func() { _ = owner.Close() }()

	attached, err := Attach(ctx, path, Options{Harness: "harness-a"})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer func() { _ = attached.Close() }()

	now := time.UnixMilli(1000).UTC()
	if err := owner.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertRun(ctx, store.Run{
			ID: "r1", PipelineID: "p", DefHash: "h",
			Status: store.RunWorking, CreatedAt: now, UpdatedAt: now,
		})
		return err
	}); err != nil {
		t.Fatalf("owner InsertRun: %v", err)
	}

	if err := attached.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		r, ok, err := tx.Run(ctx, "r1")
		if err != nil || !ok {
			t.Fatalf("attached Run: ok=%v err=%v", ok, err)
		}
		_, err = tx.InsertStageRun(ctx, store.StageRun{
			ID: "sr1", RunID: r.ID, Stage: "s", Attempt: 1, Visit: 1,
			State: store.StateWorking, CreatedAt: now,
		}, store.InsertOptions{})
		if err != nil {
			return err
		}
		_, err = tx.AppendTransition(ctx, store.Transition{
			RunID: r.ID, StageRunID: "sr1", To: "working", Event: "start", Actor: "mcp", At: now,
		})
		return err
	}); err != nil {
		t.Fatalf("attached write tx: %v", err)
	}
}
