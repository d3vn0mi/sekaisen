package engine

import (
	"cmp"
	"slices"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/limits"
	"github.com/d3vn0mi/sekaisen/store"
)

// What happens to an attempt once the engine has classified how it ended.
// Each function runs inside the caller's transaction, moves the stage run by
// compare-and-set against the row it is given and writes exactly one
// transition named after the ending.

// attemptPolicy is how a failed attempt of a stage goes on: its retries,
// then where it exhausts to.
type attemptPolicy struct {
	retry       format.RetryPolicy
	onExhausted *string
}

// policyOf is the attempt policy of any stage: its own for agents and
// actions, no retry for the others.
func policyOf(stage format.Stage) attemptPolicy {
	switch s := stage.(type) {
	case *format.AgentStage:
		return attemptPolicy{retry: s.Retry, onExhausted: s.OnExhausted}
	case *format.ActionStage:
		return attemptPolicy{retry: s.Retry, onExhausted: s.OnExhausted}
	}
	return attemptPolicy{}
}

// exhaustedTarget is where the stage stageID goes once its retries are
// used up: its on_exhausted, else the supervisor when the stage defaults to
// it, else the definition's first failed end, if it has one.
func exhaustedTarget(def *format.Definition, stageID string, p attemptPolicy) (string, bool) {
	if p.onExhausted != nil {
		return *p.onExhausted, true
	}
	if format.DefaultsToSupervisor(def, stageID) {
		return format.TargetSupervisor, true
	}
	return format.FailedEnd(def)
}

// canRetry reports whether ending may retry the attempt sr once more. An
// attempt that ended without an ending (the stage itself is wrong) never
// retries.
func canRetry(p attemptPolicy, sr store.StageRun, ending store.Ending) bool {
	return ending != "" &&
		slices.Contains(p.retry.On, format.RetryEnding(ending)) &&
		sr.RetryIndex < p.retry.Max
}

// endAttempt ends the attempt sr failed with ending, then either submits a
// retry (a new row in the same visit) or takes the stage's exhaustion edge.
// sr is the row as read in this transaction, with whatever else the caller
// changed on it. The transition is named event, or after the ending when
// event is empty; an attempt without an ending must name its event. detail
// is the transition's detail before the retry or exhaustion is added.
func (rc *runc) endAttempt(sr store.StageRun, p attemptPolicy, ending store.Ending, event string, detail *format.Object) error {
	from := sr.State
	if err := rc.leaveWaiting(from); err != nil {
		return err
	}
	if ending != "" {
		sr.Ending = ending
	}
	sr.EndedAt = rc.now
	sr.DispatchedAt = time.Time{}
	sr.WaitReason = ""
	sr.WakeAt = time.Time{}
	if err := rc.move(&sr, store.StateFailed); err != nil {
		return err
	}
	actor := rc.actorName()
	if event == "" {
		event = string(ending)
	}
	done := stageTransition(sr, from, store.StateFailed, event, actor)
	d := withDetail(detail)
	if canRetry(p, sr, ending) {
		attempts, err := rc.tx.MaxAttempt(rc.ctx, sr.RunID, sr.Stage)
		if err != nil {
			return err
		}
		d.Set("retry", object("attempt", float64(attempts+1)))
		if err := rc.appendTransition(done, d); err != nil {
			return err
		}
		_, err = rc.submit(sr.Stage, sr.Visit, sr.RetryIndex+1, actor)
		return err
	}
	target, ok := exhaustedTarget(rc.pin.def, sr.Stage, p)
	h := hop{to: target, ok: ok}
	if ok {
		// An attempt that ended without an ending hands off under its event.
		recorded := cmp.Or(string(ending), event)
		var err error
		if h, err = rc.resolve(sr, target, &recorded, nil); err != nil {
			return err
		}
	}
	d.Set("exhausted", true)
	h.setNext(d)
	if err := rc.appendTransition(done, d); err != nil {
		return err
	}
	if !h.ok {
		return rc.failRun("exhausted_no_failed_end", actor, object("stage", sr.Stage))
	}
	return rc.enter(h.to, actor)
}

// continueAttempt sends the attempt sr back for a continuation turn in the
// same session.
func (rc *runc) continueAttempt(sr store.StageRun, detail *format.Object) error {
	from := sr.State
	sr.DispatchedAt = time.Time{}
	if err := rc.move(&sr, store.StateSubmitted); err != nil {
		return err
	}
	return rc.appendTransition(stageTransition(sr, from, store.StateSubmitted, "continue", rc.actorName()), withDetail(detail))
}

// pause is a limit to write, and to hold an attempt on.
type pause struct {
	scope, key string
	until      time.Time
	reason     string
}

// pauseAttempt writes p and sends the attempt sr back to wait for it; a
// pause never costs a retry. A turn that did no usable work (refused, or
// ended without a fresh note) is not counted, and the deadline starts again
// with the next turn. A turn that left a fresh note keeps its count
// (keepTurn), and the attempt continues from the note once released; its
// deadline moves by the time it is held.
func (rc *runc) pauseAttempt(sr store.StageRun, p pause, keepTurn bool, detail *format.Object) error {
	if err := rc.tx.PutLimit(rc.ctx, store.Limit{
		Scope: p.scope, Key: p.key, PausedUntil: p.until, Reason: p.reason, SetAt: rc.now,
	}); err != nil {
		return err
	}
	from := sr.State
	sr.WaitReason = limits.PausedReason(p.scope, p.key)
	sr.HeldSince = rc.now
	sr.DispatchedAt = time.Time{}
	if !keepTurn {
		sr.TurnsUsed = max(0, sr.TurnsUsed-1)
		sr.DeadlineAt = time.Time{}
	}
	if err := rc.move(&sr, store.StateSubmitted); err != nil {
		return err
	}
	d := withDetail(detail)
	d.Set(p.scope, p.key)
	d.Set("until", millis(p.until))
	return rc.appendTransition(stageTransition(sr, from, store.StateSubmitted, "usage_limited", rc.actorName()), d)
}

// stageTransition is a transition of the stage run sr from one state to
// another; its run, time and detail are added when it is appended.
func stageTransition(sr store.StageRun, from, to store.StageRunState, event, actor string) store.Transition {
	return store.Transition{
		RunID: sr.RunID, StageRunID: sr.ID, From: string(from), To: string(to), Event: event, Actor: actor,
	}
}

// withDetail is a new detail object holding the keys of detail, in order.
func withDetail(detail *format.Object) *format.Object {
	d := format.NewObject()
	if detail != nil {
		for k, v := range detail.All() {
			d.Set(k, v)
		}
	}
	return d
}

// millis is a time as a detail holds it: milliseconds since the epoch, as
// the reference's times are, or null for no time.
func millis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return float64(t.UnixMilli())
}
