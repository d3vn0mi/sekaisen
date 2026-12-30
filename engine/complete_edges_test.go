package engine

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
)

// loopTurn completes the run's live attempt as the review loop goes: a
// draft with a PR, then a failed check.
func loopTurn(t *testing.T, r *rig, i int) Result {
	t.Helper()
	r.tick(t)
	p := CompleteParams{Token: r.lastToken(t), Outcome: "fail", Fields: raw(`{"findings":"f"}`)}
	if i%2 == 0 {
		p.Outcome, p.Fields = "drafted", raw(`{"pr_url":"u"}`)
	}
	return r.complete(t, p)
}

func TestCompleteAdvances(t *testing.T) {
	t.Run("guards count the completion being applied and record the branch taken", func(t *testing.T) {
		r := loopRig(t)
		id := r.start(t, "review-loop", map[string]any{"topic": "t"})
		var nexts []string
		for i := range 6 {
			nexts = append(nexts, loopTurn(t, r, i).Next)
		}
		if want := []string{"check", "draft", "check", "draft", "check", "failed"}; !reflect.DeepEqual(nexts, want) {
			t.Errorf("nexts: %q", nexts)
		}
		want := []string{
			`drafted {"next":"check"}`, `fail {"next":"draft","branch":0}`, `drafted {"next":"check"}`,
			`fail {"next":"draft","branch":0}`, `drafted {"next":"check"}`, `fail {"next":"failed","branch":1}`,
		}
		if got := completions(t, r.st, id); !reflect.DeepEqual(got, want) {
			t.Errorf("completions:\n%q", got)
		}
		if run := r.run(t, id); run.Status != store.RunFailed || run.CurrentStage != "failed" || run.EndedAt.IsZero() {
			t.Errorf("run: %+v", run)
		}
		var keys []string
		for _, c := range r.h.Calls() {
			keys = append(keys, strings.TrimPrefix(c.IdempotencyKey, id))
		}
		if want := []string{":draft:1", ":check:1", ":draft:2", ":check:2", ":draft:3", ":check:3"}; !reflect.DeepEqual(keys, want) {
			t.Errorf("keys: %q", keys)
		}
	})

	t.Run("a guard that cannot be evaluated fails the run and names the branch", func(t *testing.T) {
		r := loopRig(t)
		r.src["review-loop"] = loopVariant(t, map[string][2]string{"pipeline.yaml": {"count(check.fail) < 3", "check.findings > 1"}})
		id := r.start(t, "review-loop", map[string]any{"topic": "t"})
		loopTurn(t, r, 0)
		r.tick(t)
		got := r.complete(t, CompleteParams{Token: r.lastToken(t), Outcome: "fail", Fields: raw(`{"findings":"many"}`)})
		if got != done("", "now") {
			t.Errorf("result: %+v", got)
		}
		if run := r.run(t, id); run.Status != store.RunFailed {
			t.Errorf("run: %+v", run)
		}
		last := lastLog(t, r.st, id)
		if !strings.HasPrefix(last, `guard_error working>failed engine {"branchEdge":"check.fail[0]","error":"`) || !strings.Contains(last, "needs two numbers") {
			t.Errorf("last: %s", last)
		}
	})

	t.Run("a run in flight keeps its pinned definition", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		r.src["review-loop"] = loopVariant(t, map[string][2]string{
			"pipeline.yaml":   {"next: check", "next: done"},
			"briefs/draft.md": {"Write", "NEW DRAFT BRIEF. Write"},
		})
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)}); got != done("check", "now") {
			t.Errorf("old version: %+v", got)
		}
		loopTurn(t, r, 1)
		r.tick(t)
		if msg := r.h.Calls()[2].Message; strings.Contains(msg, "NEW DRAFT BRIEF") {
			t.Errorf("the pinned run got the new brief: %q", msg)
		}
		newer := r.start(t, "review-loop", map[string]any{"topic": "go"})
		r.tick(t)
		calls := r.h.Calls()
		if !strings.HasPrefix(calls[len(calls)-1].Message, "NEW DRAFT BRIEF") {
			t.Errorf("the new run's brief: %q", calls[len(calls)-1].Message)
		}
		if got := r.complete(t, CompleteParams{Token: r.lastToken(t), Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)}); got != done("done", "now") {
			t.Errorf("new version: %+v", got)
		}
		if r.run(t, newer).Status != store.RunCompleted || r.run(t, id).Status != store.RunWorking {
			t.Errorf("runs: %+v %+v", r.run(t, newer), r.run(t, id))
		}
	})

	t.Run("fields that cannot be checked are an error, and the stage is unchanged", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		recursive, err := format.DecodeJSON([]byte(`{"type":"object","$defs":{"n":{"type":"object","properties":{"a":{"$ref":"#/$defs/n"}}}},"$ref":"#/$defs/n"}`))
		if err != nil {
			t.Fatal(err)
		}
		for _, pin := range r.e.pins.m {
			if st, ok := pin.def.Stages.Get("draft"); ok {
				o, _ := st.(*format.AgentStage).Outcomes.Get("drafted")
				o.Fields = recursive.(*format.Object)
				st.(*format.AgentStage).Outcomes.Set("drafted", o)
			}
		}
		deep := `{}`
		for range 70 {
			deep = `{"a":` + deep + `}`
		}
		before := logOf(t, r.st, id)
		res, err := r.e.Complete(context.Background(), CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(deep)})
		if err == nil || res != (Result{}) || !strings.HasSuffix(err.Error(), ": schema nesting deeper than 64") {
			t.Errorf("got %+v, %v", res, err)
		}
		if got := logOf(t, r.st, id); !reflect.DeepEqual(got, before) || r.live(t, id).State != store.StateWorking {
			t.Errorf("the stage changed: %q", got[len(before):])
		}
	})

	t.Run("a completion-only engine takes the tokens a dispatching one handed out", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		c, err := New(Options{Store: r.st, CompletionOnly: true, Clock: r.clock, NewID: r.ids})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := c.Progress(context.Background(), ProgressParams{Token: tok, Note: "half"}); err != nil || got != done("", "now") {
			t.Errorf("progress: %+v %v", got, err)
		}
		if got, err := c.Complete(context.Background(), CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)}); err != nil || got != done("check", "now") {
			t.Errorf("complete: %+v %v", got, err)
		}
		if live := r.live(t, id); live.Stage != "check" {
			t.Errorf("live: %+v", live)
		}
	})

	t.Run("a late completion after a cancel is refused", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		if err := r.e.Cancel(context.Background(), id, "op"); err != nil {
			t.Fatal(err)
		}
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "blocked", Fields: raw(`{"reason":"r"}`)}); got != deny("this attempt has ended (canceled)") {
			t.Errorf("result: %+v", got)
		}
		if got := lastLog(t, r.st, id); got != `completion_refused canceled>canceled agent:drafter {"reason":"attempt ended"}` {
			t.Errorf("last: %s", got)
		}
	})

	t.Run("a completion on a run no longer working is refused", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		write(t, r.st, func(ctx context.Context, tx store.Tx) error {
			run, _, err := tx.Run(ctx, id)
			if err != nil {
				return err
			}
			run.Status = store.RunInputRequired
			_, err = tx.UpdateRun(ctx, &run)
			return err
		})
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "blocked", Fields: raw(`{"reason":"r"}`)}); got != deny("the run is input_required") {
			t.Errorf("result: %+v", got)
		}
	})
	t.Run("a token of a stage that is not an agent's is refused", func(t *testing.T) {
		r := loopRig(t)
		r.addPipeline(t, heldSrc(`who: operator, timeout: 1h, `+goOutcome))
		id := r.start(t, "held", nil)
		r.tick(t)
		edit(t, r.st, r.live(t, id).ID, func(sr *store.StageRun) { sr.TokenHash = token.Hash("gate-token") })
		want := deny("this token does not belong to an agent stage")
		if got := r.complete(t, CompleteParams{Token: "gate-token", Outcome: "go"}); got != want {
			t.Errorf("complete: %+v", got)
		}
		if got := r.progress(t, ProgressParams{Token: "gate-token", Note: "n"}); got != want {
			t.Errorf("progress: %+v", got)
		}
	})
}

func TestCompleteArtifacts(t *testing.T) {
	t.Run("artifacts are bounded and share the 64 KiB budget", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		many := make([]string, 65)
		for i := range many {
			many[i] = "a"
		}
		base := CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)}
		for artifacts, want := range map[*[]string]string{
			&many:                             "artifacts has 65 items; at most 64 are allowed",
			{"ok", strings.Repeat("y", 1025)}: "artifacts[1] is 1025 characters long; at most 1024 are allowed. An artifact names where a result lives, not the result itself",
			{strings.Repeat("😀", 513)}:        "artifacts[0] is 1026 characters long; at most 1024 are allowed. An artifact names where a result lives, not the result itself",
		} {
			p := base
			p.Artifacts = *artifacts
			if got := r.complete(t, p); got != deny(want) {
				t.Errorf("%.40q: %+v", *artifacts, got)
			}
		}
		over := base
		over.Artifacts = make([]string, 64)
		for i := range over.Artifacts {
			over.Artifacts[i] = strings.Repeat("z", 1024)
		}
		want := "fields and artifacts together are larger than 64 KiB as JSON; keep large content out of the completion and pass its location. Outcome drafted takes " + draftFields
		if got := r.complete(t, over); got != deny(want) {
			t.Errorf("over: %+v", got)
		}
		fit := base
		fit.Artifacts = make([]string, 64)
		for i := range fit.Artifacts {
			fit.Artifacts[i] = strings.Repeat("z", 1000)
		}
		if got := r.complete(t, fit); got != done("check", "now") {
			t.Fatalf("fit: %+v", got)
		}
		list, _ := json.Marshal(fit.Artifacts)
		if got := detailOf(t, r, id, "stage_completed"); got != `{"artifacts":`+string(list)+`,"next":"check"}` {
			t.Errorf("detail: %.80s", got)
		}
	})

	t.Run("an empty artifact list counts but is not recorded", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`), Artifacts: []string{}}); got != done("check", "now") {
			t.Fatal(got)
		}
		if got := detailOf(t, r, id, "stage_completed"); got != `{"next":"check"}` {
			t.Errorf("detail: %s", got)
		}
	})
}

func TestProgress(t *testing.T) {
	r := loopRig(t)
	id, tok := r.started(t)
	if got := r.progress(t, ProgressParams{Token: tok, Note: "outline done", CallerAgent: "drafter"}); got != done("", "now") {
		t.Fatalf("result: %+v", got)
	}
	if live := r.live(t, id); live.ProgressNote != "outline done" || live.ProgressSeq != 1 || !live.ProgressAt.Equal(t0) {
		t.Errorf("live: %+v", live)
	}
	if got := lastLog(t, r.st, id); got != `progress working>working agent:drafter {"bytes":12}` {
		t.Errorf("last: %s", got)
	}
	for p, want := range map[ProgressParams]string{
		{Token: tok, Note: "x", CallerAgent: "checker"}:    "this stage belongs to agent drafter, not checker",
		{Token: tok, Note: ""}:                             "note is required: say what is done and what is next",
		{Token: tok, Note: " \n\u00a0\ufeff"}:              "note is required: say what is done and what is next",
		{Token: tok, Note: strings.Repeat("é", 32*1024+1)}: "note is larger than 64 KiB; shorten it",
		{Note: "n"}: "token is required",
		{Token: "an-unknown-token-that-no-attempt-was-handed", Note: "n"}: "this token is not live: it is unknown or belongs to an earlier attempt",
	} {
		if got := r.progress(t, p); got != deny(want) {
			t.Errorf("%.40q: %+v", p.Note, got)
		}
	}
	if got := r.progress(t, ProgressParams{Token: tok, Note: strings.Repeat("é", 32*1024)}); got != done("", "now") {
		t.Errorf("64 KiB exactly: %+v", got)
	}
	r.complete(t, CompleteParams{Token: tok, Outcome: "blocked", Fields: raw(`{"reason":"r"}`)})
	if got := r.progress(t, ProgressParams{Token: tok, Note: "late"}); got != deny("this stage was already completed with outcome blocked") {
		t.Errorf("after completion: %+v", got)
	}
}

// A completion or a progress note that loses a race to another
// transaction is refused so the agent calls again: the whole body rolls
// back, no event is delivered, and the next call goes through.
func TestCompleteConflictRefusal(t *testing.T) {
	setup := func(t *testing.T) (*rig, *faultStore, string, string, *recorder) {
		r, f := faultRig(t, agentSrc(""), nil)
		r.src["review-loop"] = loopVariant(t, nil)
		id, tok := r.started(t)
		rec := &recorder{}
		r.e.Subscribe(rec.add)
		return r, f, id, tok, rec
	}
	unchanged := func(t *testing.T, r *rig, id string, rec *recorder, call func() Result) {
		t.Helper()
		run, srs, ts := snapshot(t, r.st, id)
		if got := call(); got != (Result{Error: "the stage changed meanwhile; call again", Retry: true}) {
			t.Errorf("result: %+v", got)
		}
		run2, srs2, ts2 := snapshot(t, r.st, id)
		if !reflect.DeepEqual(run, run2) || !reflect.DeepEqual(srs, srs2) || !reflect.DeepEqual(ts, ts2) {
			t.Errorf("a refused call wrote: %q", logOf(t, r.st, id))
		}
		if evs := rec.got(); len(evs) != 0 {
			t.Errorf("events: %+v", evs)
		}
	}
	params := func(tok string) CompleteParams {
		return CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)}
	}

	t.Run("the stage run's compare-and-set", func(t *testing.T) {
		r, f, id, tok, rec := setup(t)
		live := r.live(t, id).ID
		f.set(func(f *faultStore) { f.loseStageRunID = live })
		unchanged(t, r, id, rec, func() Result { return r.complete(t, params(tok)) })
		if got := r.complete(t, params(tok)); got != done("check", "now") {
			t.Errorf("the next call: %+v", got)
		}
		if len(rec.got()) == 0 {
			t.Error("the next call delivered no event")
		}
	})

	t.Run("the run's write after the stage run moved", func(t *testing.T) {
		r, f, id, tok, rec := setup(t)
		stale := r.run(t, id)
		stale.Version--
		unchanged(t, r, id, rec, func() Result {
			f.set(func(f *faultStore) { f.staleRuns = map[string]store.Run{id: stale} })
			return r.complete(t, params(tok))
		})
		if got := r.complete(t, params(tok)); got != done("check", "now") {
			t.Errorf("the next call: %+v", got)
		}
	})

	t.Run("a progress note", func(t *testing.T) {
		r, f, id, tok, rec := setup(t)
		live := r.live(t, id).ID
		f.set(func(f *faultStore) { f.loseStageRunID = live })
		unchanged(t, r, id, rec, func() Result { return r.progress(t, ProgressParams{Token: tok, Note: "n"}) })
		if got := r.progress(t, ProgressParams{Token: tok, Note: "n"}); got != done("", "now") {
			t.Errorf("the next call: %+v", got)
		}
	})

	t.Run("a store error is an error", func(t *testing.T) {
		r, f, _, tok, _ := setup(t)
		f.set(func(f *faultStore) { f.commitErr = errBoom })
		if res, err := r.e.Complete(context.Background(), params(tok)); !errors.Is(err, errBoom) || res != (Result{}) {
			t.Errorf("got %+v, %v", res, err)
		}
		if res, err := r.e.Progress(context.Background(), ProgressParams{Token: tok, Note: "n"}); !errors.Is(err, errBoom) || res != (Result{}) {
			t.Errorf("progress: %+v, %v", res, err)
		}
	})
}

// errBoom is a store failure a test injects.
var errBoom = errors.New("boom")

func TestStageOfToken(t *testing.T) {
	r := loopRig(t)
	id, tok := r.started(t)
	ctx := context.Background()
	runID, stage, ok, err := r.e.StageOfToken(ctx, tok)
	if err != nil || !ok || runID != id || stage != "draft" {
		t.Errorf("live token: %q %q %v %v", runID, stage, ok, err)
	}
	// Completing keeps the token's stage run named; it reads the same.
	if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)}); !got.OK {
		t.Fatal(got)
	}
	if runID, stage, ok, err = r.e.StageOfToken(ctx, tok); err != nil || !ok || runID != id || stage != "draft" {
		t.Errorf("completed token: %q %q %v %v", runID, stage, ok, err)
	}
	if _, _, ok, err = r.e.StageOfToken(ctx, "not-a-token"); err != nil || ok {
		t.Errorf("unknown token: %v %v", ok, err)
	}
}
