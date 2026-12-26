package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

// answerCommitTimeout bounds the commit of an answer the harness took.
const answerCommitTimeout = 30 * time.Second

// errMovedOn is the refusal of an answer the harness may have taken but
// that could not be recorded against the question it was given for.
const errMovedOn = "the turn moved on while the answer was sent; the harness may have it"

// Turns that wait on a person: the harness reports a turn waiting with a
// question, the stage run and its run move to input_required, and a
// person's answer, once the harness took it, moves them back to working.

// TurnAnswer is a person's answer to an agent's turn waiting on one.
type TurnAnswer struct {
	StageRunID string
	// Text is given to the harness's turn and kept in the transition's
	// detail.
	Text string
	// By is who answered: the transition's actor.
	By string
	// Question, when not nil, is the question the person answers, as the
	// log keeps it (StatusView.Question); the answer is refused when the
	// turn now asks another. An operator surface always sets it, so an
	// answer read for one question cannot reach another the turn asked
	// meanwhile.
	Question *string
}

// AnswerTurn gives a turn waiting on a person its answer through the
// harness, then moves its stage run and run back to working. A missing
// answerer, an empty answer or one over 64 KiB wraps ErrInvalid; a stage
// run the store does not hold wraps ErrUnknownRun; a stage run that is not
// an agent's turn waiting on a person, a harness that cannot take an
// answer, an answer while another to the same stage run is being sent
// through this engine, and a turn that moved on while the answer was sent
// wrap ErrTurn.
// The answer goes only to the question the log holds: one given for
// another question (a.Question), or a turn the harness reports asking
// something else or no longer waiting, is refused with ErrTurn before the
// harness is given it. The harness's own refusal is returned with the
// attempt's token kept out of its text, and nothing is written. Any other
// error is the store's.
func (e *Engine) AnswerTurn(ctx context.Context, a TurnAnswer) error {
	switch {
	case a.By == "":
		return refuse(ErrInvalid, "answerTurn needs who answered")
	case strings.TrimSpace(a.Text) == "":
		return refuse(ErrInvalid, "the answer is empty")
	case len(a.Text) > maxNoteBytes:
		return refuse(ErrInvalid, "the answer is larger than 64 KiB; shorten it")
	}
	var sr store.StageRun
	var asked string
	var askedAt int64
	if err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		if sr, err = waitingRow(ctx, tx, a.StageRunID, instant(e.clock.Now())); err != nil {
			return err
		}
		asked, askedAt, err = lastQuestion(ctx, tx, sr.ID)
		return err
	}); err != nil {
		return err
	}
	if a.Question != nil && *a.Question != asked {
		return refuse(ErrTurn, "the turn now asks something else; read its question again")
	}
	responder, ok := e.harness.(adapter.Responder)
	if !ok {
		return refuse(ErrTurn, "the harness cannot take an answer")
	}
	// One answer at a time per stage run, within this engine: two operators
	// answering at once would otherwise both pass the read below and both
	// reach the harness. The turn is held until both this call has recorded
	// the answer and the harness's Respond has returned, past the call
	// timeout too, as an abandoned call may still give it the answer. Two
	// engines on one store are not held apart here.
	hold := &answerHold{}
	hold.n.Store(1)
	if _, busy := e.answering.LoadOrStore(sr.ID, hold); busy {
		return refuse(ErrTurn, "another answer to this turn is being sent; read its question again")
	}
	release := func() {
		if hold.n.Add(-1) == 0 {
			e.answering.CompareAndDelete(sr.ID, hold)
		}
	}
	defer release()
	if err := e.stillAsks(ctx, sr, asked); err != nil {
		return err
	}
	// From here on the answer is sent and recorded past the caller's
	// context, each within its own bound: a caller that goes away does not
	// leave an answer the harness took without its record.
	detached := context.WithoutCancel(ctx)
	hold.n.Add(1) // the call's own share, released once Respond returns
	if _, err := call(detached, e.callTimeout, "respond", func(ctx context.Context) (struct{}, error) {
		defer release()
		return struct{}{}, responder.Respond(ctx, sr.AdapterRunID, a.Text)
	}, e.abandoned); err != nil {
		var te *timeoutError
		if errors.As(err, &te) {
			return refuse(ErrTurn, "the harness did not answer within %s; it may have the answer", te.after)
		}
		return refuse(ErrTurn, "the harness refused the answer: %s", e.harnessError(err, sr.IdempotencyKey))
	}
	cctx, cancel := context.WithTimeout(detached, answerCommitTimeout)
	defer cancel()
	answer := a.Text
	var applied bool
	err := e.commitRetrying(cctx, func(c *txc) error {
		c.actor = a.By
		applied = false
		_, at, err := lastQuestion(c.ctx, c.tx, sr.ID)
		if err != nil || at != askedAt || deadlinePassed(sr, c.now) {
			return err
		}
		applied, err = c.resumeTurn(sr, &answer)
		return err
	})
	switch {
	case errors.Is(err, store.ErrConflict):
		return refuse(ErrTurn, errMovedOn)
	case err != nil:
		return fmt.Errorf("the harness took the answer, which could not be recorded: %w", err)
	case !applied:
		return refuse(ErrTurn, errMovedOn)
	}
	return nil
}

// answerHold is an answer being sent to a stage run: AnswerTurn and the
// harness call it makes each hold a share, and the last to let go frees
// the stage run for another answer.
type answerHold struct{ n atomic.Int32 }

// stillAsks reads the turn of the waiting attempt sr from the harness, and
// refuses an answer unless the turn still waits on the question asked, the
// one the log holds: between two reads of the engine the turn may have
// been answered elsewhere, or have asked something else.
func (e *Engine) stillAsks(ctx context.Context, sr store.StageRun, asked string) error {
	o, err := call(ctx, e.callTimeout, "readRunOutcome", func(ctx context.Context) (adapter.RunOutcome, error) {
		return e.harness.ReadRunOutcome(ctx, sr.AdapterRunID)
	}, e.abandoned)
	switch {
	case err != nil && ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return refuse(ErrTurn, "the turn could not be read: %s", e.harnessError(err, sr.IdempotencyKey))
	case o.State != adapter.StateInputRequired:
		return refuse(ErrTurn, "the turn is no longer waiting on an answer")
	case askedText(o.Question, e.tokenOf(sr.IdempotencyKey)) != asked:
		return refuse(ErrTurn, "the turn now asks something else; read its question again")
	}
	return nil
}

// askedText is a harness's question as the log keeps it: the attempt's
// token tok replaced, cut past 64 KiB, and as the log's JSON reads back,
// so that a question that is not valid UTF-8 compares equal to itself.
func askedText(question, tok string) string {
	if tok != "" {
		question = strings.ReplaceAll(question, tok, tokenMark)
	}
	return asLogged(cutBytes(question, maxNoteBytes))
}

// asLogged is s as a transition's detail holds it once written and read.
func asLogged(s string) string {
	raw, err := format.EncodeJSON(s)
	if err != nil {
		return s // a string always encodes; kept as it is otherwise
	}
	v, err := format.DecodeJSON(raw)
	if back, ok := v.(string); err == nil && ok {
		return back
	}
	return s
}

// recordedQuestion is the question the stage run id's turn asked last, as
// the log keeps it; empty when it never asked.
func recordedQuestion(ctx context.Context, tx store.Tx, id string) (string, error) {
	q, _, err := lastQuestion(ctx, tx, id)
	return q, err
}

// lastQuestion is the question the stage run id's turn asked last and the
// id of the transition that keeps it; 0 when it never asked.
func lastQuestion(ctx context.Context, tx store.Tx, id string) (string, int64, error) {
	asked, ok, err := tx.LastTransition(ctx, id, "turn_input_required")
	if err != nil || !ok {
		return "", 0, err
	}
	q, _ := detailValue(asked.Detail, "question").(string)
	return q, asked.ID, nil
}

// waitingRow is the stage run id when it is an agent's turn waiting on a
// person, with its run waiting too and its deadline not passed at now; the
// refusal otherwise.
func waitingRow(ctx context.Context, tx store.Tx, id string, now time.Time) (store.StageRun, error) {
	sr, ok, err := tx.StageRun(ctx, id)
	if err != nil {
		return store.StageRun{}, err
	}
	if !ok {
		return store.StageRun{}, refuse(ErrUnknownRun, "unknown stage run %s", id)
	}
	run, ok, err := tx.Run(ctx, sr.RunID)
	if err != nil {
		return store.StageRun{}, err
	}
	if !ok || !waitingTurn(sr, run) {
		return store.StageRun{}, refuse(ErrTurn, "stage run %s is not waiting on an answer (%s)", id, sr.State)
	}
	if deadlinePassed(sr, now) {
		return store.StageRun{}, refuse(ErrTurn, "the attempt's deadline has passed; it takes no answer")
	}
	return sr, nil
}

// waitingTurn reports whether sr is an agent's turn waiting on a person
// in run: input_required with a harness turn in flight, which an operator
// gate never has.
func waitingTurn(sr store.StageRun, run store.Run) bool {
	return sr.State == store.StateInputRequired && run.Status == store.RunInputRequired &&
		!sr.DispatchedAt.IsZero() && sr.AdapterRunID != ""
}

// turnState reports whether a stage run in state s may have its turn
// under way: working, or waiting on a person.
func turnState(s store.StageRunState) bool {
	return s == store.StateWorking || s == store.StateInputRequired
}

// onTurnNow reports whether sr is an agent's turn still under way in run:
// working in a working run, or waiting on a person in a waiting one.
func onTurnNow(sr store.StageRun, run store.Run) bool {
	return sr.State == store.StateWorking && run.Status == store.RunWorking || waitingTurn(sr, run)
}

// awaitInput moves the working attempt seen, whose turn the harness
// reports waiting on a person, and its run to input_required, keeping the
// question, and announces it once the transaction commits. tok is the
// attempt's token, kept out of the question.
func (c *txc) awaitInput(seen store.StageRun, question, tok string) error {
	rc, sr, _, err := c.onTurn(seen)
	if err != nil || rc == nil || sr.State != store.StateWorking || rc.run.Status != store.RunWorking {
		return err
	}
	question = askedText(question, tok)
	if err := rc.move(&sr, store.StateInputRequired); err != nil {
		return err
	}
	if err := rc.withRunStatus(store.RunInputRequired); err != nil {
		return err
	}
	if err := rc.appendTransition(
		stageTransition(sr, store.StateWorking, store.StateInputRequired, "turn_input_required", c.actorName()),
		object("adapterRunId", sr.AdapterRunID, "question", question)); err != nil {
		return err
	}
	rc.emit(TurnInputRequired{RunID: sr.RunID, StageRunID: sr.ID, Stage: sr.Stage, Question: question})
	return nil
}

// reask records the question the waiting attempt seen asks now, when it
// is not the one the log holds: the turn went on and asked again, so it is
// recorded as resumed without an answer and waiting again, announced as a
// new wait. An answer meant for the earlier question is then refused.
func (c *txc) reask(seen store.StageRun, question, tok string) error {
	rc, sr, _, err := c.onTurn(seen)
	if err != nil || rc == nil || !waitingTurn(sr, rc.run) {
		return err
	}
	asked, err := recordedQuestion(c.ctx, c.tx, sr.ID)
	if err != nil || asked == askedText(question, tok) {
		return err
	}
	if _, err := c.resumeTurn(sr, nil); err != nil {
		return err
	}
	return c.awaitInput(sr, question, tok)
}

// resumeTurn moves the attempt seen, whose turn waited on a person, and
// its run back to working, keeping the answer when there is one (nil when
// the harness resumed the turn on its own). It reports whether the attempt
// was still waiting on the same turn.
func (c *txc) resumeTurn(seen store.StageRun, answer *string) (bool, error) {
	rc, sr, _, err := c.onTurn(seen)
	if err != nil || rc == nil || !waitingTurn(sr, rc.run) {
		return false, err
	}
	if err := rc.move(&sr, store.StateWorking); err != nil {
		return false, err
	}
	if err := rc.withRunStatus(store.RunWorking); err != nil {
		return false, err
	}
	detail := object("adapterRunId", sr.AdapterRunID)
	if answer != nil {
		detail.Set("answer", *answer)
	}
	return true, rc.appendTransition(
		stageTransition(sr, store.StateInputRequired, store.StateWorking, "turn_input_given", c.actorName()), detail)
}

// leaveWaiting sets the run back to working when an attempt about to end
// from the state from was waiting on a person, so whatever follows it starts from a
// working run, as after an operator gate.
func (rc *runc) leaveWaiting(from store.StageRunState) error {
	if from != store.StateInputRequired {
		return nil
	}
	return rc.withRunStatus(store.RunWorking)
}
