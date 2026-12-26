package serve

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/d3vn0mi/sekaisen/internal/proc"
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
	cmd.Env = proc.FilterEnv(os.Environ(), nil)
	cmd.Stdin = bytes.NewReader(stdin)
	stdout := &proc.HeadWriter{Max: stdoutMax}
	if stdoutMax > 0 {
		cmd.Stdout = stdout
	}
	stderr := &proc.HeadWriter{Max: procStderrMax}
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
	res := procResult{stdout: stdout.Buf, overflow: stdout.Over, stderr: stderr.Buf, err: err}
	if ctx.Err() != nil && err != nil {
		res.timedOut = true
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// It exited, but left a process behind that holds its output.
		res.err = nil
	}
	return res
}
