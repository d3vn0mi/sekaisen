package engine

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
)

// usageNow is 2026-11-22T12:00:00Z, a Sunday.
var usageNow = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

func at(t *testing.T, iso string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// usageRig is a rig at usageNow whose harness reports the subscription
// provider "included", over loopSrc("loop", providers, draft).
func usageRig(t *testing.T, providers, draft string) *rig {
	t.Helper()
	r := newRig(t, loopSrc("loop", providers, draft), nil)
	r.clock.Set(usageNow)
	r.h.SetCapabilities(capsWith("included"))
	return r
}

// capsWith is the fake harness's default capabilities with the
// subscription provider given.
func capsWith(subscription string) adapter.Capabilities {
	c := fakeharness.DefaultCapabilities()
	c.SubscriptionProvider = subscription
	return c
}

// limitsNow are the limits live at the rig's time.
func limitsNow(t *testing.T, r *rig) []store.Limit {
	t.Helper()
	var out []store.Limit
	if err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		out, err = tx.Limits(ctx, instant(r.clock.Now()))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func (r *rig) set(_ *testing.T, v time.Time) { r.clock.Set(v) }

// startedOn starts a run of pipeline and ticks, so its first turn is
// dispatched when it can be; it returns the run and its live stage run.
func (r *rig) startedOn(t *testing.T, pipeline string) (string, store.StageRun) {
	t.Helper()
	id := r.start(t, pipeline, nil)
	r.tick(t)
	return id, r.live(t, id)
}

func refused(text string, rt *adapter.Runtime) adapter.RunOutcome {
	return adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError, Error: text, Runtime: rt}
}

func okOn(provider string) adapter.RunOutcome {
	return adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK, Runtime: &adapter.Runtime{Provider: provider, Model: "m"}}
}

// A pause is scoped by provider or by policy: a pipeline is held only by a
// pause on a provider it may run on, or on its own policy.
func TestPauseScope(t *testing.T) {
	t.Run("a degraded turn pauses its policy and never a fleet pipeline", func(t *testing.T) {
		r := usageRig(t, "", "")
		r.addPipeline(t, loopSrc("sub", "subscription", ""))
		r.addPipeline(t, loopSrc("fleet", "fleet", ""))
		r.addPipeline(t, loopSrc("same-set", "{ allow: [included] }", ""))
		r.addPipeline(t, loopSrc("other-set", "{ allow: [key-1] }", ""))
		sub, live := r.startedOn(t, "sub")
		completed(t, r, sub, "drafted")
		r.h.SetOutcome(live.AdapterRunID, okOn("metered-key"))
		r.tick(t)
		if lims := limitsNow(t, r); len(lims) != 1 || lims[0].Scope != "policy" || lims[0].Key != "included" {
			t.Fatalf("limits %+v", lims)
		}
		for _, p := range []string{"fleet", "other-set"} {
			if _, live := r.startedOn(t, p); live.State != store.StateWorking {
				t.Errorf("%s: %+v", p, live)
			}
		}
		for _, p := range []string{"sub", "same-set"} {
			if _, live := r.startedOn(t, p); live.State != store.StateSubmitted || live.WaitReason != "paused:policy:included" {
				t.Errorf("%s: %+v", p, live)
			}
		}
	})

	t.Run("a refusal holds every fleet pipeline and the policies that allow its provider", func(t *testing.T) {
		r := usageRig(t, "", "")
		r.addPipeline(t, loopSrc("fleet-a", "fleet", ""))
		r.addPipeline(t, loopSrc("fleet-b", "fleet", ""))
		r.addPipeline(t, loopSrc("sub", "subscription", ""))
		r.addPipeline(t, loopSrc("key-2-only", "{ allow: [key-2] }", ""))
		_, live := r.startedOn(t, "fleet-a")
		r.h.SetOutcome(live.AdapterRunID, refused("You've hit your usage limit · resets 6pm", &adapter.Runtime{Provider: "key-2", Model: "m"}))
		r.tick(t)
		if lims := limitsNow(t, r); len(lims) != 1 || lims[0].Scope != "provider" || lims[0].Key != "key-2" {
			t.Fatalf("limits %+v", lims)
		}
		for _, p := range []string{"fleet-b", "key-2-only"} {
			if _, live := r.startedOn(t, p); live.State != store.StateSubmitted || live.WaitReason != "paused:provider:key-2" {
				t.Errorf("%s: %+v", p, live)
			}
		}
		if _, live := r.startedOn(t, "sub"); live.State != store.StateWorking {
			t.Errorf("sub: %+v", live)
		}
	})

	t.Run("a scheduler's reason never holds a row behind a provider outside its set", func(t *testing.T) {
		reason := "paused:provider:key-2"
		s := &recordingScheduler{refuse: func(Candidate) string { return reason }}
		r := newRig(t, loopSrc("loop", "{ allow: [key-1] }", ""), nil, scheduled(s))
		r.clock.Set(usageNow)
		r.h.SetCapabilities(capsWith("included"))
		putLimit(t, r.st, store.Limit{Scope: "provider", Key: "key-2", PausedUntil: usageNow.Add(5 * time.Hour), Reason: "limit", SetAt: usageNow})
		id, waits := r.startedOn(t, "loop")
		if waits.State != store.StateSubmitted || waits.WaitReason != reason || !waits.HeldSince.IsZero() {
			t.Fatalf("waits: %+v", waits)
		}
		reason = ""
		r.advance(t, time.Second)
		r.tick(t)
		if live := r.live(t, id); live.State != store.StateWorking || live.WaitReason != "" || !live.HeldSince.IsZero() || len(r.h.Calls()) != 1 {
			t.Errorf("admitted: %+v, %d calls", live, len(r.h.Calls()))
		}
	})

	t.Run("a subscription turn on the subscription provider pauses nothing", func(t *testing.T) {
		r := usageRig(t, "subscription", "")
		r.startedOn(t, "loop")
		r.h.SetOutcome("fr_1", okOn("included"))
		r.tick(t)
		if lims := limitsNow(t, r); len(lims) != 0 {
			t.Errorf("limits %+v", lims)
		}
	})

	t.Run("a refusal with no provider anywhere pauses the default provider", func(t *testing.T) {
		r := usageRig(t, "", "")
		r.h.SetCapabilities(capsWith(""))
		r.startedOn(t, "loop")
		r.h.SetOutcome("fr_1", refused("You've hit your limit · resets 7pm", nil))
		r.tick(t)
		if lims := limitsNow(t, r); len(lims) != 1 || lims[0].Key != "default" || !lims[0].PausedUntil.Equal(at(t, "2026-11-22T19:00:00Z")) {
			t.Errorf("limits %+v", lims)
		}
	})

	t.Run("a subscription pipeline's degraded result stands and later dispatches wait", func(t *testing.T) {
		r := usageRig(t, "subscription", "")
		id, _ := r.startedOn(t, "loop")
		completed(t, r, id, "drafted")
		r.h.SetOutcome("fr_1", okOn("metered-key"))
		r.tick(t)
		if draft := r.rows(t, id)[0]; draft.State != store.StateCompleted || draft.Runtime == nil || draft.Runtime.Provider != "metered-key" {
			t.Errorf("draft: %+v", draft)
		}
		lims := limitsNow(t, r)
		if len(lims) != 1 || lims[0].Scope != "policy" || lims[0].Key != "included" || !lims[0].PausedUntil.Equal(usageNow.Add(time.Hour)) ||
			lims[0].Reason != "a turn ran on metered-key, outside the pipeline's providers" {
			t.Fatalf("limits %+v", lims)
		}
		if got := detailOf(t, r, id, "turn_ended"); got != `{"adapterRunId":"fr_1","ending":"ok","provider":"metered-key","model":"m","degraded":true,"paused":"policy:included"}` {
			t.Errorf("turn_ended %s", got)
		}
		next, live := r.startedOn(t, "loop")
		if live.State != store.StateSubmitted || live.WaitReason != "paused:policy:included" || len(r.h.Calls()) != 1 {
			t.Errorf("next: %+v", live)
		}
		r.advance(t, time.Hour)
		r.tick(t)
		if live := r.live(t, next); live.State != store.StateWorking || live.WaitReason != "" || !live.HeldSince.IsZero() {
			t.Errorf("released: %+v", live)
		}
	})
}

// A pause is never shortened, spends no retry and no turn, and the held
// attempt's deadline restarts with its next turn or moves by the time held.
func TestPauseKeepsBudget(t *testing.T) {
	t.Run("a refused turn costs no retry and no turn", func(t *testing.T) {
		r := usageRig(t, "", "")
		id, _ := r.startedOn(t, "loop")
		tok := tokenIn(t, r.h.Calls()[0].Message)
		reset := at(t, "2026-11-22T18:00:00Z")
		r.h.SetOutcome("fr_1", refused("You've hit your weekly limit · resets 2026-11-22T18:00:00Z", &adapter.Runtime{Provider: "included", Model: "m1"}))
		r.tick(t)
		rows := r.rows(t, id)
		if row := rows[0]; len(rows) != 1 || row.Attempt != 1 || row.RetryIndex != 0 || row.State != store.StateSubmitted ||
			row.WaitReason != "paused:provider:included" || row.Runtime == nil || *row.Runtime != (store.Runtime{Provider: "included", Model: "m1"}) ||
			row.TurnsUsed != 0 || !row.DeadlineAt.IsZero() || row.Ending != "" || !row.HeldSince.Equal(usageNow) {
			t.Fatalf("rows: %+v", rows)
		}
		want := []store.Limit{{Scope: "provider", Key: "included", PausedUntil: reset,
			Reason: "You've hit your weekly limit · resets 2026-11-22T18:00:00Z", SetAt: usageNow}}
		if got := limitsNow(t, r); !reflect.DeepEqual(got, want) {
			t.Errorf("limits %+v", got)
		}
		if got := r.find(t, id, "usage_limited"); got != `working>submitted engine  {"adapterRunId":"fr_1","ending":"error",`+
			`"error":"You've hit your weekly limit · resets 2026-11-22T18:00:00Z","provider":"included","model":"m1","until":1795370400000}` {
			t.Errorf("usage_limited: %s", got)
		}
		r.set(t, reset.Add(-time.Second))
		r.tick(t)
		if n := len(r.h.Calls()); n != 1 {
			t.Fatalf("%d calls while held", n)
		}
		r.set(t, reset)
		r.tick(t)
		calls := r.h.Calls()
		if len(calls) != 2 || calls[1].IdempotencyKey != id+":draft:1:2" || tokenIn(t, calls[1].Message) != tok ||
			!strings.Contains(calls[1].Message, "Draft") {
			t.Fatalf("resent: %+v", calls)
		}
		row := r.live(t, id)
		if row.State != store.StateWorking || row.Attempt != 1 || row.RetryIndex != 0 || row.DispatchSeq != 2 || row.TurnsUsed != 1 ||
			row.WaitReason != "" || !row.DeadlineAt.Equal(reset.Add(30*time.Minute)) {
			t.Errorf("row: %+v", row)
		}
	})

	t.Run("an unreadable reset pauses one hour", func(t *testing.T) {
		r := usageRig(t, "", "")
		id, _ := r.startedOn(t, "loop")
		r.h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingKilled, Error: "You've hit your session limit"})
		r.tick(t)
		if lims := limitsNow(t, r); len(lims) != 1 || lims[0].Key != "included" || !lims[0].PausedUntil.Equal(usageNow.Add(time.Hour)) {
			t.Errorf("limits %+v", lims)
		}
		if live := r.live(t, id); live.WaitReason != "paused:provider:included" {
			t.Errorf("live: %+v", live)
		}
	})

	t.Run("a pause is never shortened", func(t *testing.T) {
		r := usageRig(t, "", "")
		a, _ := r.startedOn(t, "loop")
		b, _ := r.startedOn(t, "loop")
		late := at(t, "2026-11-22T18:00:00Z")
		r.h.SetOutcome("fr_1", refused("You've hit your limit · resets 2026-11-22T18:00:00Z", nil))
		r.h.SetOutcome("fr_2", refused("You've hit your limit · resets 2026-11-22T14:00:00Z", nil))
		r.tick(t)
		if lims := limitsNow(t, r); len(lims) != 1 || !lims[0].PausedUntil.Equal(late) {
			t.Fatalf("limits %+v", lims)
		}
		if got := detailOf(t, r, b, "usage_limited"); !strings.HasSuffix(got, `"provider":"included","until":1795356000000}`) {
			t.Errorf("b: %s", got)
		}
		r.set(t, at(t, "2026-11-22T14:00:00Z"))
		r.tick(t)
		for _, id := range []string{a, b} {
			if live := r.live(t, id); live.State != store.StateSubmitted {
				t.Errorf("%s released early: %+v", id, live)
			}
		}
	})

	t.Run("a continuation held by another run's refusal does not time out", func(t *testing.T) {
		r := usageRig(t, "", "")
		r.addPipeline(t, loopSrc("fleet-a", "fleet", ""))
		r.addPipeline(t, loopSrc("fleet-b", "fleet", "    turns: { max: 2 }\n"))
		_, la := r.startedOn(t, "fleet-a")
		b, lb := r.startedOn(t, "fleet-b")
		if !lb.DeadlineAt.Equal(usageNow.Add(30 * time.Minute)) {
			t.Fatalf("deadline %v", lb.DeadlineAt)
		}
		noted(t, r, b, "part one")
		r.h.SetOutcome(la.AdapterRunID, refused("You've hit your limit · resets 2026-11-22T14:00:00Z", nil))
		r.h.SetOutcome(lb.AdapterRunID, ok)
		r.tick(t)
		if live := r.live(t, b); live.State != store.StateSubmitted || live.WaitReason != "paused:provider:included" ||
			!live.HeldSince.Equal(usageNow) {
			t.Fatalf("held: %+v", live)
		}
		r.set(t, usageNow.Add(time.Hour))
		r.tick(t)
		if live := r.live(t, b); live.State != store.StateSubmitted || count(r.events(t, b), "timeout") != 0 {
			t.Errorf("held past its deadline: %+v", live)
		}
		r.set(t, usageNow.Add(2*time.Hour))
		r.tick(t)
		if live := r.live(t, b); live.State != store.StateWorking || !live.HeldSince.IsZero() ||
			!live.DeadlineAt.Equal(usageNow.Add(30*time.Minute+2*time.Hour)) || count(r.events(t, b), "timeout") != 0 {
			t.Errorf("released: %+v", live)
		}
	})

	t.Run("a held subscription continuation keeps its remaining budget", func(t *testing.T) {
		r := usageRig(t, "subscription", "    turns: { max: 2 }\n")
		id, _ := r.startedOn(t, "loop")
		noted(t, r, id, "outline")
		r.advance(t, 10*time.Minute)
		r.h.SetOutcome("fr_1", okOn("metered-key"))
		r.tick(t)
		if live := r.live(t, id); live.State != store.StateSubmitted || live.TurnsUsed != 1 ||
			!live.HeldSince.Equal(usageNow.Add(10*time.Minute)) || !live.DeadlineAt.Equal(usageNow.Add(30*time.Minute)) {
			t.Fatalf("held: %+v", live)
		}
		if got := detailOf(t, r, id, "usage_limited"); got != `{"adapterRunId":"fr_1","ending":"ok","provider":"metered-key","model":"m","degraded":true,"policy":"included","until":1795353000000}` {
			t.Errorf("usage_limited %s", got)
		}
		r.set(t, usageNow.Add(40*time.Minute))
		r.tick(t)
		if live := r.live(t, id); live.State != store.StateSubmitted {
			t.Fatalf("released early: %+v", live)
		}
		// The policy pause ends an hour after it began.
		r.set(t, usageNow.Add(70*time.Minute))
		r.tick(t)
		calls := r.h.Calls()
		if live := r.live(t, id); live.State != store.StateWorking || live.TurnsUsed != 2 ||
			!live.DeadlineAt.Equal(usageNow.Add(90*time.Minute)) || count(r.events(t, id), "timeout") != 0 {
			t.Errorf("released: %+v", live)
		}
		if len(calls) != 2 || calls[1].IdempotencyKey != id+":draft:1:2" || !strings.Contains(calls[1].Message, "outline") ||
			tokenIn(t, calls[1].Message) != tokenIn(t, calls[0].Message) {
			t.Errorf("continuation: %+v", calls)
		}
	})

	t.Run("an allow list pauses its policy on a turn outside it, without a retry", func(t *testing.T) {
		r := usageRig(t, "{ allow: [key-1, included, key-1] }", "")
		id, _ := r.startedOn(t, "loop")
		r.h.SetOutcome("fr_1", okOn("key-1"))
		r.tick(t)
		if lims := limitsNow(t, r); len(lims) != 0 {
			t.Fatalf("limits %+v", lims)
		}
		// The no_result retry lands on a provider outside the list without
		// completing: usage_limited, so the last retry is not spent.
		r.h.SetOutcome("fr_2", okOn("key-2"))
		r.tick(t)
		if lims := limitsNow(t, r); len(lims) != 1 || lims[0].Scope != "policy" || lims[0].Key != "included,key-1" ||
			!lims[0].PausedUntil.Equal(usageNow.Add(time.Hour)) {
			t.Fatalf("limits %+v", lims)
		}
		rows := r.rows(t, id)
		if len(rows) != 2 || rows[1].State != store.StateSubmitted || rows[1].RetryIndex != 1 ||
			rows[1].WaitReason != "paused:policy:included,key-1" || rows[1].TurnsUsed != 0 || r.run(t, id).Status != store.RunWorking {
			t.Errorf("rows: %+v", rows)
		}
		if got := detailOf(t, r, id, "usage_limited"); got != `{"adapterRunId":"fr_2","ending":"ok","provider":"key-2","model":"m","degraded":true,"policy":"included,key-1","until":1795352400000}` {
			t.Errorf("usage_limited %s", got)
		}
	})
}
