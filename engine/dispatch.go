package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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
//
// A recorded dispatch is a reservation, and the engine sending it holds a
// lease on it: ReservedUntil, its own now plus leaseCalls call timeouts,
// set when the dispatch is recorded and renewed just before the call. At
// most one engine is in a harness call for a reservation at a time, and
// only that one releases it: another engine leaves a live lease alone and
// takes a lapsed or cleared one by setting it again under the dispatch
// lock. A call the harness answered without a turn clears the lease, so
// the next pass of any one engine sends it again; recording the turn ends
// the reservation. After a crash the reservation waits for its lease to
// lapse. A pause releases only a reservation never sent under its
// sequence: a turn sent before may be live in the harness, whatever became
// of the call. A start error wrapping adapter.ErrMaybeStarted counts as an
// abandoned call, not an answered one.

// leaseCalls is how many call timeouts a lease lasts: the holder renews it
// just before its two calls, openSession and startTurn, each bounded by one
// call timeout, so the third covers recording the turn.
const leaseCalls = 3

// lease is how long this engine's lease on a reservation lasts.
func (e *Engine) lease() time.Duration { return leaseCalls * e.callTimeout }

// CompletionTools are the names of the two tools an agent reports through:
// Complete finishes a stage run and Progress saves a checkpoint. They are
// written in the brief's footer and passed to the harness with each turn.
type CompletionTools struct{ Complete, Progress string }

// The names a host that sets none gets.
const (
	DefaultCompleteTool = brief.DefaultComplete
	DefaultProgressTool = brief.DefaultProgress
)

var toolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

// CheckCompletionTools reports whether t is acceptable as
// Options.CompletionTools: each name, once the defaults fill the empty ones,
// matches the tool-name pattern, and the two differ. New applies the same
// check.
func CheckCompletionTools(t CompletionTools) error {
	_, err := checkCompletionTools(t)
	return err
}

// checkCompletionTools fills the defaults into t and checks both names.
func checkCompletionTools(t CompletionTools) (brief.Tools, error) {
	if t.Complete == "" {
		t.Complete = DefaultCompleteTool
	}
	if t.Progress == "" {
		t.Progress = DefaultProgressTool
	}
	for _, f := range []struct{ field, name string }{{"Complete", t.Complete}, {"Progress", t.Progress}} {
		if !toolNamePattern.MatchString(f.name) {
			return brief.Tools{}, fmt.Errorf("engine: Options.CompletionTools.%s must match %s (%q)", f.field, toolNamePattern, f.name)
		}
	}
	if t.Complete == t.Progress {
		return brief.Tools{}, fmt.Errorf("engine: Options.CompletionTools.Complete and Progress must differ (both %q)", t.Complete)
	}
	return brief.Tools{Complete: t.Complete, Progress: t.Progress}, nil
}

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
	// version is the row's version as this engine last wrote its lease: a
	// row at another version was written since, by whoever, and this
	// engine no longer holds it.
	version int64
	// fresh is set when this pass made the reservation: the row it claimed
	// was no reservation, so the turn was never sent under this dispatch
	// sequence. Only then does a pause found just before the call release
	// it.
	fresh bool
}

// send starts the turn p, whose dispatch the admission transaction
// recorded. A turn started earlier in the pass may have hit a usage limit,
// so the pauses are read again first: a pause holds the stage run instead,
// and so does a deadline passed meanwhile, or a stage run that moved on. A
// start that fails is recorded on the row, which keeps its dispatch
// sequence, so the next tick sends the same message under the same key. A
// call abandoned because ctx ended records nothing, and the lease lapses.
// The error is the store's.
func (e *Engine) send(ctx context.Context, p *prepared, caps adapter.Capabilities) error {
	var (
		sr store.StageRun
		ok bool
	)
	if err := e.commit(ctx, func(c *txc) error {
		var err error
		sr, ok, err = c.recheck(p, caps, e.lease())
		return err
	}); err != nil || !ok {
		// A row written between the recheck's read and its renewal is
		// another engine's now.
		if lostRace(err) {
			return nil
		}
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
		// A call abandoned at the call timeout was not answered and may
		// still be in the harness, and so may one the harness says may
		// have started (its answer was lost): its lease stays until it
		// lapses.
		var timedOut *timeoutError
		abandoned := errors.As(err, &timedOut) || errors.Is(err, adapter.ErrMaybeStarted)
		return e.commit(ctx, func(c *txc) error {
			return c.recordStartError(p, harnessText(errorText(err), p.token), abandoned)
		})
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

// recheck is the stage run of p as it is now, with ok true when this
// engine still holds it, it still waits for the turn p, under p's
// dispatch, and no pause holds it; the lease is then renewed for the call.
// A row written since this engine's lease, by anyone, is no longer held
// and is left as it is: every write moves the version on, so the version
// alone tells a cancel, a recorded turn or another engine's take-over. A
// pause on a reservation this pass made is recorded, as recordWait records
// it, which releases the reservation: no turn was sent under its sequence.
// A reservation taken over (after an abandoned call, a start error or a
// restart) may have a turn live in the harness under the same sequence: it
// is not sent, it stays reserved, so it keeps its lane and session slot for
// the rest of the pause, and only this engine's lease is cleared, so the
// next pass of any one engine tries again.
func (c *txc) recheck(p *prepared, caps adapter.Capabilities, lease time.Duration) (store.StageRun, bool, error) {
	sr, ok, err := c.tx.StageRun(c.ctx, p.stageRunID)
	if err != nil || !ok || sr.Version != p.version {
		return store.StageRun{}, false, err
	}
	lims, err := c.tx.Limits(c.ctx, c.now)
	if err != nil {
		return store.StageRun{}, false, err
	}
	if reason, held := limits.PauseReason(sr, p.providers, lims, caps, c.now); held {
		if p.fresh {
			return store.StageRun{}, false, c.writeWait(sr, reason, true)
		}
		sr.ReservedUntil = time.Time{}
		return store.StageRun{}, false, c.update(&sr)
	}
	sr.ReservedUntil = c.now.Add(lease)
	if err := c.update(&sr); err != nil {
		return store.StageRun{}, false, err
	}
	p.version = sr.Version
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
			IdempotencyKey: p.key, Tools: []string{e.completionTools.Complete, e.completionTools.Progress},
		})
	}, e.abandoned)
	if err == nil && runID == "" {
		err = errNoRunID
	}
	return clip(runID), err
}

// prepareTurn is step one: it records the dispatch of sr, a submitted
// stage run the transaction claimed and read, with this engine's lease on
// it until until, returning the turn to start, or nil when there is none.
// The token is derived from the attempt, so a resent message is the same
// one and a later turn carries the first turn's token. Store errors come
// back, and the row is tried again on the next tick; only a brief that can
// never be rendered rejects the stage run.
func (c *txc) prepareTurn(secret []byte, sr store.StageRun, caps adapter.Capabilities, until time.Time) (*prepared, error) {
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
		text = brief.RenderContinuation(sr.ProgressNote, tok, &stage.Outcomes, c.tools)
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
	if seq != sr.DispatchSeq {
		sr.DispatchSeq, sr.AdapterRunID = seq, ""
	}
	sr.TokenHash, sr.ReservedUntil = hash, until
	if err := c.update(&sr); err != nil {
		return nil, err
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
		key: token.TurnKey(sr.IdempotencyKey, seq), token: tok, version: sr.Version,
	}, nil
}

// firstTurn is the message of an attempt's first turn: its brief, with the
// supervisor's note above it when the visit carries one and the retry note
// when the attempt is a retry, or why the brief can never be rendered. The
// notes are functions of the stored log and previous attempt, so a resent
// message is the same one.
func (rc *runc) firstTurn(sr store.StageRun, stage *format.AgentStage, tok string) (text, refused string, err error) {
	template, ok := rc.pin.briefs[stage.Brief]
	if !ok {
		return "", "brief " + stage.Brief + " is missing from the definition", nil
	}
	data, err := rc.textData(&stage.Outcomes)
	if err != nil {
		return "", "", err
	}
	text, err = brief.RenderBrief(template, brief.Data{TextData: data, Token: tok, Tools: rc.tools})
	if err != nil {
		return "", "brief " + stage.Brief + " cannot be rendered: " + errorText(err), nil
	}
	note, err := rc.supervisorNote(sr)
	if err != nil {
		return "", "", err
	}
	var retry *store.Ending
	if sr.RetryIndex > 0 {
		prev, _, err := rc.tx.FindStageRun(rc.ctx, store.AttemptKey{
			RunID: sr.RunID, Stage: sr.Stage, Visit: sr.Visit, RetryIndex: sr.RetryIndex - 1,
		})
		if err != nil {
			return "", "", err
		}
		retry = &prev.Ending
	}
	return brief.WithNotes(text, note, retry), "", nil
}

// recordStartError records a turn that could not be started. A row that is
// still a reservation but was written since this engine's lease, as by
// another engine that took it over once the lease lapsed, is left as it
// is, so a late answer does not move the row under its new holder. A row
// that moved on (canceled, say) is not reserved by anyone: the failure is
// recorded against its real state. The text is the error as harnessText
// keeps it, so it compares with the stored one. When the harness answered
// the call, it has ended, so the lease is cleared, and the next pass of any
// one engine sends the turn again. An abandoned call (no answer within the
// call timeout) may still be in the harness: the lease is kept until it
// lapses. The error is logged once, and again only when it changes, so a
// harness down for hours does not grow the log every tick.
func (c *txc) recordStartError(p *prepared, text string, abandoned bool) error {
	sr, ok, err := c.tx.StageRun(c.ctx, p.stageRunID)
	if err != nil || !ok || (sr.Version != p.version && reservation(sr)) {
		return err
	}
	release := !abandoned && !sr.ReservedUntil.IsZero()
	if sr.StartError == text && !release {
		return nil
	}
	logged := sr.StartError != text
	sr.StartError = text
	if release {
		sr.ReservedUntil = time.Time{}
	}
	if err := c.update(&sr); err != nil || !logged {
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
// meets that: recording the dispatch clears the turn it held. The turn is
// recorded whatever the row's version: an engine whose lease lapsed may
// record it while another engine, which took the reservation over, is in
// its own call for it. Ending the reservation there is safe only because
// both calls carry the same turn key, which the harness deduplicates into
// one turn.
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
	// The reservation ends with its turn recorded.
	sr.ReservedUntil = time.Time{}
	sr.TurnsUsed++
	if sr.StartedAt.IsZero() {
		sr.StartedAt = c.now
	}
	sr.DispatchedAt = c.now
}
