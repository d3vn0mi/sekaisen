package engine

import (
	"context"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

// Cancel cancels a run, in one transaction: the live stage run and the run
// move to canceled, an open gate is resolved by canceled:<actor>, and the
// definition's on_cancel action, when it names one, is submitted to run
// once. The live stage run keeps its token hash, so a later completion is
// recognised and refused. A turn in flight is then asked to abort, where
// the harness can; when the harness cannot be reached, or the engine is
// completion-only, the request waits in the store for a dispatching
// engine's tick.
//
// The cancel action is a stage run of that action stage keyed
// <run>:cancel instead of by its attempt. The key is unique, so the action
// is submitted once per run, and a crash before it runs leaves it for the
// tick to run under the same key. It is the one stage run the tick runs on
// a canceled run; it never retries and never moves the run on.
//
// A missing actor wraps ErrInvalid, a run the store does not hold
// ErrUnknownRun, and a run that has ended ErrRunEnded. Any other error is
// the store's; a transaction that keeps losing to concurrent ones is tried
// four times in all, then the error wraps store.ErrConflict.
func (e *Engine) Cancel(ctx context.Context, runID, actor string) error {
	if actor == "" {
		return refuse(ErrInvalid, "cancel needs who canceled the run")
	}
	var req *abortRequest
	if err := e.commitRetrying(ctx, func(c *txc) error {
		var err error
		req, err = c.cancelRun(runID, actor)
		return err
	}); err != nil || req == nil || e.completionOnly || e.harness == nil {
		// A completion-only engine never calls the harness, even one it
		// was given: a dispatching engine's tick asks for the abort.
		return err
	}
	caps, err := e.capabilities(ctx)
	if err != nil {
		return nil // the request is in the store; the tick asks once it can
	}
	return e.abort(ctx, *req, caps)
}

// cancelRun is the body of Cancel. It returns the turn to abort, if one was
// in flight.
func (c *txc) cancelRun(runID, actor string) (*abortRequest, error) {
	run, ok, err := c.tx.Run(c.ctx, runID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, refuse(ErrUnknownRun, "unknown run %s", runID)
	}
	if run.Status != store.RunWorking && run.Status != store.RunInputRequired {
		return nil, refuse(ErrRunEnded, "run %s already ended (%s)", runID, run.Status)
	}
	rc, err := c.runOf(run)
	if err != nil {
		return nil, err
	}
	live, ok, err := c.tx.LiveStageRun(c.ctx, runID)
	if err != nil {
		return nil, err
	}
	var req *abortRequest
	if ok {
		if req, err = rc.cancelLive(live, actor); err != nil {
			return nil, err
		}
	}
	if err := rc.endRunWith(run.CurrentStage, store.RunCanceled, actor, "run_canceled",
		object("stage", run.CurrentStage)); err != nil {
		return nil, err
	}
	return req, rc.submitCancelAction(actor)
}

// cancelLive moves the run's live stage run to canceled, requests the abort
// of its turn in flight and resolves its open gate.
func (rc *runc) cancelLive(sr store.StageRun, actor string) (*abortRequest, error) {
	var req *abortRequest
	if sr.State == store.StateWorking && !sr.DispatchedAt.IsZero() && sr.AdapterRunID != "" {
		req = &abortRequest{stageRunID: sr.ID, adapterRunID: sr.AdapterRunID, key: sr.IdempotencyKey}
	}
	from := sr.State
	sr.EndedAt = rc.now
	sr.DispatchedAt = time.Time{}
	sr.WaitReason = ""
	sr.WakeAt = time.Time{}
	if req != nil {
		requestAbort(&sr, req.adapterRunID, rc.now)
	}
	if err := rc.move(&sr, store.StateCanceled); err != nil {
		return nil, err
	}
	detail := format.NewObject()
	if req != nil {
		detail.Set("adapterRunId", req.adapterRunID)
	}
	if err := rc.appendTransition(stageTransition(sr, from, store.StateCanceled, "stage_canceled", actor), detail); err != nil {
		return nil, err
	}
	if req != nil {
		if err := rc.logAbort(sr, "abort_requested", actor, req.adapterRunID); err != nil {
			return nil, err
		}
	}
	gate, ok, err := rc.tx.Gate(rc.ctx, sr.ID)
	if err != nil {
		return nil, err
	}
	if ok && gate.ResolvedBy == "" {
		gate.ResolvedBy, gate.ResolvedAt, gate.PollAt = "canceled:"+actor, rc.now, time.Time{}
		if err := rc.tx.PutGate(rc.ctx, gate); err != nil {
			return nil, err
		}
	}
	return req, nil
}

// submitCancelAction submits the run's on_cancel action, or logs that
// on_cancel names a stage that is not an action. It does not go through
// submit: the run has ended and its current stage stays where it ended.
func (rc *runc) submitCancelAction(actor string) error {
	def := rc.pin.def
	if def.OnCancel == nil {
		return nil
	}
	target := *def.OnCancel
	stage, _ := def.Stages.Get(target)
	if _, ok := stage.(*format.ActionStage); !ok {
		return rc.appendTransition(store.Transition{
			RunID: rc.run.ID, From: string(store.RunCanceled), To: string(store.RunCanceled),
			Event: "cancel_action_skipped", Actor: actor,
		}, object("stage", target, "reason", "onCancel does not name an action"))
	}
	visits, err := rc.tx.MaxVisit(rc.ctx, rc.run.ID, target)
	if err != nil {
		return err
	}
	sr, err := rc.newAttempt(target, visits+1, 0)
	if err != nil {
		return err
	}
	if sr, err = rc.insertStageRun(sr, store.InsertOptions{CancelAction: true}); err != nil {
		return err
	}
	return rc.appendTransition(stageTransition(sr, "", store.StateSubmitted, "stage_submitted", actor),
		object("onCancel", true))
}
