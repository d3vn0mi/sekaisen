package pgstore_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
)

// gateHarness blocks its first StartTurn until release is closed, and
// closes entered when it gets there.
type gateHarness struct {
	*fakeharness.Harness
	entered, release chan struct{}
	once             sync.Once
}

func (g *gateHarness) StartTurn(ctx context.Context, p adapter.StartTurn) (string, error) {
	g.once.Do(func() { close(g.entered); <-g.release })
	return g.Harness.StartTurn(ctx, p)
}

// hookStore runs its hook once, inside a transaction that took the
// dispatch lock, right after that transaction's ListWorking.
type hookStore struct {
	store.Store
	mu   sync.Mutex
	hook func()
}

func (s *hookStore) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return s.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error { return fn(ctx, &hookTx{Tx: tx, s: s}) })
}

func (s *hookStore) set(h func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook = h
}

func (s *hookStore) take() func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hook
	s.hook = nil
	return h
}

type hookTx struct {
	store.Tx
	s      *hookStore
	locked bool
}

func (t *hookTx) LockDispatch(ctx context.Context) error {
	t.locked = true
	return t.Tx.LockDispatch(ctx)
}

func (t *hookTx) ListWorking(ctx context.Context) ([]store.StageRun, error) {
	rows, err := t.Tx.ListWorking(ctx)
	if t.locked {
		if h := t.s.take(); h != nil {
			h()
		}
	}
	return rows, err
}

// A turn recorded while another engine's admission transaction is between
// two of its reads is still counted. Engine A has reserved X and is inside
// its harness call; A records the turn just after engine B's ListWorking.
// Under READ COMMITTED, B's other reads see that commit: had B read the
// reservations after ListWorking, X would be in neither listing and B would
// start Y in X's session, which allows one turn.
func TestAdmissionSeesATurnRecordedMidRead(t *testing.T) {
	ctx := testCtx(t)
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
	stA := openOn(t, pool(), schema, harnessA)
	hooked := &hookStore{Store: openOn(t, pool(), schema, harnessA)}
	secret := []byte(strings.Repeat("k", 32))
	clock := engine.NewManualClock(time.Now().UTC().Truncate(time.Millisecond))
	h := fakeharness.New()
	gate := &gateHarness{Harness: h, entered: make(chan struct{}), release: make(chan struct{})}
	errs := &reports{}
	mk := func(st store.Store, hh adapter.Harness) *engine.Engine {
		e, err := engine.New(engine.Options{
			Store: st, Harness: hh, Definitions: oneDefinition{def}, TokenSecret: secret, Clock: clock, OnError: errs.add,
		})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	a, b := mk(stA, gate), mk(hooked, h)
	in := map[string]any{"project": "p", "topic": "t"}
	x, err := a.StartRun(ctx, "wip", in, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := clock.Advance(time.Millisecond); err != nil {
		t.Fatal(err)
	}
	y, err := a.StartRun(ctx, "wip", in, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}

	aDone := make(chan error, 1)
	go func() { aDone <- a.Tick(ctx) }()
	<-gate.entered // X is reserved and A is inside its harness call.
	live := func(runID string) *store.StageRun {
		v, err := a.Status(ctx, runID)
		if err != nil || v.Live == nil {
			t.Fatalf("status %s: %+v %v", runID, v, err)
		}
		return v.Live
	}
	xID := live(x).ID
	hooked.set(func() {
		close(gate.release)
		for {
			if sr := live(x); sr.ID == xID && sr.State == store.StateWorking {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	})
	if err := b.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-aDone; err != nil {
		t.Fatal(err)
	}
	if hooked.take() != nil {
		t.Fatal("the hook never ran")
	}
	var calls []string
	for _, c := range h.Calls() {
		calls = append(calls, c.IdempotencyKey)
	}
	if len(calls) != 1 {
		t.Errorf("calls %q", calls)
	}
	if sr := live(y); sr.State != store.StateSubmitted || sr.WaitReason != "wip:drafter" {
		t.Errorf("Y: %s %q, X: %s; reported %q", sr.State, sr.WaitReason, live(x).State, errs.got())
	}
}
