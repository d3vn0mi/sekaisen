package serve

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// sharedSocketPath is a shared socket's path in a fresh folder of the
// test user, its primary group, mode 0750.
func sharedSocketPath(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o750); err != nil { //nolint:gosec // the shared socket's folder must be 0750
		t.Fatal(err)
	}
	return filepath.Join(dir, "shared.sock")
}

func groupOf(t *testing.T, path string) int {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("no stat")
	}
	return int(st.Gid)
}

// leftovers are the entries of the socket's folder other than the socket
// and its lock.
func leftovers(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if n := e.Name(); n != filepath.Base(path) && n != filepath.Base(path)+".lock" {
			out = append(out, n)
		}
	}
	return out
}

func TestSharedSocketModes(t *testing.T) {
	path := sharedSocketPath(t)
	l, err := ListenShared(path, os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	if m := mode(t, path); m != 0o660 {
		t.Errorf("socket mode %04o", m)
	}
	if g := groupOf(t, path); g != os.Getgid() {
		t.Errorf("socket group %d", g)
	}
	if m := mode(t, filepath.Dir(path)); m != 0o750 {
		t.Errorf("the folder was changed to %04o", m)
	}
	if !dials(path) {
		t.Error("the socket does not answer at its path")
	}
	if left := leftovers(t, path); len(left) != 0 {
		t.Errorf("left in the folder: %v", left)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the socket outlived its listener: %v", err)
	}
}

// With a umask that leaves the socket open to everyone, it still reaches
// its path 0660: it is bound in a staging folder only serve's user can
// enter, and moved once its group and mode are set.
func TestSharedSocketLooseUmask(t *testing.T) {
	path := sharedSocketPath(t)
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	l, err := ListenShared(path, os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if m := mode(t, path); m != 0o660 {
		t.Errorf("socket mode %04o", m)
	}
	if left := leftovers(t, path); len(left) != 0 {
		t.Errorf("left in the folder: %v", left)
	}
}

func TestSharedSocketFolderRefused(t *testing.T) {
	path := sharedSocketPath(t)
	if err := os.Chmod(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // a folder at the wrong mode on purpose
		t.Fatal(err)
	}
	if _, err := ListenShared(path, os.Getgid()); err == nil || !strings.Contains(err.Error(), "it must be 0750") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a socket was made: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "absent", "s.sock")
	if _, err := ListenShared(missing, os.Getgid()); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("missing folder: %v", err)
	}
	if _, err := ListenShared("shared.sock", os.Getgid()); err == nil || !strings.Contains(err.Error(), "must be an absolute path") {
		t.Errorf("relative path: %v", err)
	}
}

// A group serve's user is not in cannot be set: the start fails, and
// nothing is left in the folder.
func TestSharedSocketGroupRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		// root may give a file any group; the refusal cannot happen.
		t.Log("running as root: the chown refusal is not reachable")
		return
	}
	path := sharedSocketPath(t)
	// The folder must have the group asked for; the chown of the socket is
	// what fails, so give the folder the test user's group and ask for
	// another group through the check's own gid.
	_, err := listenSharedWith(path, os.Getgid(), 0)
	if err == nil || !strings.Contains(err.Error(), "the shared socket's group") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a socket was left: %v", err)
	}
	if left := leftovers(t, path); len(left) != 0 {
		t.Errorf("left in the folder: %v", left)
	}
}

func TestSharedSocketStaleAndLive(t *testing.T) {
	path := sharedSocketPath(t)
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	_ = old.Close()
	l, err := ListenShared(path, os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if !dials(path) || mode(t, path) != 0o660 {
		t.Error("the new socket does not answer")
	}
	if _, err := ListenShared(path, os.Getgid()); err == nil || !strings.Contains(err.Error(), "another process holds the shared socket's lock") {
		t.Errorf("second listener: %v", err)
	}
	if !dials(path) {
		t.Error("the first listener's socket was removed")
	}
}
