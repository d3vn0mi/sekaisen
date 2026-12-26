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
	snap, err := Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(context.Background(), dst, snap); err != nil {
		t.Fatal(err)
	}
	return snap.Counts()
}

// wantCounts is what Fill holds: every limit, the ended one too.
var wantCounts = Counts{Runs: 3, StageRuns: 6, Transitions: 8, Gates: 2, Limits: 2, Definitions: 2}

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
	snap, err := Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(context.Background(), dst, snap); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("Write: %v", err)
	}
	copytest.Same(t, before, copytest.Read(t, dst))
}

// A destination that holds a definition and nothing else is copied into;
// one that holds a limit, even an ended one, is refused like one that holds a
// run, and Empty says so before anything is written.
func TestCopyIntoAStoreWithAStoredDefinition(t *testing.T) {
	src := memstore.New()
	copytest.Fill(t, src)
	def := memstore.New()
	copytest.InTx(t, def, func(ctx context.Context, tx store.Tx) error {
		return tx.PutDefinition(ctx, store.Definition{PipelineID: "p", Hash: "h1", Version: 1, Source: []byte("format: 1\n"),
			Briefs: map[string][]byte{"b.md": {0xff, 'x'}}, LoadedAt: copytest.MS(1_700_000_000_000)})
	})
	if err := Empty(context.Background(), def); err != nil {
		t.Fatalf("Empty: %v", err)
	}
	copyOf(t, src, def)
	copytest.Same(t, copytest.Read(t, src), copytest.Read(t, def))

	paused := memstore.New()
	copytest.InTx(t, paused, func(ctx context.Context, tx store.Tx) error {
		return tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: "x", PausedUntil: copytest.MS(1), Reason: "long ended", SetAt: copytest.MS(0)})
	})
	if err := Empty(context.Background(), paused); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("Empty with a limit: %v", err)
	}
	snap, err := Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(context.Background(), paused, snap); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("Write with a limit: %v", err)
	}
	if err := Empty(context.Background(), src); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("Empty with runs: %v", err)
	}
}

// field finds a difference in every kind of value a row holds, and lets
// pass only what the store assigns, a finer time than a millisecond and an
// empty value against a nil one.
func TestFieldSeesEveryKindOfValue(t *testing.T) {
	base := store.StageRun{ID: "s", CreatedAt: copytest.MS(5), Runtime: &store.Runtime{Provider: "p"}, Fields: []byte(`{}`)}
	g := store.Gate{StageRunID: "s", Prompt: str("x"), Outcomes: []string{"a"}}
	d := store.Definition{PipelineID: "p", Briefs: map[string][]byte{"b": {1}}, Version: 1}
	for _, c := range []struct {
		name string
		a, b any
		want string
	}{
		{"a time", base, with(base, func(s *store.StageRun) { s.CreatedAt = copytest.MS(6) }), "CreatedAt"},
		{"a pointer's value", base, with(base, func(s *store.StageRun) { s.Runtime = &store.Runtime{Provider: "q"} }), "Runtime"},
		{"a nil pointer", base, with(base, func(s *store.StageRun) { s.Runtime = nil }), "Runtime"},
		{"bytes", base, with(base, func(s *store.StageRun) { s.Fields = []byte(`{"a":1}`) }), "Fields"},
		{"a prompt", g, store.Gate{StageRunID: "s", Prompt: str("y"), Outcomes: []string{"a"}}, "Prompt"},
		{"an empty prompt", g, store.Gate{StageRunID: "s", Prompt: str(""), Outcomes: []string{"a"}}, "Prompt"},
		{"a map's value", d, store.Definition{PipelineID: "p", Briefs: map[string][]byte{"b": {2}}, Version: 1}, "Briefs"},
		{"a definition's own version", d, store.Definition{PipelineID: "p", Briefs: map[string][]byte{"b": {1}}, Version: 2}, "Version"},
		{"the store's numbering", base, with(base, func(s *store.StageRun) { s.Version, s.InsertSeq = 9, 9 }), ""},
		{"a finer time", base, with(base, func(s *store.StageRun) { s.CreatedAt = s.CreatedAt.Add(time.Microsecond) }), ""},
		{"empty and nil", g, store.Gate{StageRunID: "s", Prompt: str("x"), Outcomes: []string{"a"}}, ""},
		{"an empty map", store.Definition{Briefs: map[string][]byte{}}, store.Definition{}, ""},
	} {
		if got := field(c.a, c.b); got != c.want {
			t.Errorf("%s: field = %q, want %q", c.name, got, c.want)
		}
	}
}

func with(sr store.StageRun, change func(*store.StageRun)) store.StageRun {
	change(&sr)
	return sr
}

func str(s string) *string { return &s }

// The check sees stage runs that the destination numbers in another order,
// even when no listing by time shows it.
func TestDiffSeesInsertOrder(t *testing.T) {
	a := &Snapshot{stageRuns: []store.StageRun{{ID: "x", InsertSeq: 1, CreatedAt: copytest.MS(1)}, {ID: "y", InsertSeq: 2, CreatedAt: copytest.MS(2)}}}
	b := &Snapshot{stageRuns: []store.StageRun{{ID: "x", InsertSeq: 7, CreatedAt: copytest.MS(1)}, {ID: "y", InsertSeq: 5, CreatedAt: copytest.MS(2)}}}
	if got := diff(a, b); got != "stage runs in another insert order: y before x" {
		t.Errorf("diff = %q", got)
	}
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
	snap, err := Read(context.Background(), src)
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
			copytest.Same(t, copytest.Contents{}, copytest.Read(t, dst))
			if err := Empty(context.Background(), dst); err != nil {
				t.Errorf("Empty after a failed copy: %v", err)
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
	snap, err := Read(ctx, src)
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

// Rows another writer created within one millisecond, in an order their ids
// do not follow: SQLite keeps milliseconds, so the copy lists them in
// another order, and holds the same rows all the same.
func TestCopySubMillisecondTies(t *testing.T) {
	src, dst := memstore.New(), openSQLite(t)
	base := copytest.MS(1_700_000_000_000)
	copytest.InTx(t, src, func(ctx context.Context, tx store.Tx) error {
		if err := tx.PutDefinition(ctx, store.Definition{PipelineID: "p", Hash: "h", Version: 1, Source: []byte("format: 1\n"), LoadedAt: base}); err != nil {
			return err
		}
		for _, r := range []store.Run{
			{ID: "ra", PipelineID: "p", DefHash: "h", Inputs: []byte(`{}`), Status: store.RunWorking, CreatedAt: base.Add(700 * time.Microsecond), UpdatedAt: base},
			{ID: "rb", PipelineID: "p", DefHash: "h", Inputs: []byte(`{}`), Status: store.RunWorking, CreatedAt: base.Add(300 * time.Microsecond), UpdatedAt: base},
		} {
			if _, err := tx.InsertRun(ctx, r); err != nil {
				return err
			}
		}
		for _, sr := range []store.StageRun{
			{ID: "sa", RunID: "ra", Stage: "s", Attempt: 1, State: store.StateSubmitted, CreatedAt: base.Add(900 * time.Microsecond)},
			{ID: "sb", RunID: "rb", Stage: "s", Attempt: 1, State: store.StateSubmitted, CreatedAt: base.Add(100 * time.Microsecond)},
		} {
			if _, err := tx.InsertStageRun(ctx, sr, store.InsertOptions{}); err != nil {
				return err
			}
		}
		return nil
	})
	if got := copyOf(t, src, dst); got.Runs != 2 || got.StageRuns != 2 {
		t.Errorf("counts %+v", got)
	}
}

func TestDiffMatchesRowsByKey(t *testing.T) {
	a := &Snapshot{runs: []store.Run{{ID: "x"}, {ID: "y"}}}
	b := &Snapshot{runs: []store.Run{{ID: "y"}, {ID: "x"}}}
	if got := diff(a, b); got != "" {
		t.Errorf("the same runs in another order: diff = %q", got)
	}
	b.runs[0].ID = "z"
	if got := diff(a, b); got != "run y: not in the destination" {
		t.Errorf("diff = %q", got)
	}
	c := &Snapshot{limits: []store.Limit{{Scope: "provider", Key: "k", Reason: "a"}}}
	d := &Snapshot{limits: []store.Limit{{Scope: "provider", Key: "k", Reason: "b"}}}
	if got := diff(c, d); got != "limit provider k: Reason" {
		t.Errorf("diff = %q", got)
	}
}
