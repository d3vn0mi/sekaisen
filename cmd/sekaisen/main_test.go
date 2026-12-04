package main

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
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
