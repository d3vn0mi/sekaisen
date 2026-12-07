package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/simulate"
)

// fixLoopScript is the absolute path of one of fix-loop's scripts.
func fixLoopScript(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(filepath.Dir(fixture(t, "fix-loop")), "scripts", name+".yaml")
}

// writeTemp writes text to a file name in a new temporary folder and
// returns its path.
func writeTemp(t *testing.T, dir, name, text string) string {
	t.Helper()
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestSimulatePrintsLogStatusAndCoverage(t *testing.T) {
	r := cli(t, "simulate", fixture(t, "fix-loop"), "--script", fixLoopScript(t, "happy"))
	lines := r.lines()
	if r.code != 0 || r.err != "" || lines[0] != "1 [run] run_created: - -> working by simulator" {
		t.Fatalf("got %+v", r)
	}
	if !slices.Contains(lines, "4 [draft] stage_completed drafted: working -> completed by agent:drafter") {
		t.Errorf("no completed draft in %q", lines)
	}
	want := []string{
		"status: completed",
		"edges: 3/9",
		"untaken: draft.blocked, check.fail[0], check.fail[1], review.approve, review.reject, review.on_timeout",
	}
	if got := lines[len(lines)-3:]; !slices.Equal(got, want) {
		t.Errorf("last lines %q, want %q", got, want)
	}
}

func TestSimulateOvertakenEntryIsANote(t *testing.T) {
	script := writeTemp(t, t.TempDir(), "script.yaml", "inputs: { topic: rust }\nstages:\n  check: [ { outcome: pass, after: 1h } ]")
	r := cli(t, "simulate", fixture(t, "fix-loop"), "--script", script)
	if r.code != 0 || !strings.Contains(r.out, "note: overtaken: check: outcome pass was due after the stage run had moved on\n") {
		t.Errorf("got %+v", r)
	}
}

func TestSimulateFailedEndExitsZero(t *testing.T) {
	r := cli(t, "simulate", fixture(t, "fix-loop"), "--script", fixLoopScript(t, "stuck"))
	if r.code != 0 || !strings.Contains(r.out, "[review] gate_timeout: input_required -> failed") || !strings.Contains(r.out, "status: failed\n") {
		t.Errorf("got %+v", r)
	}
}

func TestSimulateNoEndExitsOne(t *testing.T) {
	// No deadline: a turn that never answers holds the run for ever.
	dir := t.TempDir()
	file := writeTemp(t, dir, "pipeline.yaml", strings.Join([]string{
		"format: 1",
		"id: hang",
		"version: 1",
		"start: a",
		"stages:",
		"  a:",
		"    type: agent",
		"    agent: drafter",
		"    session: run",
		"    brief: a.md",
		"    outcomes: { done: { next: done } }",
		"  done: { type: end, status: completed }",
		"  failed: { type: end, status: failed }",
		"",
	}, "\n"))
	writeTemp(t, dir, "a.md", "Do it.\n")
	script := writeTemp(t, dir, "script.yaml", "stages:\n  a: [ { ending: timeout } ]\n")
	r := cli(t, "simulate", file, "--script", script)
	if r.code != 1 || !strings.Contains(r.out, "status: working (did not reach an end)\n") ||
		!regexp.MustCompile(`(?m)^problem: stalled: `).MatchString(r.out) {
		t.Errorf("got %+v", r)
	}
}

// The flag before the positional, through Main and the command's own
// options.
func TestSimulateJSONPrintsTheWholeResult(t *testing.T) {
	r := cli(t, "simulate", "--json", fixture(t, "fix-loop"), "--script", fixLoopScript(t, "happy"))
	if r.code != 0 || r.err != "" {
		t.Fatalf("got %+v", r)
	}
	var result struct {
		Status     string `json:"status"`
		ReachedEnd bool   `json:"reachedEnd"`
		Log        []map[string]any
		Coverage   struct{ Taken []string }
		Problems   []string
	}
	if err := json.Unmarshal([]byte(r.out), &result); err != nil {
		t.Fatal(err)
	}
	if result.Status != "completed" || !result.ReachedEnd || result.Problems == nil || len(result.Problems) != 0 ||
		!slices.Equal(result.Coverage.Taken, []string{"draft.drafted", "check.pass", "publish.next"}) {
		t.Errorf("got %+v", result)
	}
	first, _ := json.Marshal(result.Log[0])
	if string(first) != `{"actor":"simulator","event":"run_created","from":null,"run_stage":"run","seq":1,"to":"working"}` {
		t.Errorf("first line %s", first)
	}
	if !strings.HasPrefix(r.out, "{\n  \"status\": \"completed\",\n  \"reachedEnd\": true,\n") || !strings.HasSuffix(r.out, "}\n") {
		t.Errorf("not indented as the reference: %q", r.out)
	}
}

func TestSimulateScriptProblems(t *testing.T) {
	script := writeTemp(t, t.TempDir(), "script.yaml", "inputs: { topic: rust }\nstages:\n  nope: [ { outcome: x } ]\n  draft: [ { outcome: maybe } ]\n")
	r := cli(t, "simulate", fixture(t, "fix-loop"), "--script", script)
	want := script + ": error script stages.nope: no stage named nope\n" +
		script + ": error script stages.draft[0]: unknown outcome \"maybe\"; declared: drafted, blocked\n"
	if r.code != 1 || r.err != want || r.out != "" {
		t.Errorf("got %+v", r)
	}
}

func TestSimulateMissingFiles(t *testing.T) {
	r := cli(t, "simulate", "/nonexistent/p.yaml", "--script", fixLoopScript(t, "happy"))
	if r.code != 1 || !strings.HasPrefix(r.err, "/nonexistent/p.yaml: error load ") || r.out != "" {
		t.Errorf("got %+v", r)
	}
	r = cli(t, "simulate", fixture(t, "fix-loop"), "--script", "/nonexistent/s.yaml")
	if r.code != 1 || r.err != "/nonexistent/s.yaml: error load open /nonexistent/s.yaml: no such file or directory\n" {
		t.Errorf("got %+v", r)
	}
}

func TestSimulateDefinitionWithProblems(t *testing.T) {
	file := writeTemp(t, t.TempDir(), "pipeline.yaml", "format: 1\nid: x\n")
	r := cli(t, "simulate", file, "--explore")
	if r.code != 1 || r.out != "" || !strings.HasPrefix(r.err, file+": error load ") {
		t.Errorf("got %+v", r)
	}
	for _, line := range strings.Split(strings.TrimSuffix(r.err, "\n"), "\n") {
		if !strings.HasPrefix(line, file+": error load ") {
			t.Errorf("line %q", line)
		}
	}
}

func TestSimulateUsageErrors(t *testing.T) {
	file, happy := fixture(t, "fix-loop"), fixLoopScript(t, "happy")
	usageLine := "usage: " + simulateUsage + "\n"
	for _, argv := range [][]string{
		{"simulate"},
		{"simulate", file},
		{"simulate", file, "extra", "--script", happy},
		{"simulate", file, "--script", happy, "--nope"},
		{"simulate", file, "--script", happy, "--explore"},
		{"simulate", file, "--script", happy, "--max-paths", "5"},
		{"simulate", file, "--script", happy, "--max-depth", "0"},
		{"simulate", file, "--script", happy, "--max-steps", "5"},
	} {
		r := cli(t, argv...)
		if r.code != 2 || r.out != "" || !strings.HasSuffix(r.err, usageLine) {
			t.Errorf("%q: got %+v", argv, r)
		}
	}
	counts := "--max-depth takes a whole number, --max-paths and --max-steps positive ones\n" + usageLine
	for _, bad := range [][]string{
		{"--max-depth", "x"},
		{"--max-depth=-1"},
		{"--max-depth", "1.5"},
		{"--max-depth", "٣"}, // a digit, but not an ASCII one
		{"--max-depth", " 1"},
		{"--max-depth="},
		{"--max-paths", "0"},
		{"--max-paths", "00"},
		{"--max-paths", "1.5"},
		{"--max-steps", "0"},
		{"--max-steps", "1e3"},
		{"--max-steps", "-"},
	} {
		r := cli(t, append([]string{"simulate", file, "--explore"}, bad...)...)
		if r.code != 2 || r.err != counts {
			t.Errorf("%q: got %+v", bad, r)
		}
	}
	// The counts are checked before the mode and the positionals.
	if r := cli(t, "simulate", "--max-paths", "0"); r.err != counts {
		t.Errorf("got %+v", r)
	}
}

func TestSimulateExploreClean(t *testing.T) {
	r := cli(t, "simulate", fixture(t, "fix-loop"), "--explore")
	lines := r.lines()
	if r.code != 0 || !regexp.MustCompile(`^explore: \d+ paths, 0 problems$`).MatchString(lines[0]) ||
		!slices.Equal(lines[1:], []string{"edges: 9/9"}) {
		t.Errorf("got %+v", r)
	}
}

func TestSimulateExploreProblem(t *testing.T) {
	r := cli(t, "simulate", fixture(t, "unbounded"), "--explore")
	lines := r.lines()
	if r.code != 1 || !regexp.MustCompile(`^explore: \d+ paths, [1-9]\d* problems$`).MatchString(lines[0]) {
		t.Fatalf("got %+v", r)
	}
	// Grouped by kind and stage, with the shortest path of each group.
	if !slices.Contains(lines, "problem: step_limit at a (7 paths): a:ok → b:bad → a:ok") || lines[len(lines)-1] != "edges: 3/3" {
		t.Errorf("got %q", lines)
	}
}

func TestSimulateExploreMaxSteps(t *testing.T) {
	r := cli(t, "simulate", fixture(t, "fix-loop"), "--explore", "--max-steps", "1")
	if r.code != 1 || !regexp.MustCompile(`(?m)^problem: step_limit at `).MatchString(r.out) {
		t.Errorf("got %+v", r)
	}
}

func TestSimulateExploreTruncatedOnlyWarns(t *testing.T) {
	r := cli(t, "simulate", fixture(t, "fix-loop"), "--explore", "--max-paths", "2")
	if lines := r.lines(); r.code != 0 || !slices.Equal(lines[:2], []string{"explore: 2 paths, 0 problems", "explore: truncated at 2 paths"}) {
		t.Errorf("got %+v", r)
	}
}

func TestSimulateExploreJSON(t *testing.T) {
	r := cli(t, "simulate", fixture(t, "fix-loop"), "--explore", "--max-depth", "0", "--json")
	if r.code != 0 {
		t.Fatalf("got %+v", r)
	}
	var result struct {
		Paths     int
		Truncated bool
		Problems  []any
		Coverage  struct{ Taken, Untaken []string }
	}
	if err := json.Unmarshal([]byte(r.out), &result); err != nil {
		t.Fatal(err)
	}
	if result.Paths != 1 || result.Truncated || result.Problems == nil || len(result.Problems) != 0 ||
		!slices.Equal(result.Coverage.Taken, []string{"draft.drafted", "check.pass", "publish.next"}) || result.Coverage.Untaken == nil {
		t.Errorf("got %+v", result)
	}
}

// A count past the range of int reads as no bound at all, as the
// reference's number does.
func TestSimulateExploreHugeCounts(t *testing.T) {
	r := cli(t, "simulate", fixture(t, "fix-loop"), "--explore", "--max-depth", "0",
		"--max-paths", "99999999999999999999", "--max-steps", "99999999999999999999")
	if r.code != 0 || !strings.HasPrefix(r.out, "explore: 1 paths, 0 problems\n") || r.err != "" {
		t.Errorf("got %+v", r)
	}
}

// The report groups problems by kind and stage in the order first seen,
// each with its shortest path: a strictly shorter one replaces it, a tie
// keeps the first.
func TestExploreReport(t *testing.T) {
	got := exploreReport(&simulate.ExploreResult{
		Paths:     5,
		Truncated: true,
		Problems: []simulate.ExploreProblem{
			{Path: []string{"a:x", "b:y", "c:z"}, Problem: simulate.ProblemNoEnd, Stage: "c"},
			{Path: []string{"a:x"}, Problem: simulate.ProblemStepLimit, Stage: "a"},
			{Path: []string{"a:y", "b:y"}, Problem: simulate.ProblemNoEnd, Stage: "c"},
			{Path: []string{"a:z", "b:z"}, Problem: simulate.ProblemNoEnd, Stage: "c"},
			{Path: []string{}, Problem: simulate.ProblemPolicy, Stage: "deploy"},
		},
		Coverage: simulate.Coverage{Taken: []string{"a.x"}, Untaken: []string{"a.y", "b.z"}},
	})
	want := "explore: 5 paths, 5 problems\n" +
		"explore: truncated at 5 paths\n" +
		"problem: no_end at c (3 paths): a:y → b:y\n" +
		"problem: step_limit at a (1 path): a:x\n" +
		"problem: policy at deploy (1 path): (no decisions)\n" +
		"edges: 1/3\n" +
		"untaken: a.y, b.z\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestSimulateHelp(t *testing.T) {
	r := cli(t, "simulate", "--help")
	if r.code != 0 || r.out != "usage: "+simulateUsage+"\n" || r.err != "" {
		t.Errorf("got %+v", r)
	}
	if r := cli(t, "--help"); !strings.Contains(r.out, "simulate <file> --script") {
		t.Errorf("got %+v", r)
	}
}

// A search or a simulation that fails is reported against the file.
func TestSimulateFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	file := fixture(t, "fix-loop")
	for _, c := range []struct {
		argv   []string
		prefix string
	}{
		{[]string{"simulate", file, "--explore"}, file + ": error explore "},
		{[]string{"simulate", file, "--script", fixLoopScript(t, "happy")}, file + ": error simulate "},
	} {
		var out, errOut bytes.Buffer
		code := Main(ctx, c.argv, IO{Out: &out, Err: &errOut}, Options{})
		if code != 1 || out.Len() != 0 || !strings.HasPrefix(errOut.String(), c.prefix) || !strings.HasSuffix(errOut.String(), "context canceled\n") {
			t.Errorf("%q: %d %q %q", c.argv, code, out.String(), errOut.String())
		}
	}
	// A report that cannot be written is a failure, whatever the run found.
	for _, argv := range [][]string{
		{"simulate", file, "--script", fixLoopScript(t, "happy")},
		{"simulate", file, "--script", fixLoopScript(t, "happy"), "--json"},
		{"simulate", file, "--explore", "--max-depth", "0", "--json"},
	} {
		if code := Main(context.Background(), argv, IO{Out: failingWriter{}, Err: failingWriter{}}, Options{}); code != 1 {
			t.Errorf("%q: exit %d", argv, code)
		}
	}
}

// An answer the explorer generates and the engine refuses is the library's
// error, "explore: …"; the command prints it after its own "error explore"
// without the library's prefix, so the word is not said twice.
func TestSimulateExploreRefusedAnswer(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Dir(fixture(t, "review-loop")))); err != nil {
		t.Fatal(err)
	}
	yaml, err := fs.ReadFile(os.DirFS(dir), "pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// Minimal fields larger than a completion may carry.
	old := `fields: { pr_url: string, summary: "string?" }`
	if !bytes.Contains(yaml, []byte(old)) {
		t.Fatalf("review-loop has no %q", old)
	}
	file := writeTemp(t, dir, "pipeline.yaml", strings.Replace(string(yaml), old,
		`fields: { type: object, properties: { pr_url: { type: string, minLength: 70000 } }, required: [pr_url] }`, 1))
	r := cli(t, "simulate", file, "--explore")
	want := file + ": error explore a generated answer was refused: completion_refused: draft: fields"
	if r.code != 1 || r.out != "" || !strings.HasPrefix(r.err, want) || strings.Count(r.err, "\n") != 1 || strings.Contains(r.err, "explore explore:") {
		t.Errorf("got %+v", r)
	}
}

// The command strips one leading "explore: " from the library's error and
// prints any other message as it is.
func TestExploreErrorMessage(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"explore: refused", "refused"},
		{"explore: explore: twice", "explore: twice"},
		{"refused", "refused"},
		{"exploring: refused", "exploring: refused"},
		{"", ""},
	} {
		if got := exploreErrorMessage(errors.New(c.in)); got != c.want {
			t.Errorf("%q: got %q, want %q", c.in, got, c.want)
		}
	}
}

// The library's own error keeps its prefix.
func TestExploreLibraryErrorKeepsPrefix(t *testing.T) {
	_, err := simulate.Explore(context.Background(), &format.Loaded{}, simulate.ExploreOptions{MaxDepth: -1})
	if err == nil || !strings.HasPrefix(err.Error(), "explore: ") {
		t.Errorf("got %v", err)
	}
}
