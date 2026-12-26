package engine

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/scheduler"
	"github.com/d3vn0mi/sekaisen/store"
)

// lanes gives the rig's harness n lanes.
func lanes(r *rig, n int) {
	caps := fakeharness.DefaultCapabilities()
	caps.MaxConcurrent = n
	r.h.SetCapabilities(caps)
}

// keys are the turn keys the harness was asked to start, in order.
func keys(r *rig) []string {
	var out []string
	for _, c := range r.h.Calls() {
		out = append(out, c.IdempotencyKey)
	}
	return out
}

// finish completes the run's live stage run and ends its turn turnID at
// the harness, so its lane is free on the next tick.
func finish(t *testing.T, r *rig, runID, turnID string) {
	t.Helper()
	completed(t, r, runID, "drafted")
	r.h.SetOutcome(turnID, ok)
}

func TestWIPPerSession(t *testing.T) {
	t.Run("run-scoped sessions both dispatch", func(t *testing.T) {
		r := newRig(t, agentSrc(""), nil)
		a := r.start(t, "draft", nil)
		b := r.start(t, "draft", nil)
		r.tick(t)
		if got := keys(r); !reflect.DeepEqual(got, []string{a + ":draft:1", b + ":draft:1"}) {
			t.Errorf("calls %q", got)
		}
	})

	t.Run("a project-scoped session holds the second", func(t *testing.T) {
		r := newRig(t, agentSrc("    session: project\n"), nil)
		project := map[string]any{"project": "p"}
		a := r.start(t, "draft", project)
		r.advance(t, time.Millisecond)
		b := r.start(t, "draft", project)
		r.tick(t)
		if got := keys(r); !reflect.DeepEqual(got, []string{a + ":draft:1"}) {
			t.Fatalf("calls %q", got)
		}
		if w := r.live(t, b); w.State != store.StateSubmitted || w.WaitReason != scheduler.WIPReason("drafter") || w.DispatchSeq != 0 {
			t.Errorf("b: %+v", w)
		}
		// Still working: it still waits.
		r.tick(t)
		if n := len(r.h.Calls()); n != 1 {
			t.Errorf("calls %d", n)
		}
		finish(t, r, a, "fr_1")
		r.tick(t)
		if got := keys(r); !reflect.DeepEqual(got, []string{a + ":draft:1", b + ":draft:1"}) {
			t.Errorf("calls %q", got)
		}
		if w := r.live(t, b); w.State != store.StateWorking || w.WaitReason != "" || w.SessionKey != "project:p:drafter" {
			t.Errorf("b: %+v", w)
		}
	})
}

// A lane pool bounds its agents' turns below the harness's lanes: the
// drafter's pool has one lane of the eight.
func TestLanePoolFull(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	caps := fakeharness.DefaultCapabilities()
	caps.LanePools = []adapter.LanePool{{Agents: []string{"drafter"}, MaxConcurrent: 1}, {MaxConcurrent: 7}}
	r.h.SetCapabilities(caps)
	a := r.start(t, "draft", nil)
	r.advance(t, time.Millisecond)
	b := r.start(t, "draft", nil)
	r.tick(t)
	if got := keys(r); !reflect.DeepEqual(got, []string{a + ":draft:1"}) {
		t.Fatalf("calls %q", got)
	}
	if w := r.live(t, b); w.State != store.StateSubmitted || w.WaitReason != scheduler.LaneFull {
		t.Errorf("b: %+v", w)
	}
}

func TestLaneFull(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	lanes(r, 1)
	a := r.start(t, "draft", nil)
	r.advance(t, time.Millisecond)
	b := r.start(t, "draft", nil)
	r.tick(t)
	if got := keys(r); !reflect.DeepEqual(got, []string{a + ":draft:1"}) {
		t.Fatalf("calls %q", got)
	}
	if w := r.live(t, b); w.State != store.StateSubmitted || w.WaitReason != scheduler.LaneFull {
		t.Errorf("b: %+v", w)
	}
	finish(t, r, a, "fr_1")
	r.tick(t)
	if w := r.live(t, b); w.State != store.StateWorking || len(r.h.Calls()) != 2 {
		t.Errorf("b: %+v, calls %q", w, keys(r))
	}
}

// One admitted stage run whose reservation fails does not undo the
// others': the pass is made again without it, and it is dispatched on a
// later tick.
func TestAdmissionPartialFailure(t *testing.T) {
	three := func(t *testing.T) (*rig, *faultStore, []string) {
		t.Helper()
		r, f := faultRig(t, agentSrc(""), nil)
		var ids []string
		for range 3 {
			ids = append(ids, r.start(t, "draft", nil))
			r.advance(t, time.Millisecond)
		}
		return r, f, ids
	}
	dispatched := func(t *testing.T, r *rig, want ...string) {
		t.Helper()
		var keys []string
		for _, id := range want {
			keys = append(keys, id+":draft:1")
		}
		var got []string
		for _, c := range r.h.Calls() {
			got = append(got, c.IdempotencyKey)
		}
		if !reflect.DeepEqual(got, keys) {
			t.Errorf("calls %q, want %q", got, keys)
		}
	}

	t.Run("a lost compare-and-set", func(t *testing.T) {
		r, f, ids := three(t)
		lost := r.live(t, ids[1])
		f.set(func(f *faultStore) { f.loseStageRunID = lost.ID })
		r.tick(t)
		noReports(t, r)
		dispatched(t, r, ids[0], ids[2])
		if sr := r.live(t, ids[1]); sr.State != store.StateSubmitted || sr.DispatchSeq != 0 || sr.TokenHash != "" {
			t.Errorf("the lost reservation was written: %+v", sr)
		}
		r.tick(t)
		noReports(t, r)
		dispatched(t, r, ids[0], ids[2], ids[1])
	})

	t.Run("a lost claim", func(t *testing.T) {
		r, f, ids := three(t)
		held := r.live(t, ids[1])
		f.set(func(f *faultStore) { f.heldStageRunID = held.ID })
		r.tick(t)
		noReports(t, r)
		dispatched(t, r, ids[0], ids[2])
		if sr := r.live(t, ids[1]); sr.DispatchSeq != 0 || sr.TokenHash != "" {
			t.Errorf("the unclaimed row was reserved: %+v", sr)
		}
		f.set(func(f *faultStore) { f.heldStageRunID = "" })
		r.tick(t)
		noReports(t, r)
		dispatched(t, r, ids[0], ids[2], ids[1])
	})

	t.Run("a row that always loses", func(t *testing.T) {
		r, f, ids := three(t)
		lost := r.live(t, ids[0])
		f.set(func(f *faultStore) { f.alwaysLoseStageRunID = lost.ID })
		r.tick(t)
		r.tick(t)
		noReports(t, r)
		dispatched(t, r, ids[1], ids[2])
		f.set(func(f *faultStore) { f.alwaysLoseStageRunID = "" })
		r.tick(t)
		dispatched(t, r, ids[1], ids[2], ids[0])
	})

	t.Run("a store error", func(t *testing.T) {
		r, f, ids := three(t)
		failed := r.live(t, ids[2])
		f.set(func(f *faultStore) { f.failStageRunID, f.failStageRun = failed.ID, errStoreDown })
		r.tick(t)
		reportedOnce(t, r)
		dispatched(t, r, ids[0], ids[1])
		if sr := r.live(t, ids[2]); sr.DispatchSeq != 0 {
			t.Errorf("the failed reservation was written: %+v", sr)
		}
		r.tick(t)
		dispatched(t, r, ids[0], ids[1], ids[2])
	})

	t.Run("the row left out takes no lane", func(t *testing.T) {
		r, f, ids := three(t)
		lanes(r, 2)
		failed := r.live(t, ids[0])
		f.set(func(f *faultStore) { f.failStageRunID, f.failStageRun = failed.ID, errStoreDown })
		r.tick(t)
		reportedOnce(t, r)
		dispatched(t, r, ids[1], ids[2])
		if sr := r.live(t, ids[0]); sr.DispatchSeq != 0 || sr.WaitReason != "" {
			t.Errorf("the row left out: %+v", sr)
		}
	})

	t.Run("a failure with no stage run to leave out", func(t *testing.T) {
		r, f, ids := three(t)
		f.set(func(f *faultStore) { f.dispatchableErr = errStoreDown })
		r.tick(t)
		reportedOnce(t, r)
		dispatched(t, r)
		f.set(func(f *faultStore) { f.dispatchableErr = nil })
		r.tick(t)
		dispatched(t, r, ids...)
	})
}

// reservedSpy is the default rules, keeping every input they are given.
type reservedSpy struct {
	recordingScheduler
}

func (s *reservedSpy) Admit(in AdmitInput) []Verdict {
	s.recordingScheduler.Admit(in)
	return scheduler.Default().Admit(in)
}

func slotIDs(slots []Slot) []string {
	var out []string
	for _, s := range slots {
		out = append(out, s.StageRun.ID)
	}
	return out
}

// A start that failed keeps its reservation, and with it its lane, while
// it is sent again every tick under the same key; the lane comes back when
// its attempt ends.
func TestFailedStartHoldsThenReleases(t *testing.T) {
	for _, end := range []string{"cancel", "deadline"} {
		t.Run(end, func(t *testing.T) {
			s := &reservedSpy{}
			r := newRig(t, agentSrc(""), nil, scheduled(s))
			lanes(r, 1)
			a := r.start(t, "draft", nil)
			r.advance(t, time.Millisecond)
			r.h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
				if p.IdempotencyKey == a+":draft:1" {
					return errStoreDown
				}
				return nil
			})
			r.tick(t)
			failed := r.live(t, a)
			if failed.State != store.StateSubmitted || failed.DispatchSeq != 1 || failed.StartError == "" {
				t.Fatalf("a: %+v", failed)
			}
			b := r.start(t, "draft", nil)
			for range 2 {
				r.tick(t)
				if got := keys(r); got[len(got)-1] != a+":draft:1" || slices.Contains(got, b+":draft:1") {
					t.Fatalf("calls %q", got)
				}
				if w := r.live(t, b); w.WaitReason != scheduler.LaneFull {
					t.Errorf("b: %+v", w)
				}
				if got := slotIDs(s.last().Reserved); !reflect.DeepEqual(got, []string{failed.ID}) {
					t.Errorf("reserved %q", got)
				}
			}
			calls := len(r.h.Calls())
			switch end {
			case "cancel":
				cancel(t, r.e, a, "test")
			case "deadline":
				edit(t, r.st, failed.ID, func(sr *store.StageRun) { sr.DeadlineAt = t0 })
				// The tick that times it out still counts its lane.
				r.tick(t)
				if r.run(t, a).Status != store.RunFailed || len(r.h.Calls()) != calls {
					t.Fatalf("a: %+v, calls %q", r.run(t, a), keys(r))
				}
			}
			r.tick(t)
			if got := keys(r); len(got) != calls+1 || got[calls] != b+":draft:1" || r.live(t, b).State != store.StateWorking {
				t.Errorf("calls %q", got)
			}
			if got := s.last().Reserved; len(got) != 0 {
				t.Errorf("reserved %q", slotIDs(got))
			}
		})
	}
}

// A reservation another engine's live lease holds still counts while a
// pause holds it, but it is no candidate: it is not sent and the pause is
// not recorded on it, since that engine may be inside its harness call. It
// stays reserved, holding its lane, and goes out under the same turn key
// once the pause has ended and the lease has lapsed.
func TestPausedReservationOfAnotherEngineKept(t *testing.T) {
	s := &reservedSpy{}
	r := newRig(t, agentSrc(""), nil, scheduled(s))
	lanes(r, 1)
	a := r.start(t, "draft", nil)
	id := r.live(t, a).ID
	edit(t, r.st, id, func(sr *store.StageRun) { sr.DispatchSeq, sr.ReservedUntil = 1, t0.Add(30*time.Minute) })
	want := readStageRun(t, r.st, id)
	putLimit(t, r.st, store.Limit{Scope: "provider", Key: "included", PausedUntil: t0.Add(time.Hour), Reason: "limit", SetAt: t0})
	r.advance(t, time.Millisecond)
	b := r.start(t, "draft", nil)
	for tick := range 2 {
		r.tick(t)
		if got := s.last(); !reflect.DeepEqual(slotIDs(got.Reserved), []string{id}) || slices.Contains(candidateIDs(got), id) {
			t.Errorf("tick %d: input: reserved %q, candidates %q", tick, slotIDs(got.Reserved), candidateIDs(got))
		}
		if got := readStageRun(t, r.st, id); !reservation(got) || got.DispatchSeq != 1 || !got.HeldSince.IsZero() || !got.DeadlineAt.Equal(want.DeadlineAt) {
			t.Errorf("tick %d: the reservation was written: %+v", tick, got)
		}
		if len(r.h.Calls()) != 0 {
			t.Errorf("tick %d: calls %q", tick, keys(r))
		}
		if w := r.live(t, b); w.WaitReason != "paused:provider:included" {
			t.Errorf("tick %d: b %+v", tick, w)
		}
	}
	r.advance(t, time.Hour)
	r.tick(t)
	if got := keys(r); !reflect.DeepEqual(got, []string{a + ":draft:1"}) || r.live(t, a).State != store.StateWorking {
		t.Errorf("calls %q, a %+v", got, r.live(t, a))
	}
	if w := r.live(t, b); w.WaitReason != scheduler.LaneFull {
		t.Errorf("b: %+v", w)
	}
}

// Working, holding and reserved stage runs of other stage types are not
// the scheduler's: none reaches its input.
func TestNonAgentSlotsLeftOut(t *testing.T) {
	s := &recordingScheduler{}
	r := newRig(t, agentSrc(""), nil, scheduled(s))
	id := r.start(t, "draft", nil)
	agent := r.live(t, id)
	write(t, r.st, func(ctx context.Context, tx store.Tx) error {
		for i, sr := range []store.StageRun{
			{ID: "s_working", State: store.StateWorking},
			{ID: "s_holding", State: store.StateCompleted, DispatchedAt: t0, AdapterRunID: "fr_x"},
			{ID: "s_aborting", State: store.StateFailed, AbortRunID: "fr_y"},
			{ID: "s_reserved", State: store.StateSubmitted, DispatchSeq: 1},
		} {
			sr.RunID, sr.Stage, sr.Attempt, sr.Visit, sr.CreatedAt = id, "done", i+1, 1, t0
			if _, err := tx.InsertStageRun(ctx, sr, store.InsertOptions{}); err != nil {
				return err
			}
		}
		return nil
	})
	r.tick(t)
	in := s.last()
	all := slices.Concat(slotIDs(in.Working), slotIDs(in.Holding), slotIDs(in.Reserved), candidateIDs(in))
	if !reflect.DeepEqual(all, []string{agent.ID}) {
		t.Errorf("input: %q", all)
	}
}

// scribbler records a copy of every input, then overwrites each slice it
// was given and refuses every candidate, so the pass reads on.
type scribbler struct {
	inputs []AdmitInput
}

func (s *scribbler) Admit(in AdmitInput) []Verdict {
	s.inputs = append(s.inputs, AdmitInput{
		Working: slices.Clone(in.Working), Holding: slices.Clone(in.Holding),
		Reserved: slices.Clone(in.Reserved), Candidates: slices.Clone(in.Candidates),
	})
	out := make([]Verdict, len(in.Candidates))
	for i, c := range in.Candidates {
		out[i] = Verdict{StageRunID: c.StageRun.ID, Reason: "wip:drafter"}
	}
	for _, slots := range [][]Slot{in.Working, in.Holding, in.Reserved} {
		for i := range slots {
			slots[i] = Slot{}
		}
	}
	for i := range in.Candidates {
		in.Candidates[i] = Candidate{}
	}
	return out
}

// A scheduler that changes its input changes nothing the pass reads: the
// next page's call sees the same rows.
func TestSchedulerInputIsItsOwn(t *testing.T) {
	s := &scribbler{}
	r := newRig(t, agentSrc(""), nil, scheduled(s))
	busy := r.start(t, "draft", nil)
	r.dispatched(t, busy, "fr_x")
	done := r.start(t, "draft", nil)
	r.dispatched(t, done, "fr_y")
	r.h.Adopt(done+":draft:1", "fr_y")
	setState(t, r.st, r.live(t, done).ID, store.StateCompleted)
	for range tickBatch + 1 {
		r.start(t, "draft", nil)
	}
	reserved := r.start(t, "draft", nil)
	edit(t, r.st, r.live(t, reserved).ID, func(sr *store.StageRun) { sr.DispatchSeq = 1 })
	r.tick(t)
	if len(s.inputs) != 2 {
		t.Fatalf("%d calls", len(s.inputs))
	}
	first, second := s.inputs[0], s.inputs[1]
	if len(first.Working) != 1 || len(first.Holding) != 1 || len(first.Reserved) != 1 || len(first.Candidates) != tickBatch {
		t.Fatalf("first: %d working, %d holding, %d reserved, %d candidates",
			len(first.Working), len(first.Holding), len(first.Reserved), len(first.Candidates))
	}
	if !reflect.DeepEqual(first.Working, second.Working) || !reflect.DeepEqual(first.Holding, second.Holding) ||
		!reflect.DeepEqual(first.Reserved, second.Reserved) || !reflect.DeepEqual(first.Candidates, second.Candidates[:tickBatch]) {
		t.Errorf("the second call saw another input")
	}
}

// A stage run whose hold is released past its deadline times out in the
// pass that admitted it, and no turn starts.
func TestReleasedPastDeadline(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	id := r.start(t, "draft", nil)
	edit(t, r.st, r.live(t, id).ID, func(sr *store.StageRun) {
		sr.HeldSince, sr.DeadlineAt, sr.WaitReason = t0, t0.Add(-time.Second), "paused:provider:included"
	})
	r.advance(t, 10*time.Second)
	r.tick(t)
	if len(r.h.Calls()) != 0 || r.run(t, id).Status != store.RunFailed {
		t.Errorf("calls %q, run %+v", keys(r), r.run(t, id))
	}
	// It timed out before its dispatch was recorded.
	if sr := r.rows(t, id)[0]; sr.DispatchSeq != 0 || sr.TokenHash != "" {
		t.Errorf("dispatch recorded: %+v", sr)
	}
	if got := r.find(t, id, "timeout"); got != `submitted>failed engine  {"deadlineAt":`+msText(t0.Add(9*time.Second))+`,"exhausted":true,"next":"failed"}` {
		t.Errorf("timeout: %s", got)
	}
}

// Each reserved turn is read again just before it is sent: one whose
// stage run moved on, whose deadline passed, or whose dispatch was
// recorded again (another engine derived a new token for it), while an
// earlier turn of the pass was being started is not sent.
func TestSendRechecks(t *testing.T) {
	for _, c := range []string{"canceled", "past its deadline", "dispatched again"} {
		t.Run(c, func(t *testing.T) {
			r := newRig(t, agentSrc(""), nil)
			a := r.start(t, "draft", nil)
			r.advance(t, time.Millisecond)
			b := r.start(t, "draft", nil)
			edit(t, r.st, r.live(t, b).ID, func(sr *store.StageRun) { sr.DeadlineAt = t0.Add(time.Minute) })
			r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
				r.h.BeforeStart(nil)
				switch c {
				case "canceled":
					cancel(t, r.e, b, "test")
				case "past its deadline":
					r.advance(t, 2*time.Minute)
				default:
					edit(t, r.st, r.live(t, b).ID, func(sr *store.StageRun) { sr.DispatchSeq++ })
				}
				return nil
			})
			r.tick(t)
			if got := keys(r); !reflect.DeepEqual(got, []string{a + ":draft:1"}) {
				t.Errorf("calls %q", got)
			}
			switch c {
			case "canceled":
				if got := r.run(t, b).Status; got != store.RunCanceled {
					t.Errorf("b: %s", got)
				}
			case "past its deadline":
				r.find(t, b, "timeout")
				if got := r.run(t, b).Status; got != store.RunFailed {
					t.Errorf("b: %s", got)
				}
			default:
				if sr := r.live(t, b); sr.State != store.StateSubmitted || sr.DispatchSeq != 2 || sr.AdapterRunID != "" {
					t.Errorf("b: %+v", sr)
				}
			}
			noReports(t, r)
		})
	}
}

// The pass reads capacity only under the store's dispatch lock; one that
// cannot take it reserves nothing and is reported.
func TestAdmissionTakesTheLock(t *testing.T) {
	r, f := faultRig(t, agentSrc(""), nil)
	id := r.start(t, "draft", nil)
	f.set(func(f *faultStore) { f.lockErr = errStoreDown })
	r.tick(t)
	reportedOnce(t, r)
	if sr := r.live(t, id); sr.DispatchSeq != 0 || len(r.h.Calls()) != 0 {
		t.Errorf("reserved without the lock: %+v", sr)
	}
	f.set(func(f *faultStore) { f.lockErr = nil })
	r.tick(t)
	if len(r.h.Calls()) != 1 || f.locks != 1 || f.reserved != 1 {
		t.Errorf("calls %q, locks %d, listings under the lock %d", keys(r), f.locks, f.reserved)
	}
}

// A wait is decided under the dispatch lock but written after it is
// released. A row reserved since by another engine keeps its reservation:
// the wait, decided on the older row, is not written, whichever reason it
// has, and also when the reservation reuses the row's dispatch sequence.
func TestWaitLeavesANewerReservation(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		paused       bool
		// before is the row as the waiting pass read it, reserved the
		// row as the other engine's admission left it.
		before, reserved func(sr *store.StageRun)
	}{
		{
			name: "refused", reason: scheduler.LaneFull,
			before:   func(*store.StageRun) {},
			reserved: func(sr *store.StageRun) { sr.DispatchSeq = 1 },
		},
		{
			name: "paused", reason: "paused:provider:included", paused: true,
			before:   func(*store.StageRun) {},
			reserved: func(sr *store.StageRun) { sr.DispatchSeq = 1 },
		},
		{
			name: "the same sequence", reason: scheduler.WIPReason("drafter"),
			before: func(sr *store.StageRun) {
				sr.DispatchSeq, sr.WaitReason, sr.HeldSince = 1, "paused:provider:included", t0
			},
			reserved: func(sr *store.StageRun) { sr.WaitReason, sr.HeldSince = "", time.Time{} },
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, agentSrc(""), nil)
			id := r.live(t, r.start(t, "draft", nil)).ID
			edit(t, r.st, id, c.before)
			seen := readStageRun(t, r.st, id)
			edit(t, r.st, id, c.reserved)
			want := readStageRun(t, r.st, id)
			if err := r.e.commit(context.Background(), func(tc *txc) error { return tc.recordWait(seen, c.reason, c.paused) }); err != nil {
				t.Fatal(err)
			}
			if got := readStageRun(t, r.st, id); !reflect.DeepEqual(got, want) {
				t.Errorf("the reservation was written over: %+v", got)
			}
		})
	}
}

// A reservation a pause released, then refused when the pause ended, is
// no reservation: its wait reason says it waits, so it is checked like any
// other candidate and never sent into a session that is taken.
func TestRefusedAfterAPauseIsChecked(t *testing.T) {
	r := newRig(t, agentSrc("    session: project\n"), nil)
	project := map[string]any{"project": "p"}
	a := r.start(t, "draft", project)
	r.advance(t, time.Millisecond)
	b := r.start(t, "draft", project)
	// b was reserved, then a pause held it just before its call: its
	// dispatch is kept, and no turn is recorded. The pause has ended.
	edit(t, r.st, r.live(t, b).ID, func(sr *store.StageRun) {
		sr.DispatchSeq, sr.WaitReason, sr.HeldSince = 1, "paused:provider:included", t0
	})
	for tick := range 3 {
		r.tick(t)
		if got := keys(r); !reflect.DeepEqual(got, []string{a + ":draft:1"}) {
			t.Fatalf("tick %d: calls %q", tick, got)
		}
		if w := r.live(t, b); w.State != store.StateSubmitted || w.WaitReason != scheduler.WIPReason("drafter") {
			t.Fatalf("tick %d: b %+v", tick, w)
		}
	}
	finish(t, r, a, "fr_1")
	r.tick(t)
	if w := r.live(t, b); w.State != store.StateWorking || w.DispatchSeq != 1 {
		t.Errorf("b: %+v", w)
	}
}

// A limit written while engine A is inside the harness call of a
// reservation does not let engine B take that reservation's lane: A's
// lease is live, so B counts the reservation, leaves it alone, and refuses
// another run the limit does not hold.
func TestReservationInFlightKeepsItsLane(t *testing.T) {
	s := &reservedSpy{}
	r := newRig(t, agentSrc(""), nil)
	r.addPipeline(t, strings.Replace(agentSrc(""), "id: draft\n", "id: keyed\nproviders: { allow: [key-1] }\n", 1))
	lanes(r, 1)
	b := r.engine(t, r.h, scheduled(s))
	x := r.start(t, "draft", nil)
	r.advance(t, time.Millisecond)
	w := r.start(t, "keyed", nil)
	xID := r.live(t, x).ID
	var once atomic.Bool
	r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
		if !once.CompareAndSwap(false, true) {
			return nil
		}
		putLimit(t, r.st, store.Limit{Scope: "provider", Key: "included", PausedUntil: t0.Add(time.Hour), Reason: "limit", SetAt: t0})
		if err := b.Tick(context.Background()); err != nil {
			t.Error(err)
		}
		in := s.last()
		if got := slotIDs(in.Reserved); !reflect.DeepEqual(got, []string{xID}) {
			t.Errorf("B's reserved %q", got)
		}
		if sr := r.live(t, w); sr.WaitReason != scheduler.LaneFull {
			t.Errorf("w: %+v", sr)
		}
		return nil
	})
	r.tick(t)
	if got := keys(r); !reflect.DeepEqual(got, []string{x + ":draft:1"}) {
		t.Errorf("calls %q", got)
	}
	if sr := r.live(t, x); sr.State != store.StateWorking {
		t.Errorf("x: %+v", sr)
	}
	noReports(t, r)
}

// A limit is written while engine A is inside X's harness call, and
// engine B ticks twice meanwhile. A holds X's lease, so B neither sends X
// nor records the pause on it: X stays reserved, and B's second tick still
// counts it. At no moment are more turns live than the harness has lanes,
// or two live in one session: W, which the limit does not hold, waits.
func TestReservationResentWhileALimitIsWritten(t *testing.T) {
	for _, c := range []struct {
		name, session string
		lanes         int
		reason        string
	}{
		{name: "the lane", lanes: 1, reason: scheduler.LaneFull},
		{name: "the session", session: "    session: project\n", lanes: 2, reason: scheduler.WIPReason("drafter")},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, agentSrc(c.session), nil)
			r.addPipeline(t, strings.Replace(agentSrc(c.session), "id: draft\n", "id: keyed\nproviders: { allow: [key-1] }\n", 1))
			lanes(r, c.lanes)
			b := r.engine(t, r.h)
			project := map[string]any{"project": "p"}
			x := r.start(t, "draft", project)
			r.advance(t, time.Millisecond)
			w := r.start(t, "keyed", project)
			var once atomic.Bool
			r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
				if !once.CompareAndSwap(false, true) {
					return nil
				}
				putLimit(t, r.st, store.Limit{Scope: "provider", Key: "included", PausedUntil: t0.Add(time.Hour), Reason: "limit", SetAt: t0})
				for range 2 {
					if err := b.Tick(context.Background()); err != nil {
						t.Error(err)
					}
				}
				if sr := r.live(t, x); !reservation(sr) {
					t.Errorf("x released while its turn starts: %+v", sr)
				}
				return nil
			})
			r.tick(t)
			turns, sessions := map[string]bool{}, map[string]string{}
			for _, call := range r.h.Calls() {
				turns[call.IdempotencyKey] = true
				if k, ok := sessions[call.SessionKey]; ok && k != call.IdempotencyKey {
					t.Errorf("two turns in session %s: %s and %s", call.SessionKey, k, call.IdempotencyKey)
				}
				sessions[call.SessionKey] = call.IdempotencyKey
			}
			if len(turns) > c.lanes {
				t.Errorf("%d turns live on %d lanes: %q", len(turns), c.lanes, keys(r))
			}
			if got := keys(r); !reflect.DeepEqual(got, []string{x + ":draft:1"}) {
				t.Errorf("calls %q", got)
			}
			if sr := r.live(t, x); sr.State != store.StateWorking {
				t.Errorf("x: %+v", sr)
			}
			if sr := r.live(t, w); sr.State != store.StateSubmitted || sr.WaitReason != c.reason {
				t.Errorf("w: %+v", sr)
			}
			noReports(t, r)
		})
	}
}

// A reservation this engine's pass made is released by its recheck: a
// limit written while the pass starts an earlier turn records the pause on
// the later one, which then waits like any candidate the pause holds and
// goes out under the same turn key once the pause ends.
func TestPausedReservationReleasedByItsMaker(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	lanes(r, 2)
	a := r.start(t, "draft", nil)
	r.advance(t, time.Millisecond)
	b := r.start(t, "draft", nil)
	r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
		r.h.BeforeStart(nil)
		putLimit(t, r.st, store.Limit{Scope: "provider", Key: "included", PausedUntil: t0.Add(time.Hour), Reason: "limit", SetAt: t0})
		return nil
	})
	r.tick(t)
	if got := keys(r); !reflect.DeepEqual(got, []string{a + ":draft:1"}) {
		t.Errorf("calls %q", got)
	}
	if w := r.live(t, b); reservation(w) || w.WaitReason != "paused:provider:included" || w.HeldSince.IsZero() || w.DispatchSeq != 1 ||
		!w.ReservedUntil.IsZero() {
		t.Errorf("b: %+v", w)
	}
	r.tick(t)
	if got := keys(r); len(got) != 1 {
		t.Errorf("calls %q", got)
	}
	r.advance(t, time.Hour)
	r.tick(t)
	if got := keys(r); !reflect.DeepEqual(got, []string{a + ":draft:1", b + ":draft:1"}) || r.live(t, b).State != store.StateWorking {
		t.Errorf("calls %q, b %+v", got, r.live(t, b))
	}
}

// A scheduler that refuses a reservation gets no wait written on it and
// it is not sent: it stays reserved and keeps counting. A refused
// candidate that is no reservation records its wait.
func TestRefusedReservationKept(t *testing.T) {
	s := &recordingScheduler{refuse: func(Candidate) string { return "no" }}
	r := newRig(t, agentSrc(""), nil, scheduled(s))
	a := r.start(t, "draft", nil)
	id := r.live(t, a).ID
	edit(t, r.st, id, func(sr *store.StageRun) { sr.DispatchSeq = 1 })
	r.advance(t, time.Millisecond)
	b := r.start(t, "draft", nil)
	for tick := range 2 {
		r.tick(t)
		if got := slotIDs(s.last().Reserved); !reflect.DeepEqual(got, []string{id}) {
			t.Errorf("tick %d: reserved %q", tick, got)
		}
		if sr := r.live(t, a); !reservation(sr) || sr.DispatchSeq != 1 {
			t.Errorf("tick %d: a %+v", tick, sr)
		}
		if w := r.live(t, b); w.WaitReason != "no" {
			t.Errorf("tick %d: b %+v", tick, w)
		}
		if len(r.h.Calls()) != 0 {
			t.Errorf("tick %d: calls %q", tick, keys(r))
		}
	}
}

// The pass pages on only while its new admissions leave a lane free, and
// a reservation takes no new lane: it is resent, it is counted, and the
// lanes it holds are not free. Page one holds a reservation in a project
// session and a full page of runs refused on that session; page two holds
// a run in another session.
func TestPagingCountsReservations(t *testing.T) {
	for _, c := range []struct {
		name  string
		lanes int
		// pages is how many pages the pass lists; sent whether page
		// two's run is started.
		pages int
		sent  bool
	}{
		{name: "a lane free", lanes: 2, pages: 2, sent: true},
		{name: "every lane reserved", lanes: 1, pages: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, f := faultRig(t, agentSrc("    session: project\n"), nil)
			lanes(r, c.lanes)
			p := map[string]any{"project": "p"}
			reserved := r.start(t, "draft", p)
			edit(t, r.st, r.live(t, reserved).ID, func(sr *store.StageRun) { sr.DispatchSeq = 1 })
			for range tickBatch - 1 {
				r.start(t, "draft", p)
			}
			next := r.start(t, "draft", map[string]any{"project": "q"})
			r.tick(t)
			want := []string{reserved + ":draft:1"}
			if c.sent {
				want = append(want, next+":draft:1")
			}
			if got := keys(r); !reflect.DeepEqual(got, want) {
				t.Errorf("calls %q, want %q", got, want)
			}
			if f.pages != c.pages {
				t.Errorf("%d pages listed, want %d", f.pages, c.pages)
			}
			if w := r.live(t, next); !c.sent && w.WaitReason != "" {
				t.Errorf("next: %+v", w)
			}
		})
	}
}
