package sqlitestore

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A new store file, and the -wal and -shm beside it, must not be readable by
// other users: the file holds run inputs and token hashes.
func TestOpenCreatesOwnerOnlyFiles(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(ctx, path, Options{Harness: "test@local"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if mode := fi.Mode().Perm(); mode&0o077 != 0 {
			t.Errorf("%s mode = %o, want no group or other access", filepath.Base(p), mode)
		}
	}
}

// Attach checks the metadata without taking the write lock, so it succeeds
// while another connection holds an open write transaction.
func TestAttachDoesNotNeedTheWriteLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	owner, err := Open(ctx, path, Options{Harness: "test@local"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = owner.Close() }()

	tx, err := owner.db.BeginTx(ctx, nil) // _txlock=immediate: holds the write lock
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	a, err := Attach(ctx, path, Options{Harness: "test@local", BusyTimeout: 200_000_000})
	if err != nil {
		t.Fatalf("Attach while a writer is open: %v", err)
	}
	_ = a.Close()
}
