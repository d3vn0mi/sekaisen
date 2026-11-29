//go:build unix

package format

import (
	"path/filepath"
	"syscall"
	"testing"
)

// A brief that is not a regular file, such as a named pipe, cannot be read:
// opening a pipe would wait for a writer for ever.
func TestLoadBriefNotARegularFile(t *testing.T) {
	file := workCopy(t)
	rewrite(t, file, "briefs/draft.md", "briefs/pipe.md")
	if err := syscall.Mkfifo(filepath.Join(filepath.Dir(file), "briefs", "pipe.md"), 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	// Before the check, Load waited here for a writer for ever, so a
	// regression ends at the test binary's timeout.
	wantLoadProblems(t, mustLoadFile(t, file), "brief briefs/pipe.md: cannot be read")
}
