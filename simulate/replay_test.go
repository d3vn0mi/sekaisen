package simulate

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

// The transition log is a run's history: folding its transitions, oldest
// first, with the definition the run was pinned to rebuilds what the store
// says the run and each of its stage runs ended up as (status, current
// stage; state, outcome, ending, attempt, visit, retry index). Events that
// leave every state as it was (progress, turn_ended, reminders, aborts,
// refusals) change nothing the fold rebuilds; that they are written, and
// in what order, is pinned by the conformance logs.

type folded struct {
	status, currentStage string
	stageRuns            map[string]foldedRow
}

type foldedRow struct {
	state, outcome, ending   string
	attempt, visit, retryIdx int
}

// retryable are the endings an attempt is retried on, each logged as an
// event of its name.
var retryable = []string{"no_result", "lost", "timeout", "turn_error"}

func retried(def *format.Definition, stage, ending string, retryIndex int) bool {
	var p format.RetryPolicy
	switch s, _ := def.Stages.Get(stage); s := s.(type) {
	case *format.AgentStage:
		p = s.Retry
	case *format.ActionStage:
		p = s.Retry
	}
	return slices.Contains(p.On, format.RetryEnding(ending)) && retryIndex < p.Max
}

func endWith(t *testing.T, def *format.Definition, status string) string {
	t.Helper()
	var ends []string
	for id, st := range def.Stages.All() {
		if e, ok := st.(*format.EndStage); ok && string(e.Status) == status {
			ends = append(ends, id)
		}
	}
	if len(ends) != 1 {
		t.Fatalf("end stages with status %s: %q", status, ends)
	}
	return ends[0]
}

// fold folds the log, checking that each transition starts from the state
// the fold has reached. A run's switch between working and input_required
// writes no transition: the run is input_required while its live stage
// run is.
func fold(t *testing.T, ts []store.Transition, def *format.Definition, stageOf map[string]string) folded {
	t.Helper()
	f := folded{status: "working", stageRuns: map[string]foldedRow{}}
	ended := false
	var live string
	type retryOf struct {
		stage             string
		visit, retryIndex int
	}
	var retry *retryOf
	attempts, visits := map[string]int{}, map[string]int{}
	for i, tr := range ts {
		if tr.StageRunID == "" {
			want := f.status
			if tr.Event == "run_created" {
				want = ""
			}
			if tr.From != want {
				t.Errorf("transition %d (%s) from %q, folded %q", i+1, tr.Event, tr.From, want)
			}
			if slices.Contains([]string{"completed", "failed", "canceled"}, tr.To) && !ended {
				ended, f.status = true, tr.To
				if tr.Event == "run_ended" {
					f.currentStage = endWith(t, def, tr.To)
				}
			}
			continue
		}
		stage := stageOf[tr.StageRunID]
		before, seen := f.stageRuns[tr.StageRunID]
		if tr.From != before.state {
			t.Errorf("transition %d (%s) of %s from %q, folded %q", i+1, tr.Event, stage, tr.From, before.state)
		}
		next := before
		if !seen {
			attempts[stage]++
			next = foldedRow{attempt: attempts[stage], visit: visits[stage] + 1}
			if retry != nil && retry.stage == stage {
				next.visit, next.retryIdx = retry.visit, retry.retryIndex+1
			}
			visits[stage] = max(visits[stage], next.visit)
		}
		next.state = tr.To
		retry = nil
		if tr.Outcome != "" {
			next.outcome = tr.Outcome
		}
		if slices.Contains(retryable, tr.Event) && tr.To == "failed" {
			next.ending = tr.Event
			if retried(def, stage, tr.Event, next.retryIdx) {
				retry = &retryOf{stage: stage, visit: next.visit, retryIndex: next.retryIdx}
			}
		}
		if tr.Event == "gate_timeout" {
			next.ending = "timeout"
		}
		f.stageRuns[tr.StageRunID] = next
		if ended {
			continue
		}
		if tr.Event == "stage_submitted" {
			f.currentStage, live = stage, tr.StageRunID
		}
		if tr.StageRunID == live && tr.Event != "stage_canceled" {
			f.status = "working"
			if tr.To == "input_required" {
				f.status = "input_required"
			}
		}
	}
	return f
}

// replays folds the simulated run's log and compares it with the stored
// rows. It returns the stored stage runs.
func replays(t *testing.T, sim *simulation) []store.StageRun {
	t.Helper()
	var run store.Run
	var srs []store.StageRun
	var ts []store.Transition
	err := sim.store.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		if run, _, err = tx.Run(ctx, sim.runID); err != nil {
			return err
		}
		if srs, err = tx.ListStageRuns(ctx, store.StageRunFilter{RunID: sim.runID, Limit: unbounded}); err != nil {
			return err
		}
		ts, err = tx.Transitions(ctx, sim.runID, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	stageOf := map[string]string{}
	want := folded{status: string(run.Status), currentStage: run.CurrentStage, stageRuns: map[string]foldedRow{}}
	for _, sr := range srs {
		stageOf[sr.ID] = sr.Stage
		want.stageRuns[sr.ID] = foldedRow{
			state: string(sr.State), outcome: sr.Outcome, ending: string(sr.Ending),
			attempt: sr.Attempt, visit: sr.Visit, retryIdx: sr.RetryIndex,
		}
	}
	if got := fold(t, ts, sim.def, stageOf); !reflect.DeepEqual(got, want) {
		t.Errorf("the log folds to\n%+v\nthe store holds\n%+v", got, want)
	}
	return srs
}

func TestReplayConformanceCases(t *testing.T) {
	cases, err := os.ReadDir(filepath.Join("..", "conformance", "cases"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range cases {
		if !c.IsDir() {
			continue
		}
		n++
		t.Run(c.Name(), func(t *testing.T) {
			dir := filepath.Join("..", "conformance", "cases", c.Name())
			l, s := loadScript(t, filepath.Join(dir, "pipeline.yaml"), filepath.Join(dir, "script.yaml"))
			_, sim, err := simulate(context.Background(), l, s, Options{})
			if err != nil {
				t.Fatal(err)
			}
			replays(t, sim)
		})
	}
	if n != 13 {
		t.Errorf("%d conformance cases, want 13", n)
	}
}

func TestReplayWaitingAtGate(t *testing.T) {
	l := load(t, filepath.Join(reviewLoopDir, "pipeline.yaml"))
	r, sim, err := simulate(context.Background(), l, parse(t, l, "inputs: { topic: rust }\nstages:\n  publish: [ { ending: timeout } ]"),
		Options{MaxSteps: 20})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "status", r.Status, store.RunInputRequired)
	srs := replays(t, sim)
	if last := srs[len(srs)-1]; !slices.Contains(live, last.State) {
		t.Errorf("last stage run: %+v", last)
	}
}

func TestReplayExploredPaths(t *testing.T) {
	l := load(t, filepath.Join(reviewLoopDir, "pipeline.yaml"))
	statuses := map[store.RunStatus]bool{}
	n := 0
	_, err := Explore(context.Background(), l, ExploreOptions{MaxDepth: 40, MaxPaths: 50, inspect: func(sim *simulation) {
		n++
		var run store.Run
		if err := sim.store.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
			var err error
			run, _, err = tx.Run(ctx, sim.runID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		statuses[run.Status] = true
		replays(t, sim)
	}})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "paths", n, 50)
	// The paths between them reach every final run status but canceled,
	// and runs still going (stopped at a gate, or looping).
	for _, s := range []store.RunStatus{store.RunCompleted, store.RunFailed} {
		if !statuses[s] {
			t.Errorf("no path ended %s: %v", s, statuses)
		}
	}
}
