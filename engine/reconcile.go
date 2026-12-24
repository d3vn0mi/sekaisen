package engine

import (
	"context"
	"fmt"
	"sync"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/store"
)

// reconcileActor names the transitions restart reconciliation makes.
const reconcileActor = "engine:reconcile"

// reconcileGraceCalls is how many call timeouts past its deadline a turn
// found in flight at start waits for a harness that cannot be read, before
// it times out.
const reconcileGraceCalls = 10

// reconciliation is what the start-up reconciliation knows: the turns it
// found in flight and has not settled yet, and the reconciliation in
// progress, which a concurrent call shares and a tick waits for.
type reconciliation struct {
	mu      sync.Mutex
	stocked bool
	// stock counts the stocks taken. A turn is taken out of pending only
	// under the stock it was read from, so a read that began before a
	// Resettle took a new stock cannot take a turn out of it.
	stock int
	// order is the stock in the store's order; pending holds the ids of it
	// not settled yet.
	order   []string
	pending map[string]bool
	running *pass
}

// Reconcile settles what the store says was in flight when the engine last
// stopped; Run calls it before the first tick.
//
// Every agent stage run with a turn in flight is read from the harness: a
// turn that ended is classified as a tick would, one the harness no longer
// knows ends its attempt lost (its retry policy applies, even past its
// deadline), and one still running is kept. A turn the harness does not
// know less than one call timeout after it was dispatched is not lost yet:
// an out-of-process harness may not list a turn it has just accepted, so
// it is read again by the ticks. A turn that cannot be read yet
// is kept and settled by a later tick, and each failed read is reported;
// past its deadline it waits for the harness at most ten call timeouts,
// then times out. Aborts still due are asked again. Stage runs without a
// turn (waits, gates, checks, actions) resume from their stored times and
// are not touched. Every transition it writes names engine:reconcile.
//
// A later call only checks again the turns the first could not settle; it
// never takes in turns started since, so their deadlines apply as on any
// tick, and a call with nothing left to settle writes nothing. A call made
// while a reconciliation is in progress shares it and returns its error,
// or its own ctx's error if ctx ends first; a tick waits for it. A shared
// reconciliation runs on the ctx of the call that started it and ends
// with it, so a call that shares it gets that ctx's error once that call
// gives up. A completion-only engine has nothing to reconcile.
//
// The error is the store's, met taking stock or reading the aborts due,
// or ctx's once it ends; what one stage run could not do is reported
// through OnError.
func (e *Engine) Reconcile(ctx context.Context) error {
	return e.reconcile(ctx, false)
}

// Resettle settles the turns in flight again, as after a restart of the
// harness under a running engine, which a host calls when its harness says
// so: it takes a fresh stock of every agent stage run with a turn in flight,
// started since Reconcile or not, and settles each as Reconcile settles the
// start-up turns, under engine:reconcile. A turn that ended is classified,
// one the harness no longer knows ends lost (even past its deadline), one
// still running is kept, and a turn that cannot be read yet, or that the
// harness does not know less than one call timeout after its dispatch, is
// left to the ticks, which settle it the same way.
//
// A call made while a reconciliation (Reconcile's or Resettle's) is in
// progress does not share it: what that pass read may predate the restart,
// so it waits for the pass to end (or for its own ctx, whose error it then
// returns), and takes its own stock. A tick waits for a reconciliation in
// progress too. A completion-only engine has nothing to settle. The errors
// are those of Reconcile.
func (e *Engine) Resettle(ctx context.Context) error {
	return e.reconcile(ctx, true)
}

// reconcile is Reconcile, and Resettle when restock is set: the stock is
// then taken again, whether or not it was taken before.
func (e *Engine) reconcile(ctx context.Context, restock bool) error {
	if e.completionOnly {
		return nil
	}
	rs := &e.recon
	rs.mu.Lock()
	for rs.running != nil {
		p := rs.running
		rs.mu.Unlock()
		select {
		case <-p.done:
			if !restock {
				return p.err
			}
			// A restock takes its own stock once the pass has ended: what
			// that pass read may be older than what the host knows.
		case <-ctx.Done():
			return ctx.Err()
		}
		rs.mu.Lock()
	}
	if !rs.stocked || restock {
		// Taken under the lock, so no tick reads a start-up turn outside
		// the stock while it is taken. A restock keeps nothing of the last
		// one: what is still in flight is in the new one.
		var ids []string
		if err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			var err error
			ids, err = tx.InFlightTurnIDs(ctx)
			return err
		}); err != nil {
			rs.mu.Unlock()
			return err
		}
		rs.order, rs.pending, rs.stocked = ids, make(map[string]bool, len(ids)), true
		rs.stock++
		for _, id := range ids {
			rs.pending[id] = true
		}
	}
	ids, stock := rs.pendingIDs(), rs.stock
	p := &pass{done: make(chan struct{})}
	rs.running = p
	rs.mu.Unlock()
	defer func() {
		rs.mu.Lock()
		rs.running = nil
		rs.mu.Unlock()
		close(p.done)
	}()
	p.err = e.settleTurns(ctx, ids, stock)
	return p.err
}

// pendingIDs are the turns not settled yet, in the stock's order. The
// caller holds mu.
func (rs *reconciliation) pendingIDs() []string {
	ids := make([]string, 0, len(rs.pending))
	for _, id := range rs.order {
		if rs.pending[id] {
			ids = append(ids, id)
		}
	}
	return ids
}

// settling reports whether the stage run id is a start-up turn not settled
// yet, and the stock it is read under.
func (e *Engine) settling(id string) (bool, int) {
	e.recon.mu.Lock()
	defer e.recon.mu.Unlock()
	return e.recon.pending[id], e.recon.stock
}

// settled takes the stage run id out of the turns reconciliation has yet
// to settle, unless a stock newer than stock has been taken since.
func (e *Engine) settled(id string, stock int) {
	e.recon.mu.Lock()
	defer e.recon.mu.Unlock()
	if e.recon.stock == stock {
		delete(e.recon.pending, id)
	}
}

// settleTurns reads each start-up turn of ids, up to Concurrency at once,
// then asks for the aborts due.
func (e *Engine) settleTurns(ctx context.Context, ids []string, stock int) error {
	if len(ids) > tickBatch {
		e.report(fmt.Sprintf("reconciling %d turns in flight", len(ids)), nil)
	}
	var known *adapter.Capabilities
	caps, err := e.capabilities(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.report(harnessText(errorText(err), ""), nil)
	} else {
		known = &caps
	}
	if err := eachLimit(ctx, ids, e.concurrency, func(id string) error {
		if err := e.settleTurn(ctx, id, stock, known); err != nil && ctx.Err() == nil {
			e.report(errorText(err), err)
		}
		return ctx.Err()
	}); err != nil {
		return err
	}
	if known == nil {
		return nil
	}
	return e.flushAborts(ctx, caps)
}

// settleTurn reads the start-up turn of the stage run id, of the stock
// stock, unless the stage run is no longer working or waiting on a person.
func (e *Engine) settleTurn(ctx context.Context, id string, stock int, caps *adapter.Capabilities) error {
	var sr store.StageRun
	var found bool
	if err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		sr, found, err = tx.StageRun(ctx, id)
		return err
	}); err != nil {
		return err
	}
	if !found || !turnState(sr.State) {
		e.settled(id, stock)
		return nil
	}
	return e.observe(ctx, sr, caps)
}

// awaitReconcile waits for a reconciliation in progress, if any, until ctx
// ends; its outcome is its own.
func (e *Engine) awaitReconcile(ctx context.Context) error {
	e.recon.mu.Lock()
	p := e.recon.running
	e.recon.mu.Unlock()
	if p == nil {
		return nil
	}
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pruneSettled forgets the start-up turns whose stage runs are no longer
// working or waiting on a person: a completion or a cancel settled them
// meanwhile.
func (e *Engine) pruneSettled(ctx context.Context) error {
	e.recon.mu.Lock()
	ids, stock := e.recon.pendingIDs(), e.recon.stock
	e.recon.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	var done []string
	if err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		for _, id := range ids {
			sr, ok, err := tx.StageRun(ctx, id)
			if err != nil {
				return err
			}
			if !ok || !turnState(sr.State) {
				done = append(done, id)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, id := range done {
		e.settled(id, stock)
	}
	return nil
}
