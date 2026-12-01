package engine

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
)

// loopSrc is the pipeline id, after the reference's review loop: draft (an
// agent with a 30m deadline that retries no_result and lost once, unless
// the lines given set retry) then check (an agent), under the providers
// line given (none when empty), with the YAML lines given added to draft
// (at four spaces of indent).
func loopSrc(id, providers, draft string) string {
	src := "format: 1\nid: " + id + "\nversion: 1\ninputs: { type: object }\n"
	if providers != "" {
		src += "providers: " + providers + "\n"
	}
	if !strings.Contains(draft, "retry:") {
		draft += "    retry: { max: 1, on: [no_result, lost] }\n"
	}
	return src + "start: draft\nstages:\n" +
		"  draft:\n    type: agent\n    agent: drafter\n    brief: briefs/draft.md\n    deadline: 30m\n" + draft +
		"    outcomes:\n      drafted: { next: check }\n" +
		"  check:\n    type: agent\n    agent: checker\n    brief: briefs/draft.md\n" +
		"    outcomes:\n      pass: { next: done }\n" +
		"  done: { type: end, status: completed }\n  failed: { type: end, status: failed }\n"
}

// addPipeline loads src as another pipeline of the rig.
func (r *rig) addPipeline(t *testing.T, src string) {
	t.Helper()
	l := loadYAML(t, src, stageBriefs)
	r.src[l.Def.ID] = l
}

var ok = adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK}

// noted saves a progress note on the run's live attempt during its turn
// in flight, through stage_progress.
func noted(t *testing.T, r *rig, runID, note string) {
	t.Helper()
	tok := token.Derive(r.e.secret, r.live(t, runID).IdempotencyKey)
	if res, err := r.e.Progress(context.Background(), ProgressParams{Token: tok, Note: note}); err != nil || !res.OK {
		t.Fatalf("progress: %+v %v", res, err)
	}
}

// completed completes the run's live attempt with outcome through
// stage_complete; its turn stays in flight.
func completed(t *testing.T, r *rig, runID, outcome string) {
	t.Helper()
	tok := token.Derive(r.e.secret, r.live(t, runID).IdempotencyKey)
	if res, err := r.e.Complete(context.Background(), CompleteParams{Token: tok, Outcome: outcome}); err != nil || !res.OK {
		t.Fatalf("complete: %+v %v", res, err)
	}
}

// detailOf is the detail of the run's first transition of event.
func detailOf(t *testing.T, r *rig, runID, event string) string {
	t.Helper()
	_, _, ts := snapshot(t, r.st, runID)
	for _, tr := range ts {
		if tr.Event == event {
			return string(tr.Detail)
		}
	}
	t.Fatalf("no %s in %v", event, r.events(t, runID))
	return ""
}

func count(events []string, event string) int {
	n := 0
	for _, e := range events {
		if e == event {
			n++
		}
	}
	return n
}

func TestTurnEndings(t *testing.T) {
	t.Run("no_result retries when listed, then fails", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", ""), nil)
		id := r.start(t, "loop", nil)
		r.tick(t)
		tok := tokenIn(t, r.h.Calls()[0].Message)
		r.h.SetOutcome("fr_1", ok)
		r.tick(t)
		rows := r.rows(t, id)
		if len(rows) != 2 || rows[0].State != store.StateFailed || rows[0].Ending != store.EndingNoResult || rows[0].EndedAt.IsZero() {
			t.Fatalf("rows: %+v", rows)
		}
		if s := rows[1]; s.Attempt != 2 || s.Visit != 1 || s.RetryIndex != 1 || s.State != store.StateWorking ||
			s.IdempotencyKey != id+":draft:2" {
			t.Errorf("retry: %+v", s)
		}
		calls := r.h.Calls()
		if tokenIn(t, calls[1].Message) == tok || !strings.Contains(calls[1].Message, "Draft") {
			t.Errorf("retry message %q", calls[1].Message)
		}
		r.h.SetOutcome("fr_2", ok)
		r.tick(t)
		if run := r.run(t, id); run.Status != store.RunFailed || run.CurrentStage != "failed" {
			t.Errorf("run: %+v", run)
		}
		want := []string{"run_created", "stage_submitted", "turn_started", "no_result", "stage_submitted", "turn_started", "no_result", "run_ended"}
		if got := r.events(t, id); !reflect.DeepEqual(got, want) {
			t.Errorf("events %q", got)
		}
		_, _, ts := snapshot(t, r.st, id)
		var endings []string
		for _, tr := range ts {
			if tr.Event == "no_result" {
				endings = append(endings, tr.From+">"+tr.To+" "+string(tr.Detail))
			}
		}
		want = []string{
			`working>failed {"adapterRunId":"fr_1","ending":"ok","retry":{"attempt":2}}`,
			`working>failed {"adapterRunId":"fr_2","ending":"ok","exhausted":true,"next":"failed"}`,
		}
		if !reflect.DeepEqual(endings, want) || len(r.h.Calls()) != 2 {
			t.Errorf("endings %q after %d calls", endings, len(r.h.Calls()))
		}
	})

	t.Run("a fresh note earns a continuation in the same session", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", "    turns: { max: 3 }\n"), nil)
		id := r.start(t, "loop", nil)
		r.tick(t)
		deadline := r.live(t, id).DeadlineAt
		noted(t, r, id, "outline done; next: prose")
		r.h.SetOutcome("fr_1", ok)
		r.advance(t, time.Minute)
		r.tick(t)
		calls := r.h.Calls()
		if len(calls) != 2 {
			t.Fatalf("%d calls", len(calls))
		}
		next := calls[1]
		if next.IdempotencyKey != id+":draft:1:2" || next.SessionKey != calls[0].SessionKey ||
			!strings.Contains(next.Message, "outline done; next: prose") || strings.Contains(next.Message, "Draft") ||
			tokenIn(t, next.Message) != tokenIn(t, calls[0].Message) {
			t.Errorf("continuation %+v", next)
		}
		row := r.live(t, id)
		if row.State != store.StateWorking || row.Attempt != 1 || row.TurnsUsed != 2 || row.DispatchSeq != 2 ||
			row.AdapterRunID != "fr_2" || !row.DeadlineAt.Equal(deadline) {
			t.Errorf("row: %+v", row)
		}
		if got := r.find(t, id, "continue"); got != `working>submitted engine  {"adapterRunId":"fr_1","ending":"ok","turns":{"used":1,"max":3}}` {
			t.Errorf("continue: %s", got)
		}
	})

	t.Run("an earlier turn's note earns no further turn", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", "    turns: { max: 3 }\n"), nil)
		id := r.start(t, "loop", nil)
		r.tick(t)
		noted(t, r, id, "step one")
		r.h.SetOutcome("fr_1", ok)
		// The clock does not move: freshness cannot rest on times.
		r.tick(t)
		r.h.SetOutcome("fr_2", ok)
		r.tick(t)
		if first := r.rows(t, id)[0]; first.State != store.StateFailed || first.Ending != store.EndingNoResult || len(r.h.Calls()) != 3 {
			t.Errorf("first: %+v after %d calls", first, len(r.h.Calls()))
		}
	})

	t.Run("turns.max reached without completing is no_result", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", "    turns: { max: 2 }\n"), nil)
		id := r.start(t, "loop", nil)
		r.tick(t)
		noted(t, r, id, "first half")
		r.h.SetOutcome("fr_1", ok)
		r.tick(t)
		noted(t, r, id, "second half")
		r.h.SetOutcome("fr_2", ok)
		r.tick(t)
		rows := r.rows(t, id)
		if rows[0].State != store.StateFailed || rows[0].Ending != store.EndingNoResult || rows[0].TurnsUsed != 2 {
			t.Errorf("first: %+v", rows[0])
		}
		want := []string{"run_created", "stage_submitted", "turn_started", "progress", "continue", "turn_started", "progress", "no_result", "stage_submitted", "turn_started"}
		if got := r.events(t, id); !reflect.DeepEqual(got, want) {
			t.Errorf("events %q", got)
		}
		if got := detailOf(t, r, id, "no_result"); got != `{"adapterRunId":"fr_2","ending":"ok","turns":{"used":2,"max":2},"retry":{"attempt":2}}` {
			t.Errorf("no_result %s", got)
		}
		if len(rows) != 2 || rows[1].Attempt != 2 || rows[1].RetryIndex != 1 || !strings.Contains(r.h.Calls()[2].Message, "Draft") {
			t.Errorf("retry: %+v", rows)
		}
	})

	t.Run("a turn error not listed for retry takes on_exhausted", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", "    on_exhausted: done\n"), nil)
		id := r.start(t, "loop", nil)
		r.tick(t)
		r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingKilled, Error: "cap reached"})
		r.tick(t)
		if run := r.run(t, id); run.Status != store.RunCompleted {
			t.Errorf("run: %+v", run)
		}
		if got := detailOf(t, r, id, "turn_error"); got != `{"adapterRunId":"fr_1","ending":"killed","error":"cap reached","exhausted":true,"next":"done"}` {
			t.Errorf("turn_error %s", got)
		}
	})

	t.Run("an exhausted stage with no failed end fails the run", func(t *testing.T) {
		src := strings.Replace(agentSrc(""), "  failed: { type: end, status: failed }\n", "", 1)
		r := newRig(t, src, nil)
		id := r.start(t, "draft", nil)
		r.tick(t)
		r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError})
		r.tick(t)
		events := r.events(t, id)
		if run := r.run(t, id); run.Status != store.RunFailed ||
			!reflect.DeepEqual(events[len(events)-2:], []string{"turn_error", "exhausted_no_failed_end"}) {
			t.Errorf("run %+v, events %q", run, events)
		}
		if got := detailOf(t, r, id, "turn_error"); got != `{"adapterRunId":"fr_1","ending":"error","exhausted":true,"next":null}` {
			t.Errorf("turn_error %s", got)
		}
	})

	t.Run("a completion that lands while the end is read wins", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", ""), nil)
		id := r.start(t, "loop", nil)
		r.tick(t)
		r.h.SetOutcome("fr_1", ok)
		var once sync.Once
		r.h.BeforeRead(func(context.Context, string) error {
			once.Do(func() { completed(t, r, id, "drafted") })
			return nil
		})
		r.tick(t)
		draft := r.rows(t, id)[0]
		if draft.State != store.StateCompleted || draft.Outcome != "drafted" || draft.Ending != "" || !draft.DispatchedAt.IsZero() {
			t.Errorf("draft: %+v", draft)
		}
		if events := r.events(t, id); count(events, "no_result") != 0 || count(events, "turn_ended") != 1 {
			t.Errorf("events %q", events)
		}
	})

	t.Run("a running turn is left alone and unknown waits", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", ""), nil)
		id := r.start(t, "loop", nil)
		r.tick(t)
		r.tick(t)
		r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateUnknown})
		r.tick(t)
		if live := r.live(t, id); live.State != store.StateWorking || live.DispatchedAt.IsZero() || len(r.h.Calls()) != 1 {
			t.Errorf("live: %+v after %d calls", live, len(r.h.Calls()))
		}
	})

	t.Run("a state the harness should not report is read again", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", ""), nil)
		id := r.start(t, "loop", nil)
		r.tick(t)
		r.h.SetOutcome("fr_1", adapter.RunOutcome{State: "paused"})
		r.tick(t)
		if live := r.live(t, id); live.State != store.StateWorking || live.DispatchedAt.IsZero() {
			t.Errorf("live: %+v", live)
		}
	})

	t.Run("a hung readRunOutcome is read again on the next tick", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", ""), nil, func(o *Options) { o.CallTimeout = 20 * time.Millisecond })
		id := r.start(t, "loop", nil)
		r.tick(t)
		r.h.SetOutcome("fr_1", ok)
		hang := make(chan struct{})
		defer close(hang)
		r.h.BeforeRead(func(context.Context, string) error { <-hang; return nil })
		r.tick(t)
		if live := r.live(t, id); live.State != store.StateWorking {
			t.Errorf("live: %+v", live)
		}
		r.h.BeforeRead(nil)
		r.tick(t)
		if first := r.rows(t, id)[0]; first.State != store.StateFailed || first.Ending != store.EndingNoResult {
			t.Errorf("first: %+v", first)
		}
		if got := r.errs.got(); len(got) != 0 {
			t.Errorf("reported %q", got)
		}
	})
}

// A completed stage run's turn is still read once, for the provider it ran
// on, and then forgotten; so is one the harness no longer knows.
func TestTurnAfterCompletion(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id := r.start(t, "loop", nil)
	r.tick(t)
	completed(t, r, id, "drafted")
	r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK,
		Runtime: &adapter.Runtime{Provider: "metered-key", Model: "m2"}})
	r.tick(t)
	draft := r.rows(t, id)[0]
	if draft.State != store.StateCompleted || draft.Runtime == nil || *draft.Runtime != (store.Runtime{Provider: "metered-key", Model: "m2"}) ||
		!draft.DispatchedAt.IsZero() {
		t.Errorf("draft: %+v", draft)
	}
	if got := r.find(t, id, "turn_ended"); got != `completed>completed engine  {"adapterRunId":"fr_1","ending":"ok","provider":"metered-key","model":"m2","degraded":false}` {
		t.Errorf("turn_ended: %s", got)
	}
	if lims := limitsNow(t, r); len(lims) != 0 {
		t.Errorf("limits %+v", lims)
	}
	r.tick(t)
	if n := count(r.events(t, id), "turn_ended"); n != 1 {
		t.Errorf("%d turn_ended", n)
	}

	unknown := r.start(t, "loop", nil)
	r.tick(t)
	turn := r.live(t, unknown).AdapterRunID
	completed(t, r, unknown, "drafted")
	r.h.SetOutcome(turn, adapter.RunOutcome{State: adapter.StateUnknown})
	r.tick(t)
	if row := r.rows(t, unknown)[0]; !row.DispatchedAt.IsZero() || count(r.events(t, unknown), "turn_ended") != 0 {
		t.Errorf("row: %+v, events %q", row, r.events(t, unknown))
	}
}

// A turn in flight that names no harness turn, or on a stage run that has
// ended another way, is forgotten without asking the harness.
func TestTurnForgotten(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	var read []string
	r.h.BeforeRead(func(_ context.Context, id string) error { read = append(read, id); return nil })
	noID := r.start(t, "loop", nil)
	r.dispatched(t, noID, "")
	failed := r.start(t, "loop", nil)
	r.dispatched(t, failed, "fr_9")
	edit(t, r.st, r.live(t, failed).ID, func(sr *store.StageRun) { sr.State = store.StateFailed })
	r.tick(t)
	for _, id := range []string{noID, failed} {
		if row := r.rows(t, id)[0]; !row.DispatchedAt.IsZero() {
			t.Errorf("row: %+v", row)
		}
	}
	if len(read) != 0 {
		t.Errorf("read %q", read)
	}
}
