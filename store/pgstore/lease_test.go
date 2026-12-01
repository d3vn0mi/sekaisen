package pgstore_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
)

// leaseRig is two stores on one schema, each on a pool of its own as two
// processes would have, a shared manual clock and the wip pipeline.
type leaseRig struct {
	def    *format.Loaded
	a, b   store.Store
	clock  *engine.ManualClock
	secret []byte
	errs   *reports
}

func newLeaseRig(t *testing.T, wrapB func(store.Store) store.Store) *leaseRig {
	t.Helper()
	def, err := format.Load("testdata/wip/pipeline.yaml")
	if err != nil || len(def.Problems) > 0 {
		t.Fatalf("load: %v %q", err, def.Problems)
	}
	schema := newSchema(t)
	pool := func() *pgxpool.Pool {
		p, err := pgxpool.NewWithConfig(context.Background(), pgPool(t).Config())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	r := &leaseRig{
		def:    def,
		a:      openOn(t, pool(), schema, harnessA),
		clock:  engine.NewManualClock(time.Now().UTC().Truncate(time.Millisecond)),
		secret: []byte(strings.Repeat("k", 32)),
		errs:   &reports{},
	}
	r.b = openOn(t, pool(), schema, harnessA)
	if wrapB != nil {
		r.b = wrapB(r.b)
	}
	return r
}

func (r *leaseRig) engine(t *testing.T, st store.Store, h adapter.Harness) *engine.Engine {
	t.Helper()
	e, err := engine.New(engine.Options{
		Store: st, Harness: h, Definitions: oneDefinition{r.def}, TokenSecret: r.secret, Clock: r.clock, OnError: r.errs.add,
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// reserved starts a run with e and leaves its stage run as an engine that
// stopped after recording its dispatch leaves it, its lease ending at
// until. It returns the stage run as written.
func (r *leaseRig) reserved(ctx context.Context, t *testing.T, e *engine.Engine, until time.Time) store.StageRun {
	t.Helper()
	id, err := e.StartRun(ctx, "wip", map[string]any{"project": "p", "topic": "t"}, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	v, err := e.Status(ctx, id)
	if err != nil || v.Live == nil {
		t.Fatalf("status: %+v %v", v, err)
	}
	return r.write(ctx, t, v.Live.ID, func(sr *store.StageRun) { sr.DispatchSeq, sr.ReservedUntil = 1, until })
}

// write changes a stage run past the engines, through store a.
func (r *leaseRig) write(ctx context.Context, t *testing.T, id string, fn func(sr *store.StageRun)) store.StageRun {
	t.Helper()
	var sr store.StageRun
	if err := r.a.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		if sr, _, err = tx.StageRun(ctx, id); err != nil {
			return err
		}
		fn(&sr)
		ok, err := tx.UpdateStageRun(ctx, &sr)
		if err == nil && !ok {
			t.Error("the write lost its compare-and-set")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return sr
}

func (r *leaseRig) read(ctx context.Context, t *testing.T, id string) store.StageRun {
	t.Helper()
	var sr store.StageRun
	if err := r.a.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		sr, _, err = tx.StageRun(ctx, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return sr
}

// A lapsed lease is taken by exactly one of two engines ticking at once:
// whichever admits it first sets its own lease and is held inside its
// harness call, and the other's tick ends without sending it.
func TestEnginesTakeALapsedLeaseOnce(t *testing.T) {
	for range 5 {
		ctx := testCtx(t)
		r := newLeaseRig(t, nil)
		h := fakeharness.New()
		gate := &gateHarness{Harness: h, entered: make(chan struct{}), release: make(chan struct{})}
		a, b := r.engine(t, r.a, gate), r.engine(t, r.b, gate)
		x := r.reserved(ctx, t, a, r.clock.Now().Add(-time.Millisecond))

		done := make(chan error, 2)
		for _, e := range []*engine.Engine{a, b} {
			go func() { done <- e.Tick(ctx) }()
		}
		select {
		case <-gate.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("no engine sent x")
		}
		// The engine that did not take it ends its tick while the other is
		// still inside the call. One that sends x as well blocks behind the
		// gate: the test fails then rather than wait for its call timeout.
		select {
		case err := <-done:
			if err != nil {
				close(gate.release)
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			close(gate.release)
			t.Fatal("both engines are inside a call for x")
		}
		close(gate.release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		var calls []string
		for _, c := range h.Calls() {
			calls = append(calls, c.IdempotencyKey)
		}
		if len(calls) != 1 {
			t.Fatalf("calls %q", calls)
		}
		if sr := r.read(ctx, t, x.ID); sr.State != store.StateWorking || sr.DispatchSeq != 1 {
			t.Fatalf("x: %+v", sr)
		}
		if got := r.errs.got(); len(got) > 0 {
			t.Fatalf("reported %q", got)
		}
	}
}

// The holder renews its lease without the dispatch lock, so another
// engine's listings can read a lease lapsed that is live again by the time
// it claims the row. The claim reads the lease once more and leaves it:
// here the renewal is written just after engine B's ListWorking, under B's
// dispatch lock.
func TestLeaseRenewedDuringAdmission(t *testing.T) {
	ctx := testCtx(t)
	var hooked *hookStore
	r := newLeaseRig(t, func(st store.Store) store.Store {
		hooked = &hookStore{Store: st}
		return hooked
	})
	h := fakeharness.New()
	a, b := r.engine(t, r.a, h), r.engine(t, hooked, h)
	x := r.reserved(ctx, t, a, r.clock.Now().Add(-time.Millisecond))
	var renewed store.StageRun
	hooked.set(func() {
		renewed = r.write(ctx, t, x.ID, func(sr *store.StageRun) { sr.ReservedUntil = r.clock.Now().Add(time.Hour) })
	})
	if err := b.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if hooked.take() != nil {
		t.Fatal("the hook never ran")
	}
	if got := h.Calls(); len(got) != 0 {
		t.Errorf("B sent %d turns", len(got))
	}
	if got := r.read(ctx, t, x.ID); !reflect.DeepEqual(got, renewed) {
		t.Errorf("B wrote x:\n got %+v\nwant %+v", got, renewed)
	}
	if got := r.errs.got(); len(got) > 0 {
		t.Errorf("reported %q", got)
	}
}
