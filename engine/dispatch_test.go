package engine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// agentSrc is the pipeline draft: one agent stage draft, with the YAML
// lines given (at four spaces of indent), then the ends.
func agentSrc(lines string) string {
	return "format: 1\nid: draft\nversion: 1\ninputs: { type: object }\nstart: draft\nstages:\n" +
		"  draft:\n    type: agent\n    agent: drafter\n    brief: briefs/draft.md\n" + lines +
		"    outcomes:\n      drafted: { next: done }\n" +
		"  done: { type: end, status: completed }\n  failed: { type: end, status: failed }\n"
}

// edit changes a stage run directly, past the engine.
func edit(t *testing.T, st store.Store, id string, fn func(sr *store.StageRun)) {
	t.Helper()
	write(t, st, func(ctx context.Context, tx store.Tx) error {
		sr, _, err := tx.StageRun(ctx, id)
		if err != nil {
			return err
		}
		fn(&sr)
		_, err = tx.UpdateStageRun(ctx, &sr)
		return err
	})
}

// tokenIn is the completion token a sent message carries.
func tokenIn(t *testing.T, message string) string {
	t.Helper()
	tok, ok := brief.TokenFromMessage(message)
	if !ok {
		t.Fatalf("no token in %q", message)
	}
	return tok
}

func draftStage(t *testing.T, r *rig) *format.AgentStage {
	t.Helper()
	st, _ := r.src["draft"].Def.Stages.Get("draft")
	return st.(*format.AgentStage)
}

func TestDispatch(t *testing.T) {
	r := newRig(t, agentSrc("    deadline: 30m\n"), nil)
	var changes []string
	r.e.Subscribe(func(ev Event) {
		if c, ok := ev.(StageChanged); ok {
			changes = append(changes, string(c.From)+">"+string(c.To))
		}
	})
	id := r.start(t, "draft", map[string]any{"topic": "rust"})
	r.tick(t)
	calls := r.h.Calls()
	if len(calls) != 1 {
		t.Fatalf("calls: %+v", calls)
	}
	c := calls[0]
	session := "run:" + id + ":drafter"
	if c.IdempotencyKey != id+":draft:1" || c.Agent != "drafter" || c.SessionKey != session ||
		c.Cap != 10*time.Minute || !reflect.DeepEqual(c.Tools, []string{"stage_complete", "stage_progress"}) {
		t.Errorf("call: %+v", c)
	}
	if got := r.h.Opened(); !reflect.DeepEqual(got, []fakeharness.Session{{Agent: "drafter", Key: session}}) {
		t.Errorf("opened: %+v", got)
	}
	tok := tokenIn(t, c.Message)
	inputs := format.NewObject()
	inputs.Set("topic", "rust")
	want, err := brief.RenderBrief(string(stageBriefs["briefs/draft.md"]), brief.Data{
		TextData: brief.TextData{Inputs: inputs, RunID: id, Stages: map[string]any{}, Outcomes: &draftStage(t, r).Outcomes},
		Token:    tok,
	})
	if err != nil || c.Message != want {
		t.Errorf("message:\n%s\nwant\n%s (%v)", c.Message, want, err)
	}

	live := r.live(t, id)
	if live.State != store.StateWorking || live.AdapterRunID != "fr_1" || live.SessionKey != session ||
		live.DispatchSeq != 1 || live.TurnsUsed != 1 || !live.StartedAt.Equal(t0) || !live.DispatchedAt.Equal(t0) ||
		!live.DeadlineAt.Equal(t0.Add(30*time.Minute)) || live.TokenHash != token.Hash(tok) || live.WaitReason != "" {
		t.Errorf("live: %+v", live)
	}
	if got := r.find(t, id, "turn_started"); got != `submitted>working engine  {"adapterRunId":"fr_1","dispatchSeq":1,"idempotencyKey":"`+id+`:draft:1"}` {
		t.Errorf("turn_started: %s", got)
	}
	if !reflect.DeepEqual(changes, []string{">submitted", "submitted>working"}) {
		t.Errorf("events: %q", changes)
	}
	// A second tick has nothing to dispatch.
	r.tick(t)
	if n := len(r.h.Calls()); n != 1 {
		t.Errorf("a second tick dispatched: %d calls", n)
	}
	if errs := r.errs.got(); len(errs) != 0 {
		t.Errorf("reported: %q", errs)
	}
}

func TestDispatchSessionsAndCaps(t *testing.T) {
	r := newRig(t, agentSrc("    session: project\n    turns: { cap: 2m }\n"), nil)
	a := r.start(t, "draft", map[string]any{"project": "site"})
	b := r.start(t, "draft", map[string]any{"project": 7})
	c := r.start(t, "draft", nil)
	r.tick(t)
	var keys []string
	for _, call := range r.h.Calls() {
		keys = append(keys, call.SessionKey)
		if call.Cap != 2*time.Minute {
			t.Errorf("cap %s", call.Cap)
		}
	}
	// Started in the same millisecond: admitted in stage run id order.
	if want := []string{"project:site:drafter", "project:7:drafter", "project:" + c + ":drafter"}; !reflect.DeepEqual(keys, want) {
		t.Errorf("sessions %q want %q (runs %s %s)", keys, want, a, b)
	}
}

func TestDispatchPriority(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	r.start(t, "draft", nil)
	r.advance(t, time.Second)
	five := 5
	urgent := mustStart(t, r.e, "draft", nil, StartOptions{Priority: &five})
	r.tick(t)
	if calls := r.h.Calls(); len(calls) != 2 || calls[0].IdempotencyKey != urgent+":draft:1" {
		t.Errorf("calls: %+v", calls)
	}
}

func TestToken(t *testing.T) {
	ids := seqIDs()
	r := newRig(t, agentSrc("    deadline: 30m\n    turns: { max: 2 }\n    retry: { max: 1, on: [timeout] }\n"), nil,
		func(o *Options) {
			o.NewID = func(prefix string) string {
				if prefix == "r" {
					return "r_0000000000AA"
				}
				return ids(prefix)
			}
		})
	id := r.start(t, "draft", nil)
	r.tick(t)
	first := r.h.Calls()[0]
	tok := tokenIn(t, first.Message)
	if tok != "4I8SGLtYwvrzSyjHX83ChwtLUyVBJxgjgJ2DOQklnJg" {
		t.Errorf("token %s", tok)
	}
	live := r.live(t, id)
	if live.TokenHash != token.Hash(tok) || !token.Equal(live.TokenHash, token.Hash(tok)) || len(live.TokenHash) != 64 {
		t.Errorf("hash %q", live.TokenHash)
	}

	// The turn ended after a checkpoint: the next turn carries the same token.
	edit(t, r.st, live.ID, func(sr *store.StageRun) {
		sr.State, sr.DispatchedAt, sr.ProgressNote = store.StateSubmitted, time.Time{}, "outline done"
	})
	r.tick(t)
	second := r.h.Calls()[1]
	if second.IdempotencyKey != id+":draft:1:2" || !strings.Contains(second.Message, "outline done") ||
		tokenIn(t, second.Message) != tok || !strings.HasPrefix(second.Message, brief.ContinuationLead) {
		t.Errorf("continuation: %+v", second)
	}
	if live = r.live(t, id); live.DispatchSeq != 2 || live.TurnsUsed != 2 || live.TokenHash != token.Hash(tok) {
		t.Errorf("live: %+v", live)
	}
	if got := r.progress(t, ProgressParams{Token: tokenIn(t, second.Message), Note: "half"}); got != done("", "now") {
		t.Errorf("the continuation's token: %+v", got)
	}
	live = r.live(t, id)

	// Waiting for its next turn past the deadline, it times out; its retry
	// gets a token of its own and the retry note.
	edit(t, r.st, live.ID, func(sr *store.StageRun) { sr.State, sr.DispatchedAt = store.StateSubmitted, time.Time{} })
	r.advance(t, 30*time.Minute)
	r.tick(t)
	if got := r.find(t, id, "timeout"); got != `submitted>failed engine  {"deadlineAt":`+msText(t0.Add(30*time.Minute))+`,"retry":{"attempt":2}}` {
		t.Errorf("timeout: %s", got)
	}
	if n := len(r.h.Calls()); n != 2 {
		t.Fatalf("the retry was dispatched in the pass that timed out its attempt: %d calls", n)
	}
	r.tick(t)
	retry := r.h.Calls()[2]
	again := tokenIn(t, retry.Message)
	if retry.IdempotencyKey != id+":draft:2" || again == tok || again != token.Derive(make([]byte, 32), id+":draft:2") ||
		!strings.HasPrefix(retry.Message, brief.RenderRetryNote(store.EndingTimeout)+"\n\n") {
		t.Errorf("retry: %+v", retry)
	}

	if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted"}); got != deny("this attempt timed out; its deadline passed") {
		t.Errorf("the timed-out attempt's token: %+v", got)
	}
	if got := r.complete(t, CompleteParams{Token: again, Outcome: "drafted"}); got != done("done", "now") {
		t.Errorf("the retry's token: %+v", got)
	}

	// Only hashes reach the store.
	run, srs, ts := snapshot(t, r.st, id)
	dump := string(run.Inputs)
	for _, sr := range srs {
		dump += sr.TokenHash + sr.ProgressNote + sr.StartError + string(sr.Fields)
	}
	for _, tr := range ts {
		dump += string(tr.Detail)
	}
	if strings.Contains(dump, tok) || strings.Contains(dump, again) {
		t.Error("a token reached the store")
	}
}

func TestDispatchResend(t *testing.T) {
	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = 3
	}
	// crashed is a rig whose first dispatch recorded step one and then
	// failed before its turn was recorded.
	crashed := func(t *testing.T) (*rig, string) {
		r := newRig(t, agentSrc(""), nil, func(o *Options) { o.TokenSecret = secret })
		id := r.start(t, "draft", nil)
		r.h.BeforeStart(func(context.Context, adapter.StartTurn) error { return errors.New("crash") })
		r.tick(t)
		r.h.BeforeStart(nil)
		if sr := r.live(t, id); sr.State != store.StateSubmitted || sr.DispatchSeq != 1 || sr.AdapterRunID != "" || sr.StartError != "crash" {
			t.Fatalf("after the crash: %+v", sr)
		}
		return r, id
	}

	t.Run("same secret", func(t *testing.T) {
		r, id := crashed(t)
		before := r.live(t, id)
		r.e = r.engine(t, r.h, func(o *Options) { o.TokenSecret = append([]byte(nil), secret...) })
		r.tick(t)
		calls := r.h.Calls()
		if len(calls) != 2 || calls[1].IdempotencyKey != id+":draft:1" || calls[1].Message != calls[0].Message {
			t.Fatalf("calls: %+v", calls)
		}
		after := r.live(t, id)
		if after.TokenHash != before.TokenHash || after.DispatchSeq != 1 || after.State != store.StateWorking || after.StartError != "" {
			t.Errorf("after: %+v", after)
		}
		for _, ev := range r.events(t, id) {
			if ev == "token_rederived" {
				t.Error("re-derived under the same secret")
			}
		}
	})

	t.Run("another secret", func(t *testing.T) {
		r, id := crashed(t)
		// The harness had accepted the turn under the old token.
		sent := r.h.Calls()[0]
		if got, err := r.h.StartTurn(context.Background(), sent); got != "fr_1" || err != nil {
			t.Fatalf("accepted: %s %v", got, err)
		}
		other := make([]byte, 32)
		for i := range other {
			other[i] = 9
		}
		r.e = r.engine(t, r.h, func(o *Options) { o.TokenSecret = other })
		r.tick(t)
		resent := r.h.Calls()[2]
		tok := tokenIn(t, resent.Message)
		if resent.IdempotencyKey != id+":draft:1:2" || tok == tokenIn(t, sent.Message) {
			t.Errorf("resent: %+v", resent)
		}
		live := r.live(t, id)
		if live.AdapterRunID != "fr_2" || live.DispatchSeq != 2 || live.TokenHash != token.Hash(tok) {
			t.Errorf("live: %+v", live)
		}
		if got := r.find(t, id, "token_rederived"); got != `submitted>submitted engine  {"fromSeq":1,"toSeq":2}` {
			t.Errorf("token_rederived: %s", got)
		}
		// Only the token in the resent message is live.
		if got := r.complete(t, CompleteParams{Token: tokenIn(t, sent.Message), Outcome: "drafted"}); got.OK {
			t.Errorf("the old token: %+v", got)
		}
		if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted"}); got != done("done", "now") {
			t.Errorf("the resent token: %+v", got)
		}
	})
}

func TestDispatchBriefs(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	broken := r.start(t, "draft", nil)
	// The pinned version lost its brief, as no loader leaves one.
	for _, pin := range r.e.pins.m {
		pin.briefs = map[string]string{}
	}
	r.tick(t)
	if got := r.find(t, broken, "stage_rejected"); got != `submitted>rejected engine  {"reason":"brief briefs/draft.md is missing from the definition"}` {
		t.Errorf("rejected: %s", got)
	}
	if run := r.run(t, broken); run.Status != store.RunFailed || len(r.h.Calls()) != 0 || len(r.errs.got()) != 0 {
		t.Errorf("run %+v, calls %d, reported %q", run, len(r.h.Calls()), r.errs.got())
	}

	// A store error while rendering the brief is not a rejection.
	f := &faultStore{Store: memstore.New()}
	r = newRig(t, agentSrc(""), nil, func(o *Options) { o.Store = f })
	r.st = f
	id := r.start(t, "draft", nil)
	f.set(func(f *faultStore) { f.latestErr = errors.New("disk I/O error") })
	r.tick(t)
	if errs := r.errs.got(); !reflect.DeepEqual(errs, []string{"disk I/O error"}) {
		t.Errorf("reported: %q", errs)
	}
	if live := r.live(t, id); live.State != store.StateSubmitted || live.DispatchSeq != 0 || r.run(t, id).Status != store.RunWorking {
		t.Errorf("live: %+v", live)
	}
	f.set(func(f *faultStore) { f.latestErr = nil })
	r.tick(t)
	if calls := r.h.Calls(); len(calls) != 1 || calls[0].IdempotencyKey != id+":draft:1" {
		t.Errorf("calls: %+v", calls)
	}
}

func TestDispatchNeedsCapabilities(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	fails := 1
	r.h.OnCapabilities(func(context.Context) error {
		if fails > 0 {
			fails--
			return errors.New("not ready")
		}
		return nil
	})
	r.start(t, "draft", nil)
	r.tick(t)
	if n := len(r.h.Calls()); n != 0 || !reflect.DeepEqual(r.errs.got(), []string{"not ready"}) {
		t.Errorf("calls %d, reported %q", n, r.errs.got())
	}
	r.tick(t)
	if n := len(r.h.Calls()); n != 1 {
		t.Errorf("calls %d", n)
	}
}

func TestStartTurnToolsList(t *testing.T) {
	r := newRig(t, agentSrc(""), nil, func(o *Options) {
		o.CompletionTools = CompletionTools{Complete: "mcp__sk__done", Progress: "mcp__sk__note"}
	})
	r.start(t, "draft", map[string]any{"topic": "rust"})
	r.tick(t)
	calls := r.h.Calls()
	if len(calls) != 1 {
		t.Fatalf("calls: %+v", calls)
	}
	if want := []string{"mcp__sk__done", "mcp__sk__note"}; !reflect.DeepEqual(calls[0].Tools, want) {
		t.Errorf("tools: %q, want %q", calls[0].Tools, want)
	}
	if !strings.Contains(calls[0].Message, "call `mcp__sk__done` with") || !strings.Contains(calls[0].Message, "call `mcp__sk__note` with") {
		t.Errorf("footer: %s", calls[0].Message)
	}
}

func TestCompletionToolsInvalid(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	for _, bad := range []CompletionTools{
		{Complete: "has space"}, {Complete: "a`b"}, {Progress: "line\nbreak"},
		{Progress: strings.Repeat("x", 65)}, {Complete: "{token}"},
	} {
		_, err := New(Options{Store: r.st, Harness: r.h, Definitions: r.src, CompletionTools: bad})
		if err == nil || !strings.Contains(err.Error(), "CompletionTools") {
			t.Errorf("%+v: err = %v", bad, err)
		}
	}
	if _, err := New(Options{Store: r.st, Harness: r.h, Definitions: r.src, CompletionTools: CompletionTools{Complete: strings.Repeat("x", 64), Progress: "a.b:c-d_E9"}}); err != nil {
		t.Errorf("valid names refused: %v", err)
	}
}

func TestCompletionToolsMustDiffer(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	for _, same := range []CompletionTools{
		{Complete: "done", Progress: "done"},
		{Complete: DefaultProgressTool}, // Complete set to the Progress default
		{Progress: DefaultCompleteTool}, // Progress set to the Complete default
	} {
		_, err := New(Options{Store: r.st, Harness: r.h, Definitions: r.src, CompletionTools: same})
		if err == nil || !strings.Contains(err.Error(), "differ") {
			t.Errorf("%+v: err = %v", same, err)
		}
	}
}

func TestCompletionToolsErrorOrderFixed(t *testing.T) {
	// Both names are bad: the error is always about Complete, not whichever
	// field a map happened to yield first.
	for range 50 {
		_, err := checkCompletionTools(CompletionTools{Complete: "bad one", Progress: "bad two"})
		if err == nil || !strings.Contains(err.Error(), "CompletionTools.Complete") {
			t.Fatalf("err = %v", err)
		}
	}
}

func TestCheckCompletionTools(t *testing.T) {
	if err := CheckCompletionTools(CompletionTools{}); err != nil {
		t.Errorf("defaults: %v", err)
	}
	if err := CheckCompletionTools(CompletionTools{Complete: "a", Progress: "b"}); err != nil {
		t.Errorf("valid: %v", err)
	}
	if err := CheckCompletionTools(CompletionTools{Complete: "x", Progress: "x"}); err == nil {
		t.Error("equal names accepted")
	}
	if err := CheckCompletionTools(CompletionTools{Complete: "bad name"}); err == nil {
		t.Error("bad name accepted")
	}
}
