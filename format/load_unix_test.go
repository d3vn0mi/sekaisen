//go:build unix

package format

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A brief that is not a regular file, such as a named pipe, cannot be read:
// opening a pipe would wait for a writer for ever.
func TestLoadBriefNotARegularFile(t *testing.T) {
	file := workCopy(t)
	rewrite(t, file, "briefs/draft.md", "briefs/pipe.md")
	if err := syscall.Mkfifo(filepath.Join(filepath.Dir(file), "briefs", "pipe.md"), 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	loaded := make(chan *Loaded, 1)
	go func() {
		l, err := Load(file)
		if err != nil {
			l = &Loaded{Problems: []string{err.Error()}}
		}
		loaded <- l
	}()
	select {
	case l := <-loaded:
		wantLoadProblems(t, l, "brief briefs/pipe.md: cannot be read")
	case <-time.After(5 * time.Second):
		t.Fatal("loading a pipe as a brief did not return")
	}
}
