package engine

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
)

// hangStore is a store whose transactions, while hang is set, block until
// their ctx ends, as a call on a dead database connection does; hanging is
// closed the first time one blocks.
type hangStore struct {
	store.Store
	hang    atomic.Bool
	once    sync.Once
	hanging chan struct{}
}

func (h *hangStore) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	if h.hang.Load() {
		h.once.Do(func() { close(h.hanging) })
		<-ctx.Done()
		return ctx.Err()
	}
	return h.Store.InTx(ctx, fn)
}

// A reconciliation ends with the Run that started it: once Run returns on
// a canceled ctx, no reconciliation is in progress and nothing more is
// written, even when the harness read it was waiting for returns later.
func TestReconcileEndsWithRun(t *testing.T) {
	r := loopRig(t)
	id, _ := r.started(t)
	before := len(r.events(t, id))
	h := fakeharness.New()
	entered, release := make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	h.BeforeRead(func(context.Context, string) error {
		if reads.Add(1) == 1 {
			close(entered)
		}
		<-release
		return nil
	})
	e := r.restarted(t, h)
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- e.Run(ctx) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the reconciliation read nothing")
	}
	e.recon.mu.Lock()
	p := e.recon.running
	e.recon.mu.Unlock()
	if p == nil {
		t.Fatal("no reconciliation in progress")
	}
	cancel()
	if err := <-ran; err != nil {
		t.Errorf("Run: %v", err)
	}
	e.recon.mu.Lock()
	running := e.recon.running
	e.recon.mu.Unlock()
	close(release)
	if running != nil {
		t.Error("a reconciliation is still in progress after Run returned")
	}
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the reconciliation never ended")
	}
	if got := byActor(t, r, id, before); len(got) != 0 {
		t.Errorf("written after Run returned: %q", got)
	}
}

// A store call that hangs until its ctx ends is ended with the Run that
// made it: once the store is healthy again, a later Reconcile settles the
// turn and a later Tick goes on from there.
func TestReconcileHungStore(t *testing.T) {
	r := loopRig(t)
	id, _ := r.started(t)
	before := len(r.events(t, id))
	hs := &hangStore{Store: r.st, hanging: make(chan struct{})}
	h := fakeharness.New()
	var armed atomic.Bool
	h.BeforeRead(func(context.Context, string) error {
		if !armed.Swap(true) {
			hs.hang.Store(true)
		}
		return nil
	})
	r.pastLag(t)
	e := r.restarted(t, h, func(o *Options) { o.Store = hs })
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- e.Run(ctx) }()
	select {
	case <-hs.hanging:
	case <-time.After(10 * time.Second):
		t.Fatal("no store call hung")
	}
	cancel()
	select {
	case err := <-ran:
		if err != nil {
			t.Errorf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	hs.hang.Store(false)
	c, cancelReconcile := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelReconcile()
	if err := e.Reconcile(c); err != nil {
		t.Errorf("Reconcile on a healthy store: %v", err)
	}
	c, cancelTick := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelTick()
	if err := e.Tick(c); err != nil {
		t.Errorf("Tick on a healthy store: %v", err)
	}
	if got := byActor(t, r, id, before); len(got) < 2 || !reflect.DeepEqual(got[:2], []string{"lost " + reconciled, "stage_submitted " + reconciled}) {
		t.Errorf("written: %q", got)
	}
}

// doneWatch is a ctx that closes asked the first time its Done is called.
type doneWatch struct {
	context.Context
	once  sync.Once
	asked chan struct{}
}

func (d *doneWatch) Done() <-chan struct{} {
	d.once.Do(func() { close(d.asked) })
	return d.Context.Done()
}

// A call that joins a reconciliation in progress gets its outcome, which
// is the ctx error of the call that started it once that call gives up.
func TestReconcileJoinerSharesItsOutcome(t *testing.T) {
	r := loopRig(t)
	r.started(t)
	h := fakeharness.New()
	entered, release := make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	h.BeforeRead(func(context.Context, string) error {
		if reads.Add(1) == 1 {
			close(entered)
		}
		<-release
		return nil
	})
	defer close(release)
	e := r.restarted(t, h)
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- e.Reconcile(ctx) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the reconciliation read nothing")
	}
	// The first call is still in its pass, so the second shares it: the
	// first time it asks for its ctx's Done it is waiting on that pass.
	waiting := &doneWatch{Context: context.Background(), asked: make(chan struct{})}
	joined := make(chan error, 1)
	go func() { joined <- e.Reconcile(waiting) }()
	select {
	case <-waiting.asked:
	case <-time.After(10 * time.Second):
		t.Fatal("the second call never waited")
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("first: %v", err)
	}
	select {
	case err := <-joined:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("joined: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the joiner did not return")
	}
}
