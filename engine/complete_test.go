package engine

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

// reviewLoop is the reference's review-loop fixture.
const reviewLoop = "../testdata/fixtures/defs/review-loop/pipeline.yaml"

// loopVariant loads the review loop with each pair of old and new texts
// of edits replaced in its pipeline file or briefs (keyed by path), as
// another version of it.
func loopVariant(t *testing.T, edits map[string][2]string) *format.Loaded {
	t.Helper()
	dir := filepath.Dir(reviewLoop)
	read := func(rel string) ([]byte, error) {
		b, err := fs.ReadFile(os.DirFS(dir), rel)
		if err != nil {
			return nil, fs.ErrNotExist
		}
		if e, ok := edits[rel]; ok {
			b = []byte(strings.Replace(string(b), e[0], e[1], 1))
		}
		return b, nil
	}
	src, err := read("pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	l, err := format.LoadBytes(reviewLoop, src, read)
	if err != nil || len(l.Problems) > 0 {
		t.Fatalf("load: %v %q", err, l.Problems)
	}
	return l
}

// loopRig is a rig that also runs the review loop.
func loopRig(t *testing.T, opts ...func(o *Options)) *rig {
	t.Helper()
	r := newRig(t, agentSrc(""), nil, opts...)
	r.src["review-loop"] = loopVariant(t, nil)
	return r
}

// started starts a review loop on rust and dispatches its draft; it
// returns the run and the token its brief carries.
func (r *rig) started(t *testing.T) (string, string) {
	t.Helper()
	id := r.start(t, "review-loop", map[string]any{"topic": "rust"})
	r.tick(t)
	return id, r.lastToken(t)
}

// lastToken is the token of the last message the harness was sent.
func (r *rig) lastToken(t *testing.T) string {
	t.Helper()
	calls := r.h.Calls()
	if len(calls) == 0 {
		t.Fatal("no turn was started")
	}
	return tokenIn(t, calls[len(calls)-1].Message)
}

func (r *rig) complete(t *testing.T, p CompleteParams) Result {
	t.Helper()
	res, err := r.e.Complete(context.Background(), p)
	if err != nil {
		t.Fatalf("complete %+v: %v", p, err)
	}
	return res
}

func (r *rig) progress(t *testing.T, p ProgressParams) Result {
	t.Helper()
	res, err := r.e.Progress(context.Background(), p)
	if err != nil {
		t.Fatalf("progress %+v: %v", p, err)
	}
	return res
}

var turnError = adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError}

func raw(s string) json.RawMessage { return json.RawMessage(s) }

func done(next, applied string) Result { return Result{OK: true, Next: next, Applied: applied} }

const draftFields = "fields: pr_url: string, summary: string?"

// failRow ends the stage run id failed with ending, past the engine.
func failRow(t *testing.T, r *rig, id string, ending store.Ending) {
	t.Helper()
	edit(t, r.st, id, func(sr *store.StageRun) { sr.State, sr.Ending = store.StateFailed, ending })
}

func TestComplete(t *testing.T) {
	t.Run("advances to the next stage", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"https://example.test/pr/1","summary":"short"}`), CallerAgent: "drafter"})
		if got != done("check", "now") {
			t.Fatalf("result: %+v", got)
		}
		if run, live := r.run(t, id), r.live(t, id); run.CurrentStage != "check" || live.Stage != "check" || live.State != store.StateSubmitted {
			t.Errorf("run %+v live %+v", run, live)
		}
		if got := r.find(t, id, "stage_completed"); got != `working>completed agent:drafter drafted {"next":"check"}` {
			t.Errorf("stage_completed: %s", got)
		}
		if row := r.rows(t, id)[0]; string(row.Fields) != `{"pr_url":"https://example.test/pr/1","summary":"short"}` || row.DispatchedAt.IsZero() {
			t.Errorf("the completed row: %+v", row)
		}
		r.tick(t)
		c := r.h.Calls()[1]
		if c.Agent != "checker" || !strings.Contains(c.Message, "Check the draft for rust and pick an outcome.") || c.IdempotencyKey != id+":check:1" {
			t.Errorf("the next turn: %+v", c)
		}
	})

	t.Run("an unknown outcome lists the declared ones and changes nothing", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		run, srs, ts := snapshot(t, r.st, id)
		want := "unknown outcome \"done\". Declared outcomes:\n- drafted (" + draftFields + ")\n- blocked (fields: reason: string)"
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "done"}); got != deny(want) {
			t.Errorf("result: %+v", got)
		}
		run2, srs2, ts2 := snapshot(t, r.st, id)
		if !reflect.DeepEqual(run, run2) || !reflect.DeepEqual(srs, srs2) || !reflect.DeepEqual(ts, ts2) {
			t.Error("the refusal changed the run")
		}
	})

	t.Run("the arguments come first", func(t *testing.T) {
		r := loopRig(t)
		_, tok := r.started(t)
		for p, want := range map[*CompleteParams]string{
			{Outcome: "drafted"}: "token is required",
			{Token: tok}:         "outcome is required",
			{Token: "x", Outcome: "y", Fields: raw(`{"a":`)}: "this token is not live: it is unknown or belongs to an earlier attempt",
		} {
			if got := r.complete(t, *p); got != deny(want) {
				t.Errorf("%+v: %+v", *p, got)
			}
		}
	})

	t.Run("a wrong caller is refused", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		got := r.complete(t, CompleteParams{Token: tok, Outcome: "blocked", Fields: raw(`{"reason":"x"}`), CallerAgent: "checker"})
		if got != deny("this stage belongs to agent drafter, not checker") || r.live(t, id).State != store.StateWorking {
			t.Errorf("result: %+v", got)
		}
	})

	t.Run("an unknown token is refused", func(t *testing.T) {
		r := loopRig(t)
		r.started(t)
		got := r.complete(t, CompleteParams{Token: "an-unknown-token-that-no-attempt-was-handed", Outcome: "blocked"})
		if got != deny("this token is not live: it is unknown or belongs to an earlier attempt") {
			t.Errorf("result: %+v", got)
		}
	})

	t.Run("a token without its hash is not live; the new attempt's is", func(t *testing.T) {
		r := loopRig(t)
		id, first := r.started(t)
		edit(t, r.st, r.live(t, id).ID, func(sr *store.StageRun) { sr.TokenHash = "" })
		if got := r.complete(t, CompleteParams{Token: first, Outcome: "blocked", Fields: raw(`{"reason":"late"}`)}); got != deny("this token is not live: it is unknown or belongs to an earlier attempt") {
			t.Errorf("result: %+v", got)
		}
	})

	t.Run("a retried attempt's token is refused as ended, and the retry's accepted", func(t *testing.T) {
		r := loopRig(t)
		id, first := r.started(t)
		r.h.SetOutcome("fr_1", ok)
		r.tick(t)
		if calls := r.h.Calls(); len(calls) != 2 || calls[1].IdempotencyKey != id+":draft:2" {
			t.Fatalf("no retry: %+v", calls)
		}
		if got := r.complete(t, CompleteParams{Token: first, Outcome: "blocked", Fields: raw(`{"reason":"late"}`)}); got != deny("this attempt has ended (failed)") {
			t.Errorf("result: %+v", got)
		}
		if got := r.complete(t, CompleteParams{Token: r.lastToken(t), Outcome: "blocked", Fields: raw(`{"reason":"now"}`)}); got != done("failed", "now") {
			t.Errorf("the retry's token: %+v", got)
		}
	})

	t.Run("an ended attempt's token is refused and logged", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		r.h.SetOutcome("fr_1", turnError)
		r.tick(t)
		got := r.complete(t, CompleteParams{Token: tok, Outcome: "blocked", Fields: raw(`{"reason":"x"}`), CallerAgent: "checker"})
		if got != deny("this attempt has ended (failed)") {
			t.Errorf("result: %+v", got)
		}
		if got := lastLog(t, r.st, id); got != `completion_refused failed>failed agent:checker {"reason":"attempt ended"}` {
			t.Errorf("last: %s", got)
		}
	})

	t.Run("a dead token is logged once per stage run, and again when the reason changes", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		row := r.live(t, id).ID
		refusals := func() []string {
			var out []string
			for _, l := range logOf(t, r.st, id) {
				if strings.Contains(l, "_refused ") {
					out = append(out, l)
				}
			}
			return out
		}
		failRow(t, r, row, store.EndingTurnError)
		for range 3 {
			if got := r.complete(t, CompleteParams{Token: tok, Outcome: "blocked", Fields: raw(`{"reason":"x"}`)}); got.OK {
				t.Fatal(got)
			}
			if got := r.progress(t, ProgressParams{Token: tok, Note: "n"}); got != deny("this attempt has ended (failed)") {
				t.Fatal(got)
			}
		}
		want := []string{
			`completion_refused failed>failed agent:drafter {"reason":"attempt ended"}`,
			`progress_refused failed>failed agent:drafter {"reason":"attempt ended"}`,
		}
		if got := refusals(); !reflect.DeepEqual(got, want) {
			t.Errorf("refusals:\n%q", got)
		}
		failRow(t, r, row, store.EndingTimeout)
		for range 2 {
			if got := r.complete(t, CompleteParams{Token: tok, Outcome: "blocked"}); got != deny("this attempt timed out; its deadline passed") {
				t.Fatal(got)
			}
		}
		want = append(want, `completion_refused failed>failed agent:drafter {"reason":"attempt timed out"}`)
		if got := refusals(); !reflect.DeepEqual(got, want) {
			t.Errorf("refusals:\n%q", got)
		}
	})

	t.Run("a token past its deadline is refused before the tick records it, and after", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		r.advance(t, 30*time.Minute)
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "blocked", Fields: raw(`{"reason":"x"}`)}); got != deny("this attempt timed out; its deadline passed") {
			t.Errorf("before the tick: %+v", got)
		}
		r.tick(t)
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "blocked", Fields: raw(`{"reason":"x"}`)}); got != deny("this attempt timed out; its deadline passed") {
			t.Errorf("after the tick: %+v", got)
		}
		if got := r.find(t, id, "completion_refused"); got != `working>working agent:drafter  {"reason":"attempt timed out"}` {
			t.Errorf("logged: %s", got)
		}
		if n := count(r.events(t, id), "completion_refused"); n != 1 {
			t.Errorf("%d refusals logged", n)
		}
	})

	t.Run("a wrong caller is refused after the attempt completed", func(t *testing.T) {
		r := loopRig(t)
		_, tok := r.started(t)
		r.complete(t, CompleteParams{Token: tok, Outcome: "blocked", Fields: raw(`{"reason":"x"}`), CallerAgent: "drafter"})
		for _, outcome := range []string{"blocked", "drafted"} {
			got := r.complete(t, CompleteParams{Token: tok, Outcome: outcome, Fields: raw(`{"reason":"x"}`), CallerAgent: "checker"})
			if got != deny("this stage belongs to agent drafter, not checker") {
				t.Errorf("%s: %+v", outcome, got)
			}
		}
	})

	t.Run("a repeat of the applied completion is answered again", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		p := CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"summary":"s","pr_url":"u"}`)}
		if got := r.complete(t, p); got != done("check", "now") {
			t.Fatal(got)
		}
		before := logOf(t, r.st, id)
		p.Fields = raw(`{"pr_url":"u","summary":"s"}`)
		if got := r.complete(t, p); got != done("check", "already") {
			t.Errorf("repeat: %+v", got)
		}
		if got := logOf(t, r.st, id); !reflect.DeepEqual(got, before) {
			t.Errorf("the repeat wrote:\n%q", got[len(before):])
		}
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "blocked", Fields: raw(`{"reason":"x"}`)}); got != deny("this stage was already completed with outcome drafted") {
			t.Errorf("other outcome: %+v", got)
		}
		for _, f := range []string{`{"pr_url":"other"}`, `{"pr_url":"u","summary":"s","x":[1]}`} {
			if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(f)}); got != deny("this stage was already completed with outcome drafted and other fields") {
				t.Errorf("other fields %s: %+v", f, got)
			}
		}
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{`)}); got != deny("fields are not JSON: invalid JSON: unexpected end of input") {
			t.Errorf("fields not JSON: %+v", got)
		}
	})

	t.Run("fields that are not an object, or not JSON, are refused", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		for _, f := range []string{`["u"]`, `"u"`, `null`, `3`} {
			if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(f)}); got != deny("fields must be an object; outcome drafted takes "+draftFields) {
				t.Errorf("%s: %+v", f, got)
			}
		}
		for _, f := range []string{``, `{"pr_url":`, `{} {}`} {
			got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(f)})
			if got.OK || !strings.HasPrefix(got.Error, "fields are not JSON: invalid JSON") {
				t.Errorf("%q: %+v", f, got)
			}
		}
		if r.live(t, id).State != store.StateWorking {
			t.Error("a refusal moved the stage run")
		}
	})

	t.Run("fields over 64 KiB are refused with the declared fields", func(t *testing.T) {
		r := loopRig(t)
		_, tok := r.started(t)
		big := raw(`{"pr_url":"` + strings.Repeat("x", 64*1024) + `"}`)
		want := "fields are larger than 64 KiB; put large content in an artifact and pass its location. Outcome drafted takes " + draftFields
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: big}); got != deny(want) {
			t.Errorf("result: %+v", got)
		}
	})

	t.Run("fields that fail the schema are refused with the declared fields", func(t *testing.T) {
		r := loopRig(t)
		_, tok := r.started(t)
		got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted"})
		if got.OK || !strings.HasPrefix(got.Error, "fields for outcome drafted are invalid: ") || !strings.Contains(got.Error, "pr_url") ||
			!strings.HasSuffix(got.Error, ". Declared "+draftFields) {
			t.Errorf("missing: %+v", got)
		}
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u","colour":"red"}`)}); got.OK {
			t.Errorf("extra: %+v", got)
		}
	})

	t.Run("an outcome without fields accepts only an empty object", func(t *testing.T) {
		r := loopRig(t)
		id, tok := r.started(t)
		r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)})
		r.tick(t)
		check := r.lastToken(t)
		if got := r.complete(t, CompleteParams{Token: check, Outcome: "pass", Fields: raw(`{"note":"n"}`)}); got != deny("outcome pass declares no fields; pass {} or leave fields out") {
			t.Errorf("extra: %+v", got)
		}
		if got := r.complete(t, CompleteParams{Token: check, Outcome: "pass", Fields: raw(`{}`)}); got != done("publish", "now") {
			t.Errorf("empty: %+v", got)
		}
		if live := r.live(t, id); live.Stage != "publish" {
			t.Errorf("live: %+v", live)
		}
	})
}
