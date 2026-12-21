package storecopy

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/storecopy/copytest"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

func copyOf(t *testing.T, src, dst store.Store) Counts {
	t.Helper()
	snap, err := Read(context.Background(), src, copytest.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(context.Background(), dst, snap); err != nil {
		t.Fatal(err)
	}
	return snap.Counts()
}

var wantCounts = Counts{Runs: 3, StageRuns: 6, Transitions: 8, Gates: 2, Limits: 1, Definitions: 2}

// Every row a memstore holds, copied into another: the same contents in the
// same order, the definition no run pins left out.
func TestCopyMemstore(t *testing.T) {
	src, dst := memstore.New(), memstore.New()
	copytest.Fill(t, src)
	if got := copyOf(t, src, dst); got != wantCounts {
		t.Errorf("counts %+v, want %+v", got, wantCounts)
	}
	want := copytest.Read(t, src)
	copytest.Same(t, want, copytest.Read(t, dst))
	if len(want.StageRuns) != 6 || want.StageRuns[0].ID != "s_r1a" || len(want.Order) != 8 {
		t.Fatalf("the source reads %+v", want)
	}
	copytest.InTx(t, dst, func(ctx context.Context, tx store.Tx) error {
		if _, ok, err := tx.Definition(ctx, "p", "unpinned"); err != nil || ok {
			t.Errorf("the unpinned definition: %v %v", ok, err)
		}
		c, _, err := tx.StageRun(ctx, "s_r3c")
		if err != nil || c.IdempotencyKey != "r3:cancel" {
			t.Errorf("the cancel action's key: %q %v", c.IdempotencyKey, err)
		}
		return nil
	})
}

// openSQLite opens a new SQLite store in a file of its own.
func openSQLite(t *testing.T) store.Store {
	t.Helper()
	st, err := sqlitestore.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"), sqlitestore.Options{Harness: "copy@test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// Into a SQLite file and back out of it: the same contents.
func TestCopySQLite(t *testing.T) {
	src, mid, back := memstore.New(), openSQLite(t), memstore.New()
	copytest.Fill(t, src)
	copyOf(t, src, mid)
	want := copytest.Read(t, src)
	copytest.Same(t, want, copytest.Read(t, mid))
	if got := copyOf(t, mid, back); got != wantCounts {
		t.Errorf("counts %+v", got)
	}
	copytest.Same(t, want, copytest.Read(t, back))
}

// A destination that holds a run is refused and left as it was.
func TestCopyRefusesADestinationWithRuns(t *testing.T) {
	src, dst := memstore.New(), memstore.New()
	copytest.Fill(t, src)
	copytest.InTx(t, dst, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertRun(ctx, store.Run{ID: "mine", PipelineID: "p", DefHash: "h1", Status: store.RunWorking, CreatedAt: copytest.Now})
		return err
	})
	before := copytest.Read(t, dst)
	snap, err := Read(context.Background(), src, copytest.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(context.Background(), dst, snap); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("Write: %v", err)
	}
	copytest.Same(t, before, copytest.Read(t, dst))
}

// A destination an engine has started on holds definitions and limits:
// copied into, keeping the later pause.
func TestCopyIntoAStartedEngine(t *testing.T) {
	src, dst := memstore.New(), memstore.New()
	copytest.Fill(t, src)
	copytest.InTx(t, dst, func(ctx context.Context, tx store.Tx) error {
		if err := tx.PutDefinition(ctx, store.Definition{PipelineID: "p", Hash: "h1", Version: 1, Source: []byte("format: 1\n"),
			Briefs: map[string][]byte{"b.md": {0xff, 'x'}}, LoadedAt: copytest.MS(1_700_000_000_000)}); err != nil {
			return err
		}
		return tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: "prov", PausedUntil: copytest.MS(1_700_000_900_000), Reason: "sooner", SetAt: copytest.Now})
	})
	copyOf(t, src, dst)
	copytest.Same(t, copytest.Read(t, src), copytest.Read(t, dst))
}

// failing is a store whose transactions fail AppendTransition from the
// n-th call on, or change each transition's actor when alter is set.
type failing struct {
	store.Store
	failAt int
	alter  bool
	// rekey inserts the cancel action as an ordinary attempt.
	rekey bool
	calls *int
}

func (f failing) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return f.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error { return fn(ctx, failingTx{tx, f}) })
}

type failingTx struct {
	store.Tx
	f failing
}

func (t failingTx) InsertStageRun(ctx context.Context, sr store.StageRun, o store.InsertOptions) (store.StageRun, error) {
	if t.f.rekey {
		o.CancelAction = false
	}
	return t.Tx.InsertStageRun(ctx, sr, o)
}

func (t failingTx) AppendTransition(ctx context.Context, tr store.Transition) (int64, error) {
	*t.f.calls++
	if t.f.failAt > 0 && *t.f.calls >= t.f.failAt {
		return 0, errors.New("disk full")
	}
	if t.f.alter && tr.Event == "abort_requested" {
		tr.Actor = "someone else"
	}
	return t.Tx.AppendTransition(ctx, tr)
}

// A write that fails part way, or a destination that does not keep what it
// was given, leaves the destination empty.
func TestCopyFailsWhole(t *testing.T) {
	src := memstore.New()
	copytest.Fill(t, src)
	snap, err := Read(context.Background(), src, copytest.Now)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		f    failing
		want string
	}{
		{"write", failing{failAt: 4}, "disk full"},
		{"check", failing{alter: true}, `the copy differs from the source: transition 8 (run r3, abort_requested): Actor`},
		{"key", failing{rekey: true}, `stage run s_r3c: the destination keys it "r3:undo:1", the source "r3:cancel"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			dst := memstore.New()
			c.f.Store, c.f.calls = dst, new(int)
			err := Write(context.Background(), c.f, snap)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Write: %v, want %q", err, c.want)
			}
			if got := copytest.Read(t, dst); len(got.Runs) != 0 || len(got.StageRuns) != 0 || len(got.Limits) != 0 {
				t.Errorf("the destination holds %+v", got)
			}
		})
	}
}

// An engine opened on a copy, with the source's harness and token secret,
// carries a run on from where it stood: the turn in flight is completed with
// the token the source's engine sent, the gate answered, the run ended.
func TestEngineCarriesOnFromACopy(t *testing.T) {
	ctx := context.Background()
	l, err := format.Load("../../store/pgstore/testdata/engines/pipeline.yaml")
	if err != nil || len(l.Problems) > 0 {
		t.Fatalf("load: %v %q", err, l.Problems)
	}
	h := fakeharness.New()
	secret := []byte(strings.Repeat("s", token.MinSecretBytes))
	engineOn := func(st store.Store) *engine.Engine {
		e, err := engine.New(engine.Options{Store: st, Harness: h, Definitions: defs{l}, TokenSecret: secret,
			OnError: func(msg string, err error) { t.Errorf("engine: %s: %v", msg, err) }})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	src := memstore.New()
	first := engineOn(src)
	id, err := first.StartRun(ctx, "engines", map[string]any{"topic": "copy"}, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	calls := h.Calls()
	if len(calls) != 1 {
		t.Fatalf("%d turns sent", len(calls))
	}
	tok, ok := brief.TokenFromMessage(calls[0].Message)
	if !ok {
		t.Fatal("no token in the turn")
	}

	dst := openSQLite(t)
	snap, err := Read(ctx, src, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(ctx, dst, snap); err != nil {
		t.Fatal(err)
	}
	second := engineOn(dst)
	if r, err := second.Complete(ctx, engine.CompleteParams{Token: tok, Outcome: "drafted"}); err != nil || !r.OK {
		t.Fatalf("complete on the copy: %v %s", err, r.Error)
	}
	if err := second.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	var gate string
	copytest.InTx(t, dst, func(ctx context.Context, tx store.Tx) error {
		live, _, err := tx.LiveStageRun(ctx, id)
		gate = live.ID
		return err
	})
	if err := second.ResolveGate(ctx, engine.GateAnswer{StageRunID: gate, Outcome: "approve", By: "operator:ann"}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := second.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	calls = h.Calls()
	tok, ok = brief.TokenFromMessage(calls[len(calls)-1].Message)
	if !ok || len(calls) != 2 {
		t.Fatalf("%d turns sent, the last with a token: %v", len(calls), ok)
	}
	if r, err := second.Complete(ctx, engine.CompleteParams{Token: tok, Outcome: "published"}); err != nil || !r.OK {
		t.Fatalf("complete the publisher: %v %s", err, r.Error)
	}
	if err := second.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	copytest.InTx(t, dst, func(ctx context.Context, tx store.Tx) error {
		r, _, err := tx.Run(ctx, id)
		if err != nil || r.Status != store.RunCompleted {
			t.Errorf("the run on the copy: %s %v", r.Status, err)
		}
		return err
	})
}

type defs struct{ l *format.Loaded }

func (d defs) Current(id string) (*format.Loaded, bool) { return d.l, id == d.l.Def.ID }
