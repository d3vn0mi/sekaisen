package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/limits"
	"github.com/d3vn0mi/sekaisen/store"
)

// The agent pass of a tick: the submitted agent stage runs that may start
// a turn, in admission order. A pause holds a stage run before the
// scheduler sees it: it records why it waits, and its deadline stops
// running down. One whose deadline passed while nothing held it times out
// and takes no lane. The scheduler decides the rest; a refused one records
// why it waits, and an admitted one is checked against the pauses again
// and dispatched, one at a time.

// candidatePages is how many pages of tickBatch submitted stage runs one
// pass may look at, so a deep queue of refused ones at the head cannot
// hide one that could run.
const candidatePages = 10

// agentSlot is what admission knows about an agent stage run.
type agentSlot struct {
	slot      Slot
	providers format.Providers
	priority  int
}

// waiting is a stage run that waits, and why.
type waiting struct {
	sr     store.StageRun
	reason string
	// paused marks a wait for a pause, which holds the deadline.
	paused bool
}

// dispatchWork is what the agent pass decided in one read of the store.
type dispatchWork struct {
	expired  []store.StageRun
	waits    []waiting
	admitted []agentSlot
	// problems are stage runs left out of the pass, as messages.
	problems []string
	// capped is set when the queue went on past the last page.
	capped bool
}

// dispatchAgents is the agent pass. What one stage run could not do is
// reported and does not stop the others; the error is the store's, met
// planning or recording the waits, or ctx's once it ends.
func (e *Engine) dispatchAgents(ctx context.Context, caps adapter.Capabilities) error {
	var p dispatchWork
	now := instant(e.clock.Now())
	if err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		p, err = readDispatch(ctx, tx, e.pins, e.scheduler, caps, now)
		return err
	}); err != nil {
		return err
	}
	for _, msg := range p.problems {
		e.report(msg, nil)
	}
	// Reported once, and again only after a pass below the cap.
	if p.capped && !e.capReported.Load() {
		e.report(fmt.Sprintf("more than %d stage runs wait for dispatch; the rest wait for a later tick",
			candidatePages*tickBatch), nil)
	}
	e.capReported.Store(p.capped)

	for _, sr := range p.expired {
		if err := e.timeOut(ctx, sr, &caps, ""); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e.report(errorText(err), err)
		}
	}
	// Each wait is its own transaction: one that changed since the pass
	// read it is left for the next pass, and the others still stand.
	for _, w := range p.waits {
		err := e.commit(ctx, func(c *txc) error { return c.recordWait(w.sr, w.reason, w.paused) })
		if err != nil && !errors.Is(err, store.ErrConflict) {
			return err
		}
	}
	for _, a := range p.admitted {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.admit(ctx, a, caps); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e.report(errorText(err), err)
		}
	}
	return nil
}

// admit takes an admitted stage run off its wait and dispatches it. A turn
// started earlier in the pass may have hit a usage limit, so the pauses are
// read again first.
func (e *Engine) admit(ctx context.Context, a agentSlot, caps adapter.Capabilities) error {
	var (
		sr store.StageRun
		ok bool
	)
	if err := e.commit(ctx, func(c *txc) error {
		var err error
		sr, ok, err = c.recordAdmit(a.slot.StageRun, func(row store.StageRun) (string, bool, error) {
			lims, err := c.tx.Limits(c.ctx, c.now)
			if err != nil {
				return "", false, err
			}
			reason, held := limits.PauseReason(row, a.providers, lims, caps, c.now)
			return reason, held, nil
		})
		return err
	}); err != nil || !ok {
		return err
	}
	if deadlinePassed(sr, instant(e.clock.Now())) {
		return e.timeOut(ctx, sr, &caps, "")
	}
	return e.dispatch(ctx, sr.ID, caps)
}

// readDispatch reads what the agent pass works on and asks the scheduler.
// Only the store's errors come back; a stage run that cannot be described
// is left out and named in the pass's problems.
func readDispatch(ctx context.Context, tx store.Tx, pins *pins, sched Scheduler, caps adapter.Capabilities, now time.Time) (dispatchWork, error) {
	var p dispatchWork
	lims, err := tx.Limits(ctx, now)
	if err != nil {
		return p, err
	}
	d := &describer{ctx: ctx, tx: tx, pins: pins, runs: map[string]store.Run{}, work: &p}
	working, err := tx.ListWorking(ctx)
	if err != nil {
		return p, err
	}
	holding, err := tx.ListLaneHolders(ctx)
	if err != nil {
		return p, err
	}
	in := AdmitInput{Now: now, Capabilities: caps}
	lanes := map[string]bool{}
	for i, rows := range [][]store.StageRun{working, holding} {
		for _, sr := range rows {
			s, ok, err := d.describe(sr)
			if err != nil {
				return p, err
			}
			if !ok {
				continue
			}
			if i == 0 {
				in.Working = append(in.Working, s.slot)
			} else {
				in.Holding = append(in.Holding, s.slot)
			}
			if HoldsLane(sr, now, caps) {
				lanes[sr.ID] = true
			}
		}
	}
	free := caps.MaxConcurrent - len(lanes)

	// Page on while lanes are free and refused stage runs fill the page: the
	// store's order is admission order, so a later page never changes what
	// an earlier one decided.
	candidates := map[string]agentSlot{}
	var verdicts []Verdict
	for page := range candidatePages {
		rows, err := tx.ListDispatchable(ctx, tickBatch, page*tickBatch)
		if err != nil {
			return p, err
		}
		for _, sr := range rows {
			s, ok, err := d.describe(sr)
			if err != nil {
				return p, err
			}
			if !ok {
				continue
			}
			if reason, held := limits.PauseReason(sr, s.providers, lims, caps, now); held {
				p.waits = append(p.waits, waiting{sr: sr, reason: reason, paused: true})
				continue
			}
			if deadlinePassed(sr, now) {
				p.expired = append(p.expired, sr)
				continue
			}
			candidates[sr.ID] = s
			in.Candidates = append(in.Candidates, Candidate{Slot: s.slot, Priority: s.priority})
		}
		verdicts = sched.Admit(copyInput(in))
		admitted := 0
		for _, v := range verdicts {
			if v.Admit {
				admitted++
			}
		}
		if len(rows) < tickBatch || admitted >= free {
			break
		}
		p.capped = page == candidatePages-1
	}

	seen := map[string]bool{}
	for _, v := range verdicts {
		s, ok := candidates[v.StageRunID]
		if !ok || seen[v.StageRunID] {
			continue
		}
		seen[v.StageRunID] = true
		if v.Admit {
			p.admitted = append(p.admitted, s)
		} else {
			// A scheduler's refusal is an ordinary wait, never a pause,
			// whatever its reason says.
			p.waits = append(p.waits, waiting{sr: s.slot.StageRun, reason: v.Reason})
		}
	}
	return p, nil
}

// copyInput is in with its own slices, so a scheduler that changes them
// changes nothing the pass reads.
func copyInput(in AdmitInput) AdmitInput {
	in.Working = slices.Clone(in.Working)
	in.Holding = slices.Clone(in.Holding)
	in.Candidates = slices.Clone(in.Candidates)
	return in
}

// describer describes the agent stage runs of one pass, reading each run
// once.
type describer struct {
	ctx  context.Context
	tx   store.Tx
	pins *pins
	runs map[string]store.Run
	work *dispatchWork
}

// describe is the slot of an agent stage run, with ok false for any other
// stage run, or one whose run or definition cannot be read (named in the
// pass's problems). The error is the store's.
func (d *describer) describe(sr store.StageRun) (agentSlot, bool, error) {
	run, ok := d.runs[sr.RunID]
	if !ok {
		var err error
		if run, ok, err = d.tx.Run(d.ctx, sr.RunID); err != nil || !ok {
			return agentSlot{}, false, err
		}
		d.runs[run.ID] = run
	}
	s, ok, err := slotOf(d.ctx, d.tx, d.pins, run, sr)
	if err != nil {
		d.work.problems = append(d.work.problems, "scheduling "+sr.ID+": "+errorText(err))
		return agentSlot{}, false, nil
	}
	return s, ok, nil
}

// slotOf is the slot of sr, a stage run of run, when its stage is an
// agent stage.
func slotOf(ctx context.Context, tx store.Tx, pins *pins, run store.Run, sr store.StageRun) (agentSlot, bool, error) {
	pin, err := pins.of(ctx, tx, run)
	if err != nil {
		return agentSlot{}, false, err
	}
	st, _ := pin.def.Stages.Get(sr.Stage)
	stage, ok := st.(*format.AgentStage)
	if !ok {
		return agentSlot{}, false, nil
	}
	inputs, err := decodeValue(run.Inputs, "the inputs of run "+run.ID)
	if err != nil {
		return agentSlot{}, false, err
	}
	return agentSlot{
		slot:      Slot{StageRun: sr, Agent: stage.Agent, SessionKey: sessionKey(run.ID, inputs, stage)},
		providers: pin.def.Providers,
		priority:  run.Priority,
	}, true, nil
}

// recordWait records why a submitted stage run waits. A pause holds it:
// HeldSince is set, so its deadline does not run down. Any other reason
// releases a hold, moving the deadline on by the time held. Nothing is
// written when nothing changed.
func (c *txc) recordWait(seen store.StageRun, reason string, paused bool) error {
	sr, ok, err := c.submittedNow(seen)
	if err != nil || !ok {
		return err
	}
	return c.writeWait(sr, reason, paused)
}

func (c *txc) writeWait(sr store.StageRun, reason string, paused bool) error {
	was := sr
	if paused {
		if sr.HeldSince.IsZero() {
			sr.HeldSince = c.now
		}
	} else {
		release(&sr, c.now)
	}
	sr.WaitReason = reason
	if sr.HeldSince.Equal(was.HeldSince) && sr.DeadlineAt.Equal(was.DeadlineAt) && sr.WaitReason == was.WaitReason {
		return nil
	}
	return c.update(&sr)
}

// recordAdmit takes an admitted stage run off its wait: it clears the
// reason and releases a hold, moving the deadline on by the time held.
// paused is asked first, with the row as it now is: a pause it names holds
// the row instead, as recordWait does. It returns the row as it now is,
// with ok false when it is held or is no longer the submitted attempt seen
// was.
func (c *txc) recordAdmit(seen store.StageRun, paused func(sr store.StageRun) (string, bool, error)) (store.StageRun, bool, error) {
	sr, ok, err := c.submittedNow(seen)
	if err != nil || !ok {
		return store.StageRun{}, false, err
	}
	reason, held, err := paused(sr)
	if err != nil {
		return store.StageRun{}, false, err
	}
	if held {
		return store.StageRun{}, false, c.writeWait(sr, reason, true)
	}
	was := sr
	release(&sr, c.now)
	sr.WaitReason = ""
	if sr.HeldSince.Equal(was.HeldSince) && sr.DeadlineAt.Equal(was.DeadlineAt) && sr.WaitReason == was.WaitReason {
		return sr, true, nil
	}
	if err := c.update(&sr); err != nil {
		return store.StageRun{}, false, err
	}
	return sr, true, nil
}

// release ends a pause's hold on sr, if one holds it, moving its deadline
// on by the time held.
func release(sr *store.StageRun, now time.Time) {
	if sr.HeldSince.IsZero() {
		return
	}
	if !sr.DeadlineAt.IsZero() {
		sr.DeadlineAt = sr.DeadlineAt.Add(now.Sub(sr.HeldSince))
	}
	sr.HeldSince = time.Time{}
}

// submittedNow is the stage run as it is now, when it is still the
// submitted attempt seen was.
func (c *txc) submittedNow(seen store.StageRun) (store.StageRun, bool, error) {
	sr, ok, err := c.tx.StageRun(c.ctx, seen.ID)
	if err != nil || !ok || sr.State != store.StateSubmitted || sr.Attempt != seen.Attempt {
		return store.StageRun{}, false, err
	}
	return sr, true, nil
}
