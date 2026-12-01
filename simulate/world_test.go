package simulate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

func TestHostFunctions(t *testing.T) {
	t.Run("a failing action retries on turn_error", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }\nactions:\n  demo.publish: [ fail, ok ]")
		equal(t, "status", r.Status, store.RunCompleted)
		if !slices.Contains(events(r), "publish:turn_error") {
			t.Errorf("events: %q", events(r))
		}
		equal(t, "publish completions", len(linesOf(r, "publish", "stage_completed")), 1)
	})
	t.Run("an exhausted action takes its on_exhausted edge", func(t *testing.T) {
		l := fixLoopWith(t, "    action: demo.publish\n", "    action: demo.publish\n    on_exhausted: failed\n")
		r := simulated(t, l, "inputs: { topic: rust }\nactions: { demo.publish: [ fail, fail ] }", Options{})
		equal(t, "status", r.Status, store.RunFailed)
		equal(t, "reachedEnd", r.ReachedEnd, true)
		equal(t, "taken", r.Coverage.Taken, []string{"draft.drafted", "check.pass", "publish.on_exhausted"})
		if !slices.Contains(r.Coverage.Untaken, "publish.next") {
			t.Errorf("untaken: %q", r.Coverage.Untaken)
		}
	})
	t.Run("checks, waits and poll gates answer from the script", func(t *testing.T) {
		l := defFrom(t, `format: 1
id: hosted-flow
version: 1
start: c
stages:
  c:
    type: check
    check: demo.ready
    outcomes: { ready: w, waiting: failed }
  w: { type: wait, for: 10m, next: g }
  g:
    type: gate
    poll: { fact: demo.done, every: 5m }
    timeout: 1h
    on_timeout: { next: failed }
    outcomes: { passed: { next: done } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`, map[string]string{})
		r := simulated(t, l, "checks: { demo.ready: [ ready ] }\nfacts: { demo.done: [ false, false, true ] }", Options{})
		equal(t, "status", r.Status, store.RunCompleted)
		equal(t, "coverage", r.Coverage, Coverage{Taken: []string{"c.ready", "w.next", "g.passed"}, Untaken: []string{"c.waiting", "g.on_timeout"}})
		passed := linesOf(r, "g", "gate_passed")
		if len(passed) != 1 || passed[0].Outcome != "passed" || passed[0].Actor != "fact:demo.done" {
			t.Errorf("gate_passed: %+v", passed)
		}
		// The wait, then two polls that fail five minutes apart.
		equal(t, "elapsed", r.Elapsed, 20*time.Minute)
	})
	t.Run("a check whose list ran out returns its stage's first outcome", func(t *testing.T) {
		r := simulated(t, load(t, "../conformance/cases/happy/pipeline.yaml"), "inputs: { topic: t }", Options{})
		if lines := linesOf(r, "ready", "stage_completed"); len(lines) != 1 || lines[0].Outcome != "ready" {
			t.Errorf("ready: %+v", lines)
		}
	})
}

const cancelFlow = `format: 1
id: cancel-flow
version: 1
start: draft
on_cancel: cleanup
stages:
  draft:
    type: agent
    agent: drafter
    brief: briefs/draft.md
    outcomes: { drafted: { next: done } }
  cleanup: { type: action, action: demo.cleanup, next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

func TestCancel(t *testing.T) {
	t.Run("a scripted cancel cancels the run at its time and runs on_cancel once", func(t *testing.T) {
		r := simulated(t, defFrom(t, cancelFlow, nil),
			"stages: { draft: [ { outcome: drafted, after: 1h } ] }\ncancel: { after: 10m }", Options{})
		equal(t, "status", r.Status, store.RunCanceled)
		equal(t, "reachedEnd", r.ReachedEnd, false)
		equal(t, "problems", r.Problems, []string{})
		equal(t, "elapsed", r.Elapsed, 10*time.Minute)
		var got []string
		for _, l := range r.Log {
			got = append(got, l.RunStage+":"+l.Event+":"+l.Actor)
		}
		equal(t, "log", got, []string{
			"run:run_created:simulator",
			"draft:stage_submitted:simulator",
			"draft:turn_started:engine",
			"draft:stage_canceled:simulator",
			"draft:abort_requested:simulator",
			"run:run_canceled:simulator",
			"cleanup:stage_submitted:simulator",
			"draft:abort_settled:engine",
			"cleanup:cancel_action_completed:engine",
		})
		equal(t, "notes", r.Notes, []string{"overtaken: draft: outcome drafted was due after the stage run had moved on"})
		// on_cancel is not an edge of the coverage.
		equal(t, "coverage", r.Coverage, Coverage{Taken: []string{}, Untaken: []string{"draft.drafted", "cleanup.next"}})
	})
	t.Run("a cancel due after the run ended is left out with a note", func(t *testing.T) {
		r := runFixLoop(t, "inputs: { topic: rust }\ncancel: { after: 1h }")
		equal(t, "status", r.Status, store.RunCompleted)
		equal(t, "elapsed", r.Elapsed, time.Duration(0))
		equal(t, "notes", r.Notes, []string{"overtaken: cancel was due after the run had ended"})
	})
}

const longDraft = `format: 1
id: long-draft
version: 1
start: draft
stages:
  draft:
    type: agent
    agent: drafter
    brief: briefs/draft.md
    turns: { max: 2 }
    outcomes: { drafted: { next: done } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

func TestProgress(t *testing.T) {
	t.Run("a progress visit saves a checkpoint and the attempt continues", func(t *testing.T) {
		r := simulated(t, defFrom(t, longDraft, nil),
			"stages:\n  draft: [ { progress: half done, after: 5m }, { outcome: drafted, after: 5m } ]", Options{})
		equal(t, "status", r.Status, store.RunCompleted)
		equal(t, "problems", r.Problems, []string{})
		equal(t, "elapsed", r.Elapsed, 10*time.Minute)
		var got []string
		for _, l := range r.Log {
			from := l.From
			if from == "" {
				from = "null"
			}
			got = append(got, l.RunStage+":"+from+">"+l.To+":"+l.Event)
		}
		equal(t, "log", got, []string{
			"run:null>working:run_created",
			"draft:null>submitted:stage_submitted",
			"draft:submitted>working:turn_started",
			"draft:working>working:progress",
			"draft:working>submitted:continue",
			"draft:submitted>working:turn_started",
			"draft:working>completed:stage_completed",
			"run:working>completed:run_ended",
		})
	})
	t.Run("a note the engine refuses is reported", func(t *testing.T) {
		r := simulated(t, defFrom(t, longDraft, nil),
			"stages:\n  draft: [ { progress: "+strings.Repeat("n", 64*1024+1)+" } ]", Options{})
		if len(r.Problems) == 0 || !strings.HasPrefix(r.Problems[0], "progress_refused: draft: ") {
			t.Errorf("problems: %q", r.Problems)
		}
	})
}

func TestStops(t *testing.T) {
	t.Run("the store is read before it is dropped", func(t *testing.T) {
		l := fixLoop(t)
		r, sim, err := simulate(context.Background(), l, parse(t, l, "inputs: { topic: rust }"), Options{})
		if err != nil {
			t.Fatal(err)
		}
		transitions, _ := recorded(t, sim)
		equal(t, "rows", len(transitions), 12)
		equal(t, "status", r.Status, store.RunCompleted)
	})
	t.Run("a run that cannot move reports stalled", func(t *testing.T) {
		l := fixLoopWith(t, "defaults:\n  deadline: 30m\n", "")
		r := simulated(t, l, "inputs: { topic: rust }\nstages:\n  check: [ { ending: timeout } ]", Options{})
		equal(t, "status", r.Status, store.RunWorking)
		equal(t, "reachedEnd", r.ReachedEnd, false)
		equal(t, "problems", r.Problems, []string{"stalled: nothing is due and the run has not ended"})
	})
	t.Run("a run with no deadline holds for ever on a turn that never answers", func(t *testing.T) {
		l := defFrom(t, "format: 1\nid: hang\nversion: 1\nstart: a\nstages:\n  a:\n    type: agent\n    agent: drafter\n"+
			"    session: run\n    brief: a.md\n    outcomes: { done: { next: done } }\n"+
			"  done: { type: end, status: completed }\n  failed: { type: end, status: failed }\n",
			map[string]string{"a.md": "Do it.\n"})
		r := simulated(t, l, "stages:\n  a: [ { ending: timeout } ]\n", Options{})
		equal(t, "status", r.Status, store.RunWorking)
		if len(r.Problems) != 1 || !strings.HasPrefix(r.Problems[0], "stalled: ") {
			t.Errorf("problems: %q", r.Problems)
		}
	})
	t.Run("MaxSteps bounds the ticks", func(t *testing.T) {
		r := simulated(t, fixLoop(t), "inputs: { topic: rust }", Options{MaxSteps: 2})
		equal(t, "reachedEnd", r.ReachedEnd, false)
		equal(t, "problems", r.Problems, []string{"max_steps: the run did not end within 2 ticks"})
	})
	t.Run("a completion the engine refuses is reported", func(t *testing.T) {
		// Valid against the definition it was read with...
		script := parse(t, fixLoop(t), "inputs: { topic: rust }\nstages:\n  draft: [ { outcome: drafted }, { outcome: drafted } ]")
		// ...but the definition simulated requires a field it does not send.
		l := fixLoopWith(t, `fields: { summary: "string?" }`, `fields: { summary: string }`)
		r, err := Simulate(context.Background(), l, script, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Problems) == 0 || !strings.HasPrefix(r.Problems[0], "completion_refused: draft: ") {
			t.Errorf("problems: %q", r.Problems)
		}
		equal(t, "status", r.Status, store.RunFailed)
	})
}

func TestSimulateRefuses(t *testing.T) {
	l := fixLoop(t)
	s := parse(t, l, "inputs: { topic: rust }")
	ctx := context.Background()
	broken := *l
	broken.Problems = []string{"one", "two"}
	for _, c := range []struct {
		name string
		l    *format.Loaded
		s    *Script
		o    Options
		want string
	}{
		{"a definition with problems", &broken, s, Options{}, "definition fix-loop has problems: one; two"},
		{"no definition", nil, s, Options{}, "simulate: no definition"},
		{"no script", l, nil, Options{}, "simulate: no script"},
		{"negative steps", l, s, Options{MaxSteps: -1}, "simulate: Options.MaxSteps must not be negative (-1)"},
	} {
		if _, err := Simulate(ctx, c.l, c.s, c.o); err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	if _, err := Simulate(ctx, l, &Script{Inputs: format.NewObject()}, Options{}); err == nil ||
		!strings.Contains(err.Error(), "invalid inputs") {
		t.Errorf("inputs the definition refuses: err = %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Simulate(canceled, l, s, Options{}); !errors.Is(err, context.Canceled) {
		t.Errorf("a canceled ctx: err = %v", err)
	}
}

func TestHandBuiltScript(t *testing.T) {
	// A script built in code, with nil sections and an outcome without
	// fields, runs as the parsed one does.
	l := fixLoop(t)
	stages := &format.Map[[]Visit]{}
	stages.Set("draft", []Visit{{Kind: KindOutcome, Outcome: "drafted"}})
	in := format.NewObject()
	in.Set("topic", "rust")
	r, err := Simulate(context.Background(), l, &Script{Inputs: in, Stages: stages}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "status", r.Status, store.RunCompleted)
}

func TestIDs(t *testing.T) {
	g := &idGenerator{counts: map[string]uint64{}}
	equal(t, "first run", g.next("r"), "r_000000000001")
	equal(t, "first stage run", g.next("s"), "s_000000000001")
	for range 31 {
		g.next("s")
	}
	equal(t, "33rd stage run", g.next("s"), "s_000000000011")
	equal(t, "second run", g.next("r"), "r_000000000002")
}
