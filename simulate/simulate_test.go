package simulate

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

const (
	fixLoopDir    = "../testdata/fixtures/defs/fix-loop"
	reviewLoopDir = "../testdata/fixtures/defs/review-loop"
)

func load(t *testing.T, file string) *format.Loaded {
	t.Helper()
	l, err := format.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Problems) > 0 {
		t.Fatalf("%s: %q", file, l.Problems)
	}
	return l
}

func fixLoop(t *testing.T) *format.Loaded {
	t.Helper()
	return load(t, filepath.Join(fixLoopDir, "pipeline.yaml"))
}

// fixLoopWith is fix-loop with old replaced by replacement in its pipeline file,
// loaded from a folder of its own with the same briefs.
func fixLoopWith(t *testing.T, old, replacement string) *format.Loaded {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(fixLoopDir, "pipeline.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), old) {
		t.Fatalf("fix-loop has no %q", old)
	}
	briefs := map[string]string{}
	for _, name := range []string{"draft.md", "check.md"} {
		b, err := os.ReadFile(filepath.Join(fixLoopDir, "briefs", name)) //nolint:gosec // a fixture of this repository
		if err != nil {
			t.Fatal(err)
		}
		briefs["briefs/"+name] = string(b)
	}
	return defFrom(t, strings.Replace(string(src), old, replacement, 1), briefs)
}

// defFrom loads a pipeline file written to a temporary folder with the
// given briefs; nil briefs means one empty-ish brief at briefs/draft.md.
func defFrom(t *testing.T, yaml string, briefs map[string]string) *format.Loaded {
	t.Helper()
	dir := t.TempDir()
	if briefs == nil {
		briefs = map[string]string{"briefs/draft.md": "Write the draft.\n"}
	}
	for name, text := range briefs {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "pipeline.yaml")
	if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil { //nolint:gosec // a file of the test's own folder
		t.Fatal(err)
	}
	return load(t, file)
}

func parse(t *testing.T, l *format.Loaded, script string) *Script {
	t.Helper()
	s, err := ParseScript([]byte(script), l.Def)
	if err != nil {
		t.Fatalf("ParseScript: %v", err)
	}
	return s
}

func simulated(t *testing.T, l *format.Loaded, script string, o Options) *Result {
	t.Helper()
	r, err := Simulate(context.Background(), l, parse(t, l, script), o)
	if err != nil {
		t.Fatalf("Simulate: %v", err)
	}
	return r
}

func runFixLoop(t *testing.T, script string) *Result {
	t.Helper()
	return simulated(t, fixLoop(t), script, Options{})
}

func events(r *Result) []string {
	var out []string
	for _, l := range r.Log {
		out = append(out, l.RunStage+":"+l.Event)
	}
	return out
}

func linesOf(r *Result, stage, event string) []LogLine {
	var out []LogLine
	for _, l := range r.Log {
		if l.RunStage == stage && l.Event == event {
			out = append(out, l)
		}
	}
	return out
}

func equal[T any](t *testing.T, what string, got, want T) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v\nwant %#v", what, got, want)
	}
}

var allEdges = []string{
	"draft.drafted", "draft.blocked", "check.pass", "check.fail[0]", "check.fail[1]",
	"review.approve", "review.reject", "review.on_timeout", "publish.next",
}

func except(all []string, taken ...string) []string {
	var out []string
	for _, e := range all {
		if !slices.Contains(taken, e) {
			out = append(out, e)
		}
	}
	return out
}

func TestSimulateHappyPath(t *testing.T) {
	r := runFixLoop(t, `
inputs: { topic: rust }
stages:
  draft: [ { outcome: drafted, fields: { summary: a first draft } } ]
  check: [ { outcome: pass } ]
`)
	equal(t, "status", r.Status, store.RunCompleted)
	equal(t, "reachedEnd", r.ReachedEnd, true)
	equal(t, "problems", r.Problems, []string{})
	equal(t, "notes", r.Notes, []string{})
	equal(t, "elapsed", r.Elapsed, time.Duration(0))
	equal(t, "log", r.Log, []LogLine{
		{1, "run", "", "working", "run_created", "", "simulator"},
		{2, "draft", "", "submitted", "stage_submitted", "", "simulator"},
		{3, "draft", "submitted", "working", "turn_started", "", "engine"},
		{4, "draft", "working", "completed", "stage_completed", "drafted", "agent:drafter"},
		{5, "check", "", "submitted", "stage_submitted", "", "engine"},
		{6, "draft", "completed", "completed", "turn_ended", "", "engine"},
		{7, "check", "submitted", "working", "turn_started", "", "engine"},
		{8, "check", "working", "completed", "stage_completed", "pass", "agent:checker"},
		{9, "publish", "", "submitted", "stage_submitted", "", "engine"},
		{10, "check", "completed", "completed", "turn_ended", "", "engine"},
		{11, "publish", "submitted", "completed", "stage_completed", "", "action:demo.publish"},
		{12, "run", "working", "completed", "run_ended", "", "engine"},
	})
	taken := []string{"draft.drafted", "check.pass", "publish.next"}
	equal(t, "coverage", r.Coverage, Coverage{Taken: taken, Untaken: except(allEdges, taken...)})
}

func TestLogLineJSON(t *testing.T) {
	r := runFixLoop(t, "inputs: { topic: rust }")
	for i, want := range []string{
		`{"seq":1,"run_stage":"run","from":null,"to":"working","event":"run_created","actor":"simulator"}`,
		`{"seq":4,"run_stage":"draft","from":"working","to":"completed","event":"stage_completed","outcome":"drafted","actor":"agent:drafter"}`,
	} {
		line := r.Log[[]int{0, 3}[i]]
		got, err := line.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		equal(t, "line", string(got), want)
	}
	// The CLI's --json prints the whole result with these keys, in order.
	out, err := r.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	v, err := format.DecodeJSON(out)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "keys", v.(*format.Object).Keys(), []string{"status", "reachedEnd", "log", "coverage", "problems", "notes", "elapsedMs"})
	if !strings.Contains(string(out), `"coverage":{"taken":["draft.drafted","check.pass","publish.next"],"untaken":[`) ||
		!strings.Contains(string(out), `"problems":[],"notes":[],"elapsedMs":0}`) {
		t.Errorf("result JSON: %s", out)
	}
}

func TestSimulateIsDeterministic(t *testing.T) {
	script := `
inputs: { topic: rust }
stages:
  draft: [ { ending: lost }, { outcome: drafted } ]
  check: [ { outcome: fail }, { outcome: fail }, { outcome: fail } ]
  review: [ { resolve: approve, after: 1h } ]
actions: { demo.publish: [ fail, ok ] }
`
	a, b := runFixLoop(t, script), runFixLoop(t, script)
	if len(a.Log) <= 30 {
		t.Errorf("%d log lines, want more than 30", len(a.Log))
	}
	equal(t, "second run", b, a)
}

func TestDefaultVisits(t *testing.T) {
	t.Run("the stage's first outcome", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }")
		equal(t, "status", r.Status, store.RunCompleted)
		equal(t, "taken", r.Coverage.Taken, []string{"draft.drafted", "check.pass", "publish.next"})
	})
	t.Run("the smallest fields the outcome accepts", func(t *testing.T) {
		// drafted requires pr_url; the default answers with it filled.
		r := simulated(t, load(t, filepath.Join(reviewLoopDir, "pipeline.yaml")),
			"inputs: { topic: rust }\nstages:\n  publish: [ { resolve: approve } ]", Options{})
		equal(t, "problems", r.Problems, []string{})
		equal(t, "status", r.Status, store.RunCompleted)
		equal(t, "taken", r.Coverage.Taken, []string{"draft.drafted", "check.pass", "publish.approve"})
	})
	t.Run("fields that cannot be made minimal are an error naming the field", func(t *testing.T) {
		l := fixLoopWith(t, `fields: { summary: "string?" }`,
			`fields: { type: object, properties: { url: { type: string, pattern: "^https://" } }, required: [url] }`)
		_, err := Simulate(context.Background(), l, parse(t, l, "inputs: { topic: rust }"), Options{})
		if err == nil || err.Error() != "draft:drafted: field url: no minimal string matches pattern ^https://" {
			t.Errorf("err = %v", err)
		}
	})
}

func TestFixLoopAndGates(t *testing.T) {
	fails := "inputs: { topic: rust }\nstages:\n  check: [ { outcome: fail }, { outcome: fail }, { outcome: fail } ]\n"
	t.Run("the loop stops at the count() bound and goes to the gate", func(t *testing.T) {
		r := runFixLoop(t, fails+"  review: [ { resolve: approve, after: 2h } ]\n")
		equal(t, "status", r.Status, store.RunCompleted)
		equal(t, "reachedEnd", r.ReachedEnd, true)
		var outcomes []string
		for _, l := range linesOf(r, "check", "stage_completed") {
			outcomes = append(outcomes, l.Outcome)
		}
		equal(t, "check outcomes", outcomes, []string{"fail", "fail", "fail"})
		equal(t, "drafts", len(linesOf(r, "draft", "stage_completed")), 3)
		resolved := linesOf(r, "review", "gate_resolved")
		if len(resolved) != 1 || resolved[0].Outcome != "approve" || resolved[0].Actor != Actor {
			t.Errorf("gate_resolved: %+v", resolved)
		}
		equal(t, "taken", r.Coverage.Taken, []string{"draft.drafted", "check.fail[0]", "check.fail[1]", "review.approve", "publish.next"})
		equal(t, "elapsed", r.Elapsed, 2*time.Hour)
	})
	t.Run("a gate timeout on the virtual clock", func(t *testing.T) {
		r := runFixLoop(t, fails+"  review: [ { ending: timeout } ]\n")
		equal(t, "status", r.Status, store.RunFailed)
		equal(t, "reachedEnd", r.ReachedEnd, true)
		ev := events(r)
		equal(t, "last events", ev[len(ev)-2:], []string{"review:gate_timeout", "run:run_ended"})
		if !slices.Contains(r.Coverage.Taken, "review.on_timeout") {
			t.Errorf("taken: %q", r.Coverage.Taken)
		}
		equal(t, "elapsed", r.Elapsed, 24*time.Hour)
	})
	t.Run("a resolve due after the gate's timeout is overtaken", func(t *testing.T) {
		r := runFixLoop(t, fails+"  review: [ { resolve: approve, after: 25h } ]\n")
		equal(t, "status", r.Status, store.RunFailed)
		if slices.Contains(events(r), "review:gate_resolved") {
			t.Errorf("events: %q", events(r))
		}
		equal(t, "elapsed", r.Elapsed, 24*time.Hour)
		equal(t, "problems", r.Problems, []string{})
		equal(t, "notes", r.Notes, []string{"overtaken: review: resolve approve was due after the stage run had moved on"})
	})
}

func TestTurnEndings(t *testing.T) {
	t.Run("a lost turn is settled by the restarted engine and retried", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }\nstages:\n  draft: [ { ending: lost }, { outcome: drafted } ]")
		equal(t, "status", r.Status, store.RunCompleted)
		i := slices.IndexFunc(r.Log, func(l LogLine) bool { return l.Event == "lost" })
		if i < 0 {
			t.Fatalf("no lost line: %q", events(r))
		}
		lost, next := r.Log[i], r.Log[i+1]
		if lost.RunStage != "draft" || lost.From != "working" || lost.To != "failed" || lost.Actor != "engine:reconcile" {
			t.Errorf("lost: %+v", lost)
		}
		if next.RunStage != "draft" || next.Event != "stage_submitted" || next.To != "submitted" {
			t.Errorf("after lost: %+v", next)
		}
		equal(t, "draft turns", len(linesOf(r, "draft", "turn_started")), 2)
		// The harness reports the cut turn, so it is settled at once, not at
		// the stage's deadline.
		equal(t, "elapsed", r.Elapsed, time.Duration(0))
	})
	t.Run("a usage limit pauses until its reset", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }\nstages:\n  draft: [ { ending: usage_limited, resets: 2h }, { outcome: drafted } ]")
		equal(t, "status", r.Status, store.RunCompleted)
		i := slices.IndexFunc(r.Log, func(l LogLine) bool { return l.Event == "usage_limited" })
		if i < 0 || r.Log[i].RunStage != "draft" || r.Log[i].From != "working" || r.Log[i].To != "submitted" ||
			r.Log[i+1].Event != "turn_started" {
			t.Errorf("log: %+v", r.Log)
		}
		equal(t, "elapsed", r.Elapsed, 2*time.Hour)
	})
	t.Run("a usage limit with no reset pauses for the default hour", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }\nstages:\n  draft: [ { ending: usage_limited }, { outcome: drafted } ]")
		equal(t, "status", r.Status, store.RunCompleted)
		equal(t, "elapsed", r.Elapsed, time.Hour)
	})
	t.Run("a timeout ends the attempt at its deadline and exhausts", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }\nstages:\n  check: [ { ending: timeout } ]")
		equal(t, "status", r.Status, store.RunFailed)
		equal(t, "reachedEnd", r.ReachedEnd, true)
		if !slices.Contains(events(r), "check:timeout") {
			t.Errorf("events: %q", events(r))
		}
		equal(t, "elapsed", r.Elapsed, 30*time.Minute)
	})
	t.Run("an outcome due after the deadline is overtaken", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }\nstages:\n  check: [ { outcome: pass, after: 1h } ]")
		equal(t, "status", r.Status, store.RunFailed)
		if !slices.Contains(events(r), "check:timeout") {
			t.Errorf("events: %q", events(r))
		}
		equal(t, "problems", r.Problems, []string{})
		equal(t, "notes", r.Notes, []string{"overtaken: check: outcome pass was due after the stage run had moved on"})
	})
	t.Run("a progress note and an ending due after the deadline are overtaken", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }\nstages:\n  draft: [ { progress: late, after: 1h } ]")
		equal(t, "notes", r.Notes, []string{"overtaken: draft: progress was due after the stage run had moved on"})
		r = runFixLoop(t, "inputs: { topic: rust }\nstages:\n  draft: [ { ending: turn_error, after: 1h } ]")
		equal(t, "notes", r.Notes, []string{"overtaken: draft: ending turn_error was due after the stage run had moved on"})
	})
	t.Run("a question asked and an answer given after the deadline are overtaken", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }\nstages:\n  check: [ { asks: Which, after: 1h } ]")
		equal(t, "notes", r.Notes, []string{"overtaken: check: asks was due after the stage run had moved on"})
		r = runFixLoop(t, "inputs: { topic: rust }\nstages:\n  check: [ { asks: Which, after: 1m, answer: { text: main, after: 1h } } ]")
		ev := events(r)
		if !slices.Contains(ev, "check:turn_input_required") || !slices.Contains(ev, "check:timeout") {
			t.Errorf("events: %q", ev)
		}
		equal(t, "notes", r.Notes, []string{"overtaken: check: answer main was due after the stage run had moved on"})
	})
	t.Run("an answered question goes on to the next entry", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }\nstages:\n  check: [ { asks: Which, after: 1m, answer: { text: main, after: 2m } }, { outcome: pass, after: 3m } ]")
		equal(t, "status", r.Status, store.RunCompleted)
		ev := events(r)
		if !slices.Contains(ev, "check:turn_input_given") || !slices.Contains(ev, "check:stage_completed") {
			t.Errorf("events: %q", ev)
		}
	})
	t.Run("no_result and turn_error end the attempt as the engine classifies them", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }\nstages:\n  draft: [ { ending: no_result, after: 5m }, { ending: turn_error } ]")
		equal(t, "status", r.Status, store.RunFailed)
		ev := events(r)
		if !slices.Contains(ev, "draft:no_result") || !slices.Contains(ev, "draft:turn_error") {
			t.Errorf("events: %q", ev)
		}
		equal(t, "elapsed", r.Elapsed, 5*time.Minute)
	})
}
