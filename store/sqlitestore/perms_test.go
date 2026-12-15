//go:build unix

package sqlitestore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

// A store file, or a -wal or -shm beside it, that others can reach is refused
// by every opener, and so is a symlink, which Open would otherwise follow.
func TestRefusesReachableFilesAndSymlinks(t *testing.T) {
	ctx := t.Context()
	newStore := func(t *testing.T) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "state.db")
		s, err := Open(ctx, path, Options{Harness: "h"})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() }) // keeps -wal and -shm in place
		return path
	}
	refused := func(t *testing.T, path, want string) {
		t.Helper()
		opens := map[string]func() (*Store, error){
			"open":    func() (*Store, error) { return Open(ctx, path, Options{Harness: "h"}) },
			"attach":  func() (*Store, error) { return Attach(ctx, path, Options{Harness: "h"}) },
			"inspect": func() (*Store, error) { return Inspect(ctx, path, Options{}) },
		}
		for name, open := range opens {
			s, err := open()
			if err == nil {
				_ = s.Close()
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s = %v, want %q", name, err, want)
			}
		}
	}

	for _, suffix := range []string{"", "-wal", "-shm"} {
		t.Run("group readable file"+suffix, func(t *testing.T) {
			path := newStore(t)
			if err := os.Chmod(path+suffix, 0o640); err != nil { //nolint:gosec // the test needs a group-readable file
				t.Fatal(err)
			}
			refused(t, path, "group or other")
		})
	}

	t.Run("symlink to a store", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "link.db")
		if err := os.Symlink(newStore(t), link); err != nil {
			t.Fatal(err)
		}
		refused(t, link, "symbolic link")
	})

	t.Run("dangling symlink creates nothing", func(t *testing.T) {
		dir := t.TempDir()
		target, link := filepath.Join(dir, "target.db"), filepath.Join(dir, "link.db")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if s, err := Open(ctx, link, Options{Harness: "h"}); err == nil {
			_ = s.Close()
			t.Fatal("Open followed a dangling symlink")
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Fatalf("the target exists: %v", err)
		}
	})

	t.Run("another user's file", func(t *testing.T) {
		fi, err := os.Stat(newStore(t))
		if err != nil {
			t.Fatal(err)
		}
		if err := privateTo(fi, os.Geteuid()+1); err == nil || !strings.Contains(err.Error(), "owned by") {
			t.Fatalf("privateTo another uid = %v", err)
		}
	})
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
