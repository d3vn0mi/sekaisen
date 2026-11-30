package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// inRun runs body on the run in one transaction, as a completion or a tick
// does.
func inRun(e *Engine, runID string, body func(rc *runc) error) error {
	return e.commit(context.Background(), func(c *txc) error {
		run, ok, err := c.tx.Run(c.ctx, runID)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("no run " + runID)
		}
		rc, err := c.runOf(run)
		if err != nil {
			return err
		}
		return body(rc)
	})
}

// completeLive completes the run's live stage run with outcome and fields,
// as an agent's completion does, and advances the run.
func completeLive(e *Engine, runID, outcome, fields string) (string, error) {
	var next string
	err := inRun(e, runID, func(rc *runc) error {
		live, ok, err := rc.tx.LiveStageRun(rc.ctx, runID)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("no live stage run")
		}
		from := live.State
		live.Outcome = outcome
		if fields != "" {
			live.Fields = json.RawMessage(fields)
		}
		live.EndedAt = rc.now
		if err := rc.move(&live, store.StateCompleted); err != nil {
			return err
		}
		next, err = rc.advance(live, outcome, store.Transition{
			StageRunID: live.ID, From: string(from), To: string(store.StateCompleted),
			Event: "stage_completed", Outcome: outcome, Actor: "agent:" + live.Stage,
		}, nil)
		return err
	})
	return next, err
}

func mustComplete(t *testing.T, e *Engine, runID, outcome, fields, want string) {
	t.Helper()
	next, err := completeLive(e, runID, outcome, fields)
	if err != nil || next != want {
		t.Fatalf("%s: next %q, %v; want %q", outcome, next, err, want)
	}
}

// completions are the run's stage_completed rows as outcome and detail.
func completions(t *testing.T, st store.Store, runID string) []string {
	t.Helper()
	_, _, ts := snapshot(t, st, runID)
	var out []string
	for _, tr := range ts {
		if tr.Event == "stage_completed" {
			out = append(out, tr.Outcome+" "+string(tr.Detail))
		}
	}
	return out
}

func lastLog(t *testing.T, st store.Store, runID string) string {
	t.Helper()
	log := logOf(t, st, runID)
	return log[len(log)-1]
}

// Guards count the completion being applied, attempts are cumulative
// across visits, and each completion records the branch it took.
func TestGuardBranches(t *testing.T) {
	st := memstore.New()
	e := startEngine(t, st, sourceOf{"flow": loadYAML(t, flowYAML, flowBriefs)})
	var rec recorder
	e.Subscribe(rec.add)
	id := mustStart(t, e, "flow", map[string]any{"topic": "t"}, StartOptions{})

	mustComplete(t, e, id, "drafted", `{"pr_url":"u"}`, "check")
	mustComplete(t, e, id, "fail", `{"findings":"f"}`, "draft")
	mustComplete(t, e, id, "drafted", `{"pr_url":"u"}`, "check")
	mustComplete(t, e, id, "fail", `{"findings":"f"}`, "failed")
	want := []string{
		`drafted {"next":"check"}`,
		`fail {"next":"draft","branch":0}`,
		`drafted {"next":"check"}`,
		`fail {"next":"failed","branch":1}`,
	}
	if got := completions(t, st, id); !reflect.DeepEqual(got, want) {
		t.Fatalf("completions\n got %q\nwant %q", got, want)
	}
	if got := lastLog(t, st, id); got != `run_ended working>failed engine {"stage":"failed"}` {
		t.Fatalf("last %q", got)
	}
	run, srs, _ := snapshot(t, st, id)
	if run.Status != store.RunFailed || run.CurrentStage != "failed" || !run.EndedAt.Equal(t0) {
		t.Fatalf("run %+v", run)
	}
	var keys []string
	for _, sr := range srs {
		keys = append(keys, fmt.Sprintf("%s v%d", strings.TrimPrefix(sr.IdempotencyKey, id), sr.Visit))
	}
	if want := []string{":draft:1 v1", ":check:1 v1", ":draft:2 v2", ":check:2 v2"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("attempts %q", keys)
	}
	if got := rec.got(); got[len(got)-1] != (RunEnded{RunID: id, Status: store.RunFailed, Stage: "failed"}) {
		t.Fatalf("events %+v", got)
	}

	// Inputs and attempts guards; an outcome that leads to a gate.
	a := mustStart(t, e, "flow", map[string]any{"topic": "t", "n": 2}, StartOptions{})
	mustComplete(t, e, a, "big", "", "publish")
	if live := mustStatus(t, e, a).Live; live.Stage != "publish" || !live.WakeAt.Equal(t0) {
		t.Fatalf("gate %+v", live)
	}
	b := mustStart(t, e, "flow", map[string]any{"topic": "t", "n": 1}, StartOptions{})
	mustComplete(t, e, b, "big", "", "draft")
	mustComplete(t, e, b, "big", "", "done")
	if got := completions(t, st, b); !reflect.DeepEqual(got, []string{`big {"next":"draft","branch":1}`, `big {"next":"done","branch":2}`}) {
		t.Fatalf("completions %q", got)
	}
	if got := lastLog(t, st, b); got != `run_ended working>completed engine {"stage":"done"}` {
		t.Fatalf("last %q", got)
	}
}

// A guard that cannot be evaluated, an outcome with nowhere to go and a
// stage the definition lacks each fail the run where it stands.
func TestAdvanceFailures(t *testing.T) {
	st := memstore.New()
	e := startEngine(t, st, sourceOf{"flow": loadYAML(t, flowYAML, flowBriefs)})
	start := func() string { return mustStart(t, e, "flow", map[string]any{"topic": "t"}, StartOptions{}) }

	t.Run("a guard that cannot be evaluated", func(t *testing.T) {
		id := start()
		mustComplete(t, e, id, "drafted", `{"pr_url":"u"}`, "check")
		mustComplete(t, e, id, "bad", `{"findings":"many"}`, "")
		if got := completions(t, st, id)[1]; got != `bad {"next":null}` {
			t.Fatalf("completion %q", got)
		}
		want := `guard_error working>failed engine {"branchEdge":"check.bad[0]","error":"\">\" needs two numbers, got string and number in guard \"check.findings > 1\""}`
		if got := lastLog(t, st, id); got != want {
			t.Fatalf("last\n got %s\nwant %s", got, want)
		}
		if run, _, _ := snapshot(t, st, id); run.Status != store.RunFailed || run.CurrentStage != "check" {
			t.Fatalf("run %+v", run)
		}
	})

	t.Run("an outcome with no next", func(t *testing.T) {
		id := start()
		mustComplete(t, e, id, "nope", "", "")
		want := `guard_error working>failed engine {"error":"stage draft has no next for outcome nope"}`
		if got := lastLog(t, st, id); got != want {
			t.Fatalf("last\n got %s\nwant %s", got, want)
		}
	})

	t.Run("a stage the definition lacks", func(t *testing.T) {
		id := start()
		if err := inRun(e, id, func(rc *runc) error { return rc.enter("ghost", "test") }); err != nil {
			t.Fatal(err)
		}
		if got := lastLog(t, st, id); got != `unknown_stage working>failed test {"stage":"ghost"}` {
			t.Fatalf("last %s", got)
		}
		if run, _, _ := snapshot(t, st, id); run.Status != store.RunFailed || run.CurrentStage != "draft" {
			t.Fatalf("run %+v", run)
		}
	})

	t.Run("the detail given is kept", func(t *testing.T) {
		id := start()
		err := inRun(e, id, func(rc *runc) error {
			live, _, err := rc.tx.LiveStageRun(rc.ctx, id)
			if err != nil {
				return err
			}
			_, err = rc.advance(live, "drafted", store.Transition{StageRunID: live.ID, Event: "stage_completed", Outcome: "drafted"},
				object("next", "x", "10", 1.0, "why", "<&>"))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := completions(t, st, id)[0]; got != `drafted {"10":1,"next":"check","why":"<&>"}` {
			t.Fatalf("completion %q", got)
		}
	})
}

// choose on branches the definition cannot hold: a guard that does not
// parse, and no branch that matches.
func TestChoose(t *testing.T) {
	st := memstore.New()
	e := startEngine(t, st, sourceOf{"flow": loadYAML(t, flowYAML, flowBriefs)})
	id := mustStart(t, e, "flow", map[string]any{"topic": "t"}, StartOptions{})
	broken, never := "count(", "attempts(draft) > 5"
	var got []choice
	err := inRun(e, id, func(rc *runc) error {
		for _, next := range []format.Next{
			{Stage: "check"},
			{Branches: []format.Branch{{If: &never, To: "a"}, {If: &broken, To: "b"}}},
			{Branches: []format.Branch{{If: &never, To: "a"}}},
		} {
			ch, err := rc.choose("draft", "big", next)
			if err != nil {
				return err
			}
			got = append(got, ch)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, parseErr := (&pinned{guards: map[string]parsedGuard{}}).guard(broken)
	want := []choice{
		{to: "check", branch: -1},
		{failed: true, problem: parseErr.Error(), edge: "draft.big[1]"},
		{failed: true, problem: "no branch of draft.big matched"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("choices\n got %+v\nwant %+v", got, want)
	}
}

func TestRunStatusAndConflicts(t *testing.T) {
	st := memstore.New()
	e := startEngine(t, st, sourceOf{"flow": loadYAML(t, flowYAML, flowBriefs)})
	id := mustStart(t, e, "flow", map[string]any{"topic": "t"}, StartOptions{})

	err := inRun(e, id, func(rc *runc) error {
		if err := rc.withRunStatus(store.RunInputRequired); err != nil {
			return err
		}
		v := rc.run.Version
		if err := rc.withRunStatus(store.RunInputRequired); err != nil || rc.run.Version != v {
			t.Errorf("the same status wrote again: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if run, _, _ := snapshot(t, st, id); run.Status != store.RunInputRequired || !run.UpdatedAt.Equal(t0) {
		t.Fatalf("run %+v", run)
	}

	// A run whose status changed under the body is a conflict.
	err = inRun(e, id, func(rc *runc) error {
		r := rc.run
		r.Status = store.RunWorking
		if err := rc.updateRun(&r); err != nil {
			return err
		}
		return rc.endRun("done", store.RunCompleted, "test")
	})
	if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "run "+id+" changed state during the transaction") {
		t.Fatalf("endRun = %v", err)
	}
	if run, _, _ := snapshot(t, st, id); run.Status != store.RunInputRequired {
		t.Fatalf("a conflict wrote: %+v", run)
	}
}

func TestNextOf(t *testing.T) {
	l := loadYAML(t, "format: 1\nid: n\nversion: 1\nstart: c\nstages:\n"+
		"  c: { type: check, check: demo.ready, outcomes: { yes: a } }\n"+
		"  a: { type: action, action: demo.notify, next: w }\n"+
		"  w: { type: wait, for: 1m, next: done }\n"+
		"  done: { type: end, status: completed }\n", nil)
	get := func(id string) format.Stage { s, _ := l.Def.Stages.Get(id); return s }
	for _, tc := range []struct {
		stage   string
		outcome string
		want    string
		ok      bool
	}{
		{"c", "yes", "a", true}, {"c", "no", "", false},
		{"a", "anything", "w", true}, {"w", "", "done", true},
		{"done", "x", "", false}, {"ghost", "x", "", false},
	} {
		if next, ok := nextOf(get(tc.stage), tc.outcome); next.Stage != tc.want || ok != tc.ok {
			t.Errorf("%s.%s: %+v %v", tc.stage, tc.outcome, next, ok)
		}
	}
	gate, _ := loadYAML(t, flowYAML, flowBriefs).Def.Stages.Get("publish")
	if next, ok := nextOf(gate, "approve"); !ok || next.Stage != "done" {
		t.Errorf("gate approve: %+v %v", next, ok)
	}
	if _, ok := nextOf(gate, "reject"); ok {
		t.Error("an outcome the gate lacks leads somewhere")
	}
	if _, ok := nextOf(&format.ActionStage{}, "x"); ok {
		t.Error("an action with no next leads somewhere")
	}
}
