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
// deadline), and one still running is kept. A turn that cannot be read yet
// is kept and settled by a later tick, and each failed read is reported;
// past its deadline it waits for the harness at most ten call timeouts,
// then times out. Aborts still due are asked again. Stage runs without a
// turn (waits, gates, checks, actions) resume from their stored times and
// are not touched. Every transition it writes names engine:reconcile.
//
// A later call only checks again the turns the first could not settle; it
// never takes in turns started since, so their deadlines apply as on any
// tick, and a call with nothing left to settle writes nothing. A call made
// while a reconciliation is in progress shares it, and a tick waits for
// it. A reconciliation is not cut short when the caller that started it
// gives up: it runs on for the callers sharing it and the ticks waiting
// for it, each harness call bounded by the call timeout. A
// completion-only engine has nothing to reconcile.
//
// The error is the store's, met taking stock or reading the aborts due,
// or ctx's once it ends; what one stage run could not do is reported
// through OnError.
func (e *Engine) Reconcile(ctx context.Context) error {
	if e.completionOnly {
		return nil
	}
	rs := &e.recon
	rs.mu.Lock()
	p := rs.running
	if p == nil {
		if !rs.stocked {
			// Taken under the lock, so no tick reads a start-up turn
			// outside the stock while it is taken.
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
			for _, id := range ids {
				rs.pending[id] = true
			}
		}
		p = &pass{done: make(chan struct{})}
		rs.running = p
		go e.reconcilePass(context.WithoutCancel(ctx), p, rs.pendingIDs())
	}
	rs.mu.Unlock()
	select {
	case <-p.done:
		return p.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// reconcilePass settles the start-up turns ids and hands its outcome to
// every caller waiting on p.
func (e *Engine) reconcilePass(ctx context.Context, p *pass, ids []string) {
	p.err = e.settleTurns(ctx, ids)
	e.recon.mu.Lock()
	e.recon.running = nil
	e.recon.mu.Unlock()
	close(p.done)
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
// yet.
func (e *Engine) settling(id string) bool {
	e.recon.mu.Lock()
	defer e.recon.mu.Unlock()
	return e.recon.pending[id]
}

// settled takes the stage run id out of the turns reconciliation has yet
// to settle.
func (e *Engine) settled(id string) {
	e.recon.mu.Lock()
	defer e.recon.mu.Unlock()
	delete(e.recon.pending, id)
}

// settleTurns reads each start-up turn of ids, up to Concurrency at once,
// then asks for the aborts due.
func (e *Engine) settleTurns(ctx context.Context, ids []string) error {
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
		if err := e.settleTurn(ctx, id, known); err != nil && ctx.Err() == nil {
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

// settleTurn reads the start-up turn of the stage run id, unless the stage
// run is no longer working.
func (e *Engine) settleTurn(ctx context.Context, id string, caps *adapter.Capabilities) error {
	var sr store.StageRun
	var found bool
	if err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		sr, found, err = tx.StageRun(ctx, id)
		return err
	}); err != nil {
		return err
	}
	if !found || sr.State != store.StateWorking {
		e.settled(id)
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
// working: a completion or a cancel settled them meanwhile.
func (e *Engine) pruneSettled(ctx context.Context) error {
	e.recon.mu.Lock()
	ids := e.recon.pendingIDs()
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
			if !ok || sr.State != store.StateWorking {
				done = append(done, id)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, id := range done {
		e.settled(id)
	}
	return nil
}
