package serve

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	// procStderrMax is how much of a command's stderr is kept.
	procStderrMax = 2 << 10
	// procWaitDelay is how long a command's output may stay open after it
	// exits or is killed, as when it left a process behind that holds it.
	procWaitDelay = time.Second
)

// procResult is how one run of a command went.
type procResult struct {
	// stdout is at most the cap runProc was given; overflow reports that
	// the command wrote more.
	stdout   []byte
	overflow bool
	// stderr is the first 2 KiB the command wrote there.
	stderr []byte
	// err is the run's error, nil when the command exited 0.
	err error
	// timedOut reports that ctx ended and the run failed.
	timedOut bool
}

// runProc runs argv once, its program an absolute path from the
// configuration, with stdin on its standard input. It gets serve's
// environment without any variable whose name holds TOKEN, SECRET,
// PASSWORD or KEY, a working folder of /, and its own process group, which
// is killed when ctx ends and again once it exits, so nothing it started
// runs on. Up to stdoutMax bytes of its stdout are kept; with stdoutMax 0
// its stdout is discarded.
func runProc(ctx context.Context, argv []string, stdin []byte, stdoutMax int) procResult {
	//nolint:gosec // the operator's command, an absolute path from the configuration
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = "/"
	cmd.Env = filterEnv(os.Environ())
	cmd.Stdin = bytes.NewReader(stdin)
	stdout := &headWriter{max: stdoutMax}
	if stdoutMax > 0 {
		cmd.Stdout = stdout
	}
	stderr := &headWriter{max: procStderrMax}
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = procWaitDelay
	err := cmd.Run()
	if cmd.Process != nil {
		// Whatever it left behind in its group is killed too. The group
		// may be gone already.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	res := procResult{stdout: stdout.buf, overflow: stdout.over, stderr: stderr.buf, err: err}
	if ctx.Err() != nil && err != nil {
		res.timedOut = true
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// It exited, but left a process behind that holds its output.
		res.err = nil
	}
	return res
}

// filterEnv is env without the variables whose name holds TOKEN, SECRET,
// PASSWORD or KEY, in any case.
func filterEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		if strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") ||
			strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "KEY") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// headWriter keeps the first max bytes written to it and discards the
// rest, so the command never blocks on a full pipe; over reports that
// some were discarded.
type headWriter struct {
	max  int
	buf  []byte
	over bool
}

func (w *headWriter) Write(p []byte) (int, error) {
	room := w.max - len(w.buf)
	if room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
	}
	if len(p) > max(room, 0) {
		w.over = true
	}
	return len(p), nil
}
