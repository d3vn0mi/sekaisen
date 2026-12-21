package storecopy

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

// ms is the time n milliseconds after the epoch, in UTC.
func ms(n int64) time.Time { return time.UnixMilli(n).UTC() }

// now is when the copies are made: after the ended limit, before the one in
// force ends.
var now = ms(1_700_000_500_000)

func inTx(t *testing.T, st store.Store, fn func(ctx context.Context, tx store.Tx) error) {
	t.Helper()
	if err := st.InTx(context.Background(), fn); err != nil {
		t.Fatal(err)
	}
}

func str(s string) *string { return &s }

// fill writes every kind of row into st, every field of a stage run set on
// one of them: three runs whose stage runs and transitions are interleaved
// across the store, two stage runs created at the same time (InsertSeq breaks
// the tie), an operator gate, a poll gate, a cancel action, a pending abort,
// a reserved row, a limit in force and one that has ended, and two
// definitions, one of them pinned by no run.
func fill(t *testing.T, st store.Store) {
	t.Helper()
	inTx(t, st, func(ctx context.Context, tx store.Tx) error {
		for _, d := range []store.Definition{
			{PipelineID: "p", Hash: "h1", Version: 1, Source: []byte("format: 1\n"), Briefs: map[string][]byte{"b.md": {0xff, 'x'}}, LoadedAt: ms(1_700_000_000_000)},
			{PipelineID: "q", Hash: "h2", Version: 3, Source: []byte("format: 1\nid: q\n"), LoadedAt: ms(1_700_000_000_001)},
			{PipelineID: "p", Hash: "unpinned", Version: 2, Source: []byte("x"), LoadedAt: ms(1_700_000_000_002)},
		} {
			if err := tx.PutDefinition(ctx, d); err != nil {
				return err
			}
		}
		for _, r := range []store.Run{
			{ID: "r1", PipelineID: "p", DefHash: "h1", Inputs: json.RawMessage(`{"topic":"rust","n":[1,2]}`), Status: store.RunCompleted,
				CurrentStage: "done", Priority: 2, CreatedAt: ms(1_700_000_000_100), UpdatedAt: ms(1_700_000_000_900), EndedAt: ms(1_700_000_000_900)},
			{ID: "r2", PipelineID: "p", DefHash: "h1", Inputs: json.RawMessage(`{}`), Status: store.RunInputRequired, CurrentStage: "review",
				CreatedAt: ms(1_700_000_000_200), UpdatedAt: ms(1_700_000_000_300)},
			{ID: "r3", PipelineID: "q", DefHash: "h2", Inputs: json.RawMessage(`{"a":"\u00e9"}`), Status: store.RunCanceled, CurrentStage: "work",
				Priority: -1, CreatedAt: ms(1_700_000_000_200), UpdatedAt: ms(1_700_000_000_400), EndedAt: ms(1_700_000_000_400)},
		} {
			if _, err := tx.InsertRun(ctx, r); err != nil {
				return err
			}
		}
		full := store.StageRun{
			ID: "s_full", RunID: "r3", Stage: "work", Attempt: 2, Visit: 1, RetryIndex: 1,
			State: store.StateCanceled, Outcome: "", Ending: store.Ending("timeout"), Fields: json.RawMessage(`{"k":"v"}`),
			TokenHash: strings.Repeat("ab", 32), AdapterRunID: "turn-9", SessionKey: "sess-1", TurnsUsed: 3, DispatchSeq: 2,
			DispatchedAt: ms(1_700_000_000_250), ObservedAt: ms(1_700_000_000_260), StartError: "once refused",
			Runtime: &store.Runtime{Provider: "prov", Model: "mod"}, CreatedAt: ms(1_700_000_000_210), StartedAt: ms(1_700_000_000_220),
			EndedAt: ms(1_700_000_000_400), DeadlineAt: ms(1_700_000_003_000), HeldSince: ms(1_700_000_000_215),
			WakeAt: ms(1_700_000_000_500), ReservedUntil: ms(1_700_000_000_600), ProgressNote: "half way", ProgressAt: ms(1_700_000_000_270),
			ProgressSeq: 2, WaitReason: "provider paused", AbortRunID: "turn-9", AbortAttempts: 2, AbortNextAt: ms(1_700_000_000_700),
		}
		// Inserted in this order: InsertSeq is not the CreatedAt order.
		for _, sr := range []struct {
			sr     store.StageRun
			cancel bool
		}{
			{store.StageRun{ID: "s_r2a", RunID: "r2", Stage: "draft", Attempt: 1, Visit: 1, State: store.StateCompleted, Outcome: "drafted",
				Fields: json.RawMessage(`{"summary":"ok"}`), CreatedAt: ms(1_700_000_000_200), EndedAt: ms(1_700_000_000_250)}, false},
			{store.StageRun{ID: "s_r1a", RunID: "r1", Stage: "draft", Attempt: 1, Visit: 1, State: store.StateCompleted, Outcome: "drafted",
				CreatedAt: ms(1_700_000_000_100), Runtime: &store.Runtime{}}, false},
			{full, false},
			{store.StageRun{ID: "s_r2g", RunID: "r2", Stage: "review", Attempt: 1, Visit: 1, State: store.StateInputRequired,
				CreatedAt: ms(1_700_000_000_200)}, false},
			{store.StageRun{ID: "s_r3c", RunID: "r3", Stage: "undo", Attempt: 1, Visit: 1, State: store.StateSubmitted,
				CreatedAt: ms(1_700_000_000_400), ReservedUntil: ms(1_700_000_090_400), DispatchSeq: 1}, true},
			{store.StageRun{ID: "s_r1p", RunID: "r1", Stage: "poll", Attempt: 1, Visit: 1, State: store.StateCompleted, Outcome: "merged",
				CreatedAt: ms(1_700_000_000_150)}, false},
		} {
			if _, err := tx.InsertStageRun(ctx, sr.sr, store.InsertOptions{CancelAction: sr.cancel}); err != nil {
				return err
			}
		}
		for _, g := range []store.Gate{
			{StageRunID: "s_r2g", Kind: "operator", WaitingOn: "operator", RemindAt: ms(1_700_000_001_000), Prompt: str("ship it?"),
				Outcomes: []string{"approve", "reject"}},
			{StageRunID: "s_r1p", Kind: "poll", WaitingOn: "pr.merged", ResolvedBy: "fact:pr.merged", ResolvedAt: ms(1_700_000_000_800),
				PollAt: ms(1_700_000_000_790), PollFailures: 2, PollError: "exit status 1", Outcomes: []string{}},
		} {
			if err := tx.PutGate(ctx, g); err != nil {
				return err
			}
		}
		for _, tr := range []store.Transition{
			{RunID: "r1", To: "working", Event: "run_created", Actor: "api", At: ms(1_700_000_000_100), Detail: json.RawMessage(`{"inputs":{}}`)},
			{RunID: "r2", To: "working", Event: "run_created", Actor: "api", At: ms(1_700_000_000_200)},
			{RunID: "r1", StageRunID: "s_r1a", From: "working", To: "completed", Event: "stage_completed", Outcome: "drafted", Actor: "agent:d", At: ms(1_700_000_000_140)},
			{RunID: "r3", To: "working", Event: "run_created", Actor: "api", At: ms(1_700_000_000_200)},
			{RunID: "r2", StageRunID: "s_r2a", From: "working", To: "completed", Event: "stage_completed", Outcome: "drafted", Actor: "agent:d", At: ms(1_700_000_000_250)},
			{RunID: "r3", StageRunID: "s_full", From: "working", To: "canceled", Event: "stage_canceled", Actor: "operator:ann", At: ms(1_700_000_000_400)},
			{RunID: "r1", From: "working", To: "completed", Event: "run_completed", Actor: "engine", At: ms(1_700_000_000_900), Detail: json.RawMessage(`{"why":"\u0000 ok"}`)},
			{RunID: "r3", StageRunID: "s_full", From: "canceled", To: "canceled", Event: "abort_requested", Actor: "engine", At: ms(1_700_000_000_400)},
		} {
			if _, err := tx.AppendTransition(ctx, tr); err != nil {
				return err
			}
		}
		for _, l := range []store.Limit{
			{Scope: "provider", Key: "prov", PausedUntil: ms(1_700_001_000_000), Reason: "429", SetAt: ms(1_700_000_000_300)},
			{Scope: "provider", Key: "old", PausedUntil: ms(1_700_000_400_000), Reason: "ended", SetAt: ms(1_700_000_000_300)},
		} {
			if err := tx.PutLimit(ctx, l); err != nil {
				return err
			}
		}
		return nil
	})
}

// contents is what a test reads of a store, in each listing's order, with
// what the store assigns blanked and every time in UTC to the millisecond.
type contents struct {
	Defs        []store.Definition
	Runs        []store.Run
	StageRuns   []store.StageRun
	Transitions map[string][]store.Transition
	// Order is the store-wide order of the transitions: each one's run and
	// place in that run's log, by ID.
	Order []string
	// BySeq is the stage runs' ids in InsertSeq order.
	BySeq  []string
	Gates  []store.Gate
	Limits []store.Limit
}

func blankTimes(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			blankTimes(v.Elem())
		}
	case reflect.Struct:
		if t, ok := v.Interface().(time.Time); ok {
			v.Set(reflect.ValueOf(t.Truncate(time.Millisecond).UTC()))
			return
		}
		for i := range v.NumField() {
			blankTimes(v.Field(i))
		}
	case reflect.Slice:
		if v.Len() == 0 && !v.IsNil() {
			v.Set(reflect.Zero(v.Type()))
		}
		if v.Type().Elem().Kind() == reflect.Struct {
			for i := range v.Len() {
				blankTimes(v.Index(i))
			}
		}
	case reflect.Map:
		if v.Len() == 0 && !v.IsNil() {
			v.Set(reflect.Zero(v.Type()))
		}
	}
}

func read(t *testing.T, st store.Store) contents {
	t.Helper()
	var c contents
	inTx(t, st, func(ctx context.Context, tx store.Tx) error {
		runs, err := tx.ListRuns(ctx, store.RunFilter{Limit: math.MaxInt})
		if err != nil {
			return err
		}
		pins := map[[2]string]bool{}
		c.Transitions = map[string][]store.Transition{}
		type placed struct {
			id    int64
			where string
		}
		var all []placed
		for _, r := range runs {
			if !pins[[2]string{r.PipelineID, r.DefHash}] {
				pins[[2]string{r.PipelineID, r.DefHash}] = true
				d, ok, err := tx.Definition(ctx, r.PipelineID, r.DefHash)
				if err != nil {
					return err
				}
				if ok {
					c.Defs = append(c.Defs, d)
				}
			}
			ts, err := tx.Transitions(ctx, r.ID, 0)
			if err != nil {
				return err
			}
			for i := range ts {
				all = append(all, placed{ts[i].ID, r.ID + "#" + string(rune('0'+i))})
				ts[i].ID = 0
			}
			c.Transitions[r.ID] = ts
			r.Version = 0
			c.Runs = append(c.Runs, r)
		}
		sort.Slice(all, func(i, j int) bool { return all[i].id < all[j].id })
		for _, p := range all {
			c.Order = append(c.Order, p.where)
		}
		srs, err := tx.ListStageRuns(ctx, store.StageRunFilter{Limit: math.MaxInt})
		if err != nil {
			return err
		}
		bySeq := slices.Clone(srs)
		sort.Slice(bySeq, func(i, j int) bool { return bySeq[i].InsertSeq < bySeq[j].InsertSeq })
		for _, sr := range bySeq {
			c.BySeq = append(c.BySeq, sr.ID)
		}
		for _, sr := range srs {
			g, ok, err := tx.Gate(ctx, sr.ID)
			if err != nil {
				return err
			}
			if ok {
				c.Gates = append(c.Gates, g)
			}
			sr.Version, sr.InsertSeq = 0, 0
			c.StageRuns = append(c.StageRuns, sr)
		}
		c.Limits, err = tx.Limits(ctx, now)
		return err
	})
	blankTimes(reflect.ValueOf(&c).Elem())
	return c
}

// same fails t when b does not hold what a holds.
func same(t *testing.T, a, b contents) {
	t.Helper()
	av, bv := reflect.ValueOf(a), reflect.ValueOf(b)
	for i := range av.NumField() {
		if !reflect.DeepEqual(av.Field(i).Interface(), bv.Field(i).Interface()) {
			t.Errorf("%s differ:\n%+v\nwant\n%+v", av.Type().Field(i).Name, bv.Field(i).Interface(), av.Field(i).Interface())
		}
	}
}

func copyOf(t *testing.T, src, dst store.Store) Counts {
	t.Helper()
	snap, err := Read(context.Background(), src, now)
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
	fill(t, src)
	if got := copyOf(t, src, dst); got != wantCounts {
		t.Errorf("counts %+v, want %+v", got, wantCounts)
	}
	want := read(t, src)
	same(t, want, read(t, dst))
	if len(want.StageRuns) != 6 || want.StageRuns[0].ID != "s_r1a" || len(want.Order) != 8 {
		t.Fatalf("the source reads %+v", want)
	}
	inTx(t, dst, func(ctx context.Context, tx store.Tx) error {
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
	fill(t, src)
	copyOf(t, src, mid)
	want := read(t, src)
	same(t, want, read(t, mid))
	if got := copyOf(t, mid, back); got != wantCounts {
		t.Errorf("counts %+v", got)
	}
	same(t, want, read(t, back))
}

// A destination that holds a run is refused and left as it was.
func TestCopyRefusesADestinationWithRuns(t *testing.T) {
	src, dst := memstore.New(), memstore.New()
	fill(t, src)
	inTx(t, dst, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertRun(ctx, store.Run{ID: "mine", PipelineID: "p", DefHash: "h1", Status: store.RunWorking, CreatedAt: now})
		return err
	})
	before := read(t, dst)
	snap, err := Read(context.Background(), src, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(context.Background(), dst, snap); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("Write: %v", err)
	}
	same(t, before, read(t, dst))
}

// A destination an engine has started on holds definitions and limits:
// copied into, keeping the later pause.
func TestCopyIntoAStartedEngine(t *testing.T) {
	src, dst := memstore.New(), memstore.New()
	fill(t, src)
	inTx(t, dst, func(ctx context.Context, tx store.Tx) error {
		if err := tx.PutDefinition(ctx, store.Definition{PipelineID: "p", Hash: "h1", Version: 1, Source: []byte("format: 1\n"),
			Briefs: map[string][]byte{"b.md": {0xff, 'x'}}, LoadedAt: ms(1_700_000_000_000)}); err != nil {
			return err
		}
		return tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: "prov", PausedUntil: ms(1_700_000_900_000), Reason: "sooner", SetAt: now})
	})
	copyOf(t, src, dst)
	same(t, read(t, src), read(t, dst))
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
	fill(t, src)
	snap, err := Read(context.Background(), src, now)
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
			if got := read(t, dst); len(got.Runs) != 0 || len(got.StageRuns) != 0 || len(got.Limits) != 0 {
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
	inTx(t, dst, func(ctx context.Context, tx store.Tx) error {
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
	inTx(t, dst, func(ctx context.Context, tx store.Tx) error {
		r, _, err := tx.Run(ctx, id)
		if err != nil || r.Status != store.RunCompleted {
			t.Errorf("the run on the copy: %s %v", r.Status, err)
		}
		return err
	})
}

type defs struct{ l *format.Loaded }

func (d defs) Current(id string) (*format.Loaded, bool) { return d.l, id == d.l.Def.ID }
