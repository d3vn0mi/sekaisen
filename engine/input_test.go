package engine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/adapter/route"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
)

// asking is a turn waiting on a person with question.
func asking(question string) adapter.RunOutcome {
	return adapter.RunOutcome{State: adapter.StateInputRequired, Question: question}
}

// askedRun starts a run of the loop pipeline (lines added to draft), and
// has its first turn ask question; it returns the run and the waiting
// stage run.
func askedRun(t *testing.T, r *rig, question string) (string, store.StageRun) {
	t.Helper()
	id := r.start(t, "loop", nil)
	r.tick(t)
	r.h.SetOutcome("fr_1", asking(question))
	r.tick(t)
	live := r.live(t, id)
	if live.State != store.StateInputRequired {
		t.Fatalf("live = %+v; want input_required", live)
	}
	return id, live
}

// inputEvents are the TurnInputRequired events r delivers.
func inputEvents(r *rig) *recorder {
	rec := &recorder{}
	r.e.Subscribe(func(ev Event) {
		if _, ok := ev.(TurnInputRequired); ok {
			rec.add(ev)
		}
	})
	return rec
}

func TestTurnWaitsAndIsAnswered(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, loopSrc("loop", "", ""), nil)
	rec := inputEvents(r)
	id, live := askedRun(t, r, "Which branch?")
	if run := r.run(t, id); run.Status != store.RunInputRequired {
		t.Errorf("run status %s", run.Status)
	}
	if got := r.find(t, id, "turn_input_required"); got != `working>input_required engine  {"adapterRunId":"fr_1","question":"Which branch?"}` {
		t.Errorf("waiting: %s", got)
	}
	announced := []Event{TurnInputRequired{RunID: id, StageRunID: live.ID, Stage: "draft", Question: "Which branch?"}}
	if got := rec.got(); !reflect.DeepEqual(got, announced) {
		t.Errorf("events %+v", got)
	}
	if v := mustStatus(t, r.e, id); deref(v.Question) != "Which branch?" {
		t.Errorf("status question %v", v.Question)
	}

	// Read again while it waits on the same question: nothing more.
	r.tick(t)
	if n := count(r.events(t, id), "turn_input_required"); n != 1 || len(rec.got()) != 1 {
		t.Errorf("%d waits, %d events", n, len(rec.got()))
	}
	// Another question: the turn went on and asked again.
	r.h.SetOutcome("fr_1", asking("Which branch, again?"))
	r.tick(t)
	want := []string{"run_created", "stage_submitted", "turn_started", "turn_input_required", "turn_input_given", "turn_input_required"}
	if got := r.events(t, id); !reflect.DeepEqual(got, want) || len(rec.got()) != 2 {
		t.Errorf("events %q, %d announced", got, len(rec.got()))
	}
	if v := mustStatus(t, r.e, id); deref(v.Question) != "Which branch, again?" {
		t.Errorf("status question %v", v.Question)
	}
	// An answer meant for the first question is refused.
	err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, Text: "main", By: "operator:ann", Question: ptr("Which branch?")})
	if !errors.Is(err, ErrTurn) || err.Error() != "the turn now asks something else; read its question again" {
		t.Errorf("a stale answer: %v", err)
	}

	if err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, Text: "main", By: "operator:ann", Question: ptr("Which branch, again?")}); err != nil {
		t.Fatal(err)
	}
	if v := mustStatus(t, r.e, id); v.Question != nil {
		t.Errorf("status question %q after the answer", *v.Question)
	}
	if got := r.h.Answers(); !reflect.DeepEqual(got, []fakeharness.Answer{{RunID: "fr_1", Text: "main"}}) {
		t.Errorf("answers %+v", got)
	}
	_, _, ts := snapshot(t, r.st, id)
	last := ts[len(ts)-1]
	if got := last.From + ">" + last.To + " " + last.Event + " " + last.Actor + " " + string(last.Detail); got != `input_required>working turn_input_given operator:ann {"adapterRunId":"fr_1","answer":"main"}` {
		t.Errorf("answered: %s", got)
	}
	if live, run := r.live(t, id), r.run(t, id); live.State != store.StateWorking || run.Status != store.RunWorking {
		t.Errorf("after the answer: %s, run %s", live.State, run.Status)
	}
	r.tick(t)
	completed(t, r, id, "drafted")
	if live := r.live(t, id); live.Stage != "check" {
		t.Errorf("live %+v", live)
	}
}

func TestTurnResumesWithoutAnAnswer(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, _ := askedRun(t, r, "Which branch?")
	r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateRunning})
	r.tick(t)
	if got := r.find(t, id, "turn_input_given"); got != `input_required>working engine  {"adapterRunId":"fr_1"}` {
		t.Errorf("resumed: %s", got)
	}
	if run := r.run(t, id); run.Status != store.RunWorking {
		t.Errorf("run status %s", run.Status)
	}
}

func TestTurnEndsWhileWaiting(t *testing.T) {
	t.Run("ended well, it is no_result and retries", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", ""), nil)
		id, _ := askedRun(t, r, "Which branch?")
		r.h.SetOutcome("fr_1", ok)
		r.tick(t)
		if got := r.find(t, id, "no_result"); got != `input_required>failed engine  {"adapterRunId":"fr_1","ending":"ok","retry":{"attempt":2}}` {
			t.Errorf("ending: %s", got)
		}
		if run, live := r.run(t, id), r.live(t, id); run.Status != store.RunWorking || live.Attempt != 2 {
			t.Errorf("run %s, live %+v", run.Status, live)
		}
	})

	t.Run("a fresh note earns no continuation", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", "    turns: { max: 3 }\n"), nil)
		id, _ := askedRun(t, r, "Which branch?")
		noted(t, r, id, "outline done")
		if got := r.find(t, id, "progress"); !strings.HasPrefix(got, "input_required>input_required agent:drafter") {
			t.Errorf("progress: %s", got)
		}
		r.h.SetOutcome("fr_1", ok)
		r.tick(t)
		if got := r.find(t, id, "no_result"); got != `input_required>failed engine  {"adapterRunId":"fr_1","ending":"ok","turns":{"used":1,"max":3},"retry":{"attempt":2}}` {
			t.Errorf("ending: %s", got)
		}
		if n := count(r.events(t, id), "continue"); n != 0 {
			t.Errorf("%d continuations", n)
		}
	})

	t.Run("a usage limit is turn_error, and its pause is written", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", ""), nil)
		id, _ := askedRun(t, r, "Which branch?")
		r.h.SetOutcome("fr_1", refused("You've hit your usage limit · resets 6pm", nil))
		r.tick(t)
		got := r.find(t, id, "turn_error")
		if !strings.HasPrefix(got, "input_required>failed engine ") || !strings.Contains(got, `"paused":"provider:`) {
			t.Errorf("ending: %s", got)
		}
		if n := count(r.events(t, id), "usage_limited"); n != 0 {
			t.Errorf("%d pauses of the attempt", n)
		}
		if lims := limitsNow(t, r); len(lims) != 1 {
			t.Errorf("limits %+v", lims)
		}
		if run := r.run(t, id); run.Status != store.RunFailed {
			t.Errorf("run %s", run.Status)
		}
	})
}

func TestTurnTimesOutWhileWaiting(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, _ := askedRun(t, r, "Which branch?")
	r.advance(t, 31*time.Minute)
	r.tick(t)
	if got := r.find(t, id, "timeout"); !strings.HasPrefix(got, "input_required>failed engine ") {
		t.Errorf("timeout: %s", got)
	}
	if got := r.h.Aborted(); !reflect.DeepEqual(got, []string{"fr_1"}) {
		t.Errorf("aborted %q", got)
	}
	if got := r.find(t, id, "run_ended"); !strings.HasPrefix(got, "working>failed ") {
		t.Errorf("run ended: %s", got)
	}
}

func TestTurnCompletesWhileWaiting(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, _ := askedRun(t, r, "Which branch?")
	completed(t, r, id, "drafted")
	if got := r.find(t, id, "stage_completed"); !strings.HasPrefix(got, "input_required>completed agent:drafter drafted") {
		t.Errorf("completed: %s", got)
	}
	if run, live := r.run(t, id), r.live(t, id); run.Status != store.RunWorking || live.Stage != "check" {
		t.Errorf("run %s, live %+v", run.Status, live)
	}
}

func TestTurnCanceledWhileWaiting(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, _ := askedRun(t, r, "Which branch?")
	if err := r.e.Cancel(context.Background(), id, "operator:ann"); err != nil {
		t.Fatal(err)
	}
	if got := r.find(t, id, "stage_canceled"); !strings.HasPrefix(got, "input_required>canceled operator:ann") {
		t.Errorf("stage: %s", got)
	}
	if got := r.find(t, id, "run_canceled"); !strings.HasPrefix(got, "input_required>canceled operator:ann") {
		t.Errorf("run: %s", got)
	}
	if got := r.find(t, id, "abort_requested"); !strings.Contains(got, `"adapterRunId":"fr_1"`) {
		t.Errorf("abort: %s", got)
	}
}

func TestWaitingTurnReconciled(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, _ := askedRun(t, r, "Which branch?")
	// Past the grace a turn dispatched a moment ago gets from a harness
	// out of process.
	r.advance(t, time.Minute)
	r.e = r.engine(t, fakeharness.New())
	if err := r.e.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.find(t, id, "lost"); !strings.HasPrefix(got, "input_required>failed engine:reconcile") {
		t.Errorf("lost: %s", got)
	}
	if run := r.run(t, id); run.Status != store.RunWorking {
		t.Errorf("run %s", run.Status)
	}
}

func TestWaitingTurnHoldsItsLane(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	caps := fakeharness.DefaultCapabilities()
	caps.MaxConcurrent = 1
	r.h.SetCapabilities(caps)
	askedRun(t, r, "Which branch?")
	r.start(t, "loop", nil)
	r.tick(t)
	if n := len(r.h.Calls()); n != 1 {
		t.Errorf("%d turns started past a lane of one", n)
	}
}

func TestWaitingTurnQuestionIsBounded(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id := r.start(t, "loop", nil)
	r.tick(t)
	tok := token.Derive(r.e.secret, r.live(t, id).IdempotencyKey)
	r.h.SetOutcome("fr_1", asking("token "+tok+" "+strings.Repeat("é", 40*1024)))
	r.tick(t)
	d := detailOf(t, r, id, "turn_input_required")
	if strings.Contains(d, tok) || !strings.Contains(d, "token [token] ") {
		t.Errorf("the token reached the detail")
	}
	if len(d) > maxNoteBytes+200 {
		t.Errorf("detail of %d bytes", len(d))
	}
}

// bareHarness is a harness that cannot take an answer.
type bareHarness struct{ adapter.Harness }

func TestAnswerTurnRefused(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, loopSrc("loop", "", ""), nil)
	_, live := askedRun(t, r, "Which branch?")
	cases := []struct {
		name string
		a    TurnAnswer
		kind error
		text string
	}{
		{"no answerer", TurnAnswer{StageRunID: live.ID, Text: "main"}, ErrInvalid, "answerTurn needs who answered"},
		{"no text", TurnAnswer{StageRunID: live.ID, By: "ann"}, ErrInvalid, "the answer is empty"},
		{"too long", TurnAnswer{StageRunID: live.ID, By: "ann", Text: strings.Repeat("x", maxNoteBytes+1)}, ErrInvalid, "the answer is larger than 64 KiB; shorten it"},
		{"unknown", TurnAnswer{StageRunID: "s_nope", By: "ann", Text: "main"}, ErrUnknownRun, "unknown stage run s_nope"},
	}
	for _, c := range cases {
		err := r.e.AnswerTurn(ctx, c.a)
		if !errors.Is(err, c.kind) || err.Error() != c.text {
			t.Errorf("%s: %v", c.name, err)
		}
	}

	r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateRunning})
	r.tick(t)
	err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "ann", Text: "main"})
	if !errors.Is(err, ErrTurn) || err.Error() != "stage run "+live.ID+" is not waiting on an answer (working)" {
		t.Errorf("a working turn: %v", err)
	}
	if n := len(r.h.Answers()); n != 0 {
		t.Errorf("%d answers reached the harness", n)
	}

	t.Run("an operator gate", func(t *testing.T) {
		g := newRig(t, heldSrc("who: operator, timeout: 1h, "+goOutcome), nil)
		gid := g.start(t, "held", nil)
		g.tick(t)
		gate := g.live(t, gid)
		err := g.e.AnswerTurn(ctx, TurnAnswer{StageRunID: gate.ID, By: "ann", Text: "main"})
		if !errors.Is(err, ErrTurn) || err.Error() != "stage run "+gate.ID+" is not waiting on an answer (input_required)" {
			t.Errorf("a gate: %v", err)
		}
	})

	t.Run("a harness that cannot take an answer", func(t *testing.T) {
		b := newRig(t, loopSrc("loop", "", ""), nil)
		_, w := askedRun(t, b, "Which branch?")
		b.e = b.engine(t, nil, func(o *Options) { o.Harness = bareHarness{b.h} })
		err := b.e.AnswerTurn(ctx, TurnAnswer{StageRunID: w.ID, By: "ann", Text: "main"})
		if !errors.Is(err, ErrTurn) || err.Error() != "the harness cannot take an answer" {
			t.Errorf("bare harness: %v", err)
		}
	})
}

func TestAnswerTurnReadsTheTurnFirst(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		now  adapter.RunOutcome
		text string
	}{
		{"it asks something else", asking("Ship to production?"), "the turn now asks something else; read its question again"},
		{"it was answered elsewhere", adapter.RunOutcome{State: adapter.StateRunning}, "the turn is no longer waiting on an answer"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, loopSrc("loop", "", ""), nil)
			_, live := askedRun(t, r, "Ship to staging?")
			r.h.SetOutcome("fr_1", c.now)
			err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, Text: "yes", By: "ann"})
			if !errors.Is(err, ErrTurn) || err.Error() != c.text {
				t.Errorf("answer: %v", err)
			}
			if n := len(r.h.Answers()); n != 0 {
				t.Errorf("%d answers reached the harness", n)
			}
		})
	}
	t.Run("the read fails", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", ""), nil)
		_, live := askedRun(t, r, "Ship to staging?")
		r.h.BeforeRead(func(context.Context, string) error { return errors.New("the gateway is down") })
		err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, Text: "yes", By: "ann"})
		if !errors.Is(err, ErrTurn) || err.Error() != "the turn could not be read: the gateway is down" {
			t.Errorf("answer: %v", err)
		}
	})
}

func TestAnswerTurnHarnessRefuses(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, live := askedRun(t, r, "Which branch?")
	tok := token.Derive(r.e.secret, live.IdempotencyKey)
	r.h.OnRespond(func(context.Context, string, string) error { return errors.New("no session for " + tok) })
	err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "ann", Text: "main"})
	if err == nil || err.Error() != "the harness refused the answer: no session for [token]" {
		t.Errorf("refused: %v", err)
	}
	if n := count(r.events(t, id), "turn_input_given"); n != 0 || r.live(t, id).State != store.StateInputRequired {
		t.Errorf("a refused answer was recorded")
	}
}

func TestAnswerTurnLosesToTheTurn(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, live := askedRun(t, r, "Which branch?")
	r.h.OnRespond(func(context.Context, string, string) error {
		completed(t, r, id, "drafted")
		return nil
	})
	err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "ann", Text: "main"})
	if !errors.Is(err, ErrTurn) || err.Error() != "the turn moved on while the answer was sent; the harness may have it" {
		t.Errorf("lost: %v", err)
	}
	if n := count(r.events(t, id), "turn_input_given"); n != 0 {
		t.Errorf("an answer was recorded on a completed attempt")
	}
}

func ptr(s string) *string { return &s }

// A tick reads the turn after the harness took the answer and before the
// answer is recorded: the turn runs again, but it is not taken as answered
// outside sekaisen. The answer is recorded, with who gave it, once.
func TestAnswerTurnRecordedOverATick(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, live := askedRun(t, r, "Which branch?")
	r.h.OnRespond(func(context.Context, string, string) error {
		r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateRunning})
		r.tick(t)
		return nil
	})
	if err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "ann", Text: "main", Question: ptr("Which branch?")}); err != nil {
		t.Fatal(err)
	}
	if n := count(r.events(t, id), "turn_input_given"); n != 1 {
		t.Errorf("%d turn_input_given; want 1", n)
	}
	if got := r.find(t, id, "turn_input_given"); got != `input_required>working ann  {"adapterRunId":"fr_1","answer":"main"}` {
		t.Errorf("given: %s", got)
	}
	// Once the answer is recorded, the turn is read as before.
	r.tick(t)
	if live := r.live(t, id); live.State != store.StateWorking {
		t.Errorf("live %s", live.State)
	}
}

// A question that is not valid UTF-8 is kept as the log writes it: read
// again it is the same question, and it can be answered.
func TestQuestionNotUTF8(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, live := askedRun(t, r, "a\xffb")
	r.tick(t)
	r.tick(t)
	if n := count(r.events(t, id), "turn_input_required"); n != 1 {
		t.Fatalf("%d waits for one question", n)
	}
	q := mustStatus(t, r.e, id).Question
	if q == nil || *q != "a\uFFFDb" {
		t.Fatalf("status question %v", q)
	}
	if err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, Text: "yes", By: "ann", Question: q}); err != nil {
		t.Fatal(err)
	}
}

// The turn asks again while the answer is sent: the answer is not recorded
// against the new question.
func TestAnswerTurnLosesToANewQuestion(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, live := askedRun(t, r, "Ship to staging?")
	r.h.OnRespond(func(context.Context, string, string) error {
		r.h.SetOutcome("fr_1", asking("Ship to production?"))
		r.tick(t)
		return nil
	})
	err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "ann", Text: "yes", Question: ptr("Ship to staging?")})
	if !errors.Is(err, ErrTurn) || err.Error() != "the turn moved on while the answer was sent; the harness may have it" {
		t.Errorf("answer: %v", err)
	}
	_, _, ts := snapshot(t, r.st, id)
	for _, tr := range ts {
		if tr.Event == "turn_input_given" && tr.Actor == "ann" {
			t.Errorf("the answer was recorded against the new question: %+v", tr)
		}
	}
	if live := r.live(t, id); live.State != store.StateInputRequired {
		t.Errorf("live %s; want waiting on the new question", live.State)
	}
}

// The caller goes away once the harness took the answer: the answer is
// still recorded, with who gave it.
func TestAnswerTurnRecordedAfterTheCallerLeft(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, live := askedRun(t, r, "Which branch?")
	r.h.OnRespond(func(context.Context, string, string) error {
		cancel()
		return nil
	})
	if err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "ann", Text: "main", Question: ptr("Which branch?")}); err != nil {
		t.Fatal(err)
	}
	if got := r.find(t, id, "turn_input_given"); !strings.HasPrefix(got, "input_required>working ann ") {
		t.Errorf("given: %s", got)
	}
}

// An attempt past its deadline takes no answer: the harness is not given
// it.
func TestAnswerTurnPastTheDeadline(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	_, live := askedRun(t, r, "Which branch?")
	r.advance(t, 31*time.Minute)
	err := r.e.AnswerTurn(context.Background(), TurnAnswer{StageRunID: live.ID, By: "ann", Text: "main", Question: ptr("Which branch?")})
	if !errors.Is(err, ErrTurn) || err.Error() != "the attempt's deadline has passed; it takes no answer" {
		t.Errorf("answer: %v", err)
	}
	if n := len(r.h.Answers()); n != 0 {
		t.Errorf("%d answers reached the harness", n)
	}
}

// A harness that does not answer within the call timeout may have taken
// the answer: the refusal says so, and nothing is recorded.
func TestAnswerTurnRespondTimesOut(t *testing.T) {
	// Every call has this timeout, the ones that make the turn ask too: long
	// enough for those under a loaded race run, short for the test.
	r := newRig(t, loopSrc("loop", "", ""), nil, func(o *Options) { o.CallTimeout = 250 * time.Millisecond })
	id, live := askedRun(t, r, "Which branch?")
	r.h.OnRespond(func(ctx context.Context, _, _ string) error {
		<-ctx.Done()
		return ctx.Err()
	})
	err := r.e.AnswerTurn(context.Background(), TurnAnswer{StageRunID: live.ID, By: "ann", Text: "main", Question: ptr("Which branch?")})
	if !errors.Is(err, ErrTurn) || err.Error() != "the harness did not answer within 250ms; it may have the answer" {
		t.Errorf("answer: %v", err)
	}
	if n := count(r.events(t, id), "turn_input_given"); n != 0 {
		t.Errorf("%d answers recorded", n)
	}
}

// Two answers to one question at once: the harness is given the first, and
// the second is refused before it reaches the harness.
func TestAnswerTurnOneAtATime(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id, live := askedRun(t, r, "Which branch?")
	inside, release := make(chan struct{}), make(chan struct{})
	r.h.OnRespond(func(context.Context, string, string) error {
		close(inside)
		<-release
		r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateRunning})
		return nil
	})
	first := make(chan error, 1)
	go func() {
		first <- r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "ann", Text: "main", Question: ptr("Which branch?")})
	}()
	<-inside
	err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "bob", Text: "dev", Question: ptr("Which branch?")})
	if !errors.Is(err, ErrTurn) || err.Error() != "another answer to this turn is being sent; read its question again" {
		t.Errorf("the second answer: %v", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("the first answer: %v", err)
	}
	if got := r.h.Answers(); len(got) != 1 || got[0].Text != "main" {
		t.Errorf("the harness was given %+v", got)
	}
	if n := count(r.events(t, id), "turn_input_given"); n != 1 {
		t.Errorf("%d answers recorded", n)
	}
	// Once the first is sent, the turn takes an answer again when it asks.
	r.h.SetOutcome("fr_1", asking("Merge now?"))
	r.tick(t)
	r.h.OnRespond(nil)
	if err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "bob", Text: "yes", Question: ptr("Merge now?")}); err != nil {
		t.Errorf("an answer to the next question: %v", err)
	}
}

// answerless is a harness that is no adapter.Responder.
type answerless struct{ adapter.Harness }

// Behind a router, a harness that cannot take an answer still gets none:
// the router is a Responder, so the engine reads the turn and calls
// Respond, and the router refuses it. Nothing is written.
func TestAnswerTurnThroughARouterToAHarnessWithoutAnswers(t *testing.T) {
	ctx := context.Background()
	h := fakeharness.New()
	rt, err := route.New(route.Options{Default: answerless{h}})
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, loopSrc("loop", "", ""), nil, func(o *Options) { o.Harness = rt })
	r.h = h
	id, live := askedRun(t, r, "Which branch?")
	err = r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "ann", Text: "main", Question: ptr("Which branch?")})
	if !errors.Is(err, ErrTurn) || err.Error() != "the harness refused the answer: route: the default harness cannot take an answer" {
		t.Errorf("answer: %v", err)
	}
	if n := count(r.events(t, id), "turn_input_given"); n != 0 || r.live(t, id).State != store.StateInputRequired || len(h.Answers()) != 0 {
		t.Errorf("an answer the harness cannot take was recorded or given")
	}
}

// An answer the harness did not take within the call timeout may still be
// on its way in: until that call returns, another answer to the turn is
// refused. A refused read of the turn frees it at once.
func TestAnswerTurnHeldUntilTheCallReturns(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, loopSrc("loop", "", ""), nil, func(o *Options) { o.CallTimeout = 250 * time.Millisecond })
	_, live := askedRun(t, r, "Which branch?")
	release, returned := make(chan struct{}), make(chan struct{})
	r.h.OnRespond(func(context.Context, string, string) error {
		<-release
		return errors.New("too late")
	})
	err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "ann", Text: "main", Question: ptr("Which branch?")})
	if !errors.Is(err, ErrTurn) || !strings.Contains(err.Error(), "did not answer within") {
		t.Fatalf("the first answer: %v", err)
	}
	err = r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "bob", Text: "dev", Question: ptr("Which branch?")})
	if !errors.Is(err, ErrTurn) || err.Error() != "another answer to this turn is being sent; read its question again" {
		t.Errorf("an answer while the first call runs: %v", err)
	}
	r.h.OnRespond(func(context.Context, string, string) error { close(returned); return nil })
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		err = r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "bob", Text: "dev", Question: ptr("Which branch?")})
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("an answer once the first call returned: %v", err)
	}
	<-returned

	// A refusal before the call frees the turn too.
	r2 := newRig(t, loopSrc("loop", "", ""), nil)
	_, other := askedRun(t, r2, "Ship it?")
	r2.h.SetOutcome(other.AdapterRunID, adapter.RunOutcome{State: adapter.StateRunning})
	for range 2 {
		err := r2.e.AnswerTurn(ctx, TurnAnswer{StageRunID: other.ID, By: "ann", Text: "yes", Question: ptr("Ship it?")})
		if !errors.Is(err, ErrTurn) || err.Error() != "the turn is no longer waiting on an answer" {
			t.Errorf("refused read: %v", err)
		}
	}
}

// beforeTx is a store that runs fn once before the next transaction after
// arm is called.
type beforeTx struct {
	store.Store
	mu sync.Mutex
	fn func()
}

func (b *beforeTx) arm(fn func()) {
	b.mu.Lock()
	b.fn = fn
	b.mu.Unlock()
}

func (b *beforeTx) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	b.mu.Lock()
	hook := b.fn
	b.fn = nil
	b.mu.Unlock()
	if hook != nil {
		hook()
	}
	return b.Store.InTx(ctx, fn)
}

// Between the harness taking an answer and the engine recording it, the
// turn is still held: a harness that reports the question a while longer
// is not given a second answer.
func TestAnswerTurnHeldUntilRecorded(t *testing.T) {
	ctx := context.Background()
	var wrapped *beforeTx
	r := newRig(t, loopSrc("loop", "", ""), nil, func(o *Options) {
		wrapped = &beforeTx{Store: o.Store}
		o.Store = wrapped
	})
	_, live := askedRun(t, r, "Which branch?")
	var second error
	var once sync.Once
	r.h.OnRespond(func(context.Context, string, string) error {
		// The turn still asks, as the harness reads it, until it gets going.
		once.Do(func() {
			wrapped.arm(func() {
				second = r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "bob", Text: "dev", Question: ptr("Which branch?")})
			})
		})
		return nil
	})
	if err := r.e.AnswerTurn(ctx, TurnAnswer{StageRunID: live.ID, By: "ann", Text: "main", Question: ptr("Which branch?")}); err != nil {
		t.Fatalf("the first answer: %v", err)
	}
	if !errors.Is(second, ErrTurn) || second.Error() != "another answer to this turn is being sent; read its question again" {
		t.Errorf("an answer before the first is recorded: %v", second)
	}
	if got := r.h.Answers(); len(got) != 1 {
		t.Errorf("the harness was given %+v", got)
	}
}
