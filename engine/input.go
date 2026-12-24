package engine

import (
	"context"
	"strings"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/store"
)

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
}

// AnswerTurn gives a turn waiting on a person its answer through the
// harness, then moves its stage run and run back to working. A missing
// answerer, an empty answer or one over 64 KiB wraps ErrInvalid; a stage
// run the store does not hold wraps ErrUnknownRun; a stage run that is not
// an agent's turn waiting on a person, a harness that cannot take an
// answer, and a turn that moved on while the answer was sent wrap ErrTurn.
// The harness's own refusal is returned with the attempt's token kept out
// of its text, and nothing is written. Any other error is the store's.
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
	if err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		sr, err = waitingRow(ctx, tx, a.StageRunID)
		return err
	}); err != nil {
		return err
	}
	responder, ok := e.harness.(adapter.Responder)
	if !ok {
		return refuse(ErrTurn, "the harness cannot take an answer")
	}
	if _, err := call(ctx, e.callTimeout, "respond", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, responder.Respond(ctx, sr.AdapterRunID, a.Text)
	}, e.abandoned); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return refuse(ErrTurn, "the harness refused the answer: %s", e.harnessError(err, sr.IdempotencyKey))
	}
	answer := a.Text
	var applied bool
	if err := e.commitRetrying(ctx, func(c *txc) error {
		c.actor = a.By
		var err error
		applied, err = c.resumeTurn(sr, &answer)
		return err
	}); err != nil {
		return err
	}
	if !applied {
		return refuse(ErrTurn, "the turn moved on while the answer was sent; the harness may have it")
	}
	return nil
}

// waitingRow is the stage run id when it is an agent's turn waiting on a
// person, with its run waiting too; the refusal otherwise.
func waitingRow(ctx context.Context, tx store.Tx, id string) (store.StageRun, error) {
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
	if tok != "" {
		question = strings.ReplaceAll(question, tok, tokenMark)
	}
	question = cutBytes(question, maxNoteBytes)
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
