package engine

import (
	"context"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/store"
)

// A harness turn to abort is recorded on its stage run (AbortRunID) in the
// transaction that decided it, and cleared once the harness has answered,
// cannot abort at all, or has failed maxAbortAttempts calls. The request
// lives in the store, so one a crash interrupted is asked again by the next
// engine.

const (
	// maxAbortAttempts is how many failed abort calls give a request up.
	maxAbortAttempts = 5
	abortBackoff     = time.Minute
	abortBackoffCap  = 30 * time.Minute
	// abortBudget is how long, on the engine's clock, a tick goes on
	// starting abort calls; the rest wait for the next tick.
	abortBudget = 10 * time.Second
)

// abortBackoffAfter is the wait before the next abort call after failed
// failed ones: a minute, doubling, at most 30 minutes.
func abortBackoffAfter(failed int) time.Duration {
	d := abortBackoff
	for i := 1; i < failed && d < abortBackoffCap; i++ {
		d *= 2
	}
	return min(d, abortBackoffCap)
}

// abortRequest is a harness turn to abort and the stage run it belongs to.
type abortRequest struct {
	stageRunID   string
	adapterRunID string
	// key is the attempt's idempotency key, which its token is derived
	// from, so an error text echoing the token can be cleaned.
	key string
}

// requestAbort records on sr a new abort request for the turn, due at
// once.
func requestAbort(sr *store.StageRun, adapterRunID string, now time.Time) {
	sr.AbortRunID, sr.AbortAttempts, sr.AbortNextAt = adapterRunID, 0, now
}

// logAbort logs an abort event against sr in the state it is now in.
func (c *txc) logAbort(sr store.StageRun, event, actor string, adapterRunID string, extra ...any) error {
	return c.appendTransition(stageTransition(sr, sr.State, sr.State, event, actor),
		object(append([]any{"adapterRunId", adapterRunID}, extra...)...))
}

// settleAbort drops an abort request the harness has answered, or one it
// can never take, and logs how it ended. reason is empty when the harness
// answered.
func (c *txc) settleAbort(req abortRequest, aborted bool, reason string) error {
	sr, ok, err := c.tx.StageRun(c.ctx, req.stageRunID)
	if err != nil || !ok || sr.AbortRunID != req.adapterRunID {
		return err
	}
	logged := sr
	sr.AbortRunID, sr.AbortNextAt = "", time.Time{}
	if err := c.update(&sr); err != nil {
		return err
	}
	extra := []any{"aborted", aborted}
	if reason != "" {
		extra = append(extra, "reason", reason)
	}
	return c.logAbort(logged, "abort_settled", c.actorName(), req.adapterRunID, extra...)
}

// failAbort counts a failed abort call: the next one waits out a doubling
// backoff, and after maxAbortAttempts failures the request is given up and
// logged. text is the call's error as harnessText keeps it.
func (c *txc) failAbort(req abortRequest, text string) error {
	sr, ok, err := c.tx.StageRun(c.ctx, req.stageRunID)
	if err != nil || !ok || sr.AbortRunID != req.adapterRunID {
		return err
	}
	logged := sr
	sr.AbortAttempts++
	abandon := sr.AbortAttempts >= maxAbortAttempts
	if abandon {
		sr.AbortRunID, sr.AbortNextAt = "", time.Time{}
	} else {
		sr.AbortNextAt = c.now.Add(abortBackoffAfter(sr.AbortAttempts))
	}
	if err := c.update(&sr); err != nil || !abandon {
		return err
	}
	return c.logAbort(logged, "abort_abandoned", c.actorName(), req.adapterRunID,
		"attempts", float64(sr.AbortAttempts), "error", text)
}

// flushAborts asks for the stored aborts that are due, earliest first, so
// one in backoff never crowds out the others. It stops starting calls once
// abortBudget has passed on the engine's clock. What one abort could not
// record is reported and does not stop the others; one that lost a race to
// another writer is not reported, and is read again on a later pass. The
// error is the store's, met reading the aborts due, or ctx's once it ends.
func (e *Engine) flushAborts(ctx context.Context, caps adapter.Capabilities) error {
	started := instant(e.clock.Now())
	var due []store.StageRun
	if err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		due, err = tx.ListStageRuns(ctx, store.StageRunFilter{AbortDueBy: started, Limit: tickBatch})
		return err
	}); err != nil {
		return err
	}
	for _, sr := range due {
		if e.clock.Now().Sub(started) >= abortBudget {
			return nil
		}
		if sr.AbortRunID == "" {
			continue
		}
		if err := e.abort(ctx, abortRequest{stageRunID: sr.ID, adapterRunID: sr.AbortRunID, key: sr.IdempotencyKey}, caps); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e.reportFailure(err)
		}
	}
	return ctx.Err()
}

// abort asks the harness to stop a turn, where it can. The request is
// dropped, and logged, once the harness answers or when it cannot abort at
// all. A call that fails is reported and asked again after a doubling
// backoff. A call abandoned because ctx ended leaves the request as it is.
// The error is the store's.
func (e *Engine) abort(ctx context.Context, req abortRequest, caps adapter.Capabilities) error {
	if !e.startAbort(req.adapterRunID) {
		return nil
	}
	defer e.endAbort(req.adapterRunID)
	aborter, can := e.harness.(adapter.Aborter)
	if !caps.CanAbort || !can {
		return e.commit(ctx, func(c *txc) error {
			return c.settleAbort(req, false, "the harness cannot abort turns")
		})
	}
	aborted, err := call(ctx, e.callTimeout, "abortTurn", func(ctx context.Context) (bool, error) {
		return aborter.AbortTurn(ctx, req.adapterRunID)
	}, e.abandoned)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		text := e.harnessError(err, req.key)
		e.report("aborting turn "+req.adapterRunID+": "+text, nil)
		return e.commit(ctx, func(c *txc) error { return c.failAbort(req, text) })
	}
	return e.commit(ctx, func(c *txc) error { return c.settleAbort(req, aborted, "") })
}

// startAbort marks the turn as being aborted now, or reports false when an
// abort of it is already being asked.
func (e *Engine) startAbort(adapterRunID string) bool {
	e.abortMu.Lock()
	defer e.abortMu.Unlock()
	if e.aborting[adapterRunID] {
		return false
	}
	e.aborting[adapterRunID] = true
	return true
}

func (e *Engine) endAbort(adapterRunID string) {
	e.abortMu.Lock()
	defer e.abortMu.Unlock()
	delete(e.aborting, adapterRunID)
}
