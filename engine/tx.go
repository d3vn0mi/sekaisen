package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/store"
)

// engineActor names the transitions the engine makes on its own.
const engineActor = "engine"

// moves are the changes of state a stage run may make, as docs/design.md
// lists them. A retry is a new row, so no move models one; a write that
// keeps the state (a progress note, a wait reason) is not a move.
var moves = map[store.StageRunState][]store.StageRunState{
	store.StateSubmitted: {
		store.StateWorking, store.StateInputRequired, store.StateCompleted,
		store.StateFailed, store.StateCanceled, store.StateRejected,
	},
	store.StateWorking: {
		store.StateSubmitted, store.StateInputRequired, store.StateCompleted, store.StateFailed, store.StateCanceled,
	},
	store.StateInputRequired: {
		store.StateWorking, store.StateCompleted, store.StateFailed, store.StateCanceled,
	},
}

// allowed reports whether a stage run may move from one state to another.
// A new row starts submitted (from is empty).
func allowed(from, to store.StageRunState) bool {
	if from == "" {
		return to == store.StateSubmitted
	}
	return slices.Contains(moves[from], to)
}

// LifecycleError is a change of a stage run's state its lifecycle does not
// allow. The engine refuses it: it is a bug, never a state of the work.
type LifecycleError struct {
	// From is empty for a new stage run.
	From, To store.StageRunState
}

func (e *LifecycleError) Error() string {
	from := string(e.From)
	if from == "" {
		from = "(new)"
	}
	return fmt.Sprintf("illegal stage run transition %s -> %s", from, e.To)
}

// txc is what a transaction body works with. It holds the store's
// transaction and nothing that reaches the harness or a host function, so a
// body cannot call either: those calls happen between transactions.
type txc struct {
	// ctx is the transaction's own ctx, as InTx gave it.
	ctx context.Context
	tx  store.Tx
	// now is the transaction's time, read once when the body starts.
	now time.Time
	// actor names the engine's own transitions in this transaction;
	// engineActor when empty.
	actor string
	pins  *pins
	// newID makes the ids of the rows the body inserts.
	newID func(prefix string) string
	// tools are the completion tools the footer names.
	tools  brief.Tools
	events []Event
	// handoff is the hand-off the last move recorded, and the stage it
	// enters, until the next new stage run takes it.
	handoff     *Handoff
	handoffNext string
}

// commit runs body once in one transaction and, only when the transaction
// has committed, delivers the events the body queued. A body that returns
// an error or panics rolls back and delivers nothing; a body that lost a
// compare-and-set it cannot continue past returns an error wrapping
// store.ErrConflict, and the caller reads again later.
func (e *Engine) commit(ctx context.Context, body func(c *txc) error) error {
	var queued []Event
	err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		c := &txc{ctx: ctx, tx: tx, now: instant(e.clock.Now()), pins: e.pins, newID: e.newID, tools: e.completionTools}
		err := body(c)
		queued = c.events
		return err
	})
	if err != nil {
		return err
	}
	e.emit(queued)
	return nil
}

// conflictRetries is how many more times a call of the API (StartRun,
// Cancel, ResolveGate) runs its body after the body lost a compare-and-set
// to another transaction.
const conflictRetries = 3

// commitRetrying is commit for a call of the API: a body that lost a
// compare-and-set is run again, in a new transaction, up to
// conflictRetries more times, and then its error, which wraps
// store.ErrConflict, comes back. Any other error comes back at once.
func (e *Engine) commitRetrying(ctx context.Context, body func(c *txc) error) error {
	for try := 0; ; try++ {
		err := e.commit(ctx, body)
		if err == nil || !errors.Is(err, store.ErrConflict) || try == conflictRetries || ctx.Err() != nil {
			return err
		}
	}
}

// emit queues an event for delivery after the commit.
func (c *txc) emit(ev Event) { c.events = append(c.events, ev) }

// actorName is who the engine's own transitions in c name.
func (c *txc) actorName() string {
	if c.actor == "" {
		return engineActor
	}
	return c.actor
}

// pinned is the definition version run is pinned to.
func (c *txc) pinned(run store.Run) (*pinned, error) {
	return c.pins.of(c.ctx, c.tx, run)
}

// insertStageRun stores a new stage run, which starts submitted, and queues
// its StageChanged.
func (c *txc) insertStageRun(sr store.StageRun, o store.InsertOptions) (store.StageRun, error) {
	if !allowed("", sr.State) {
		return store.StageRun{}, &LifecycleError{To: sr.State}
	}
	got, err := c.tx.InsertStageRun(c.ctx, sr, o)
	if err != nil {
		return store.StageRun{}, err
	}
	ev := StageChanged{RunID: got.RunID, StageRunID: got.ID, Stage: got.Stage, To: got.State}
	if c.handoff != nil && c.handoffNext == got.Stage {
		ev.Handoff = c.handoff
	}
	c.handoff, c.handoffNext = nil, ""
	c.emit(ev)
	return got, nil
}

// move is the one way a stage run changes state. sr is the row as read in
// this transaction, with whatever else the caller changed on it; move sets
// its state to to, writes it whole by compare-and-set and queues
// StageChanged. A move the lifecycle does not allow is a LifecycleError and
// writes nothing. A row that changed since it was read is store.ErrConflict.
func (c *txc) move(sr *store.StageRun, to store.StageRunState) error {
	from, err := c.storedState(sr)
	if err != nil {
		return err
	}
	if !allowed(from, to) {
		return &LifecycleError{From: from, To: to}
	}
	sr.State = to
	if err := c.writeStageRun(sr); err != nil {
		return err
	}
	c.emit(StageChanged{RunID: sr.RunID, StageRunID: sr.ID, Stage: sr.Stage, From: from, To: to})
	return nil
}

// update writes a stage run that keeps its state, by compare-and-set, and
// queues nothing. A change of state is refused: it must go through move.
func (c *txc) update(sr *store.StageRun) error {
	from, err := c.storedState(sr)
	if err != nil {
		return err
	}
	if sr.State != from {
		return fmt.Errorf("stage run %s: a change of state from %s to %s must be a move", sr.ID, from, sr.State)
	}
	return c.writeStageRun(sr)
}

// storedState is the state sr has in the store, which is the state it was
// read with when the versions agree.
func (c *txc) storedState(sr *store.StageRun) (store.StageRunState, error) {
	cur, ok, err := c.tx.StageRun(c.ctx, sr.ID)
	if err != nil {
		return "", err
	}
	if !ok || cur.Version != sr.Version {
		return "", changed("stage run", sr.ID)
	}
	return cur.State, nil
}

func (c *txc) writeStageRun(sr *store.StageRun) error {
	ok, err := c.tx.UpdateStageRun(c.ctx, sr)
	if err != nil {
		return err
	}
	if !ok {
		return changed("stage run", sr.ID)
	}
	return nil
}

// updateRun writes a run by compare-and-set. A run that changed since it
// was read is store.ErrConflict.
func (c *txc) updateRun(r *store.Run) error {
	ok, err := c.tx.UpdateRun(c.ctx, r)
	if err != nil {
		return err
	}
	if !ok {
		return changed("run", r.ID)
	}
	return nil
}

func changed(what, id string) error {
	return fmt.Errorf("%s %s changed during the transaction: %w", what, id, store.ErrConflict)
}

// appendTransition writes t to the log at the transaction's time. An empty
// Actor is the transaction's own; detail is written as JSON.stringify
// writes it, and a nil detail is absent (null).
func (c *txc) appendTransition(t store.Transition, detail any) error {
	t.At = c.now
	if t.Actor == "" {
		t.Actor = c.actorName()
	}
	t.Detail = nil
	if detail != nil {
		b, err := format.EncodeJSON(detail)
		if err != nil {
			return fmt.Errorf("the detail of %s cannot be written: %w", t.Event, err)
		}
		t.Detail = b
	}
	if _, err := c.tx.AppendTransition(c.ctx, t); err != nil {
		return err
	}
	if h, next := handoffIn(detail); h != nil {
		c.handoff, c.handoffNext = h, next
	}
	return nil
}

// handoffIn is the hand-off a transition's detail records, and the stage
// the move enters; nil when it records none.
func handoffIn(detail any) (*Handoff, string) {
	d, ok := detail.(*format.Object)
	if !ok {
		return nil, ""
	}
	v, _ := d.Get("handoff")
	h, ok := v.(*format.Object)
	if !ok {
		return nil, ""
	}
	str := func(o *format.Object, key string) string {
		v, _ := o.Get(key)
		s, _ := v.(string)
		return s
	}
	return &Handoff{Stage: str(h, "stage"), StageRun: str(h, "stage_run"), Ending: str(h, "ending"), Outcome: str(h, "outcome")},
		str(d, "next")
}
