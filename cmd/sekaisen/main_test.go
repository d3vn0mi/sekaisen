package main

import (
	"bytes"
	"context"
	"errors"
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
