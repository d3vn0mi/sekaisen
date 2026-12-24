package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// testEngine is a completion-only engine on st with a manual clock at t0.
func testEngine(t *testing.T, st store.Store, opts ...func(o *Options)) *Engine {
	t.Helper()
	o := Options{Store: st, CompletionOnly: true, Clock: NewManualClock(t0)}
	for _, f := range opts {
		f(&o)
	}
	e, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// readStageRun reads a stage run in its own transaction.
func readStageRun(t *testing.T, st store.Store, id string) store.StageRun {
	t.Helper()
	var sr store.StageRun
	err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		sr, _, err = tx.StageRun(ctx, id)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return sr
}

// setState writes a stage run's state directly, past the engine.
func setState(t *testing.T, st store.Store, id string, s store.StageRunState) {
	t.Helper()
	err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		sr, _, err := tx.StageRun(ctx, id)
		if err != nil {
			return err
		}
		sr.State = s
		_, err = tx.UpdateStageRun(ctx, &sr)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

var allStates = []store.StageRunState{
	store.StateSubmitted, store.StateWorking, store.StateInputRequired, store.StateCompleted,
	store.StateFailed, store.StateCanceled, store.StateRejected,
}

// The moves of docs/design.md. The reference's own table also has
// working -> working, which no move of it makes and the documented
// lifecycle does not list.
var legalMoves = map[string]bool{
	"submitted>working": true, "submitted>input_required": true, "submitted>completed": true,
	"submitted>failed": true, "submitted>canceled": true, "submitted>rejected": true,
	"working>submitted": true, "working>input_required": true, "working>completed": true, "working>failed": true,
	"working>canceled":       true,
	"input_required>working": true, "input_required>completed": true, "input_required>failed": true,
	"input_required>canceled": true,
}

func TestLifecycle(t *testing.T) {
	for _, from := range allStates {
		for _, to := range allStates {
			legal := legalMoves[string(from)+">"+string(to)]
			t.Run(fmt.Sprintf("%s>%s", from, to), func(t *testing.T) {
				st := memstore.New()
				_, sr := seed(t, st)
				setState(t, st, sr.ID, from)
				before := readStageRun(t, st, sr.ID)
				e := testEngine(t, st)
				var rec recorder
				e.Subscribe(rec.add)
				err := e.commit(context.Background(), func(c *txc) error {
					row, _, err := c.tx.StageRun(c.ctx, sr.ID)
					if err != nil {
						return err
					}
					return c.move(&row, to)
				})
				after := readStageRun(t, st, sr.ID)
				if allowed(from, to) != legal {
					t.Fatalf("allowed(%s, %s) = %v", from, to, !legal)
				}
				if legal {
					want := StageChanged{RunID: "r_1", StageRunID: sr.ID, Stage: "draft", From: from, To: to}
					if err != nil || after.State != to || len(rec.got()) != 1 || rec.got()[0] != want {
						t.Fatalf("move: err %v, state %s, events %+v", err, after.State, rec.got())
					}
					return
				}
				var le *LifecycleError
				if !errors.As(err, &le) || le.From != from || le.To != to {
					t.Fatalf("move = %v, want a LifecycleError", err)
				}
				if want := fmt.Sprintf("illegal stage run transition %s -> %s", from, to); err.Error() != want {
					t.Fatalf("error %q, want %q", err, want)
				}
				if !reflect.DeepEqual(after, before) || len(rec.got()) != 0 {
					t.Fatalf("a refused move wrote %+v or delivered %+v", after, rec.got())
				}
			})
		}
	}

	t.Run("final states have no exits", func(t *testing.T) {
		for _, s := range allStates[3:] {
			if len(moves[s]) != 0 {
				t.Errorf("%s has moves %v", s, moves[s])
			}
		}
	})

	t.Run("a new stage run starts submitted", func(t *testing.T) {
		st := memstore.New()
		run, _ := seed(t, st)
		e := testEngine(t, st)
		var rec recorder
		e.Subscribe(rec.add)
		add := func(id string, s store.StageRunState) error {
			return e.commit(context.Background(), func(c *txc) error {
				_, err := c.insertStageRun(store.StageRun{
					ID: id, RunID: run.ID, Stage: "check", Attempt: 1, Visit: 1, State: s, CreatedAt: c.now,
				}, store.InsertOptions{})
				return err
			})
		}
		if err := add("s_2", store.StateWorking); err == nil ||
			err.Error() != "illegal stage run transition (new) -> working" {
			t.Fatalf("insert working = %v", err)
		}
		if err := add("s_2", store.StateSubmitted); err != nil {
			t.Fatal(err)
		}
		if err := add("s_2", store.StateSubmitted); !errors.Is(err, store.ErrDuplicate) {
			t.Fatalf("a reused id = %v", err)
		}
		want := StageChanged{RunID: run.ID, StageRunID: "s_2", Stage: "check", To: store.StateSubmitted}
		if got := rec.got(); len(got) != 1 || got[0] != want {
			t.Fatalf("events = %+v, want [%+v]", got, want)
		}
	})

	t.Run("a write that keeps the state is not a move", func(t *testing.T) {
		st := memstore.New()
		_, sr := seed(t, st)
		e := testEngine(t, st)
		var rec recorder
		e.Subscribe(rec.add)
		write := func(change func(sr *store.StageRun)) error {
			return e.commit(context.Background(), func(c *txc) error {
				row, _, err := c.tx.StageRun(c.ctx, sr.ID)
				if err != nil {
					return err
				}
				change(&row)
				return c.update(&row)
			})
		}
		if err := write(func(sr *store.StageRun) { sr.WaitReason = "lane_full" }); err != nil {
			t.Fatal(err)
		}
		err := write(func(sr *store.StageRun) { sr.State = store.StateCompleted })
		if err == nil || err.Error() != "stage run s_1: a change of state from submitted to completed must be a move" {
			t.Fatalf("update with a new state = %v", err)
		}
		err = write(func(sr *store.StageRun) { sr.Version = 1 })
		if !errors.Is(err, store.ErrConflict) || err.Error() !=
			"stage run s_1 changed during the transaction: "+store.ErrConflict.Error() {
			t.Fatalf("update of a stale row = %v", err)
		}
		got := readStageRun(t, st, sr.ID)
		if got.State != store.StateSubmitted || got.WaitReason != "lane_full" || got.Version != 2 || len(rec.got()) != 0 {
			t.Fatalf("stage run %+v, events %+v", got, rec.got())
		}
	})
}

func TestEventsAfterCommit(t *testing.T) {
	t.Run("a listener reading the store sees the change", func(t *testing.T) {
		st := memstore.New()
		_, sr := seed(t, st)
		e := testEngine(t, st)
		var seen store.StageRunState
		e.Subscribe(func(Event) {
			err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
				row, _, err := tx.StageRun(ctx, sr.ID)
				seen = row.State
				return err
			})
			if err != nil {
				t.Error(err)
			}
		})
		done := make(chan error, 1)
		go func() {
			done <- e.commit(context.Background(), func(c *txc) error {
				row, _, err := c.tx.StageRun(c.ctx, sr.ID)
				if err != nil {
					return err
				}
				return c.move(&row, store.StateWorking)
			})
		}()
		select {
		case err := <-done:
			if err != nil || seen != store.StateWorking {
				t.Fatalf("commit = %v, the listener saw %q", err, seen)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the listener ran inside the transaction")
		}
	})

	queue := func(c *txc) {
		c.emit(RunEnded{RunID: "r_1", Status: store.RunCompleted, Stage: "done"})
		c.emit(GateOpened{RunID: "r_1", StageRunID: "s_1", Stage: "review", Outcomes: []string{"ok"}})
	}

	t.Run("a body that fails or panics delivers nothing", func(t *testing.T) {
		e := testEngine(t, memstore.New())
		var rec recorder
		e.Subscribe(rec.add)
		failed := errors.New("failed")
		if err := e.commit(context.Background(), func(c *txc) error { queue(c); return failed }); !errors.Is(err, failed) {
			t.Fatalf("commit = %v", err)
		}
		func() {
			defer func() {
				if r := recover(); r != "boom" {
					t.Fatalf("recovered %v, want the body's panic", r)
				}
			}()
			_ = e.commit(context.Background(), func(c *txc) error { queue(c); panic("boom") })
		}()
		if got := rec.got(); len(got) != 0 {
			t.Fatalf("events = %+v", got)
		}
	})

	t.Run("events arrive in order; a panicking listener is reported", func(t *testing.T) {
		var mu sync.Mutex
		var log []string
		var reports []string
		e := testEngine(t, memstore.New(), func(o *Options) {
			o.OnError = func(msg string, err error) {
				mu.Lock()
				defer mu.Unlock()
				reports = append(reports, msg+": "+err.Error())
				panic("the handler's own failure")
			}
		})
		listen := func(name string) func(Event) {
			return func(ev Event) {
				mu.Lock()
				log = append(log, fmt.Sprintf("%s %T", name, ev))
				mu.Unlock()
				if name == "b" {
					panic("boom")
				}
			}
		}
		e.Subscribe(listen("a"))
		e.Subscribe(listen("b"))
		cancel := e.Subscribe(listen("c"))
		if err := e.commit(context.Background(), func(c *txc) error { queue(c); return nil }); err != nil {
			t.Fatal(err)
		}
		cancel()
		cancel()
		if err := e.commit(context.Background(), func(c *txc) error {
			c.emit(GateReminder{RunID: "r_1", Reminder: 1})
			c.emit(StageChanged{RunID: "r_1"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		want := []string{
			"a engine.RunEnded", "b engine.RunEnded", "c engine.RunEnded",
			"a engine.GateOpened", "b engine.GateOpened", "c engine.GateOpened",
			"a engine.GateReminder", "b engine.GateReminder", "a engine.StageChanged", "b engine.StageChanged",
		}
		if !reflect.DeepEqual(log, want) {
			t.Fatalf("deliveries %q, want %q", log, want)
		}
		if len(reports) != 4 || reports[0] != "an event listener panicked: boom" {
			t.Fatalf("reports %q", reports)
		}
		for _, ev := range []Event{StageChanged{}, RunEnded{}, GateOpened{}, GateReminder{}} {
			ev.isEvent()
		}
	})
}

func TestClock(t *testing.T) {
	c := NewManualClock(t0)
	if !c.Now().Equal(t0) {
		t.Fatalf("Now = %v", c.Now())
	}
	if err := c.Advance(50 * time.Millisecond); err != nil || !c.Now().Equal(t0.Add(50*time.Millisecond)) {
		t.Fatalf("Advance: %v, %v", err, c.Now())
	}
	if err := c.Advance(-time.Nanosecond); !errors.Is(err, ErrNegativeAdvance) || !c.Now().Equal(t0.Add(50*time.Millisecond)) {
		t.Fatalf("a negative step: %v, %v", err, c.Now())
	}
	c.Set(t0.Add(-time.Hour))
	if !c.Now().Equal(t0.Add(-time.Hour)) {
		t.Fatalf("Set: %v", c.Now())
	}
	if d := time.Since(SystemClock().Now()); d < 0 || d > time.Second {
		t.Fatalf("the system clock is %v off", d)
	}

	// A transaction reads the clock once, in UTC, cut to the millisecond.
	zone := time.FixedZone("UTC+2", 2*60*60)
	c.Set(time.Date(2026, 1, 2, 5, 4, 5, 123_987_654, zone))
	st := memstore.New()
	run, sr := seed(t, st)
	e := testEngine(t, st, func(o *Options) { o.Clock = c })
	err := e.commit(context.Background(), func(x *txc) error {
		want := time.Date(2026, 1, 2, 3, 4, 5, 123_000_000, time.UTC)
		if x.now != want || x.now.Location() != time.UTC {
			t.Errorf("now = %v, want %v", x.now, want)
		}
		if err := c.Advance(time.Hour); err != nil {
			return err
		}
		return x.appendTransition(store.Transition{RunID: run.ID, StageRunID: sr.ID, Event: "progress"}, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, ts := snapshot(t, st, run.ID)
	if len(ts) != 1 || !ts[0].At.Equal(time.Date(2026, 1, 2, 3, 4, 5, 123_000_000, time.UTC)) {
		t.Fatalf("transitions %+v", ts)
	}
}

func TestAppendTransition(t *testing.T) {
	st := memstore.New()
	run, _ := seed(t, st)
	e := testEngine(t, st)
	detail := format.NewObject()
	detail.Set("next", "check")
	detail.Set("10", 3.0)
	detail.Set("text", "<a & b> ")
	err := e.commit(context.Background(), func(c *txc) error {
		if err := c.appendTransition(store.Transition{RunID: run.ID, Event: "a"}, nil); err != nil {
			return err
		}
		if err := c.appendTransition(store.Transition{RunID: run.ID, Event: "b", Actor: "api"}, detail); err != nil {
			return err
		}
		c.actor = "engine:reconcile"
		if err := c.appendTransition(store.Transition{RunID: run.ID, Event: "c"}, format.NewObject()); err != nil {
			return err
		}
		if err := c.appendTransition(store.Transition{RunID: run.ID, Event: "d"}, make(chan int)); err == nil ||
			!strings.HasPrefix(err.Error(), "the detail of d cannot be written: ") {
			t.Errorf("an unwritable detail = %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, ts := snapshot(t, st, run.ID)
	got := []string{}
	for _, tr := range ts {
		got = append(got, tr.Event+" "+tr.Actor+" "+string(tr.Detail))
	}
	want := []string{"a engine ", "b api {\"10\":3,\"next\":\"check\",\"text\":\"<a & b> \"}", "c engine:reconcile {}"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("transitions %q, want %q", got, want)
	}
	if ts[0].Detail != nil {
		t.Fatalf("a nil detail was written as %q", ts[0].Detail)
	}
}
