package serve

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// ListenShared opens the shared socket at path for the group gid. The
// folder must exist, be a folder and not a link, belong to this user, have
// the group gid and mode 0750 (checkSharedSocketDir); it is never made or
// changed. Since the group can enter the folder, the socket never sits in
// it with the mode the umask left: it is bound in a fresh staging folder of
// this user's, mode 0700, beside it, given the group gid and mode 0660
// there, then moved to path. The listener holds <path>.lock until it
// closes, and closing removes the socket.
func ListenShared(path string, gid int) (net.Listener, error) {
	return listenSharedWith(path, gid, gid)
}

// listenSharedWith is ListenShared with the folder's group and the
// socket's group apart, so a test can make the socket's chown fail.
func listenSharedWith(path string, folderGid, socketGid int) (net.Listener, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("serve: the shared socket %s must be an absolute path", path)
	}
	dir := filepath.Dir(path)
	if msg := checkSharedSocketDir(dir, os.Geteuid(), folderGid); msg != "" {
		return nil, fmt.Errorf("serve: shared socket %s: %s", path, msg)
	}
	lock, err := lockSocket(path, "shared socket")
	if err != nil {
		return nil, err
	}
	l, err := bindShared(path, socketGid)
	if err != nil {
		_ = lock.Close() // the bind's error is the one to report
		return nil, err
	}
	return &sharedListener{UnixListener: l, path: path, lock: lock}, nil
}

// bindShared removes a stale socket at path, then binds the socket in a
// staging folder, sets its group and mode, and moves it to path.
func bindShared(path string, gid int) (*net.UnixListener, error) {
	if err := clearStaleSocket(path, "shared socket"); err != nil {
		return nil, err
	}
	staging, err := os.MkdirTemp(filepath.Dir(path), ".shared-")
	if err != nil {
		return nil, fmt.Errorf("serve: the shared socket's staging folder: %w", err)
	}
	// MkdirTemp makes it 0700 whatever the umask; the socket is reachable
	// through it by this user only until it moves.
	// A staging folder that cannot be removed is an empty folder of this
	// user's, closed to others; the next start makes a new one beside it.
	defer func() { _ = os.RemoveAll(staging) }()
	staged := filepath.Join(staging, filepath.Base(path))
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: staged, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("serve: open the shared socket: %w", err)
	}
	// The listener is bound to the staging name; once moved, closing it
	// must not unlink that name but the socket's own path, which Close does.
	l.SetUnlinkOnClose(false)
	fail := func(format string, err error) (*net.UnixListener, error) {
		_ = l.Close() // the step's error is the one to report
		return nil, fmt.Errorf(format, err)
	}
	if err := os.Chown(staged, -1, gid); err != nil {
		return fail("serve: the shared socket's group: %w", err)
	}
	if err := os.Chmod(staged, 0o660); err != nil { //nolint:gosec // the shared socket is for its group: 0660 is its point
		return fail("serve: the shared socket's mode: %w", err)
	}
	if err := os.Rename(staged, path); err != nil {
		return fail("serve: move the shared socket into place: %w", err)
	}
	return l, nil
}

// sharedListener is the shared socket's listener: it removes the socket at
// its path on close, then releases the lock.
type sharedListener struct {
	*net.UnixListener
	path string
	lock *os.File
}

// Close stops the listener, removes the socket, and releases the lock.
func (l *sharedListener) Close() error {
	err := l.UnixListener.Close()
	if rerr := os.Remove(l.path); err == nil && rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		err = rerr
	}
	if lerr := l.lock.Close(); err == nil {
		err = lerr
	}
	return err
}
