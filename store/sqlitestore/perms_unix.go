//go:build unix

package sqlitestore

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// noFollow keeps Open from following a symbolic link put at the store's path.
const noFollow = syscall.O_NOFOLLOW

// checkPrivate refuses a store file, or the -wal or -shm beside it, that is a
// symbolic link, another user's, or open to group or others. The file has no
// grants of its own, so its owner and mode are the whole access boundary. A
// missing file passes.
func checkPrivate(path string) error {
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("sqlitestore: %w", err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("sqlitestore: %s is a symbolic link; name the file itself", p)
		}
		if err := privateTo(fi, os.Geteuid()); err != nil {
			return fmt.Errorf("sqlitestore: %s %w", p, err)
		}
	}
	return nil
}

// privateTo reports why fi is not uid's alone, or nil when it is.
func privateTo(fi os.FileInfo, uid int) error {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
		return fmt.Errorf("is owned by uid %d, not %d", st.Uid, uid)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("has mode %#o, open to group or other; chmod 600 it", perm)
	}
	return nil
}
