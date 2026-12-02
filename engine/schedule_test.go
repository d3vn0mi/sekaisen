package engine

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/scheduler"
	"github.com/d3vn0mi/sekaisen/store"
)

// recordingScheduler keeps every input it is given and refuses a candidate
// with the reason refuse gives it ("" admits; nil admits all).
type recordingScheduler struct {
	mu     sync.Mutex
	inputs []AdmitInput
	refuse func(c Candidate) string
}

func (s *recordingScheduler) Admit(in AdmitInput) []Verdict {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inputs = append(s.inputs, in)
	out := make([]Verdict, 0, len(in.Candidates))
	for _, c := range in.Candidates {
		reason := ""
		if s.refuse != nil {
			reason = s.refuse(c)
		}
		out = append(out, Verdict{StageRunID: c.StageRun.ID, Admit: reason == "", Reason: reason})
	}
	return out
}

func (s *recordingScheduler) last() AdmitInput {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inputs[len(s.inputs)-1]
}

func scheduled(s Scheduler) func(o *Options) { return func(o *Options) { o.Scheduler = s } }

// admitAll gives the engine a scheduler that admits every candidate, for a
// test whose subject is not the admission rules but that runs more turns
// at once than they allow.
func admitAll(o *Options) {
	o.Scheduler = schedulerFunc(func(in AdmitInput) []Verdict {
		out := make([]Verdict, len(in.Candidates))
		for i, c := range in.Candidates {
			out[i] = Verdict{StageRunID: c.StageRun.ID, Admit: true}
		}
		return out
	})
}

func candidateIDs(in AdmitInput) []string {
	var out []string
	for _, c := range in.Candidates {
		out = append(out, c.StageRun.ID)
	}
	return out
}

func putLimit(t *testing.T, st store.Store, l store.Limit) {
	t.Helper()
	write(t, st, func(ctx context.Context, tx store.Tx) error { return tx.PutLimit(ctx, l) })
}

func TestAdmitInput(t *testing.T) {
	s := &recordingScheduler{}
	r := newRig(t, agentSrc(""), nil, scheduled(s))
	a := r.start(t, "draft", nil)
	r.tick(t)
	c := r.start(t, "draft", nil)
	r.tick(t)
	done := r.live(t, c)
	edit(t, r.st, done.ID, func(sr *store.StageRun) { sr.State = store.StateCompleted })
	five := 5
	d := mustStart(t, r.e, "draft", nil, StartOptions{Priority: &five})
	r.tick(t)
	in := s.last()
	if !in.Now.Equal(t0) || in.Capabilities.MaxConcurrent != 8 {
		t.Errorf("input: %+v", in)
	}
	if len(in.Working) != 1 || in.Working[0].StageRun.RunID != a || in.Working[0].Agent != "drafter" ||
		in.Working[0].SessionKey != "run:"+a+":drafter" {
		t.Errorf("working: %+v", in.Working)
	}
	if len(in.Holding) != 1 || in.Holding[0].StageRun.ID != done.ID {
		t.Errorf("holding: %+v", in.Holding)
	}
	if len(in.Candidates) != 1 || in.Candidates[0].StageRun.RunID != d || in.Candidates[0].Priority != 5 {
		t.Errorf("candidates: %+v", in.Candidates)
	}
}

func TestPauseHoldsBeforeAdmission(t *testing.T) {
	s := &recordingScheduler{}
	r := newRig(t, agentSrc(""), nil, scheduled(s))
	id := r.start(t, "draft", nil)
	sr := r.live(t, id)
	edit(t, r.st, sr.ID, func(sr *store.StageRun) { sr.DeadlineAt = t0.Add(10 * time.Minute) })
	putLimit(t, r.st, store.Limit{Scope: "provider", Key: "included", PausedUntil: t0.Add(time.Hour), Reason: "limit", SetAt: t0})
	r.tick(t)
	held := r.live(t, id)
	if held.WaitReason != "paused:provider:included" || !held.HeldSince.Equal(t0) || len(candidateIDs(s.last())) != 0 {
		t.Errorf("held %+v, offered %q", held, candidateIDs(s.last()))
	}
	// Past its deadline while held: it does not time out, and the hold
	// keeps its start.
	r.advance(t, 20*time.Minute)
	r.tick(t)
	if got := r.live(t, id); got.State != store.StateSubmitted || !got.HeldSince.Equal(t0) || got.Version != held.Version {
		t.Errorf("still held: %+v", got)
	}
	// Once the pause ends the hold is released and the deadline moves on by
	// the time held.
	r.advance(t, 40*time.Minute)
	r.tick(t)
	live := r.live(t, id)
	if live.State != store.StateWorking || !live.HeldSince.IsZero() || live.WaitReason != "" ||
		!live.DeadlineAt.Equal(t0.Add(70*time.Minute)) || len(r.h.Calls()) != 1 {
		t.Errorf("released: %+v", live)
	}
}

func TestExpiredBeforeAdmission(t *testing.T) {
	s := &recordingScheduler{}
	r := newRig(t, agentSrc(""), nil, scheduled(s))
	id := r.start(t, "draft", nil)
	edit(t, r.st, r.live(t, id).ID, func(sr *store.StageRun) { sr.DeadlineAt = t0 })
	r.tick(t)
	if got := r.find(t, id, "timeout"); got != `submitted>failed engine  {"deadlineAt":`+msText(t0)+`,"exhausted":true,"next":"failed"}` {
		t.Errorf("timeout: %s", got)
	}
	if len(candidateIDs(s.last())) != 0 || len(r.h.Calls()) != 0 || r.run(t, id).Status != store.RunFailed {
		t.Errorf("offered %q, calls %d", candidateIDs(s.last()), len(r.h.Calls()))
	}
}

func TestRefusedWaits(t *testing.T) {
	reason := "lane_full"
	s := &recordingScheduler{refuse: func(Candidate) string { return reason }}
	r := newRig(t, agentSrc(""), nil, scheduled(s))
	id := r.start(t, "draft", nil)
	r.tick(t)
	waits := r.live(t, id)
	if waits.WaitReason != "lane_full" || !waits.HeldSince.IsZero() || len(r.h.Calls()) != 0 {
		t.Errorf("waits: %+v", waits)
	}
	// A refusal that does not change writes nothing.
	r.tick(t)
	if got := r.live(t, id); got.Version != waits.Version {
		t.Errorf("rewritten: %+v", got)
	}
	// Pauses are the engine's alone: a scheduler's refusal never holds the
	// deadline, whatever its reason says; the reason is an ordinary wait.
	reason = "paused:policy:included"
	r.advance(t, time.Second)
	r.tick(t)
	if got := r.live(t, id); got.WaitReason != reason || !got.HeldSince.IsZero() {
		t.Errorf("paused: %+v", got)
	}
	reason = ""
	r.tick(t)
	if got := r.live(t, id); got.State != store.StateWorking || got.WaitReason != "" || !got.HeldSince.IsZero() {
		t.Errorf("admitted: %+v", got)
	}
}

func TestPausesReadAgainBeforeEachStart(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	a := r.start(t, "draft", nil)
	r.advance(t, time.Millisecond)
	b := r.start(t, "draft", nil)
	// The first start is refused for a usage limit that pauses every fleet
	// dispatch; the second admitted row must not start after it.
	r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
		putLimit(t, r.st, store.Limit{Scope: "provider", Key: "included", PausedUntil: t0.Add(time.Hour), Reason: "limit", SetAt: t0})
		r.h.BeforeStart(nil)
		return nil
	})
	r.tick(t)
	if n := len(r.h.Calls()); n != 1 || r.live(t, a).State != store.StateWorking {
		t.Fatalf("calls %d, a %+v", n, r.live(t, a))
	}
	if held := r.live(t, b); held.State != store.StateSubmitted || held.WaitReason != "paused:provider:included" ||
		!held.HeldSince.Equal(instant(r.clock.Now())) {
		t.Errorf("b: %+v", held)
	}
}

func TestCandidatePages(t *testing.T) {
	t.Run("past the cap, reported once until it clears", func(t *testing.T) {
		s := &recordingScheduler{refuse: func(Candidate) string { return "wip:drafter" }}
		r := newRig(t, agentSrc(""), nil, scheduled(s))
		var ids []string
		for range 1001 {
			ids = append(ids, r.start(t, "draft", nil))
		}
		capped := func() int {
			n := 0
			for _, m := range r.errs.got() {
				if strings.Contains(m, "wait for dispatch") {
					n++
				}
			}
			return n
		}
		r.tick(t)
		if capped() != 1 || len(s.last().Candidates) != 1000 {
			t.Fatalf("reported %d, offered %d", capped(), len(s.last().Candidates))
		}
		if got := r.errs.got()[0]; got != "more than 1000 stage runs wait for dispatch; the rest wait for a later tick" {
			t.Errorf("message %q", got)
		}
		r.tick(t)
		if capped() != 1 {
			t.Errorf("reported again: %d", capped())
		}
		// Below the cap the condition clears; past it again it is reported again.
		for _, id := range ids[len(ids)-10:] {
			cancel(t, r.e, id, "test")
		}
		r.tick(t)
		if capped() != 1 {
			t.Errorf("reported below the cap: %d", capped())
		}
		for range 10 {
			r.start(t, "draft", nil)
		}
		r.tick(t)
		if capped() != 2 {
			t.Errorf("reported %d", capped())
		}
	})

	t.Run("a deep queue of refused ones does not hide one that can run", func(t *testing.T) {
		var quiet string
		s := &recordingScheduler{refuse: func(c Candidate) string {
			if c.StageRun.RunID == quiet {
				return ""
			}
			return "wip:drafter"
		}}
		r := newRig(t, agentSrc(""), nil, scheduled(s))
		five := 5
		for range 101 {
			mustStart(t, r.e, "draft", nil, StartOptions{Priority: &five})
		}
		quiet = r.start(t, "draft", nil)
		r.tick(t)
		if calls := r.h.Calls(); len(calls) != 1 || r.live(t, quiet).State != store.StateWorking {
			t.Errorf("calls %+v", calls)
		}
	})

	t.Run("no further page once the lanes are taken", func(t *testing.T) {
		r := newRig(t, agentSrc(""), nil, admitAll)
		for range 150 {
			r.start(t, "draft", nil)
		}
		r.tick(t)
		if n := len(r.h.Calls()); n != 100 {
			t.Errorf("first tick: %d calls", n)
		}
		r.tick(t)
		if n := len(r.h.Calls()); n != 150 {
			t.Errorf("second tick: %d calls", n)
		}
	})
}

func TestUndescribableStageRun(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	write(t, r.st, func(ctx context.Context, tx store.Tx) error {
		if err := tx.PutDefinition(ctx, store.Definition{PipelineID: "draft", Hash: "garbled", Version: 1, Source: []byte("stages: ["), LoadedAt: t0}); err != nil {
			return err
		}
		if _, err := tx.InsertRun(ctx, store.Run{ID: "r_orphan", PipelineID: "draft", DefHash: "garbled", Status: store.RunWorking,
			CurrentStage: "draft", CreatedAt: t0, UpdatedAt: t0}); err != nil {
			return err
		}
		_, err := tx.InsertStageRun(ctx, store.StageRun{ID: "s_orphan", RunID: "r_orphan", Stage: "draft", Attempt: 1, Visit: 1,
			State: store.StateSubmitted, CreatedAt: t0.Add(-time.Second)}, store.InsertOptions{})
		return err
	})
	ok := r.start(t, "draft", nil)
	r.tick(t)
	if live := r.live(t, ok); live.State != store.StateWorking {
		t.Errorf("live: %+v", live)
	}
	errs := r.errs.got()
	if len(errs) != 1 || !strings.HasPrefix(errs[0], "scheduling s_orphan: definition draft@garbled of run r_orphan ") {
		t.Errorf("reported %q", errs)
	}
}

// A reservation whose definition this engine cannot read is still sent by
// some engine, so it holds a lane, though no session slot.
func TestUndescribableReservationTakesALane(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	lanes(r, 1)
	write(t, r.st, func(ctx context.Context, tx store.Tx) error {
		if err := tx.PutDefinition(ctx, store.Definition{PipelineID: "draft", Hash: "garbled", Version: 1, Source: []byte("stages: ["), LoadedAt: t0}); err != nil {
			return err
		}
		if _, err := tx.InsertRun(ctx, store.Run{ID: "r_orphan", PipelineID: "draft", DefHash: "garbled", Status: store.RunWorking,
			CurrentStage: "draft", CreatedAt: t0, UpdatedAt: t0}); err != nil {
			return err
		}
		_, err := tx.InsertStageRun(ctx, store.StageRun{ID: "s_orphan", RunID: "r_orphan", Stage: "draft", Attempt: 1, Visit: 1,
			State: store.StateSubmitted, DispatchSeq: 1, ReservedUntil: t0.Add(30 * time.Minute), CreatedAt: t0.Add(-time.Second)}, store.InsertOptions{})
		return err
	})
	id := r.start(t, "draft", nil)
	r.tick(t)
	if live := r.live(t, id); live.State != store.StateSubmitted || live.WaitReason != scheduler.LaneFull {
		t.Errorf("live: %+v", live)
	}
	if n := len(r.h.Calls()); n != 0 {
		t.Errorf("calls %q", keys(r))
	}
}

func TestWaitBookkeeping(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	id := r.start(t, "draft", nil)
	seen := r.live(t, id)
	edit(t, r.st, seen.ID, func(sr *store.StageRun) { sr.DeadlineAt = t0.Add(2 * time.Second) })
	body := func(fn func(c *txc) error) {
		t.Helper()
		if err := r.e.commit(context.Background(), fn); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(reason string, paused bool) store.StageRun {
		t.Helper()
		now := readStageRun(t, r.st, seen.ID)
		body(func(c *txc) error { return c.recordWait(now, reason, paused) })
		return readStageRun(t, r.st, seen.ID)
	}
	r.advance(t, time.Second)
	held := wait("paused:provider:included", true)
	if held.WaitReason != "paused:provider:included" || !held.HeldSince.Equal(t0.Add(time.Second)) || !held.DeadlineAt.Equal(t0.Add(2*time.Second)) {
		t.Errorf("held: %+v", held)
	}
	// Still paused later: the hold keeps its start, and nothing is written.
	r.advance(t, 200*time.Millisecond)
	if got := wait("paused:provider:included", true); got.Version != held.Version {
		t.Errorf("rewritten: %+v", got)
	}
	// The pause is over but the lane is full: released, deadline moved.
	r.advance(t, 300*time.Millisecond)
	if got := wait("lane_full", false); got.WaitReason != "lane_full" || !got.HeldSince.IsZero() || !got.DeadlineAt.Equal(t0.Add(2500*time.Millisecond)) {
		t.Errorf("released: %+v", got)
	}

	edit(t, r.st, seen.ID, func(sr *store.StageRun) {
		sr.DeadlineAt, sr.HeldSince, sr.WaitReason = t0.Add(2*time.Second), t0.Add(time.Second), "paused:policy:x"
	})
	var got store.StageRun
	var ok bool
	body(func(c *txc) (err error) { got, ok, err = c.recordAdmit(seen); return err })
	if !ok || got.WaitReason != "" || !got.HeldSince.IsZero() || !got.DeadlineAt.Equal(t0.Add(2500*time.Millisecond)) ||
		!reflect.DeepEqual(got, readStageRun(t, r.st, seen.ID)) {
		t.Errorf("admitted: %+v", got)
	}
	// Admitting a row with nothing to clear writes nothing.
	body(func(c *txc) (err error) { got, ok, err = c.recordAdmit(seen); return err })
	if !ok || got.Version != readStageRun(t, r.st, seen.ID).Version {
		t.Errorf("again: %+v", got)
	}
	setState(t, r.st, seen.ID, store.StateCanceled)
	body(func(c *txc) (err error) { _, ok, err = c.recordAdmit(seen); return err })
	if ok {
		t.Error("admitted a canceled row")
	}
	body(func(c *txc) error { return c.recordWait(seen, "lane_full", false) })
	if got := readStageRun(t, r.st, seen.ID); got.WaitReason != "" {
		t.Errorf("a canceled row waits: %+v", got)
	}
}

// With the default rules and one lane, a pipeline whose agent stage loops
// back to itself does not starve another run of the same agent: each new
// attempt queues behind the other run's waiting one.
func TestBusyDoesNotStarve(t *testing.T) {
	src := "format: 1\nid: draft\nversion: 1\ninputs: { type: object }\nstart: draft\nstages:\n" +
		"  draft:\n    type: agent\n    agent: drafter\n    brief: briefs/draft.md\n    retry: { max: 0, on: [] }\n" +
		"    outcomes:\n      again: { next: draft }\n      drafted: { next: done }\n" +
		"  done: { type: end, status: completed }\n  failed: { type: end, status: failed }\n"
	r := newRig(t, src, nil)
	caps := fakeharness.DefaultCapabilities()
	caps.MaxConcurrent = 1
	r.h.SetCapabilities(caps)
	busy := r.start(t, "draft", nil)
	r.advance(t, time.Second)
	quiet := r.start(t, "draft", nil)
	var order []string
	for i := range 10 {
		r.advance(t, time.Second)
		r.tick(t)
		calls := r.h.Calls()
		if len(calls) != i+1 {
			t.Fatalf("tick %d: %d calls", i, len(calls))
		}
		run := busy
		if strings.HasPrefix(calls[i].IdempotencyKey, quiet+":") {
			run = quiet
		}
		order = append(order, map[string]string{busy: "busy", quiet: "quiet"}[run])
		if w := r.live(t, run); w.WaitReason != "" {
			t.Errorf("admitted with a wait reason: %+v", w)
		}
		other := map[string]string{busy: quiet, quiet: busy}[run]
		if w := r.live(t, other); w.State != store.StateSubmitted || w.WaitReason != scheduler.LaneFull {
			t.Errorf("tick %d, the other: %+v", i, w)
		}
		completed(t, r, run, "again")
		r.h.SetOutcome(fmt.Sprintf("fr_%d", i+1), ok)
	}
	want := []string{"busy", "quiet", "busy", "quiet", "busy", "quiet", "busy", "quiet", "busy", "quiet"}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("order %q", order)
	}
}
