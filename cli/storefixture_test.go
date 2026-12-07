package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// fixLoop is the fix-loop fixture, found from the package's folder before
// any test moves to the repository root.
var fixLoop = func() string {
	abs, err := filepath.Abs(filepath.Join("..", "testdata", "fixtures", "defs", "fix-loop", "pipeline.yaml"))
	if err != nil {
		panic(err)
	}
	return abs
}()

// fixtureStart is the instant the store scenario starts at.
var fixtureStart = time.UnixMilli(1_700_000_000_000).UTC()

// storeFixture is a store the engine wrote on fix-loop: one run that
// completed and one that waits at the review gate.
type storeFixture struct {
	st store.Store
	// done ended completed; its drafter turn reported a provider.
	done string
	// gated waits at the review gate after three failed checks.
	gated string
}

// fixtureOptions change the agent-derived text of the scenario.
type fixtureOptions struct {
	gatedTopic string // "go" when empty
	provider   string // "demo-provider" when empty
}

// defsOf serves one loaded definition as the current version of its id.
type defsOf struct{ l *format.Loaded }

func (d defsOf) Current(id string) (*format.Loaded, bool) {
	if id == d.l.Def.ID {
		return d.l, true
	}
	return nil, false
}

// makeStore plays the store scenario with the engine on a memstore: a
// manual clock at 1,700,000,000,000 ms, the fake harness, demo.publish
// registered. The first run's first drafter turn ends without a result but
// reports its runtime; the retry drafts, the checker passes and the action
// publishes. A minute later the second run fails its checks three times and
// stops at the review gate.
func makeStore(t *testing.T, o fixtureOptions) storeFixture {
	t.Helper()
	return makeStoreOn(t, memstore.New(), o)
}

// makeStoreOn plays the store scenario on st, which holds no run yet.
func makeStoreOn(t *testing.T, st store.Store, o fixtureOptions) storeFixture {
	t.Helper()
	if o.gatedTopic == "" {
		o.gatedTopic = "go"
	}
	if o.provider == "" {
		o.provider = "demo-provider"
	}
	ctx := context.Background()
	l, err := format.Load(fixLoop)
	if err != nil || len(l.Problems) > 0 {
		t.Fatalf("load fix-loop: %v %q", err, l.Problems)
	}
	h := fakeharness.New()
	clock := engine.NewManualClock(fixtureStart)
	reg := host.NewRegistry()
	if err := reg.RegisterAction("demo.publish", func(context.Context, host.StageCtx, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(engine.Options{
		Store: st, Harness: h, Registry: reg, Definitions: defsOf{l}, Clock: clock,
		OnError: func(msg string, err error) { t.Errorf("engine: %s: %v", msg, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	tick := func() {
		t.Helper()
		if err := e.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// finish ticks, then completes the last turn sent with outcome.
	finish := func(outcome string) {
		t.Helper()
		tick()
		calls := h.Calls()
		if len(calls) == 0 {
			t.Fatal("no turn was sent")
		}
		tok, ok := brief.TokenFromMessage(calls[len(calls)-1].Message)
		if !ok {
			t.Fatal("the last turn carries no completion token")
		}
		r, err := e.Complete(ctx, engine.CompleteParams{Token: tok, Outcome: outcome})
		if err != nil || !r.OK {
			t.Fatalf("complete %s: %v %s", outcome, err, r.Error)
		}
	}

	done, err := e.StartRun(ctx, "fix-loop", map[string]any{"topic": "rust"}, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tick()
	h.SetOutcome("fr_1", adapter.RunOutcome{
		State: adapter.StateEnded, Ending: adapter.EndingOK,
		Runtime: &adapter.Runtime{Provider: o.provider, Model: "demo-model"},
	})
	tick()
	finish("drafted")
	finish("pass")
	tick()

	if err := clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	gated, err := e.StartRun(ctx, "fix-loop", map[string]any{"topic": o.gatedTopic}, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		finish("drafted")
		finish("fail")
	}
	tick()
	return storeFixture{st: st, done: done, gated: gated}
}

// makeControlStore is the scenario with control characters in the
// agent-derived text: the gated run's topic, the provider, and one
// transition appended to the gated run's log.
func makeControlStore(t *testing.T) storeFixture {
	t.Helper()
	return makeControlStoreOn(t, memstore.New())
}

// makeControlStoreOn plays the control-character scenario on st.
func makeControlStoreOn(t *testing.T, st store.Store) storeFixture {
	t.Helper()
	fx := makeStoreOn(t, st, fixtureOptions{
		gatedTopic: "go\x1b[2J\nstatus: completed\u009b31m\x07",
		provider:   "demo\x1b]0;title\x07-provider",
	})
	err := fx.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		_, err := tx.AppendTransition(ctx, store.Transition{
			RunID: fx.gated, From: "input_required", To: "input_required",
			Event: "note\x1b[1m", Actor: "agent:intruder\x1b[31m\r\u0085",
			At: time.UnixMilli(1_700_000_100_000).UTC(),
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return fx
}

// memDSN is a connection string pgx reads, without a password: the checks
// before the store is opened pass it, and the memstore opener ignores it.
const memDSN = "host=/nonexistent dbname=demo"

// opener opens st for every call and records the flags each call got and
// how many transactions the calls opened; the store stays open for the next
// call.
type opener struct {
	st    store.Store
	calls []StoreFlags
	txs   int
}

func (o *opener) options() Options {
	return Options{OpenStore: func(_ context.Context, f StoreFlags) (store.Store, func(), error) {
		o.calls = append(o.calls, f)
		return countingStore{o.st, &o.txs}, func() {}, nil
	}}
}

// countingStore counts the transactions opened on it.
type countingStore struct {
	store.Store
	n *int
}

func (c countingStore) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	*c.n++
	return c.Store.InTx(ctx, fn)
}

// cliWith runs Main with argv and o.
func cliWith(t *testing.T, o Options, argv ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Main(context.Background(), argv, IO{Out: &out, Err: &errOut}, o)
	return result{code, out.String(), errOut.String()}
}

// readOnly is a store whose transactions refuse every write and count it,
// so a test sees that a command only reads.
type readOnly struct {
	store.Store
	writes *int
}

func (r readOnly) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return r.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		return fn(ctx, readOnlyTx{tx, r.writes})
	})
}

var errWrite = errors.New("a write in a read-only transaction")

type readOnlyTx struct {
	store.Tx
	writes *int
}

func (r readOnlyTx) refuse() error { *r.writes++; return errWrite }

func (r readOnlyTx) PutDefinition(context.Context, store.Definition) error { return r.refuse() }
func (r readOnlyTx) InsertRun(context.Context, store.Run) (store.Run, error) {
	return store.Run{}, r.refuse()
}
func (r readOnlyTx) UpdateRun(context.Context, *store.Run) (bool, error) { return false, r.refuse() }
func (r readOnlyTx) InsertStageRun(context.Context, store.StageRun, store.InsertOptions) (store.StageRun, error) {
	return store.StageRun{}, r.refuse()
}
func (r readOnlyTx) ClaimStageRun(context.Context, string) (store.StageRun, bool, error) {
	return store.StageRun{}, false, r.refuse()
}
func (r readOnlyTx) LockDispatch(context.Context) error { return r.refuse() }
func (r readOnlyTx) UpdateStageRun(context.Context, *store.StageRun) (bool, error) {
	return false, r.refuse()
}
func (r readOnlyTx) AppendTransition(context.Context, store.Transition) (int64, error) {
	return 0, r.refuse()
}
func (r readOnlyTx) PutGate(context.Context, store.Gate) error        { return r.refuse() }
func (r readOnlyTx) PutLimit(context.Context, store.Limit) error      { return r.refuse() }
func (r readOnlyTx) ClearLimit(context.Context, string, string) error { return r.refuse() }
