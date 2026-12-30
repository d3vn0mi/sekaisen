package engine

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/fields"
	"github.com/d3vn0mi/sekaisen/internal/jstext"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
)

// CompleteParams are what an agent passes to stage_complete.
type CompleteParams struct {
	// Token is the completion token the attempt's brief carries.
	Token string
	// Outcome is one of the stage's declared outcomes.
	Outcome string
	// CallerAgent is the agent the harness says is calling, checked against
	// the stage's agent; empty when the harness does not say. It is clipped
	// to 1,000 UTF-16 code units before any use.
	CallerAgent string
	// Fields is the outcome's fields as JSON text; nil when not given,
	// which is read as {}.
	Fields json.RawMessage
	// Artifacts name where large results live; nil when not given, empty
	// when given empty.
	Artifacts []string
}

// ProgressParams are what an agent passes to stage_progress.
type ProgressParams struct {
	Token string
	// Note is the checkpoint a later turn starts from.
	Note string
	// CallerAgent is as in CompleteParams.
	CallerAgent string
}

// Result is the answer to a completion or a progress note. A refusal has
// OK false and Error saying why, to show to the agent, which may call
// again.
type Result struct {
	OK bool
	// Next is the stage the run moved to (an end stage's id when the run
	// ended there); empty when the run failed without reaching one, and
	// for a progress note.
	Next string
	// Applied is "now" for a change made by this call and "already" for a
	// repeat of the completion that was applied.
	Applied string
	Error   string
	// Retry is true on a refusal of a call that lost a race to another
	// transaction: the same call may go through when made again.
	Retry bool
}

// The values of Result.Applied.
const (
	appliedNow     = "now"
	appliedAlready = "already"
)

// stageChanged is the refusal of a call that lost a race to another
// transaction on the same stage run or run.
const stageChanged = "the stage changed meanwhile; call again"

func deny(text string) Result { return Result{Error: text} }

// Complete records an agent's completion of its attempt and moves the run
// on by the outcome's next, in one transaction, after the checks of
// stage_complete in their order: the arguments (fields text over 1 MiB is
// refused before it is decoded), the token, an attempt that has not ended
// (a refusal is logged as completion_refused, once per stage run and again
// when the reason changes), the caller, a repeat of the completion already
// applied (answered again, changing nothing), a working run, the outcome,
// and its fields and artifacts.
//
// A refusal is a Result, never an error. The error is the store's, a
// pinned definition that does not load again, or fields that cannot be
// checked (a schema the validator refuses, or a validation that cannot
// finish); the stage is then unchanged.
func (e *Engine) Complete(ctx context.Context, p CompleteParams) (Result, error) {
	p.CallerAgent = clip(p.CallerAgent)
	if p.Token == "" {
		return deny("token is required"), nil
	}
	if p.Outcome == "" {
		return deny("outcome is required"), nil
	}
	if bad := fields.CheckArtifacts(p.Artifacts); bad != "" {
		return deny(bad), nil
	}
	if len(p.Fields) > fields.MaxFieldsTextBytes {
		return deny("fields are larger than 1 MiB; put large content in an artifact and pass its location"), nil
	}
	in := completion{p: p, fields: format.NewObject()}
	if p.Fields != nil {
		v, err := format.DecodeJSON(p.Fields)
		if err != nil {
			in.notJSON = "fields are not JSON: " + err.Error()
		} else {
			in.fields = v
		}
	}
	var res Result
	err := e.commit(ctx, func(c *txc) error {
		var err error
		res, err = c.complete(in)
		return err
	})
	return answer(res, err)
}

// Progress saves an agent's checkpoint note on its attempt and logs a
// progress transition. The note must not be blank and is at most 64 KiB;
// the token is checked as Complete checks it (an ended attempt is logged as
// progress_refused), and a completed attempt refuses it. Refusals and
// errors are as for Complete.
func (e *Engine) Progress(ctx context.Context, p ProgressParams) (Result, error) {
	p.CallerAgent = clip(p.CallerAgent)
	if p.Token == "" {
		return deny("token is required"), nil
	}
	if jstext.Trim(p.Note) == "" {
		return deny("note is required: say what is done and what is next"), nil
	}
	if len(p.Note) > fields.MaxNoteBytes {
		return deny("note is larger than 64 KiB; shorten it"), nil
	}
	var res Result
	err := e.commit(ctx, func(c *txc) error {
		var err error
		res, err = c.progress(p)
		return err
	})
	return answer(res, err)
}

// answer is the result of a completion body: one that lost a race to
// another transaction rolled back and is refused, so the agent calls again.
func answer(res Result, err error) (Result, error) {
	switch {
	case errors.Is(err, store.ErrConflict):
		return Result{Error: stageChanged, Retry: true}, nil
	case err != nil:
		return Result{}, err
	}
	return res, nil
}

// completion is a stage_complete call with its fields decoded: {} when
// none were given, and notJSON the refusal when they are not JSON.
type completion struct {
	p       CompleteParams
	fields  any
	notJSON string
}

func (c *txc) complete(in completion) (Result, error) {
	t, err := c.byToken(in.p.Token, in.p.CallerAgent, "completion_refused")
	if err != nil || t.refusal != "" {
		return deny(t.refusal), err
	}
	if t.rc == nil {
		return c.repeated(t.sr, in)
	}
	rc, sr, stage := t.rc, t.sr, t.stage
	o, ok := stage.Outcomes.Get(in.p.Outcome)
	if !ok {
		return deny(`unknown outcome "` + in.p.Outcome + `". Declared outcomes:` + "\n" + brief.OutcomesList(&stage.Outcomes)), nil
	}
	if in.notJSON != "" {
		return deny(in.notJSON), nil
	}
	problem, err := fields.CheckFields(in.p.Outcome, o.Fields, in.fields, in.p.Artifacts)
	if err != nil || problem != "" {
		return deny(problem), err
	}
	text, err := format.EncodeJSON(in.fields)
	if err != nil {
		return Result{}, err
	}

	from := sr.State
	if err := rc.leaveWaiting(from); err != nil {
		return Result{}, err
	}
	sr.Outcome, sr.Fields, sr.EndedAt = in.p.Outcome, text, c.now
	if err := rc.move(&sr, store.StateCompleted); err != nil {
		return Result{}, err
	}
	var detail *format.Object
	if len(in.p.Artifacts) > 0 {
		list := make([]any, len(in.p.Artifacts))
		for i, a := range in.p.Artifacts {
			list[i] = a
		}
		detail = object("artifacts", list)
	}
	done := stageTransition(sr, from, store.StateCompleted, "stage_completed", "agent:"+stage.Agent)
	done.Outcome = in.p.Outcome
	next, err := rc.advance(sr, in.p.Outcome, done, detail)
	if err != nil {
		return Result{}, err
	}
	return Result{OK: true, Next: next, Applied: appliedNow}, nil
}

// repeated answers a completion for an attempt already completed: the
// same outcome with the same fields, key order aside, succeeds again and
// changes nothing; any other is refused.
func (c *txc) repeated(sr store.StageRun, in completion) (Result, error) {
	if sr.Outcome != in.p.Outcome {
		return deny("this stage was already completed with outcome " + sr.Outcome), nil
	}
	if in.notJSON != "" {
		return deny(in.notJSON), nil
	}
	var stored any
	if sr.Fields != nil {
		var err error
		if stored, err = format.DecodeJSON(sr.Fields); err != nil {
			return Result{}, err
		}
	}
	a, err := stableJSON(in.fields)
	if err != nil {
		return Result{}, err
	}
	b, err := stableJSON(stored)
	if err != nil {
		return Result{}, err
	}
	if a != b {
		return deny("this stage was already completed with outcome " + sr.Outcome + " and other fields"), nil
	}
	done, ok, err := c.tx.LastTransition(c.ctx, sr.ID, "stage_completed")
	if err != nil {
		return Result{}, err
	}
	next := ""
	if ok {
		next, _ = detailValue(done.Detail, "next").(string)
	}
	return Result{OK: true, Next: next, Applied: appliedAlready}, nil
}

func (c *txc) progress(p ProgressParams) (Result, error) {
	t, err := c.byToken(p.Token, p.CallerAgent, "progress_refused")
	if err != nil || t.refusal != "" {
		return deny(t.refusal), err
	}
	sr := t.sr
	if t.rc == nil {
		return deny("this stage was already completed with outcome " + sr.Outcome), nil
	}
	sr.ProgressNote, sr.ProgressAt, sr.ProgressSeq = p.Note, c.now, sr.DispatchSeq
	if err := c.update(&sr); err != nil {
		return Result{}, err
	}
	if err := c.appendTransition(stageTransition(sr, sr.State, sr.State, "progress", "agent:"+t.stage.Agent),
		object("bytes", float64(len(p.Note)))); err != nil {
		return Result{}, err
	}
	return Result{OK: true, Applied: appliedNow}, nil
}

// tokenRow is the agent stage run a token belongs to: refusal says why the
// call is refused; otherwise rc is nil when the attempt is already
// completed, and set while it is live.
type tokenRow struct {
	refusal string
	rc      *runc
	sr      store.StageRun
	stage   *format.AgentStage
}

func refusal(text string) (tokenRow, error) { return tokenRow{refusal: text}, nil }

// byToken finds the agent stage run tok belongs to, in the order of the
// checks: the token is known, its attempt has not ended (a refusal is
// logged as refusedEvent), the caller is the stage's agent, then either the
// attempt is already completed or the run is still working.
func (c *txc) byToken(tok, caller, refusedEvent string) (tokenRow, error) {
	hash := token.Hash(tok)
	sr, ok, err := c.tx.StageRunByTokenHash(c.ctx, hash)
	if err != nil {
		return tokenRow{}, err
	}
	if !ok || sr.TokenHash == "" || !token.Equal(sr.TokenHash, hash) {
		return refusal("this token is not live: it is unknown or belongs to an earlier attempt")
	}
	run, ok, err := c.tx.Run(c.ctx, sr.RunID)
	if err != nil {
		return tokenRow{}, err
	}
	var rc *runc
	var stage *format.AgentStage
	if ok {
		if rc, err = c.runOf(run); err != nil {
			return tokenRow{}, err
		}
		st, _ := rc.pin.def.Stages.Get(sr.Stage)
		stage, _ = st.(*format.AgentStage)
	}
	if stage == nil {
		return refusal("this token does not belong to an agent stage")
	}

	// An attempt past its deadline is over even before the tick records it.
	overdue := sr.State != store.StateCompleted && deadlinePassed(sr, c.now)
	live := sr.State == store.StateSubmitted || sr.State == store.StateWorking ||
		sr.State == store.StateInputRequired || sr.State == store.StateCompleted
	if overdue || !live {
		timedOut := overdue || sr.Ending == store.EndingTimeout
		reason := "attempt ended"
		if timedOut {
			reason = "attempt timed out"
		}
		if err := c.logRefusal(sr, refusedEvent, reason, caller, stage.Agent); err != nil {
			return tokenRow{}, err
		}
		if timedOut {
			return refusal("this attempt timed out; its deadline passed")
		}
		return refusal("this attempt has ended (" + string(sr.State) + ")")
	}
	if caller != "" && caller != stage.Agent {
		return refusal("this stage belongs to agent " + stage.Agent + ", not " + caller)
	}
	if sr.State == store.StateCompleted {
		return tokenRow{sr: sr, stage: stage}, nil
	}
	if run.Status != store.RunWorking && !waitingTurn(sr, run) {
		return refusal("the run is " + string(run.Status))
	}
	return tokenRow{rc: rc, sr: sr, stage: stage}, nil
}

// logRefusal logs a call with the token of an ended attempt, once per
// stage run and again only when the reason changes, so an agent that keeps
// calling with a dead token cannot grow the log.
func (c *txc) logRefusal(sr store.StageRun, event, reason, caller, agent string) error {
	last, ok, err := c.tx.LastTransition(c.ctx, sr.ID, event)
	if err != nil {
		return err
	}
	if ok && detailValue(last.Detail, "reason") == reason {
		return nil
	}
	if caller == "" {
		caller = agent
	}
	return c.appendTransition(stageTransition(sr, sr.State, sr.State, event, "agent:"+caller), object("reason", reason))
}

// StageOfToken names the run and the stage a completion token belongs to,
// read in one transaction; ok is false when no stage run holds the token.
// It changes nothing and is no check of the token: a host uses it to say
// what a call it made applied to.
func (e *Engine) StageOfToken(ctx context.Context, tok string) (runID, stage string, ok bool, err error) {
	hash := token.Hash(tok)
	err = e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		sr, found, err := tx.StageRunByTokenHash(ctx, hash)
		if err != nil || !found || sr.TokenHash == "" || !token.Equal(sr.TokenHash, hash) {
			return err
		}
		runID, stage, ok = sr.RunID, sr.Stage, true
		return nil
	})
	return runID, stage, ok, err
}
