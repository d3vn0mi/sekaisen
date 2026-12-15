package sqlitestore

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestOpenFileAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")

	s, err := Open(ctx, path, Options{Harness: "test@local"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var journalMode string
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}
	var syncMode int
	if err := s.db.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&syncMode); err != nil {
		t.Fatalf("PRAGMA synchronous: %v", err)
	}
	if syncMode != 2 { // FULL == 2
		t.Fatalf("synchronous = %d, want 2 (FULL)", syncMode)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Closing twice is idempotent.
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	s2, err := Open(ctx, path, Options{Harness: "test@local"})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
}

func TestOpenMemoryIsolated(t *testing.T) {
	ctx := context.Background()
	s1, err := Open(ctx, ":memory:", Options{Harness: "h1"})
	if err != nil {
		t.Fatalf("Open s1: %v", err)
	}
	defer func() { _ = s1.Close() }()

	// A second :memory: store with a different harness must not collide.
	s2, err := Open(ctx, ":memory:", Options{Harness: "h2"})
	if err != nil {
		t.Fatalf("Open s2: %v", err)
	}
	defer func() { _ = s2.Close() }()
}

func TestOpenValidation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")

	cases := []struct {
		name string
		path string
		opts Options
	}{
		{"empty path", "", Options{Harness: "h"}},
		{"empty harness", path, Options{Harness: ""}},
		{"bad harness chars", path, Options{Harness: "bad/harness"}},
		{"harness too long", path, Options{Harness: strings.Repeat("a", 65)}},
		{"negative timeout", path, Options{Harness: "h", BusyTimeout: -1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Open(ctx, tc.path, tc.opts); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestOpenHarnessMismatchAndNewerSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")

	s, err := Open(ctx, path, Options{Harness: "harness-a"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	_, err = Open(ctx, path, Options{Harness: "harness-b"})
	if err == nil || !strings.Contains(err.Error(), "harness-a") || !strings.Contains(err.Error(), "harness-b") {
		t.Fatalf("expected harness mismatch error naming both, got: %v", err)
	}

	// Simulate a newer schema version written by a future build.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE meta SET value = '99' WHERE key = 'schema_version'`); err != nil {
		_ = db.Close()
		t.Fatalf("bump schema_version: %v", err)
	}
	_ = db.Close()

	_, err = Open(ctx, path, Options{Harness: "harness-a"})
	if err == nil || !strings.Contains(err.Error(), "version 99") {
		t.Fatalf("expected newer schema error, got: %v", err)
	}
}

// The TypeScript build also recorded schema_version 1, with no harness and
// other columns: it is refused by name, not by a later missing column.
func TestRefusesTypeScriptStore(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ts.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		CREATE TABLE runs (run_id TEXT PRIMARY KEY);
		INSERT INTO meta VALUES ('schema_version', '1'), ('engine_version', '0.1.0')`); err != nil {
		t.Fatalf("write the old store: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	opens := map[string]func() (*Store, error){
		"open":    func() (*Store, error) { return Open(ctx, path, Options{Harness: "h"}) },
		"attach":  func() (*Store, error) { return Attach(ctx, path, Options{Harness: "h"}) },
		"inspect": func() (*Store, error) { return Inspect(ctx, path, Options{}) },
	}
	for name, open := range opens {
		t.Run(name, func(t *testing.T) {
			s, err := open()
			if err == nil {
				_ = s.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "TypeScript") {
				t.Fatalf("got %v, want a refusal naming the TypeScript build", err)
			}
		})
	}
}

func TestOpenSpecialCharactersInPath(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "dir with spaces #1")
	path := filepath.Join(dir, "state%20?.db")
	// Ensure parent exists because SQLite won't create directories.
	if err := mkdirAll(dir); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	s, err := Open(ctx, path, Options{Harness: "special@1"})
	if err != nil {
		t.Fatalf("Open special path: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestOpenConcurrentGoroutines(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "concurrent.db")

	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	stores := make(chan *Store, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(ctx, path, Options{Harness: "conc@1"})
			if err != nil {
				errs <- err
				return
			}
			stores <- s
		}()
	}
	wg.Wait()
	close(errs)
	close(stores)

	for err := range errs {
		t.Errorf("concurrent Open failed: %v", err)
	}
	for s := range stores {
		_ = s.Close()
	}
}

func TestOpenTxLockImmediate(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "txlock.db")

	s1, err := Open(ctx, path, Options{Harness: "h", BusyTimeout: 50 * 1e6})
	if err != nil {
		t.Fatalf("Open s1: %v", err)
	}
	defer func() { _ = s1.Close() }()

	s2, err := Open(ctx, path, Options{Harness: "h", BusyTimeout: 50 * 1e6})
	if err != nil {
		t.Fatalf("Open s2: %v", err)
	}
	defer func() { _ = s2.Close() }()

	// s1 starts a transaction. With _txlock=immediate, s1 holds the write lock
	// immediately even before running any write statement.
	tx1, err := s1.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("s1 BeginTx: %v", err)
	}
	defer func() { _ = tx1.Rollback() }()

	// s2 trying to start a write transaction must block until BusyTimeout and
	// fail with SQLITE_BUSY.
	tx2, err := s2.db.BeginTx(ctx, nil)
	if err == nil {
		_ = tx2.Rollback()
		t.Fatalf("expected SQLITE_BUSY from s2 BeginTx when s1 holds IMMEDIATE lock")
	}
	if !isBusyError(err) {
		t.Fatalf("expected busy error, got: %v", err)
	}
}
