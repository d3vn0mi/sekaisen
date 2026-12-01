package engine

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/limits"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
)

// A turn is dispatched in three steps, so a crash at any point is
// recoverable: record the dispatch (its sequence and the token hash), in
// the agent pass's admission transaction, call the harness outside any
// transaction, then record the turn. A dispatch recorded without its turn
// is sent again under the same turn key, so a harness that did accept it
// drops the duplicate.

// completionTools are the tools a dispatched turn needs to report back.
var completionTools = []string{"stage_complete", "stage_progress"}

// errNoRunID is a harness that started a turn without naming it. An empty
// run id means no turn in the store, so the start counts as failed.
var errNoRunID = errors.New("the harness returned no run id")

// errNoSecret is a dispatch on an engine that derives no token.
var errNoSecret = errors.New("a completion-only engine starts no turns")

// prepared is a turn to start, as step one recorded it.
type prepared struct {
	stageRunID  string
	attempt     int
	dispatchSeq int
	agent       string
	sessionKey  string
	message     string
	cap         time.Duration
	// key is the turn key the harness deduplicates on.
	key string
	// token is the attempt's token, the message carries it; it is kept out
	// of every error text the harness answers with.
	token string
	// providers are the provider policy of the run's definition.
	providers format.Providers
	// own is set when this pass made the reservation: the row was no
	// reservation before the pass recorded its dispatch. Only then does a
	// pause found just before the call release it.
	own bool
}

// send starts the turn p, whose dispatch the admission transaction
// recorded. A turn started earlier in the pass may have hit a usage limit,
// so the pauses are read again first: a pause holds the stage run instead,
// and so does a deadline passed meanwhile, or a stage run that moved on. A
// start that fails is recorded on the row, which keeps its dispatch
// sequence, so the next tick sends the same message under the same key. A
// call abandoned because ctx ended records nothing. The error is the
// store's.
func (e *Engine) send(ctx context.Context, p *prepared, caps adapter.Capabilities) error {
	var (
		sr store.StageRun
		ok bool
	)
	if err := e.commit(ctx, func(c *txc) error {
		var err error
		sr, ok, err = c.recheck(p, caps)
		return err
	}); err != nil || !ok {
		return err
	}
	if deadlinePassed(sr, instant(e.clock.Now())) {
		return e.timeOut(ctx, sr, &caps, "")
	}
	runID, err := e.startTurn(ctx, p)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return e.commit(ctx, func(c *txc) error { return c.recordStartError(p, harnessText(errorText(err), p.token)) })
	}
	var req *abortRequest
	if err := e.commit(ctx, func(c *txc) error {
		var err error
		req, err = c.recordTurn(p, runID)
		return err
	}); err != nil || req == nil {
		return err
	}
	return e.abort(ctx, *req, caps)
}

// recheck is the stage run of p as it is now, with ok true when it still
// waits for the turn p, under p's dispatch, and no pause holds it. A pause
// that does is recorded, as recordWait records it, when this pass made the
// reservation. Any other reservation is left as it is and not sent: the
// engine that made it may be inside its harness call, and a pause would
// free its lane and session slot before that turn is recorded.
func (c *txc) recheck(p *prepared, caps adapter.Capabilities) (store.StageRun, bool, error) {
	sr, ok, err := c.tx.StageRun(c.ctx, p.stageRunID)
	if err != nil || !ok || sr.State != store.StateSubmitted || sr.Attempt != p.attempt ||
		sr.DispatchSeq != p.dispatchSeq || sr.AdapterRunID != "" {
		return store.StageRun{}, false, err
	}
	lims, err := c.tx.Limits(c.ctx, c.now)
	if err != nil {
		return store.StageRun{}, false, err
	}
	if reason, held := limits.PauseReason(sr, p.providers, lims, caps, c.now); held {
		if !p.own {
			return store.StageRun{}, false, nil
		}
		return store.StageRun{}, false, c.writeWait(sr, reason, true)
	}
	return sr, true, nil
}

// startTurn is step two: the session opened and the turn started, each
// call bounded by the call timeout. The run id the harness names is clipped
// like an error text before anything keeps it.
func (e *Engine) startTurn(ctx context.Context, p *prepared) (string, error) {
	if _, err := call(ctx, e.callTimeout, "openSession", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, e.harness.OpenSession(ctx, p.agent, p.sessionKey)
	}, e.abandoned); err != nil {
		return "", err
	}
	runID, err := call(ctx, e.callTimeout, "startTurn", func(ctx context.Context) (string, error) {
		return e.harness.StartTurn(ctx, adapter.StartTurn{
			Agent: p.agent, SessionKey: p.sessionKey, Message: p.message, Cap: p.cap,
			IdempotencyKey: p.key, Tools: slices.Clone(completionTools),
		})
	}, e.abandoned)
	if err == nil && runID == "" {
		err = errNoRunID
	}
	return clip(runID), err
}

// prepareTurn is step one: it records the dispatch of sr, a submitted
// stage run the transaction claimed and read, returning the turn to start,
// or nil when there is none. The token is derived from the attempt, so a
// resent message is the same one and a later turn carries the first turn's
// token. Store errors come back, and the row is tried again on the next
// tick; only a brief that can never be rendered rejects the stage run.
func (c *txc) prepareTurn(secret []byte, sr store.StageRun, caps adapter.Capabilities) (*prepared, error) {
	run, ok, err := c.tx.Run(c.ctx, sr.RunID)
	if err != nil || !ok || run.Status != store.RunWorking {
		return nil, err
	}
	rc, err := c.runOf(run)
	if err != nil {
		return nil, err
	}
	st, _ := rc.pin.def.Stages.Get(sr.Stage)
	stage, ok := st.(*format.AgentStage)
	if !ok {
		return nil, nil
	}
	inputs, err := rc.inputs()
	if err != nil {
		return nil, err
	}
	if secret == nil {
		return nil, errNoSecret
	}
	tok := token.Derive(secret, sr.IdempotencyKey)
	hash := token.Hash(tok)
	text := ""
	if sr.TurnsUsed == 0 {
		var refused string
		if text, refused, err = rc.firstTurn(sr, stage, tok); err != nil {
			return nil, err
		}
		if refused != "" {
			return nil, rc.rejectStageRun(sr, refused)
		}
	} else {
		text = brief.RenderContinuation(sr.ProgressNote, tok, &stage.Outcomes)
	}

	// The hash is set when the attempt is first dispatched. Another one
	// means the secret changed, as after a restart without a configured
	// secret. A turn the harness may hold carries the old token, so the new
	// message goes out under a new turn key rather than being deduplicated
	// into that turn, and the change is logged.
	rederived := sr.TokenHash != "" && sr.TokenHash != hash
	unrecorded := sr.DispatchSeq > 0 && sr.AdapterRunID == ""
	seq := sr.DispatchSeq + 1
	if unrecorded && !rederived {
		seq = sr.DispatchSeq
	}
	fromSeq := sr.DispatchSeq
	if sr.TokenHash != hash || seq != sr.DispatchSeq {
		if seq != sr.DispatchSeq {
			sr.DispatchSeq, sr.AdapterRunID = seq, ""
		}
		sr.TokenHash = hash
		if err := c.update(&sr); err != nil {
			return nil, err
		}
	}
	if rederived {
		if err := c.appendTransition(stageTransition(sr, sr.State, sr.State, "token_rederived", engineActor),
			object("fromSeq", float64(fromSeq), "toSeq", float64(seq))); err != nil {
			return nil, err
		}
	}
	turnCap := caps.TurnCap
	if stage.Turns.Cap != nil {
		turnCap = *stage.Turns.Cap
	}
	return &prepared{
		stageRunID: sr.ID, attempt: sr.Attempt, dispatchSeq: seq, agent: stage.Agent,
		sessionKey: sessionKey(run.ID, inputs, stage), message: text, cap: turnCap,
		key: token.TurnKey(sr.IdempotencyKey, seq), token: tok,
	}, nil
}

// firstTurn is the message of an attempt's first turn: its brief, with the
// retry note above it when the attempt is a retry, or why the brief can
// never be rendered. The note is a function of the stored previous
// attempt, so a resent message is the same one.
func (rc *runc) firstTurn(sr store.StageRun, stage *format.AgentStage, tok string) (text, refused string, err error) {
	template, ok := rc.pin.briefs[stage.Brief]
	if !ok {
		return "", "brief " + stage.Brief + " is missing from the definition", nil
	}
	data, err := rc.textData(&stage.Outcomes)
	if err != nil {
		return "", "", err
	}
	text, err = brief.RenderBrief(template, brief.Data{TextData: data, Token: tok})
	if err != nil {
		return "", "brief " + stage.Brief + " cannot be rendered: " + errorText(err), nil
	}
	if sr.RetryIndex == 0 {
		return text, "", nil
	}
	prev, _, err := rc.tx.FindStageRun(rc.ctx, store.AttemptKey{
		RunID: sr.RunID, Stage: sr.Stage, Visit: sr.Visit, RetryIndex: sr.RetryIndex - 1,
	})
	if err != nil {
		return "", "", err
	}
	return brief.WithRetryNote(text, prev.Ending), "", nil
}

// recordStartError records a turn that could not be started against the
// stage run in the state it is now in; text is the error as harnessText
// keeps it, so it compares with the stored one. It is logged once, and again only
// when its error changes, so a harness down for hours does not grow the
// log every tick.
func (c *txc) recordStartError(p *prepared, text string) error {
	sr, ok, err := c.tx.StageRun(c.ctx, p.stageRunID)
	if err != nil || !ok || sr.StartError == text {
		return err
	}
	sr.StartError = text
	if err := c.update(&sr); err != nil {
		return err
	}
	return c.appendTransition(stageTransition(sr, sr.State, sr.State, "turn_start_failed", engineActor),
		object("dispatchSeq", float64(p.dispatchSeq), "error", text))
}

// recordTurn is step three: the stage run moves to working on the turn
// adapterRunID. When it moved on while the harness was starting the turn,
// an agent that already completed it keeps its turn, and any other turn is
// to be aborted: recordTurn then returns the abort request. A stage run
// that already holds this very turn under this dispatch, as when another
// engine sent the same turn key meanwhile and recorded the answer first,
// is left as it is, whatever happened to the turn since. One engine never
// meets that: recording the dispatch clears the turn it held.
func (c *txc) recordTurn(p *prepared, adapterRunID string) (*abortRequest, error) {
	sr, ok, err := c.tx.StageRun(c.ctx, p.stageRunID)
	if err != nil || !ok {
		return nil, err
	}
	var deadline *time.Duration
	if run, ok, err := c.tx.Run(c.ctx, sr.RunID); err != nil {
		return nil, err
	} else if ok {
		pin, err := c.pinned(run)
		if err != nil {
			return nil, err
		}
		if st, _ := pin.def.Stages.Get(sr.Stage); st != nil {
			if a, ok := st.(*format.AgentStage); ok {
				deadline = a.Deadline
			}
		}
	}
	if sr.AdapterRunID == adapterRunID && sr.DispatchSeq == p.dispatchSeq {
		return nil, nil
	}
	detail := object("adapterRunId", adapterRunID, "dispatchSeq", float64(p.dispatchSeq), "idempotencyKey", p.key)
	if sr.State == store.StateSubmitted && sr.Attempt == p.attempt && sr.DispatchSeq == p.dispatchSeq {
		c.takeTurn(&sr, p, adapterRunID)
		sr.WaitReason, sr.StartError = "", ""
		if sr.DeadlineAt.IsZero() && deadline != nil {
			sr.DeadlineAt = instant(c.now.Add(*deadline))
		}
		if err := c.move(&sr, store.StateWorking); err != nil {
			return nil, err
		}
		return nil, c.appendTransition(stageTransition(sr, store.StateSubmitted, store.StateWorking, "turn_started", engineActor), detail)
	}
	completed := sr.State == store.StateCompleted
	if completed {
		// Its turn's end is still read, for the provider it ran on.
		c.takeTurn(&sr, p, adapterRunID)
	} else {
		requestAbort(&sr, adapterRunID, c.now)
	}
	if err := c.update(&sr); err != nil {
		return nil, err
	}
	if err := c.appendTransition(stageTransition(sr, sr.State, sr.State, "turn_start_superseded", engineActor), detail); err != nil {
		return nil, err
	}
	if completed {
		return nil, nil
	}
	if err := c.logAbort(sr, "abort_requested", engineActor, adapterRunID); err != nil {
		return nil, err
	}
	return &abortRequest{stageRunID: sr.ID, adapterRunID: adapterRunID, key: sr.IdempotencyKey}, nil
}

// takeTurn records on sr the turn adapterRunID as started now.
func (c *txc) takeTurn(sr *store.StageRun, p *prepared, adapterRunID string) {
	sr.AdapterRunID, sr.SessionKey = adapterRunID, p.sessionKey
	sr.TurnsUsed++
	if sr.StartedAt.IsZero() {
		sr.StartedAt = c.now
	}
	sr.DispatchedAt = c.now
}
