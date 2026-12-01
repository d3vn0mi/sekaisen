package engine

import (
	"context"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

// Turns: what the engine decides about an agent stage run's turn, each the
// body of one transaction. The harness calls happen around them; every
// body re-reads the stage run and does nothing when it moved on since the
// harness was asked.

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

// timeOut ends the attempt of seen once its deadline has passed, and asks
// the harness to abort the turn it had in flight.
func (e *Engine) timeOut(ctx context.Context, seen store.StageRun, caps adapter.Capabilities) error {
	var req *abortRequest
	if err := e.commit(ctx, func(c *txc) error {
		var err error
		req, err = c.recordTimeout(seen)
		return err
	}); err != nil || req == nil {
		return err
	}
	return e.abort(ctx, *req, caps)
}

// recordTimeout ends an attempt whose deadline passed, and returns the
// harness turn to abort when one was in flight. The token keeps its hash,
// so a late completion is refused as timed out.
func (c *txc) recordTimeout(seen store.StageRun) (*abortRequest, error) {
	rc, sr, stage, err := c.onTurn(seen)
	if err != nil || rc == nil {
		return nil, err
	}
	live := sr.State == store.StateWorking || sr.State == store.StateSubmitted
	if !live || rc.run.Status != store.RunWorking || !deadlinePassed(sr, c.now) {
		return nil, nil
	}
	inFlight := ""
	if sr.State == store.StateWorking && !sr.DispatchedAt.IsZero() {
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
