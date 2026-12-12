package sqlitestore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func mkdirAll(dir string) error {
	return os.MkdirAll(dir, 0o750)
}

func TestParseMigrationsValidation(t *testing.T) {
	t.Run("valid consecutive", func(t *testing.T) {
		fsys := fstest.MapFS{
			"migrations/0002_two.sql": {Data: []byte("SELECT 2;")},
			"migrations/0001_one.sql": {Data: []byte("SELECT 1;")},
		}
		got, err := parseMigrations(fsys)
		if err != nil {
			t.Fatalf("parseMigrations: %v", err)
		}
		if len(got) != 2 || got[0].version != 1 || got[1].version != 2 {
			t.Fatalf("unexpected migrations: %+v", got)
		}
	})

	t.Run("bad filename", func(t *testing.T) {
		fsys := fstest.MapFS{
			"migrations/init.sql": {Data: []byte("SELECT 1;")},
		}
		if _, err := parseMigrations(fsys); err == nil {
			t.Fatal("expected error for bad filename")
		}
	})

	t.Run("non-consecutive versions", func(t *testing.T) {
		fsys := fstest.MapFS{
			"migrations/0001_one.sql":   {Data: []byte("SELECT 1;")},
			"migrations/0003_three.sql": {Data: []byte("SELECT 3;")},
		}
		if _, err := parseMigrations(fsys); err == nil {
			t.Fatal("expected error for gap in versions")
		}
	})
}

func TestOpenMultiVersionMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "migrate.db")

	m1, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	s1, err := openWith(ctx, path, Options{Harness: "mig@1"}, defaultBusyTimeout, m1)
	if err != nil {
		t.Fatalf("openWith v1: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("Close v1: %v", err)
	}

	// Open with a synthetic v2 migration.
	m2 := append(append([]migration(nil), m1...), migration{
		version: 2,
		name:    "0002_test_col.sql",
		sql:     `ALTER TABLE meta ADD COLUMN note TEXT;`,
	})
	s2, err := openWith(ctx, path, Options{Harness: "mig@1"}, defaultBusyTimeout, m2)
	if err != nil {
		t.Fatalf("openWith v2: %v", err)
	}
	defer func() { _ = s2.Close() }()

	var v string
	if err := s2.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&v); err != nil {
		t.Fatalf("read schema_version: %v", err)
	}
	if v != "2" {
		t.Fatalf("schema_version = %q, want 2", v)
	}

	// Attach with v1 build must refuse the v2 file.
	if _, err := Attach(ctx, path, Options{Harness: "mig@1"}); err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("expected Attach to refuse v2, got: %v", err)
	}
}
