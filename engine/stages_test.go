package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store"
)

// flowSrc is the pipeline flow: start, the stages given (YAML at two
// spaces of indent) and the ends done and failed.
func flowSrc(start, stages string) string {
	return "format: 1\nid: flow\nversion: 1\ninputs: { type: object }\nstart: " + start + "\nstages:\n" + stages +
		"  done: { type: end, status: completed }\n  failed: { type: end, status: failed }\n"
}

const checkReady = "  c: { type: check, check: demo.ready, outcomes: { yes: done, no: failed } }\n"

func TestCheckStages(t *testing.T) {
	var (
		mu     sync.Mutex
		seen   []host.StageCtx
		answer = "no"
	)
	r := newRig(t, flowSrc("c", checkReady), func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.ready", func(_ context.Context, sc host.StageCtx) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, sc)
			return answer, nil
		})
	})
	a := r.start(t, "flow", map[string]any{"pr": 7})
	r.tick(t)
	if run := r.run(t, a); run.Status != store.RunFailed || run.CurrentStage != "failed" {
		t.Fatalf("a: %+v", run)
	}
	answer = "yes"
	b := r.start(t, "flow", map[string]any{"pr": 8})
	r.tick(t)
	if run := r.run(t, b); run.Status != store.RunCompleted || run.CurrentStage != "done" {
		t.Fatalf("b: %+v", run)
	}
	for i, want := range []struct {
		run string
		pr  float64
	}{{a, 7}, {b, 8}} {
		sc := seen[i]
		pr, _ := sc.Inputs.(*format.Object).Get("pr")
		if sc.RunID != want.run || sc.Stage != "c" || pr != want.pr || !sc.Now.Equal(t0) {
			t.Errorf("call %d saw %+v", i, sc)
		}
	}
	if got := r.find(t, b, "stage_completed"); got != `submitted>completed check:demo.ready yes {"next":"done"}` {
		t.Errorf("completed: %s", got)
	}
	if row := r.rows(t, b)[0]; row.State != store.StateCompleted || row.Outcome != "yes" || !row.WakeAt.IsZero() {
		t.Errorf("row: %+v", row)
	}
}

func TestCheckSeesEarlierFields(t *testing.T) {
	var field any
	r := newRig(t, `format: 1
id: flow
version: 1
start: draft
stages:
  draft:
    type: agent
    agent: drafter
    brief: briefs/draft.md
    outcomes:
      drafted: { fields: { pr_url: string }, next: c }
  c: { type: check, check: demo.ready, outcomes: { yes: done } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`, func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.ready", func(_ context.Context, sc host.StageCtx) (string, error) {
			field, _ = sc.Field("draft", "pr_url")
			return "yes", nil
		})
	})
	id := r.start(t, "flow", nil)
	mustComplete(t, r.e, id, "drafted", `{"pr_url":"https://example.test/pr/1"}`, "c")
	r.tick(t)
	if field != "https://example.test/pr/1" || r.run(t, id).Status != store.RunCompleted {
		t.Fatalf("field %v, run %+v", field, r.run(t, id))
	}
}

func TestCheckSeesAllStages(t *testing.T) {
	var first, second []byte
	r := newRig(t, `format: 1
id: flow
version: 1
start: draft
stages:
  draft:
    type: agent
    agent: drafter
    brief: briefs/draft.md
    outcomes:
      drafted: { fields: { pr_url: string }, next: c }
  c: { type: check, check: demo.ready, outcomes: { yes: done } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`, func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.ready", func(_ context.Context, sc host.StageCtx) (string, error) {
			stages := sc.Stages()
			first, _ = json.Marshal(stages)
			// A change to the copy reaches neither the store nor a later call.
			stages["draft"].(*format.Object).Set("pr_url", "x")
			second, _ = json.Marshal(sc.Stages())
			return "yes", nil
		})
	})
	id := r.start(t, "flow", nil)
	mustComplete(t, r.e, id, "drafted", `{"pr_url":"https://example.test/pr/1"}`, "c")
	r.tick(t)
	const want = `{"draft":{"pr_url":"https://example.test/pr/1"}}`
	if string(first) != want || string(second) != want {
		t.Fatalf("first %s, second %s", first, second)
	}
}

func TestCheckFailures(t *testing.T) {
	behave := func() (string, error) { return "maybe", nil }
	r := newRig(t, flowSrc("c", "  c: { type: check, check: demo.ready, outcomes: { yes: done } }\n"), func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.ready", func(context.Context, host.StageCtx) (string, error) { return behave() })
	})
	a := r.start(t, "flow", nil)
	r.tick(t)
	if run := r.run(t, a); run.Status != store.RunFailed || run.CurrentStage != "failed" {
		t.Fatalf("a: %+v", run)
	}
	if got := r.find(t, a, "check_invalid_outcome"); got !=
		`submitted>failed engine  {"check":"demo.ready","returned":"maybe","declared":["yes"],"exhausted":true,"next":"failed"}` {
		t.Errorf("invalid: %s", got)
	}

	behave = func() (string, error) { return "", errors.New("no network") }
	b := r.start(t, "flow", nil)
	r.tick(t)
	if row := r.rows(t, b)[0]; row.State != store.StateFailed || row.Ending != store.EndingTurnError {
		t.Errorf("row: %+v", row)
	}
	if got := r.find(t, b, "turn_error"); got !=
		`submitted>failed engine  {"check":"demo.ready","error":"no network","exhausted":true,"next":"failed"}` {
		t.Errorf("turn_error: %s", got)
	}

	behave = func() (string, error) { panic(errors.New("boom")) }
	c := r.start(t, "flow", nil)
	r.tick(t)
	if got := r.find(t, c, "turn_error"); got != `submitted>failed engine  {"check":"demo.ready","error":"boom","exhausted":true,"next":"failed"}` {
		t.Errorf("panic: %s", got)
	}

	behave = func() (string, error) { return "", errors.New("") }
	d := r.start(t, "flow", nil)
	r.tick(t)
	if got := r.find(t, d, "turn_error"); got != `submitted>failed engine  {"check":"demo.ready","error":"(no error text)","exhausted":true,"next":"failed"}` {
		t.Errorf("no text: %s", got)
	}
}

func TestCheckTimeout(t *testing.T) {
	r := newRig(t, flowSrc("c", "  c: { type: check, check: demo.slow, outcomes: { yes: done } }\n"), func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.slow", func(ctx context.Context, _ host.StageCtx) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		})
	}, func(o *Options) { o.CallTimeout = 20 * time.Millisecond })
	id := r.start(t, "flow", nil)
	r.tick(t)
	if row := r.rows(t, id)[0]; row.State != store.StateFailed || row.Ending != store.EndingTimeout {
		t.Fatalf("row: %+v", row)
	}
	if got := r.find(t, id, "timeout"); got !=
		`submitted>failed engine  {"check":"demo.slow","error":"check demo.slow timed out after 20 ms","exhausted":true,"next":"failed"}` {
		t.Errorf("timeout: %s", got)
	}
	if r.run(t, id).Status != store.RunFailed {
		t.Errorf("run: %+v", r.run(t, id))
	}
}

func TestUnregisteredStages(t *testing.T) {
	r := newRig(t, flowSrc("c", "  c: { type: check, check: demo.missing, outcomes: { yes: done } }\n"), nil)
	id := r.start(t, "flow", nil)
	r.tick(t)
	r.tick(t)
	if msgs := r.errs.got(); len(msgs) > 0 {
		t.Errorf("reported: %q", msgs)
	}
	if row := r.rows(t, id)[0]; row.State != store.StateRejected {
		t.Errorf("row: %+v", row)
	}
	if got := r.events(t, id); !reflect.DeepEqual(got, []string{"run_created", "stage_submitted", "stage_rejected", "stage_rejected"}) {
		t.Errorf("events: %v", got)
	}
	if got := r.find(t, id, "stage_rejected"); got != `submitted>rejected engine  {"reason":"check demo.missing is not registered"}` {
		t.Errorf("rejected: %s", got)
	}
	if run := r.run(t, id); run.Status != store.RunFailed || run.CurrentStage != "c" {
		t.Errorf("run: %+v", run)
	}

	a := newRig(t, flowSrc("a", "  a: { type: action, action: demo.missing, next: done }\n"), nil)
	id = a.start(t, "flow", nil)
	a.tick(t)
	if got := a.find(t, id, "stage_rejected"); got != `submitted>rejected engine  {"reason":"action demo.missing is not registered"}` {
		t.Errorf("action: %s", got)
	}
}

// One row per attempt, by visit and retry index, keyed run:stage:attempt;
// the cancel action keyed run:cancel, once.
func TestAttemptRows(t *testing.T) {
	var (
		keys   []string
		throws = 1
		answer = []string{"again", "done"}
	)
	r := newRig(t, flowSrc("a", `  a: { type: action, action: demo.notify, next: c, retry: { max: 2, on: [turn_error] } }
  c: { type: check, check: demo.more, outcomes: { again: a, done: done } }
`), func(reg *host.Registry) {
		_ = reg.RegisterAction("demo.notify", func(_ context.Context, _ host.StageCtx, key string) error {
			keys = append(keys, key)
			if throws--; throws >= 0 {
				return errors.New("smtp down")
			}
			return nil
		})
		_ = reg.RegisterCheck("demo.more", func(context.Context, host.StageCtx) (string, error) {
			a := answer[0]
			answer = answer[1:]
			return a, nil
		})
	})
	id := r.start(t, "flow", nil)
	r.tick(t)
	if want := []string{id + ":a:1"}; !reflect.DeepEqual(keys, want) || r.run(t, id).Status != store.RunWorking {
		t.Fatalf("keys %v, run %+v", keys, r.run(t, id))
	}
	if got := r.find(t, id, "turn_error"); got != `submitted>failed engine  {"action":"demo.notify","error":"smtp down","retry":{"attempt":2}}` {
		t.Errorf("turn_error: %s", got)
	}
	for range 4 {
		r.tick(t)
	}
	if want := []string{id + ":a:1", id + ":a:2", id + ":a:3"}; !reflect.DeepEqual(keys, want) {
		t.Errorf("keys %v", keys)
	}
	var got []string
	for _, sr := range r.rows(t, id) {
		got = append(got, fmt.Sprintf("%s %d v%d r%d %s %s %s", sr.Stage, sr.Attempt, sr.Visit, sr.RetryIndex, sr.State, sr.Ending, sr.IdempotencyKey))
	}
	want := []string{
		"a 1 v1 r0 failed turn_error " + id + ":a:1",
		"a 2 v1 r1 completed  " + id + ":a:2",
		"c 1 v1 r0 completed  " + id + ":c:1",
		"a 3 v2 r0 completed  " + id + ":a:3",
		"c 2 v2 r0 completed  " + id + ":c:2",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rows:\n%q\nwant\n%q", got, want)
	}
	if run := r.run(t, id); run.Status != store.RunCompleted {
		t.Errorf("run: %+v", run)
	}

	c := newRig(t, "format: 1\nid: flow\nversion: 1\nstart: w\non_cancel: undo\nstages:\n"+
		"  w: { type: wait, for: 1h, next: done }\n  undo: { type: action, action: demo.undo, next: done }\n"+
		"  done: { type: end, status: completed }\n", func(reg *host.Registry) {
		_ = reg.RegisterAction("demo.undo", func(context.Context, host.StageCtx, string) error { return nil })
	})
	id = c.start(t, "flow", nil)
	if err := c.e.Cancel(context.Background(), id, "api"); err != nil {
		t.Fatal(err)
	}
	undo := c.rows(t, id)[1]
	if undo.Stage != "undo" || undo.IdempotencyKey != id+":cancel" || undo.Attempt != 1 || undo.Visit != 1 || undo.RetryIndex != 0 {
		t.Errorf("cancel row: %+v", undo)
	}
	err := inRun(c.e, id, func(rc *runc) error {
		sr, err := rc.newAttempt("undo", 2, 0)
		if err != nil {
			return err
		}
		_, err = rc.insertStageRun(sr, store.InsertOptions{CancelAction: true})
		return err
	})
	if !errors.Is(err, store.ErrDuplicate) {
		t.Errorf("a second cancel row: %v", err)
	}
}

func TestActionExhaustion(t *testing.T) {
	calls := 0
	r := newRig(t, flowSrc("a", `  a: { type: action, action: demo.notify, next: done, retry: { max: 1, on: [turn_error] }, on_exhausted: fallback }
  fallback: { type: check, check: demo.ok, outcomes: { yes: failed } }
`), func(reg *host.Registry) {
		_ = reg.RegisterAction("demo.notify", func(context.Context, host.StageCtx, string) error {
			calls++
			return errors.New("nope")
		})
		_ = reg.RegisterCheck("demo.ok", func(context.Context, host.StageCtx) (string, error) { return "yes", nil })
	})
	id := r.start(t, "flow", nil)
	for range 4 {
		r.tick(t)
	}
	if run := r.run(t, id); calls != 2 || run.Status != store.RunFailed || run.CurrentStage != "failed" {
		t.Fatalf("calls %d, run %+v", calls, run)
	}
	var stages []string
	for _, sr := range r.rows(t, id) {
		stages = append(stages, sr.Stage)
	}
	if !reflect.DeepEqual(stages, []string{"a", "a", "fallback"}) {
		t.Errorf("stages: %v", stages)
	}

	calls = 0
	d := newRig(t, flowSrc("a", "  a: { type: action, action: demo.notify, next: done }\n"), func(reg *host.Registry) {
		_ = reg.RegisterAction("demo.notify", func(context.Context, host.StageCtx, string) error {
			calls++
			return errors.New("nope")
		})
	})
	id = d.start(t, "flow", nil)
	d.tick(t)
	d.tick(t)
	if calls != 1 || d.run(t, id).Status != store.RunFailed {
		t.Errorf("a default action retry retried: %d calls", calls)
	}
}
