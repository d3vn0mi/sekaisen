package engine

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
)

// The transition log is a run's history: folding its transitions, oldest
// first, with the definition the run was pinned to rebuilds what the store
// says the run and each of its stage runs ended up as (status, current
// stage; state, outcome, ending, attempt, visit, retry index). Events that
// leave every state as it was change nothing the fold rebuilds.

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
	st, _ := def.Stages.Get(stage)
	p := policyOf(st).retry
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

// replays folds the run's log and compares it with the stored rows.
func replays(t *testing.T, r *rig, runID string) {
	t.Helper()
	run, srs, ts := snapshot(t, r.st, runID)
	def := r.e.pins.m[pinKey{run.PipelineID, run.DefHash}].def
	stageOf := map[string]string{}
	want := folded{status: string(run.Status), currentStage: run.CurrentStage, stageRuns: map[string]foldedRow{}}
	for _, sr := range srs {
		stageOf[sr.ID] = sr.Stage
		want.stageRuns[sr.ID] = foldedRow{
			state: string(sr.State), outcome: sr.Outcome, ending: string(sr.Ending),
			attempt: sr.Attempt, visit: sr.Visit, retryIdx: sr.RetryIndex,
		}
	}
	if got := fold(t, ts, def, stageOf); !reflect.DeepEqual(got, want) {
		t.Errorf("the log folds to\n%+v\nthe store holds\n%+v", got, want)
	}
}

func TestReplay(t *testing.T) {
	t.Run("completions round the loop to the failed end", func(t *testing.T) {
		r := loopRig(t)
		id := r.start(t, "review-loop", map[string]any{"topic": "t"})
		for i := range 6 {
			loopTurn(t, r, i)
		}
		replays(t, r, id)
	})

	t.Run("a lost turn retried, then a timeout", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		r.pastLag(t)
		e := r.restarted(t, nil)
		reconcile(t, e)
		tick(t, e)
		r.e = e
		r.complete(t, CompleteParams{Token: tokenIn(t, e.harness.(*fakeharness.Harness).Calls()[0].Message), Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)})
		tick(t, e)
		r.advance(t, 15*time.Minute)
		tick(t, e)
		replays(t, r, id)
		if r.run(t, id).Status != store.RunFailed {
			t.Errorf("run: %+v %q", r.run(t, id), r.events(t, id))
		}
	})

	t.Run("a turn without a result retried, then blocked", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		r.h.SetOutcome("fr_1", ok)
		r.tick(t)
		r.complete(t, CompleteParams{Token: r.lastToken(t), Outcome: "blocked", Fields: raw(`{"reason":"r"}`)})
		if rows := r.rows(t, id); len(rows) != 2 || rows[1].RetryIndex != 1 || r.run(t, id).Status != store.RunFailed {
			t.Fatalf("rows: %+v", rows)
		}
		replays(t, r, id)
	})

	t.Run("a run still waiting at an operator gate replays as input_required", func(t *testing.T) {
		r := loopRig(t)
		id := r.start(t, "review-loop", map[string]any{"topic": "t"})
		loopTurn(t, r, 0)
		r.tick(t)
		r.complete(t, CompleteParams{Token: r.lastToken(t), Outcome: "pass", Fields: raw(`{}`)})
		r.tick(t)
		if run := r.run(t, id); run.Status != store.RunInputRequired {
			t.Fatalf("run: %+v", run)
		}
		replays(t, r, id)
	})

	t.Run("a canceled run", func(t *testing.T) {
		r := loopRig(t)
		id, _ := r.started(t)
		if err := r.e.Cancel(context.Background(), id, "op"); err != nil {
			t.Fatal(err)
		}
		replays(t, r, id)
	})
}
