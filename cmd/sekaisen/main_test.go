package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"
)

// build builds sekaisen into the test's own folder.
func build(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "sekaisen")
	out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput() //nolint:gosec // the go tool building this package into the test's folder
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// TestBinary: the program's exit codes and where its usage goes.
func TestBinary(t *testing.T) {
	bin := build(t)
	for _, c := range []struct {
		name     string
		argv     []string
		code     int
		stdout   string // a prefix
		stderr   string // a prefix
		quietOut bool
	}{
		{"no argument", nil, 2, "", "usage: sekaisen <command> [options]\n", true},
		{"--help", []string{"--help"}, 0, "usage: sekaisen <command> [options]\n", "", false},
		{"-h", []string{"-h", "check"}, 0, "usage: sekaisen <command> [options]\n", "", false},
		{"an unknown command", []string{"bogus"}, 2, "", "unknown command: bogus\nusage: sekaisen <command> [options]\n", true},
		{"a command's usage error", []string{"check"}, 2, "", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, c.argv...) //nolint:gosec // the binary this test built, with the test's own arguments
			var out, errOut bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errOut
			code := 0
			if err := cmd.Run(); err != nil {
				var ee *exec.ExitError
				if !errors.As(err, &ee) {
					t.Fatal(err)
				}
				code = ee.ExitCode()
			}
			if code != c.code || !strings.HasPrefix(out.String(), c.stdout) || !strings.HasPrefix(errOut.String(), c.stderr) ||
				(c.quietOut && out.Len() != 0) || (c.code == 0 && errOut.Len() != 0) || (c.code == 2 && errOut.Len() == 0) {
				t.Errorf("exit %d\nstdout %q\nstderr %q", code, out.String(), errOut.String())
			}
		})
	}
}

func TestResolveVersion(t *testing.T) {
	info := func(v string) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) { return &debug.BuildInfo{Main: debug.Module{Version: v}}, true }
	}
	none := func() (*debug.BuildInfo, bool) { return nil, false }
	for _, c := range []struct {
		name, linked string
		read         func() (*debug.BuildInfo, bool)
		want         string
	}{
		{"linked", "v0.0.0-test", info("v0.1.0"), "v0.0.0-test"},
		{"build information", "", info("v0.1.0"), "v0.1.0"},
		{"empty build information version", "", info(""), "(devel)"},
		{"no build information", "", none, "(devel)"},
	} {
		if got := resolveVersion(c.linked, c.read); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// TestBinaryVersion: a binary built with a linked version prints it, and
// whatever follows --version is ignored.
func TestBinaryVersion(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "sekaisen")
	out, err := exec.Command("go", "build", "-ldflags", "-X main.version=v0.0.0-test", "-o", bin, ".").CombinedOutput() //nolint:gosec // the go tool building this package into the test's folder
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for _, argv := range [][]string{{"--version"}, {"--version", "check", "x"}} {
		got, err := exec.Command(bin, argv...).Output() //nolint:gosec // the binary this test built
		if err != nil || string(got) != "sekaisen v0.0.0-test\n" {
			t.Errorf("%q: %q, %v", argv, got, err)
		}
	}
}

// TestReloadOnHangup: each SIGHUP calls reload while it is armed, and none
// after stop.
func TestReloadOnHangup(t *testing.T) {
	calls := make(chan struct{}, 4)
	stop := reloadOnHangup(func() { calls <- struct{}{} })
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-calls:
	case <-time.After(5 * time.Second):
		t.Fatal("no reload after SIGHUP")
	}
	stop()
	if len(calls) != 0 {
		t.Error("a second reload")
	}
}

// stopHelperEnv makes the test binary run stopHelper instead of the tests.
const stopHelperEnv = "SEKAISEN_TEST_STOP_HELPER"

// stopHelper is a command that keeps shutting down long after its context
// ends, as serve can for over a minute.
func stopHelper() {
	ctx, stop := stopContext()
	fmt.Println("ready")
	<-ctx.Done()
	fmt.Println("stopping")
	time.Sleep(time.Minute)
	stop()
	os.Exit(0)
}

func TestMain(m *testing.M) {
	if os.Getenv(stopHelperEnv) == "1" {
		stopHelper()
	}
	os.Exit(m.Run())
}

// TestSecondSignalEnds: the first SIGINT ends the command's context; a
// second one ends the process, however long the shutdown takes.
func TestSecondSignalEnds(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$") //nolint:gosec // the test binary itself, as the helper
	cmd.Env = append(os.Environ(), stopHelperEnv+"=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	lines := bufio.NewScanner(out)
	expect := func(want string) {
		t.Helper()
		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("got %q, want %q: %v", lines.Text(), want, lines.Err())
		}
	}
	expect("ready")
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	expect("stopping")
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// The context stops catching signals just after it ends; send until one
	// lands.
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case err := <-done:
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("exit: %v", err)
			}
			if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGINT {
				t.Fatalf("exit: %v", err)
			}
			return
		case <-tick.C:
			_ = cmd.Process.Signal(os.Interrupt)
		case <-deadline:
			t.Fatal("a second SIGINT did not end the process")
		}
	}
}

// TestStopContextEndsOnSignal: SIGINT ends the context, in process.
func TestStopContextEndsOnSignal(t *testing.T) {
	ctx, stop := stopContext()
	defer stop()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("SIGINT did not end the context")
	}
}
