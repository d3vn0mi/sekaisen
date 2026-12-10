package engine

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/store"
)

// Gates, each function the body of one transaction. An operator gate moves
// its stage run to input_required and the run with it; a poll gate's stage
// run is working while the tick polls its fact, and the run stays working.
// The gate row holds what the wait needs across restarts: the prompt, the
// outcomes, the next reminder and poll, and who resolved it.
//
// The timeout counts from when the gate was entered. With on_timeout.next
// the gate takes that edge once it passes; otherwise the first reminder is
// due when it passes and the next ones every remind after.

// maxPollBackoff is the longest a poll waits after its fact keeps failing,
// as a multiple of every.
const maxPollBackoff = 8

// stepGate runs one due gate: it opens it on first sight, then takes its
// timeout edge, sends a reminder, or returns the fact to poll.
func (rc *runc) stepGate(has lookup, sr store.StageRun, stage *format.GateStage) (*hostCall, error) {
	if sr.State == store.StateSubmitted {
		if stage.Poll != nil && !has(factCall, stage.Poll.Fact) {
			return nil, rc.rejectStageRun(sr, "fact "+stage.Poll.Fact+" is not registered")
		}
		if err := rc.openGate(&sr, stage); err != nil {
			return nil, err
		}
	}
	gate, ok, err := rc.tx.Gate(rc.ctx, sr.ID)
	if err != nil {
		return nil, err
	}
	if !ok || gate.ResolvedBy != "" {
		if sr.WakeAt.IsZero() {
			return nil, nil
		}
		sr.WakeAt = time.Time{}
		return nil, rc.update(&sr)
	}
	timeoutAt := timeoutOf(sr, stage)
	if stage.OnTimeout.Next != "" && !rc.now.Before(timeoutAt) {
		return nil, rc.timeOutGate(sr, gate, stage.OnTimeout.Next, timeoutAt)
	}
	if !gate.RemindAt.IsZero() && !rc.now.Before(gate.RemindAt) {
		if gate, err = rc.remind(&sr, gate, stage); err != nil {
			return nil, err
		}
	}
	if stage.Poll != nil && !gate.PollAt.IsZero() && !rc.now.Before(gate.PollAt) {
		if !has(factCall, stage.Poll.Fact) {
			// The gate opened under a registry that had the fact, as before a
			// restart with another registry. It has run, so it cannot be
			// rejected: it fails as a turn error, then retries or exhausts.
			return nil, rc.endAttempt(sr, policyOf(stage), store.EndingTurnError, "",
				object(string(factCall), stage.Poll.Fact, "error", errNotRegistered.Error()))
		}
		return rc.prepare(has, sr, factCall, stage.Poll.Fact, false)
	}
	return nil, rc.reschedule(&sr, gate, stage)
}

// openGate opens the gate of sr: the gate row, the stage run working (a
// poll gate) or input_required with its run (an operator gate), and, for
// an operator gate entered before its timeout, GateOpened. sr is left as
// written.
func (rc *runc) openGate(sr *store.StageRun, stage *format.GateStage) error {
	operator := stage.Poll == nil
	to := store.StateWorking
	if operator {
		to = store.StateInputRequired
	}
	timeoutAt := timeoutOf(*sr, stage)
	gate := store.Gate{StageRunID: sr.ID, Kind: "poll", Outcomes: stage.Outcomes.Keys()}
	if operator {
		gate.Kind, gate.WaitingOn = "operator", "operator"
	} else {
		gate.WaitingOn, gate.PollAt = "fact:"+stage.Poll.Fact, rc.now
	}
	if stage.OnTimeout.Next == "" {
		gate.RemindAt = timeoutAt
	}
	if stage.Prompt != nil {
		data, err := rc.textData(&stage.Outcomes)
		if err != nil {
			return err
		}
		prompt, err := brief.RenderText(*stage.Prompt, data)
		if err != nil {
			return err
		}
		gate.Prompt = &prompt
	}
	from := sr.State
	sr.StartedAt = rc.now
	sr.DeadlineAt = timeoutAt
	sr.WakeAt = nextWake(gate, stage, timeoutAt)
	if err := rc.move(sr, to); err != nil {
		return err
	}
	if err := rc.tx.PutGate(rc.ctx, gate); err != nil {
		return err
	}
	if err := rc.appendTransition(stageTransition(*sr, from, to, "gate_opened", engineActor),
		object("kind", gate.Kind, "timeoutAt", millis(timeoutAt))); err != nil {
		return err
	}
	if !operator {
		return nil
	}
	if err := rc.withRunStatus(store.RunInputRequired); err != nil {
		return err
	}
	// A gate first seen at or past its timeout is not announced here: it
	// takes its timeout edge, or its first reminder announces it, in the
	// same transaction.
	if rc.now.Before(timeoutAt) {
		rc.emit(GateOpened{
			RunID: sr.RunID, StageRunID: sr.ID, Stage: sr.Stage, Prompt: gate.Prompt, Outcomes: outcomesOf(gate),
		})
	}
	return nil
}

// timeOutGate ends a gate whose timeout passed and takes its next edge,
// which may hand the run off to the supervisor.
func (rc *runc) timeOutGate(sr store.StageRun, gate store.Gate, next string, timeoutAt time.Time) error {
	from := sr.State
	sr.Ending = store.EndingTimeout
	sr.EndedAt = rc.now
	sr.WakeAt = time.Time{}
	if err := rc.move(&sr, store.StateFailed); err != nil {
		return err
	}
	gate.ResolvedBy, gate.ResolvedAt, gate.PollAt = "timeout", rc.now, time.Time{}
	if err := rc.tx.PutGate(rc.ctx, gate); err != nil {
		return err
	}
	if err := rc.withRunStatus(store.RunWorking); err != nil {
		return err
	}
	ending := string(store.EndingTimeout)
	h, err := rc.resolve(sr, next, &ending, nil)
	if err != nil {
		return err
	}
	d := object("timeoutAt", millis(timeoutAt))
	h.setNext(d)
	if err := rc.appendTransition(stageTransition(sr, from, store.StateFailed, "gate_timeout", engineActor), d); err != nil {
		return err
	}
	if !h.ok {
		return rc.failRun("exhausted_no_failed_end", engineActor, object("stage", sr.Stage))
	}
	return rc.enter(h.to, engineActor)
}

// remind writes a gate_reminder transition and schedules the next one. An
// operator gate also emits GateReminder, numbered from 1 by counting the
// stage run's reminders in the log; its GateOpened came only on entry. A
// poll gate has nobody to remind, so the transition is the whole reminder.
// The stage run is written by compare-and-set too, so the gate row and the
// reminder stand only while it is as the body read it: a Cancel that
// resolved the gate meanwhile wins.
func (rc *runc) remind(sr *store.StageRun, gate store.Gate, stage *format.GateStage) (store.Gate, error) {
	every := stage.OnTimeout.Remind
	if every == 0 {
		every = stage.Timeout
	}
	gate.RemindAt = rc.now.Add(every)
	if err := rc.update(sr); err != nil {
		return store.Gate{}, err
	}
	if err := rc.tx.PutGate(rc.ctx, gate); err != nil {
		return store.Gate{}, err
	}
	sent, err := rc.tx.CountTransitions(rc.ctx, sr.ID, "gate_reminder")
	if err != nil {
		return store.Gate{}, err
	}
	if err := rc.appendTransition(stageTransition(*sr, sr.State, sr.State, "gate_reminder", engineActor),
		object("nextReminderAt", millis(gate.RemindAt))); err != nil {
		return store.Gate{}, err
	}
	if gate.Kind == "operator" {
		rc.emit(GateReminder{
			RunID: sr.RunID, StageRunID: sr.ID, Stage: sr.Stage, Prompt: gate.Prompt, Outcomes: outcomesOf(gate),
			Reminder: sent + 1,
		})
	}
	return gate, nil
}

// reschedule sets sr to wake for the gate's next poll, reminder or
// timeout, from the gate's fields as the caller set them, and writes sr by
// compare-and-set even when the wake time is unchanged: the gate row the
// caller writes next stands only while the stage run is as the body read
// it. The stage run is written before the gate, as every gate body does,
// so two bodies never take the two rows in opposite order.
func (rc *runc) reschedule(sr *store.StageRun, gate store.Gate, stage *format.GateStage) error {
	sr.WakeAt = nextWake(gate, stage, timeoutOf(*sr, stage))
	return rc.update(sr)
}

// nextWake is the earliest of the gate's next poll, next reminder and, with
// a next edge, its timeout; zero when there is none.
func nextWake(gate store.Gate, stage *format.GateStage, timeoutAt time.Time) time.Time {
	times := []time.Time{gate.PollAt, gate.RemindAt}
	if stage.OnTimeout.Next != "" {
		times = append(times, timeoutAt)
	}
	var wake time.Time
	for _, t := range times {
		if !t.IsZero() && (wake.IsZero() || t.Before(wake)) {
			wake = t
		}
	}
	return wake
}

// timeoutOf is when the gate of sr times out: its timeout after it was
// entered.
func timeoutOf(sr store.StageRun, stage *format.GateStage) time.Time {
	if !sr.DeadlineAt.IsZero() {
		return sr.DeadlineAt
	}
	return instant(sr.CreatedAt.Add(stage.Timeout))
}

// outcomesOf is the gate's outcomes as an event lists them: never nil.
func outcomesOf(g store.Gate) []string {
	return append([]string{}, g.Outcomes...)
}

// recordFact records a poll's answer: true passes the gate with its one
// outcome, false polls again after every.
func (rc *runc) recordFact(sr store.StageRun, gate store.Gate, stage *format.GateStage, fact string, holds bool) error {
	if !holds {
		gate.PollAt, gate.PollFailures = rc.now.Add(stage.Poll.Every), 0
		if err := rc.reschedule(&sr, gate, stage); err != nil {
			return err
		}
		return rc.tx.PutGate(rc.ctx, gate)
	}
	keys := stage.Outcomes.Keys()
	if len(keys) == 0 {
		// The loader refuses a poll gate without its one outcome, so only a
		// definition built by hand gets here. The gate has run, so it fails
		// as a turn error, as one whose fact is gone does.
		return rc.endAttempt(sr, policyOf(stage), store.EndingTurnError, "",
			object(string(factCall), fact, "error", "poll gate "+sr.Stage+" declares no outcome"))
	}
	outcome := keys[0]
	from := sr.State
	sr.Outcome = outcome
	sr.EndedAt = rc.now
	sr.WakeAt = time.Time{}
	if err := rc.move(&sr, store.StateCompleted); err != nil {
		return err
	}
	gate.ResolvedBy, gate.ResolvedAt, gate.PollAt = "fact:"+fact, rc.now, time.Time{}
	if err := rc.tx.PutGate(rc.ctx, gate); err != nil {
		return err
	}
	done := stageTransition(sr, from, store.StateCompleted, "gate_passed", "fact:"+fact)
	done.Outcome = outcome
	_, err := rc.advance(sr, outcome, done, nil)
	return err
}

// recordFactError records a poll whose fact failed: the next poll backs
// off, doubling up to maxPollBackoff times every. A poll_error transition
// is written for the first failure in a row and whenever the error text
// changes, so a fact that keeps failing the same way does not flood the
// log.
func (rc *runc) recordFactError(sr store.StageRun, gate store.Gate, stage *format.GateStage, fact string, callErr error) error {
	failures := gate.PollFailures + 1
	backoff := maxPollBackoff
	if failures < 3 { // 2^failures stays under the cap
		backoff = 1 << failures
	}
	text := clip(errorText(callErr))
	changed := text != gate.PollError
	gate.PollAt = rc.now.Add(stage.Poll.Every * time.Duration(backoff))
	gate.PollFailures, gate.PollError = failures, text
	if err := rc.reschedule(&sr, gate, stage); err != nil {
		return err
	}
	if err := rc.tx.PutGate(rc.ctx, gate); err != nil {
		return err
	}
	if failures == 1 || changed {
		return rc.appendTransition(stageTransition(sr, sr.State, sr.State, "poll_error", engineActor),
			object("fact", fact, "error", text, "failures", float64(failures), "nextPollAt", millis(gate.PollAt)))
	}
	return nil
}

// maxNoteBytes is the most a gate resolution's note may hold, in UTF-8
// bytes.
const maxNoteBytes = 64 * 1024

// GateAnswer is an operator's answer to a gate.
type GateAnswer struct {
	StageRunID string
	// Outcome is one of the gate's declared outcomes.
	Outcome string
	// By is who resolved the gate: the gate row's resolver and the
	// transition's actor.
	By string
	// Note is kept in the transition's detail; nil when none was given.
	Note *string
}

// ResolveGate records an operator's answer to an open operator gate and
// moves the run on by its outcome. A missing resolver, a note over 64 KiB
// or an outcome the gate does not declare wraps ErrInvalid; a stage run the
// store does not hold wraps ErrUnknownRun; a stage run that is not an open
// operator gate (one not opened yet, a poll gate, one already resolved)
// wraps ErrGate. Any other error is the store's; a transaction that keeps
// losing to concurrent ones is tried four times in all, then the error
// wraps store.ErrConflict.
func (e *Engine) ResolveGate(ctx context.Context, a GateAnswer) error {
	if a.By == "" {
		return refuse(ErrInvalid, "resolveGate needs who resolved the gate")
	}
	if a.Note != nil && len(*a.Note) > maxNoteBytes {
		return refuse(ErrInvalid, "note is larger than 64 KiB; shorten it")
	}
	return e.commitRetrying(ctx, func(c *txc) error { return c.resolveGate(a) })
}

func (c *txc) resolveGate(a GateAnswer) error {
	sr, ok, err := c.tx.StageRun(c.ctx, a.StageRunID)
	if err != nil {
		return err
	}
	if !ok {
		return refuse(ErrUnknownRun, "unknown stage run %s", a.StageRunID)
	}
	notGate := refuse(ErrGate, "stage run %s is not waiting on a gate", a.StageRunID)
	gate, ok, err := c.tx.Gate(c.ctx, sr.ID)
	if err != nil || !ok {
		return cmp.Or(err, notGate)
	}
	if gate.ResolvedBy != "" {
		return refuse(ErrGate, "gate already resolved by %s", gate.ResolvedBy)
	}
	if gate.Kind != "operator" {
		return refuse(ErrGate, "stage run %s is a poll gate; it passes when its fact holds", a.StageRunID)
	}
	run, ok, err := c.tx.Run(c.ctx, sr.RunID)
	if err != nil || !ok {
		return cmp.Or(err, notGate)
	}
	rc, err := c.runOf(run)
	if err != nil {
		return err
	}
	st, _ := rc.pin.def.Stages.Get(sr.Stage)
	stage, isGate := st.(*format.GateStage)
	if !isGate {
		return notGate
	}
	if sr.State != store.StateInputRequired || run.Status != store.RunInputRequired {
		return refuse(ErrGate, "stage run %s is not waiting on the operator (%s)", a.StageRunID, sr.State)
	}
	if _, declared := stage.Outcomes.Get(a.Outcome); !declared {
		return refuse(ErrInvalid, "unknown outcome \"%s\" for gate %s; declared outcomes: %s",
			a.Outcome, sr.Stage, strings.Join(stage.Outcomes.Keys(), ", "))
	}
	from := sr.State
	sr.Outcome = a.Outcome
	sr.EndedAt = c.now
	sr.WakeAt = time.Time{}
	if err := rc.move(&sr, store.StateCompleted); err != nil {
		return err
	}
	gate.ResolvedBy, gate.ResolvedAt = a.By, c.now
	if err := c.tx.PutGate(c.ctx, gate); err != nil {
		return err
	}
	if err := rc.withRunStatus(store.RunWorking); err != nil {
		return err
	}
	done := stageTransition(sr, from, store.StateCompleted, "gate_resolved", a.By)
	done.Outcome = a.Outcome
	var detail *format.Object
	if a.Note != nil {
		detail = object("note", *a.Note)
	}
	_, err = rc.advance(sr, a.Outcome, done, detail)
	return err
}
