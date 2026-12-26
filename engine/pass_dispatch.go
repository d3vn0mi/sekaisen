package engine

import (
	"context"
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
// running down. A reservation is the exception. One whose lease is live
// (another engine's, or this engine's own after an abandoned call) may
// have a call in the harness: it counts, and is otherwise left alone, no
// candidate. One whose lease lapsed or was cleared reaches the scheduler
// as it is, and a refusal of it is not recorded. A pause found on it just
// before its call is recorded only when the pass made it; one taken over
// stays reserved, since a turn sent before under its sequence may be
// live. A stage run whose deadline passed while nothing held it times out
// and takes no lane. The scheduler decides the rest, and the dispatch of
// every admitted one is recorded in the same transaction, under the
// store's dispatch lock, with this engine's lease, so another engine's
// pass sees those reservations before it decides. The turns are then
// started one at a time, outside any transaction; a refused stage run
// records why it waits.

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
// reported and does not stop the others: an error met reserving one rolls
// the pass's transaction back, and the admission transaction is made again,
// its reads included, under the dispatch lock, with that stage run left out
// of the candidates: it takes no lane or session slot, so the others are
// still reserved, and it is tried on the next tick. The error is the
// store's, met reading or recording the waits, or ctx's once it ends.
func (e *Engine) dispatchAgents(ctx context.Context, caps adapter.Capabilities) error {
	var (
		p      dispatchWork
		turns  []*prepared
		skip   = map[string]bool{}
		failed []error
	)
	for {
		var at string
		err := e.commit(ctx, func(c *txc) error {
			if err := c.tx.LockDispatch(c.ctx); err != nil {
				return err
			}
			var err error
			if p, err = readDispatch(c.ctx, c.tx, e.pins, e.scheduler, caps, c.now, skip); err != nil {
				return err
			}
			turns, at, err = c.reserve(&p, e.secret, caps, c.now.Add(e.lease()))
			return err
		})
		if err == nil {
			break
		}
		// Each rerun leaves out one more stage run, one the read before it
		// admitted, and a stage run left out is never a candidate again in
		// this pass: there is at most one rerun per admitted stage run, so
		// the loop ends. An error tied to no stage run, or to one already
		// left out, ends the pass.
		if at == "" || skip[at] || ctx.Err() != nil {
			return err
		}
		skip[at] = true
		failed = append(failed, err)
	}
	for _, err := range failed {
		e.reportFailure(err)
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
			e.reportFailure(err)
		}
	}
	// Each wait is its own transaction: one that changed since the pass
	// read it is left for the next pass, and the others still stand.
	for _, w := range p.waits {
		err := e.commit(ctx, func(c *txc) error { return c.recordWait(w.sr, w.reason, w.paused) })
		if err != nil && !lostRace(err) {
			return err
		}
	}
	for _, t := range turns {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.send(ctx, t, caps); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e.reportFailure(err)
		}
	}
	return nil
}

// reserve records the dispatch of every admitted stage run of p, in the
// pass's transaction, with this engine's lease until until, and returns
// the turns to start. On an error it also returns the stage run it met the
// error on.
func (c *txc) reserve(p *dispatchWork, secret []byte, caps adapter.Capabilities, until time.Time) ([]*prepared, string, error) {
	var turns []*prepared
	for _, a := range p.admitted {
		id := a.slot.StageRun.ID
		t, err := c.reserveOne(p, a, secret, caps, until)
		if err != nil {
			return nil, id, err
		}
		if t != nil {
			turns = append(turns, t)
		}
	}
	return turns, "", nil
}

// reserveOne claims an admitted stage run, takes it off its wait and
// records its dispatch, with this engine's lease. Nil is a stage run with
// no turn to start: claimed by another transaction, held by a live lease
// (another engine's, or this engine's own after an abandoned call), no
// longer the submitted attempt the pass read, past its deadline once a hold
// is released (left in p's expired), or rejected for a brief that can never
// be rendered.
func (c *txc) reserveOne(p *dispatchWork, a agentSlot, secret []byte, caps adapter.Capabilities, until time.Time) (*prepared, error) {
	claimed, ok, err := c.tx.ClaimStageRun(c.ctx, a.slot.StageRun.ID)
	if err != nil || !ok {
		return nil, err
	}
	// The lease as the row lock reads it: its holder renews it without the
	// dispatch lock, so the listings may have read it lapsed.
	if leased(claimed, c.now) {
		return nil, nil
	}
	sr, ok, err := c.recordAdmit(a.slot.StageRun)
	if err != nil || !ok {
		return nil, err
	}
	if deadlinePassed(sr, c.now) {
		p.expired = append(p.expired, sr)
		return nil, nil
	}
	t, err := c.prepareTurn(secret, sr, caps, until)
	if err != nil || t == nil {
		return nil, err
	}
	t.providers = a.providers
	// The row as the lock read it, before this pass recorded the dispatch:
	// one that was a reservation already may have been sent under this
	// sequence, by any engine.
	t.fresh = !reservation(claimed)
	return t, nil
}

// leased reports whether sr is a reservation a live lease holds at now:
// another engine's, or this engine's own after an abandoned call.
func leased(sr store.StageRun, now time.Time) bool {
	return reservation(sr) && sr.ReservedUntil.After(now)
}

// reservation reports whether sr is reserved: submitted, with a dispatch
// recorded, no turn and no wait reason.
func reservation(sr store.StageRun) bool {
	return sr.State == store.StateSubmitted && sr.DispatchSeq > 0 && sr.AdapterRunID == "" && sr.WaitReason == ""
}

// readDispatch reads what the agent pass works on and asks the scheduler.
// A stage run in skip is no candidate; it still counts when it is working,
// holding a lane or reserved. Only the store's errors come back; a stage
// run that cannot be described is left out and named in the pass's
// problems.
func readDispatch(ctx context.Context, tx store.Tx, pins *pins, sched Scheduler, caps adapter.Capabilities, now time.Time, skip map[string]bool) (dispatchWork, error) {
	var p dispatchWork
	lims, err := tx.Limits(ctx, now)
	if err != nil {
		return p, err
	}
	d := &describer{ctx: ctx, tx: tx, pins: pins, runs: map[string]store.Run{}, slots: map[string]described{}, bad: map[string]bool{}, work: &p}
	// The listings are read in the order a stage run moves through them:
	// reserved, then working, then holding a lane. Under READ COMMITTED each
	// read sees its own snapshot, and a turn is recorded without the
	// dispatch lock, so a row can move on between two reads; it moves only
	// forward, into a list read later, so it is seen at least once. The
	// scheduler counts by id, so one seen twice counts once. Any other order
	// can miss a row that moved, and admit a second turn into its session
	// or its lane.
	reserved, err := tx.ListReserved(ctx)
	if err != nil {
		return p, err
	}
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
	// Every reservation counts, however far down the candidate pages it is,
	// and also when a pause now holds it. A pause is recorded on a
	// reservation only by the engine that made it in its own pass, just
	// before the call; one taken over is never recorded paused, and keeps
	// its lane and session slot. One a live lease holds (another engine's,
	// or this engine's own after an abandoned call) is no candidate: a call
	// may be inside the harness. Nor is one a live pause holds: nobody holds
	// its lease, and taking it only to give it back would write the row on
	// every tick. One this engine cannot describe holds a lane, no slot.
	isReserved, held := map[string]bool{}, map[string]bool{}
	for _, sr := range reserved {
		s, ok, err := d.describe(sr)
		if err != nil {
			return p, err
		}
		if !ok {
			// A reservation whose agent and session are unknown here takes
			// no session slot a candidate could share, but some engine may
			// be sending it: it holds a lane all the same.
			if d.bad[sr.ID] {
				in.Reserved = append(in.Reserved, Slot{StageRun: sr})
				lanes[sr.ID] = true
			}
			continue
		}
		in.Reserved = append(in.Reserved, s.slot)
		isReserved[sr.ID] = true
		// A reservation nobody holds, under a live pause, is left as it is:
		// no write while the pause lasts, and it keeps its slot.
		_, paused := limits.PauseReason(sr, s.providers, lims, caps, now)
		held[sr.ID] = leased(sr, now) || paused
		lanes[sr.ID] = true
	}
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
			if skip[sr.ID] || held[sr.ID] {
				continue
			}
			s, ok, err := d.describe(sr)
			if err != nil {
				return p, err
			}
			if !ok {
				continue
			}
			// A reservation under a pause is never a candidate (held above).
			if reason, paused := limits.PauseReason(sr, s.providers, lims, caps, now); paused {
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
		// A reserved stage run admitted takes no lane it did not hold.
		admitted := 0
		for _, v := range verdicts {
			if v.Admit && !isReserved[v.StageRunID] {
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
		switch {
		case v.Admit:
			p.admitted = append(p.admitted, s)
		case isReserved[v.StageRunID]:
			// A refused reservation is neither sent nor released: it stays
			// reserved, and a later pass decides again.
		default:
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
	in.Reserved = slices.Clone(in.Reserved)
	in.Candidates = slices.Clone(in.Candidates)
	in.Capabilities.LanePools = slices.Clone(in.Capabilities.LanePools)
	for i := range in.Capabilities.LanePools {
		in.Capabilities.LanePools[i].Agents = slices.Clone(in.Capabilities.LanePools[i].Agents)
	}
	return in
}

// describer describes the agent stage runs of one pass, reading each run
// once and describing each stage run once: a reserved one is listed again
// among the candidates.
type describer struct {
	ctx   context.Context
	tx    store.Tx
	pins  *pins
	runs  map[string]store.Run
	slots map[string]described
	// bad holds the stage runs whose run or definition could not be read,
	// unlike one of another stage type, which is no agent's to describe.
	bad  map[string]bool
	work *dispatchWork
}

type described struct {
	slot agentSlot
	ok   bool
}

// describe is the slot of an agent stage run, with ok false for any other
// stage run, or one whose run or definition cannot be read (named in the
// pass's problems). The error is the store's.
func (d *describer) describe(sr store.StageRun) (agentSlot, bool, error) {
	if s, ok := d.slots[sr.ID]; ok {
		// The row as this listing read it.
		s.slot.slot.StageRun = sr
		return s.slot, s.ok, nil
	}
	s, ok, err := d.slotOf(sr)
	if err == nil {
		d.slots[sr.ID] = described{s, ok}
	}
	return s, ok, err
}

func (d *describer) slotOf(sr store.StageRun) (agentSlot, bool, error) {
	run, ok := d.runs[sr.RunID]
	if !ok {
		var err error
		if run, ok, err = d.tx.Run(d.ctx, sr.RunID); err != nil || !ok {
			d.bad[sr.ID] = err == nil
			return agentSlot{}, false, err
		}
		d.runs[run.ID] = run
	}
	s, ok, err := slotOf(d.ctx, d.tx, d.pins, run, sr)
	if err != nil {
		d.work.problems = append(d.work.problems, "scheduling "+sr.ID+": "+errorText(err))
		d.bad[sr.ID] = true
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
// written when nothing changed, or when the row changed since seen was
// read: the wait was decided after the dispatch lock was released, and
// another engine may have reserved the row since, which a wait would undo.
// The next pass decides again.
func (c *txc) recordWait(seen store.StageRun, reason string, paused bool) error {
	sr, ok, err := c.submittedNow(seen)
	if err != nil || !ok || sr.Version != seen.Version {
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
	// A row that waits is no reservation, and no engine holds it.
	sr.ReservedUntil = time.Time{}
	if sr.HeldSince.Equal(was.HeldSince) && sr.DeadlineAt.Equal(was.DeadlineAt) && sr.WaitReason == was.WaitReason &&
		sr.ReservedUntil.Equal(was.ReservedUntil) {
		return nil
	}
	return c.update(&sr)
}

// recordAdmit takes an admitted stage run off its wait: it clears the
// reason and releases a hold, moving the deadline on by the time held. It
// returns the row as it now is, with ok false when it is no longer the
// submitted attempt seen was.
func (c *txc) recordAdmit(seen store.StageRun) (store.StageRun, bool, error) {
	sr, ok, err := c.submittedNow(seen)
	if err != nil || !ok {
		return store.StageRun{}, false, err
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
