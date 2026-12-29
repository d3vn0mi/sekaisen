package engine

import (
	"context"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/limits"
	"github.com/d3vn0mi/sekaisen/store"
)

// Turns: what the engine decides about an agent stage run's turn in
// flight, each the body of one transaction. The harness calls happen
// around them; every body re-reads the stage run and does nothing when it
// moved on since the harness was asked.

// observeTurns is the first pass of a tick: every stage run with a turn in
// flight, up to Concurrency at once. When more are in flight than one pass
// reads, the least recently observed are taken, and marked, so every one is
// read in turn. Each mark is its own transaction, which reads the row
// again and marks it as it is now; only a row that changes inside that
// transaction is left for the next pass. caps is nil when the
// harness's capabilities could not be read: deadlines are still enforced,
// but no turn is read or aborted. One stage run that fails is reported and
// does not hold up the others; only a store error reading or marking the
// work or an ended ctx comes back.
func (e *Engine) observeTurns(ctx context.Context, caps *adapter.Capabilities) error {
	var rows []store.StageRun
	if err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		rows, err = tx.ListStageRuns(ctx, store.StageRunFilter{InFlight: true, Limit: tickBatch + 1})
		return err
	}); err != nil {
		return err
	}
	if len(rows) > tickBatch {
		marked := make([]store.StageRun, 0, tickBatch)
		for _, listed := range rows[:tickBatch] {
			var sr store.StageRun
			var found bool
			err := e.commit(ctx, func(c *txc) error {
				var err error
				if sr, found, err = c.tx.StageRun(c.ctx, listed.ID); err != nil || !found {
					return err
				}
				sr.ObservedAt = c.now
				return c.update(&sr)
			})
			switch {
			case err == nil && found:
				marked = append(marked, sr)
			case err != nil && !lostRace(err):
				return err
			}
		}
		rows = marked
	}
	return eachLimit(ctx, rows, e.concurrency, func(sr store.StageRun) error {
		if err := e.observe(ctx, sr, caps); err != nil && ctx.Err() == nil {
			e.reportFailure(err)
		}
		return ctx.Err()
	})
}

// observe is one stage run with a turn in flight: an attempt past its
// deadline times out; otherwise the turn's end, once the harness reports
// it, is recorded, and so is a turn that began or stopped waiting on a
// person. A turn the harness no longer knows is left to its
// deadline, unless its stage run completed, when there is nothing left to
// learn. A turn the harness reports it cut itself (ending lost) ends the
// attempt lost, with its retry policy. A read that fails is tried again on
// the next tick.
//
// A start-up turn reconciliation has not settled yet is settled here as
// reconciliation would, with its transitions named engine:reconcile: a
// turn the harness does not know is lost, even past its deadline, since
// the restart killed it rather than the clock, unless it was dispatched
// less than one call timeout ago, when it is read again on a later tick
// (a harness out of process may not list a turn it has just accepted);
// past its deadline it waits for a harness that cannot be read at most
// reconcileGraceCalls call timeouts; and a failed read is reported. Such a
// turn stays
// reconciliation's until the commit that records what became of it
// lands: one that loses to another transaction or meets a store error
// leaves it for the next pass, under the same actor.
func (e *Engine) observe(ctx context.Context, sr store.StageRun, caps *adapter.Capabilities) error {
	settling, stock := e.settling(sr.ID)
	actor := ""
	if settling {
		actor = reconcileActor
	}
	now := instant(e.clock.Now())
	turnLive := sr.State == store.StateWorking || sr.State == store.StateInputRequired
	overdue := turnLive && deadlinePassed(sr, now)
	if overdue && !settling {
		return e.timeOut(ctx, sr, caps, "")
	}
	graceOver := overdue && now.After(sr.DeadlineAt.Add(reconcileGraceCalls*e.callTimeout))
	// done takes a start-up turn out of what reconciliation has yet to
	// settle, under the stock it was read under: a read that began before
	// a Resettle took a new stock leaves the turn in it.
	done := func() { e.settled(sr.ID, stock) }
	// settle commits body, then, once it landed, takes the turn out of
	// what reconciliation has yet to settle.
	settle := func(body func(c *txc) error) error {
		if err := e.commit(ctx, body); err != nil {
			return err
		}
		done()
		return nil
	}
	giveUp := func() error {
		req, err := e.recordTimeOut(ctx, sr, actor)
		if err != nil {
			return err
		}
		done()
		return e.abortTurn(ctx, req, caps)
	}
	if caps == nil {
		if graceOver {
			return giveUp()
		}
		return nil
	}
	if sr.AdapterRunID == "" || (!turnLive && sr.State != store.StateCompleted) {
		return settle(func(c *txc) error { return c.forgetTurn(sr) })
	}
	o, err := call(ctx, e.callTimeout, "readRunOutcome", func(ctx context.Context) (adapter.RunOutcome, error) {
		return e.harness.ReadRunOutcome(ctx, sr.AdapterRunID)
	}, e.abandoned)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if settling {
			e.report("reading turn "+sr.AdapterRunID+": "+e.harnessError(err, sr.IdempotencyKey), nil)
			if graceOver {
				return giveUp()
			}
		}
		return nil
	}
	switch o.State {
	case adapter.StateUnknown:
		switch {
		case sr.State == store.StateCompleted:
			return settle(func(c *txc) error { return c.forgetTurn(sr) })
		case settling && freshTurn(sr, now, e.callTimeout):
			// An out-of-process harness may not list a turn it accepted a
			// moment ago: it stays reconciliation's, read again by the
			// next tick.
			return nil
		case settling:
			return settle(func(c *txc) error {
				c.actor = actor
				return c.recordLost(sr)
			})
		}
		return nil
	case adapter.StateEnded:
		// A turn the harness itself cut ends lost, as an unknown one does
		// at start-up; a start-up turn even past its deadline (any other
		// timed out above, before it was read).
		if o.Ending == adapter.EndingLost {
			if !turnLive {
				return settle(func(c *txc) error { return c.forgetTurn(sr) })
			}
			return settle(func(c *txc) error {
				c.actor = actor
				return c.recordLost(sr)
			})
		}
	case adapter.StateRunning, adapter.StateInputRequired:
	default:
		// A state the harness should not report: read again later.
		return nil
	}
	if overdue {
		return giveUp()
	}
	switch {
	case o.State == adapter.StateRunning && sr.State == store.StateInputRequired:
		if _, answering := e.answering.Load(sr.ID); answering {
			// An answer is being sent through this engine: the harness may
			// have taken it and AnswerTurn records it with who gave it. A
			// later tick reads the turn again.
			return nil
		}
		// Answered outside sekaisen: the turn goes on without an answer.
		return settle(func(c *txc) error {
			c.actor = actor
			_, err := c.resumeTurn(sr, nil)
			return err
		})
	case o.State == adapter.StateInputRequired && sr.State == store.StateWorking:
		tok := e.tokenOf(sr.IdempotencyKey)
		return settle(func(c *txc) error {
			c.actor = actor
			return c.awaitInput(sr, o.Question, tok)
		})
	case o.State == adapter.StateInputRequired && sr.State == store.StateInputRequired:
		tok := e.tokenOf(sr.IdempotencyKey)
		changed, err := e.questionChanged(ctx, sr, askedText(o.Question, tok))
		if err != nil || !changed {
			if err == nil {
				done()
			}
			return err
		}
		return settle(func(c *txc) error {
			c.actor = actor
			return c.reask(sr, o.Question, tok)
		})
	case o.State != adapter.StateEnded:
		// Still running, or waiting on an attempt that already ended.
		done()
		return nil
	}
	tok := e.tokenOf(sr.IdempotencyKey)
	o = bounded(o, tok)
	return settle(func(c *txc) error {
		c.actor = actor
		return c.recordTurnEnd(sr, o, *caps, tok)
	})
}

// questionChanged reports whether the waiting stage run sr's turn asks
// asked, as the log keeps a question, rather than the question the log
// holds; read without writing, so a turn that keeps waiting on the same
// question costs no write.
func (e *Engine) questionChanged(ctx context.Context, sr store.StageRun, asked string) (bool, error) {
	var recorded string
	err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		recorded, err = recordedQuestion(ctx, tx, sr.ID)
		return err
	})
	return err == nil && recorded != asked, err
}

// freshTurn reports whether the turn of sr was dispatched less than one
// call timeout from now, by the engine's clock, on either side: another
// engine's clock may run ahead (or this one was stepped back), and skew
// within a call timeout must not end a live turn. A dispatch time further
// ahead is beyond the skew allowed, so the grace never outlasts one call
// timeout past now; a zero one is long past.
func freshTurn(sr store.StageRun, now time.Time, callTimeout time.Duration) bool {
	if sr.DispatchedAt.IsZero() {
		return false
	}
	d := now.Sub(sr.DispatchedAt)
	return d > -callTimeout && d < callTimeout
}

// deadlinePassed reports whether the attempt's deadline has passed. A
// stage run a pause holds is not running down its deadline, which moves
// on when the hold is released.
func deadlinePassed(sr store.StageRun, now time.Time) bool {
	return !sr.DeadlineAt.IsZero() && sr.HeldSince.IsZero() && !now.Before(sr.DeadlineAt)
}

// sameTurn reports whether sr is still on the turn seen saw.
func sameTurn(sr, seen store.StageRun) bool {
	return sr.Attempt == seen.Attempt && sr.DispatchSeq == seen.DispatchSeq && sr.AdapterRunID == seen.AdapterRunID
}

// onTurn is the stage run seen, as it is now, with a context on its run and
// its agent stage, when it is still on the turn seen saw; nil otherwise.
func (c *txc) onTurn(seen store.StageRun) (*runc, store.StageRun, *format.AgentStage, error) {
	sr, ok, err := c.tx.StageRun(c.ctx, seen.ID)
	if err != nil || !ok || !sameTurn(sr, seen) {
		return nil, store.StageRun{}, nil, err
	}
	if !seen.DispatchedAt.IsZero() && sr.DispatchedAt.IsZero() {
		return nil, store.StageRun{}, nil, nil
	}
	run, ok, err := c.tx.Run(c.ctx, sr.RunID)
	if err != nil || !ok {
		return nil, store.StageRun{}, nil, err
	}
	rc, err := c.runOf(run)
	if err != nil {
		return nil, store.StageRun{}, nil, err
	}
	st, _ := rc.pin.def.Stages.Get(sr.Stage)
	stage, ok := st.(*format.AgentStage)
	if !ok {
		return nil, store.StageRun{}, nil, nil
	}
	return rc, sr, stage, nil
}

// recordTurnEnd records the end o of the turn seen had in flight. On a
// stage run that is no longer working it only records the provider, and
// applies the provider policy; on a working one it classifies the ending
// and continues, pauses, retries or exhausts the attempt. tok is the
// attempt's token, kept out of the error text recorded.
func (c *txc) recordTurnEnd(seen store.StageRun, o adapter.RunOutcome, caps adapter.Capabilities, tok string) error {
	rc, sr, stage, err := c.onTurn(seen)
	if err != nil || rc == nil {
		return err
	}
	detail := object("adapterRunId", sr.AdapterRunID, "ending", string(o.Ending))
	if o.Error != "" {
		detail.Set("error", harnessText(o.Error, tok))
	}
	if o.Runtime != nil {
		sr.Runtime = &store.Runtime{Provider: o.Runtime.Provider, Model: o.Runtime.Model}
		detail.Set("provider", o.Runtime.Provider)
		detail.Set("model", o.Runtime.Model)
	}

	// A turn outside the pipeline's providers pauses that policy. With
	// stage_complete its work stands; without, it is a usage limit.
	var policyPause *pause
	if o.Ending == adapter.EndingOK {
		key, degraded := limits.DegradedPolicy(rc.pin.def.Providers, o.Runtime, caps)
		if o.Runtime != nil {
			detail.Set("degraded", degraded)
		}
		if degraded {
			policyPause = &pause{
				scope: limits.PolicyScope, key: key, until: c.now.Add(limits.DefaultPause),
				reason: "a turn ran on " + o.Runtime.Provider + ", outside the pipeline's providers",
			}
		}
	}

	if !onTurnNow(sr, rc.run) {
		if policyPause != nil {
			if err := c.tx.PutLimit(c.ctx, store.Limit{
				Scope: policyPause.scope, Key: policyPause.key, PausedUntil: policyPause.until,
				Reason: policyPause.reason, SetAt: c.now,
			}); err != nil {
				return err
			}
			detail.Set("paused", policyPause.scope+":"+policyPause.key)
		}
		return c.closeTurn(sr, "turn_ended", detail)
	}

	ending, err := limits.Classify(o, sr)
	if err != nil {
		return err
	}
	turns := object("used", float64(sr.TurnsUsed), "max", float64(stage.Turns.Max))
	if sr.State == store.StateInputRequired {
		return rc.endWaiting(sr, stage, ending, policyPause, o, caps, tok, turns, detail)
	}
	canContinue := sr.TurnsUsed < stage.Turns.Max && !deadlinePassed(sr, c.now)
	if policyPause != nil {
		return rc.pauseAttempt(sr, *policyPause, ending == limits.Continue && canContinue, detail)
	}
	if ending == limits.Continue {
		if canContinue {
			detail.Set("turns", turns)
			return rc.continueAttempt(sr, detail)
		}
		ending = limits.NoResult
		detail.Set("turns", turns)
	}
	if ending == limits.UsageLimited {
		reason, ok := limits.RefusalLine(o.Error)
		if !ok {
			reason = o.Error
		}
		return rc.pauseAttempt(sr, pause{
			scope: limits.ProviderScope, key: limits.RefusedProvider(o.Runtime, caps),
			until: limits.ParseReset(o.Error, c.now), reason: harnessText(reason, tok),
		}, false, detail)
	}
	return rc.endAttempt(sr, policyOf(stage), store.Ending(ending), "", detail)
}

// endWaiting ends the attempt sr whose turn ended while it waited on a
// person, with the ending classified: never continued and never paused,
// since the question went unanswered. An ending that would continue is
// no_result; a usage limit, or a turn outside the pipeline's providers, is
// turn_error, its pause still written for the turns that come after.
func (rc *runc) endWaiting(sr store.StageRun, stage *format.AgentStage, ending string, policyPause *pause,
	o adapter.RunOutcome, caps adapter.Capabilities, tok string, turns, detail *format.Object,
) error {
	p := policyPause
	if p == nil && ending == limits.UsageLimited {
		reason, ok := limits.RefusalLine(o.Error)
		if !ok {
			reason = o.Error
		}
		p = &pause{
			scope: limits.ProviderScope, key: limits.RefusedProvider(o.Runtime, caps),
			until: limits.ParseReset(o.Error, rc.now), reason: harnessText(reason, tok),
		}
	}
	if p != nil {
		if err := rc.tx.PutLimit(rc.ctx, store.Limit{
			Scope: p.scope, Key: p.key, PausedUntil: p.until, Reason: p.reason, SetAt: rc.now,
		}); err != nil {
			return err
		}
		detail.Set("paused", p.scope+":"+p.key)
		ending = limits.TurnError
	}
	if ending == limits.Continue {
		ending = limits.NoResult
		detail.Set("turns", turns)
	}
	return rc.endAttempt(sr, policyOf(stage), store.Ending(ending), "", detail)
}

// closeTurn stops watching the turn of sr, which is no longer working, and
// logs event against it.
func (c *txc) closeTurn(sr store.StageRun, event string, detail *format.Object) error {
	sr.DispatchedAt = time.Time{}
	if err := c.update(&sr); err != nil {
		return err
	}
	return c.appendTransition(stageTransition(sr, sr.State, sr.State, event, c.actorName()), detail)
}

// recordLost ends a working attempt whose turn the harness no longer
// knows, as after a restart that killed it: the attempt is lost and the
// retry policy applies. The token keeps its hash, so a late completion is
// refused.
func (c *txc) recordLost(seen store.StageRun) error {
	rc, sr, stage, err := c.onTurn(seen)
	if err != nil || rc == nil || !onTurnNow(sr, rc.run) {
		return err
	}
	return rc.endAttempt(sr, policyOf(stage), store.EndingLost, "", object("adapterRunId", sr.AdapterRunID))
}

// forgetTurn stops watching a turn there is nothing more to learn about.
func (c *txc) forgetTurn(seen store.StageRun) error {
	sr, ok, err := c.tx.StageRun(c.ctx, seen.ID)
	if err != nil || !ok || !sameTurn(sr, seen) || sr.DispatchedAt.IsZero() {
		return err
	}
	sr.DispatchedAt = time.Time{}
	return c.update(&sr)
}

// timeOut ends the attempt of seen once its deadline has passed, and asks
// the harness to abort the turn it had in flight. Without the capabilities
// (caps nil) the abort request waits in the store for a later tick. actor
// names the transitions; the engine's own when empty.
func (e *Engine) timeOut(ctx context.Context, seen store.StageRun, caps *adapter.Capabilities, actor string) error {
	req, err := e.recordTimeOut(ctx, seen, actor)
	if err != nil {
		return err
	}
	return e.abortTurn(ctx, req, caps)
}

// recordTimeOut commits the timeout of seen's attempt and returns the turn
// to abort, if any.
func (e *Engine) recordTimeOut(ctx context.Context, seen store.StageRun, actor string) (*abortRequest, error) {
	var req *abortRequest
	err := e.commit(ctx, func(c *txc) error {
		c.actor = actor
		var err error
		req, err = c.recordTimeout(seen)
		return err
	})
	return req, err
}

// abortTurn asks the harness to abort the turn of req, when there is one
// and the capabilities are known; otherwise the request waits in the store.
func (e *Engine) abortTurn(ctx context.Context, req *abortRequest, caps *adapter.Capabilities) error {
	if req == nil || caps == nil {
		return nil
	}
	return e.abort(ctx, *req, *caps)
}

// recordTimeout ends an attempt whose deadline passed, and returns the
// harness turn to abort when one was in flight. The token keeps its hash,
// so a late completion is refused as timed out.
func (c *txc) recordTimeout(seen store.StageRun) (*abortRequest, error) {
	rc, sr, stage, err := c.onTurn(seen)
	if err != nil || rc == nil {
		return nil, err
	}
	live := sr.State == store.StateSubmitted && rc.run.Status == store.RunWorking || onTurnNow(sr, rc.run)
	if !live || !deadlinePassed(sr, c.now) {
		return nil, nil
	}
	inFlight := ""
	if sr.State != store.StateSubmitted && !sr.DispatchedAt.IsZero() {
		inFlight = sr.AdapterRunID
	}
	detail := object("deadlineAt", millis(sr.DeadlineAt))
	if inFlight != "" {
		requestAbort(&sr, inFlight, c.now)
		detail.Set("adapterRunId", inFlight)
	}
	if err := rc.endAttempt(sr, policyOf(stage), store.EndingTimeout, "", detail); err != nil {
		return nil, err
	}
	if inFlight == "" {
		return nil, nil
	}
	failed := sr
	failed.State = store.StateFailed
	if err := c.logAbort(failed, "abort_requested", c.actorName(), inFlight); err != nil {
		return nil, err
	}
	return &abortRequest{stageRunID: sr.ID, adapterRunID: inFlight, key: sr.IdempotencyKey}, nil
}
