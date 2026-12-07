package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// runVersion runs Main with the given version and returns what it printed.
func runVersion(t *testing.T, version string, argv ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Main(context.Background(), argv, IO{Out: &out, Err: &errOut}, Options{Version: version})
	return result{code, out.String(), errOut.String()}
}

func TestVersion(t *testing.T) {
	for _, c := range []struct {
		name    string
		version string
		argv    []string
		out     string
	}{
		{"alone", "v0.1.0", []string{"--version"}, "sekaisen v0.1.0\n"},
		{"anything after it is ignored", "v0.1.0", []string{"--version", "check", "x"}, "sekaisen v0.1.0\n"},
		{"no version set", "", []string{"--version"}, "sekaisen (devel)\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := runVersion(t, c.version, c.argv...)
			if r.code != 0 || r.out != c.out || r.err != "" {
				t.Errorf("got %+v", r)
			}
		})
	}
}

func TestVersionOnlyFirst(t *testing.T) {
	r := runVersion(t, "v1", "check", "--version")
	if r.code != 2 || r.out != "" || !strings.Contains(r.err, "usage: sekaisen check") {
		t.Errorf("check --version: %+v", r)
	}
}

func TestVersionWriteFailure(t *testing.T) {
	code := Main(context.Background(), []string{"--version"}, IO{Out: failingWriter{}, Err: failingWriter{}}, Options{})
	if code != 1 {
		t.Errorf("exit %d", code)
	}
}

func TestHelpListsVersion(t *testing.T) {
	for _, flag := range []string{"--help", "-h"} {
		r := cli(t, flag)
		if r.code != 0 || !strings.HasSuffix(r.out, "  --help                     show this text\n  --version                  print the version\n") {
			t.Errorf("%s: %+v", flag, r)
		}
	}
}
