package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunUsage(t *testing.T) {
	for name, args := range map[string][]string{
		"no state dir": {},
		"a stray word": {"--state-dir", "x", "extra"},
		"unknown flag": {"--nope"},
		"zero timeout": {"--state-dir", "x", "--timeout", "0s"},
		"bad duration": {"--state-dir", "x", "--timeout", "soon"},
	} {
		var out, errOut bytes.Buffer
		if code := run(context.Background(), args, &out, &errOut); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
		if out.Len() != 0 {
			t.Errorf("%s: stdout %q", name, out.String())
		}
	}
}

func TestRunFailsWhenTheGatewayIsNotThere(t *testing.T) {
	var out, errOut bytes.Buffer
	args := []string{"--url", "ws://127.0.0.1:1", "--state-dir", filepath.Join(t.TempDir(), "s"), "--timeout", "300ms"}
	if code := run(context.Background(), args, &out, &errOut); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	if !strings.HasPrefix(out.String(), "FAIL connect: ") {
		t.Errorf("output %q", out.String())
	}
}
