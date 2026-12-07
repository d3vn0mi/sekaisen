package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// result is what one call of a command printed.
type result struct {
	code     int
	out, err string
}

// lines is the output split into lines, without the last newline.
func (r result) lines() []string {
	return strings.Split(strings.TrimSuffix(r.out, "\n"), "\n")
}

// cli runs Main with argv in the test's working directory.
func cli(t *testing.T, argv ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Main(context.Background(), argv, IO{Out: &out, Err: &errOut}, Options{})
	return result{code, out.String(), errOut.String()}
}

// fixture is the absolute path of a fixture definition, as the reference's
// tests name them.
func fixture(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "testdata", "fixtures", "defs", name, "pipeline.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheckCleanFile(t *testing.T) {
	good := fixture(t, "review-loop")
	r := cli(t, "check", good)
	lines := r.lines()
	if r.code != 0 || lines[0] != good+": info policy providers: fleet" || lines[len(lines)-1] != "check: 0 errors, 0 warnings" || r.err != "" {
		t.Errorf("got %+v", r)
	}
}

func TestCheckBrokenFile(t *testing.T) {
	bad := fixture(t, "unbounded")
	r := cli(t, "check", bad)
	lines := r.lines()
	if r.code != 1 || !strings.Contains(r.out, bad+": error termination [a] cycle a → b → a is unbounded\n") || lines[len(lines)-1] != "check: 1 errors, 0 warnings" {
		t.Errorf("got %+v", r)
	}
}

func TestCheckUnregisteredHostNamesWarn(t *testing.T) {
	r := cli(t, "check", fixture(t, "hosted"))
	lines := r.lines()
	if r.code != 0 || !strings.Contains(r.out, "warning references [c] check demo.ready is not registered by the host") || lines[len(lines)-1] != "check: 0 errors, 1 warnings" {
		t.Errorf("got %+v", r)
	}
}

func TestCheckJSON(t *testing.T) {
	bad := fixture(t, "unbounded")
	r := cli(t, "check", "--json", bad)
	if r.code != 1 {
		t.Errorf("code %d", r.code)
	}
	var rows []map[string]string
	if err := json.Unmarshal([]byte(r.out), &rows); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"file": bad, "check": "termination", "severity": "error", "stage": "a", "message": "cycle a → b → a is unbounded"}
	found := false
	for _, row := range rows {
		if len(row) == len(want) && row["file"] == want["file"] && row["check"] == want["check"] && row["severity"] == want["severity"] && row["stage"] == want["stage"] && row["message"] == want["message"] {
			found = true
		}
	}
	if !found {
		t.Errorf("no termination row in %s", r.out)
	}
	// Key order: file, check, severity, stage (left out when empty), message.
	if !strings.Contains(r.out, "{\n    \"file\": \""+bad+"\",\n    \"check\": \"termination\",\n    \"severity\": \"error\",\n    \"stage\": \"a\",\n    \"message\": ") {
		t.Errorf("key order: %s", r.out)
	}
	if !strings.HasSuffix(r.out, "\n]\n") {
		t.Errorf("no final newline: %q", r.out)
	}
}

func TestCheckUsageErrors(t *testing.T) {
	good := fixture(t, "review-loop")
	for _, argv := range [][]string{{"check"}, {"check", "--nope", good}, {"check", "--help", "--nope"}, {"check", "--json=1", good}, {"check", "-h"}} {
		r := cli(t, argv...)
		if r.code != 2 || r.out != "" || !strings.HasSuffix(r.err, "usage: sekaisen check <file...> [--json]\n") {
			t.Errorf("%q: got %+v", argv, r)
		}
	}
	if r := cli(t, "check", "--nope", good); r.err != "unknown option --nope\nusage: sekaisen check <file...> [--json]\n" {
		t.Errorf("got %q", r.err)
	}
}

func TestCheckHelp(t *testing.T) {
	r := cli(t, "check", "--help", "--json", "x")
	if r.code != 0 || r.out != "usage: sekaisen check <file...> [--json]\n" || r.err != "" {
		t.Errorf("got %+v", r)
	}
}

func TestCheckMissingFile(t *testing.T) {
	good := fixture(t, "review-loop")
	r := cli(t, "check", "/nonexistent/p.yaml", good)
	lines := r.lines()
	if r.code != 1 || !strings.Contains(r.out, "/nonexistent/p.yaml: error load ") || !strings.Contains(r.out, good+": info policy") || lines[len(lines)-1] != "check: 1 errors, 0 warnings" {
		t.Errorf("got %+v", r)
	}
	// The error names the file as given, not the absolute path the loader
	// opened.
	r = cli(t, "check", "nope.yaml")
	if r.lines()[0] != "nope.yaml: error load open nope.yaml: no such file or directory" {
		t.Errorf("got %q", r.out)
	}
	r = cli(t, "check", "--json", "nope.yaml")
	if !strings.Contains(r.out, "\"message\": \"open nope.yaml: no such file or directory\"") {
		t.Errorf("got %q", r.out)
	}
}

func TestCheckCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out, errOut bytes.Buffer
	file := fixture(t, "review-loop")
	code := Check(ctx, []string{file}, IO{Out: &out, Err: &errOut})
	if code != 1 || out.Len() != 0 || errOut.String() != file+": error check context canceled\n" {
		t.Errorf("got %d %q %q", code, out.String(), errOut.String())
	}
}

// failingWriter refuses every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestOutputThatCannotBeWrittenFails(t *testing.T) {
	good := fixture(t, "review-loop")
	for _, argv := range [][]string{{"check", good}, {"check", "--help"}, {"--help"}, {"render", good}} {
		if code := Main(context.Background(), argv, IO{Out: failingWriter{}, Err: failingWriter{}}, Options{}); code != 1 {
			t.Errorf("%q: code %d, want 1", argv, code)
		}
	}
}

func TestMainUsage(t *testing.T) {
	r := cli(t)
	if r.code != 2 || r.out != "" || r.err != usage {
		t.Errorf("no command: %+v", r)
	}
	for _, argv := range [][]string{{"--help"}, {"-h"}, {"--help", "x"}, {"-h", "--nope"}} {
		if r := cli(t, argv...); r.code != 0 || r.out != usage || r.err != "" {
			t.Errorf("%q: %+v", argv, r)
		}
	}
	r = cli(t, "frobnicate")
	if r.code != 2 || r.out != "" || r.err != "unknown command: frobnicate\n"+usage {
		t.Errorf("unknown command: %+v", r)
	}
	if !slices.Contains(strings.Split(usage, "\n"), "  --help                     show this text") {
		t.Error("the usage lost its --help line")
	}
}
