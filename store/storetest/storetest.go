// Package storetest is the contract suite every store.Store passes.
//
// A store's own test calls Run with a function that opens a new, empty store:
//
//	func TestContract(t *testing.T) {
//		storetest.Run(t, func(t *testing.T) store.Store { return memstore.New() })
//	}
//
// The fixtures keep every reference intact (a run's definition, a stage run's
// run, a transition's or a gate's stage run exist first), so a store that
// enforces foreign keys passes too. A refused write ends its transaction: the
// suite never goes on writing in a transaction after a store method returned
// an error.
package storetest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

type contractCase struct {
	name string
	fn   func(t *testing.T, s store.Store)
}

// Run runs the contract suite, one subtest per behaviour. open returns a new,
// empty store for each subtest; Run closes it when the subtest ends.
//
// The suite calls t.Fatal inside transaction bodies, so a store must release
// what it holds (its lock, its connection) when a body exits through
// runtime.Goexit.
func Run(t *testing.T, open func(t *testing.T) store.Store) {
	t.Helper()
	cases := []contractCase{
		// Rows and their round trips.
		{"Definitions", testDefinitions},
		{"RowsRoundTrip", testRowsRoundTrip},
		{"ValuesUnchanged", testValuesUnchanged},
		{"CallerTextBytes", testCallerTextBytes},
		{"RowsAreCopies", testRowsAreCopies},
		{"TokenHash", testTokenHash},
		{"IdempotencyKey", testIdempotencyKey},
		// Filters and counts.
		{"ListFilters", testListFilters},
		{"FindStageRun", testFindStageRun},
		{"Counts", testCounts},
		{"AttemptsAndVisits", testAttemptsAndVisits},
		{"LatestCompleted", testLatestCompleted},
		{"WakeTimes", testWakeTimes},
		{"Dispatchable", testDispatchable},
		{"Working", testWorking},
		{"LaneHolders", testLaneHolders},
		{"Reserved", testReserved},
		{"LockDispatch", testLockDispatch},
		{"InFlightTurnIDs", testInFlightTurnIDs},
		{"AbortRequests", testAbortRequests},
		{"LimitGuards", testLimitGuards},
		{"Transitions", testTransitions},
		{"AppendOnly", testAppendOnly},
		{"LimitsActive", testLimitsActive},
		{"PutLimitLaterEnd", testPutLimitLaterEnd},
		{"LimitsAtNow", testLimitsAtNow},
		// Every order of every listing.
		{"OrderStageRuns", testOrderStageRuns},
		{"OrderInFlight", testOrderInFlight},
		{"OrderWakeAndAbort", testOrderWakeAndAbort},
		{"OrderDispatchable", testOrderDispatchable},
		{"OrderNewest", testOrderNewest},
		{"OrderRuns", testOrderRuns},
		{"OrderLimits", testOrderLimits},
		{"OrderTransitions", testOrderTransitions},
		// Compare-and-set, refusals and transactions.
		{"CompareAndSet", testCompareAndSet},
		{"Immutable", testImmutable},
		{"Duplicate", testDuplicate},
		{"IDLength", testIDLength},
		{"LimitKeyLength", testLimitKeyLength},
		{"RollbackOnError", testRollbackOnError},
		{"RollbackOnPanic", testRollbackOnPanic},
		{"Nested", testNested},
		{"TxDone", testTxDone},
		{"ConcurrentTransactions", testConcurrentTransactions},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := open(t)
			t.Cleanup(func() {
				if err := s.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			})
			c.fn(t, s)
		})
	}
}

// ms is the UTC instant n milliseconds after the Unix epoch, as the engine
// hands times to a store.
func ms(n int64) time.Time { return time.UnixMilli(n).UTC() }

// inTx runs fn in one transaction that must commit.
func inTx(t *testing.T, s store.Store, fn func(ctx context.Context, tx store.Tx)) {
	t.Helper()
	err := s.InTx(t.Context(), func(ctx context.Context, tx store.Tx) error {
		fn(ctx, tx)
		return nil
	})
	if err != nil {
		t.Fatalf("InTx: %v", err)
	}
}

// txErr runs fn in one transaction and returns the error InTx returned.
func txErr(t *testing.T, s store.Store, fn func(ctx context.Context, tx store.Tx) error) error {
	t.Helper()
	return s.InTx(t.Context(), fn)
}

// result holds what a store method returned, so one call can be checked
// inline: val(tx.InsertRun(ctx, r)).must(t), look(tx.Run(ctx, id)).found(t).
type result[T any] struct {
	v   T
	ok  bool
	err error
}

func val[T any](v T, err error) result[T] { return result[T]{v: v, ok: true, err: err} }

func look[T any](v T, ok bool, err error) result[T] { return result[T]{v: v, ok: ok, err: err} }

// must is the value, failing the test on an error.
func (r result[T]) must(t *testing.T) T {
	t.Helper()
	if r.err != nil {
		t.Fatalf("unexpected error: %v", r.err)
	}
	return r.v
}

// found is the row, failing the test on an error or when there is none.
func (r result[T]) found(t *testing.T) T {
	t.Helper()
	v := r.must(t)
	if !r.ok {
		t.Fatalf("row not found")
	}
	return v
}

// none fails the test on an error or when a row was found.
func (r result[T]) none(t *testing.T, what string) {
	t.Helper()
	if r.err != nil {
		t.Fatalf("%s: unexpected error: %v", what, r.err)
	}
	if r.ok {
		t.Fatalf("%s: found %+v, want none", what, r.v)
	}
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// equal compares deeply; an empty slice equals a nil one, since a store may
// return either for no rows.
func equal[T any](t *testing.T, what string, got, want T) {
	t.Helper()
	g, w := reflect.ValueOf(got), reflect.ValueOf(want)
	if g.Kind() == reflect.Slice && w.Kind() == reflect.Slice && g.Len() == 0 && w.Len() == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s:\n got %+v\nwant %+v", what, got, want)
	}
}

func ids(rows []store.StageRun) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.ID
	}
	return out
}

func runIDs(rows []store.Run) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.ID
	}
	return out
}

func definition(pipelineID, hash string) store.Definition {
	return store.Definition{
		PipelineID: pipelineID,
		Hash:       hash,
		Version:    1,
		Source:     []byte("format: 1\nid: " + pipelineID + "\nversion: 1\n"),
		Briefs:     map[string][]byte{"briefs/a.md": []byte("A")},
		LoadedAt:   ms(1),
	}
}

func newRun(id string, mods ...func(*store.Run)) store.Run {
	r := store.Run{
		ID:           id,
		PipelineID:   "demo",
		DefHash:      "h1",
		Inputs:       json.RawMessage(`{"topic":"x"}`),
		Status:       store.RunWorking,
		CurrentStage: "draft",
		CreatedAt:    ms(1000),
		UpdatedAt:    ms(1000),
	}
	for _, m := range mods {
		m(&r)
	}
	return r
}

func newStageRun(id string, mods ...func(*store.StageRun)) store.StageRun {
	sr := store.StageRun{
		ID:         id,
		RunID:      "r1",
		Stage:      "draft",
		Attempt:    1,
		Visit:      1,
		RetryIndex: 0,
		State:      store.StateSubmitted,
		CreatedAt:  ms(1000),
	}
	for _, m := range mods {
		m(&sr)
	}
	return sr
}

// seed stores the demo definition and the given runs, or run r1 when none is
// given.
func seed(ctx context.Context, t *testing.T, tx store.Tx, runs ...store.Run) {
	t.Helper()
	noErr(t, tx.PutDefinition(ctx, definition("demo", "h1")))
	if len(runs) == 0 {
		runs = []store.Run{newRun("r1")}
	}
	for _, r := range runs {
		val(tx.InsertRun(ctx, r)).must(t)
	}
}

func insert(ctx context.Context, t *testing.T, tx store.Tx, sr store.StageRun) store.StageRun {
	t.Helper()
	return val(tx.InsertStageRun(ctx, sr, store.InsertOptions{})).must(t)
}

func transition(runID, stageRunID, event string, at int64) store.Transition {
	return store.Transition{
		RunID:      runID,
		StageRunID: stageRunID,
		To:         "working",
		Event:      event,
		Actor:      "engine",
		At:         ms(at),
	}
}

func testDefinitions(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		d := definition("demo", "h1")
		noErr(t, tx.PutDefinition(ctx, d))
		equal(t, "stored definition", look(tx.Definition(ctx, "demo", "h1")).found(t), d)

		again := d
		again.Version = 9
		again.Source = []byte("other")
		again.Briefs = map[string][]byte{"briefs/b.md": []byte("B")}
		again.LoadedAt = ms(99)
		noErr(t, tx.PutDefinition(ctx, again))
		equal(t, "definition after a second put", look(tx.Definition(ctx, "demo", "h1")).found(t), d)

		other := definition("other", "h1")
		other.Version = 2
		noErr(t, tx.PutDefinition(ctx, other))
		equal(t, "same hash, other pipeline", look(tx.Definition(ctx, "other", "h1")).found(t), other)
		equal(t, "first pipeline", look(tx.Definition(ctx, "demo", "h1")).found(t), d)

		look(tx.Definition(ctx, "demo", "h2")).none(t, "unknown hash")
		look(tx.Definition(ctx, "nope", "h1")).none(t, "unknown pipeline")

		// Brief bytes come back exactly, whether or not they are UTF-8, and
		// an empty brief is still a brief.
		raw := definition("raw", "h1")
		raw.Briefs = map[string][]byte{"briefs/bad.md": {'D', 0xff, 0xfe, '\n'}, "briefs/empty.md": {}}
		noErr(t, tx.PutDefinition(ctx, raw))
		got := look(tx.Definition(ctx, "raw", "h1")).found(t)
		bad, okBad := got.Briefs["briefs/bad.md"]
		empty, okEmpty := got.Briefs["briefs/empty.md"]
		if len(got.Briefs) != 2 || !okBad || !bytes.Equal(bad, raw.Briefs["briefs/bad.md"]) || !okEmpty || len(empty) != 0 {
			t.Fatalf("brief bytes: got %q, want %q", got.Briefs, raw.Briefs)
		}
	})
}

func fullStageRun() store.StageRun {
	return newStageRun("s1", func(sr *store.StageRun) {
		sr.Attempt = 3
		sr.Visit = 2
		sr.RetryIndex = 1
		sr.State = store.StateWorking
		sr.Outcome = "approve"
		sr.Ending = store.EndingTimeout
		sr.Fields = json.RawMessage(`{"a":[1]}`)
		sr.TokenHash = "abc"
		sr.AdapterRunID = "h_1"
		sr.SessionKey = "run:r1:drafter"
		sr.TurnsUsed = 2
		sr.DispatchSeq = 3
		sr.DispatchedAt = ms(1010)
		sr.ObservedAt = ms(1011)
		sr.StartError = "no lane"
		sr.Runtime = &store.Runtime{Provider: "p", Model: "m"}
		sr.StartedAt = ms(1001)
		sr.EndedAt = ms(1002)
		sr.DeadlineAt = ms(1003)
		sr.HeldSince = ms(1004)
		sr.WakeAt = ms(1005)
		sr.ReservedUntil = ms(1008)
		sr.ProgressNote = "half"
		sr.ProgressAt = ms(1006)
		sr.ProgressSeq = 1
		sr.WaitReason = "gate"
		sr.AbortRunID = "h_0"
		sr.AbortAttempts = 2
		sr.AbortNextAt = ms(1007)
	})
}

func testRowsRoundTrip(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		look(tx.Run(ctx, "nope")).none(t, "unknown run")
		look(tx.StageRun(ctx, "nope")).none(t, "unknown stage run")
		look(tx.ClaimStageRun(ctx, "nope")).none(t, "unknown claim")
		look(tx.Gate(ctx, "nope")).none(t, "unknown gate")

		full := newRun("full", func(r *store.Run) {
			r.Status = store.RunInputRequired
			r.Priority = 7
			r.UpdatedAt = ms(2000)
			r.EndedAt = ms(3000)
		})
		got := val(tx.InsertRun(ctx, full)).must(t)
		full.Version = 1
		equal(t, "inserted run", got, full)
		equal(t, "read run", look(tx.Run(ctx, "full")).found(t), full)

		bare := newRun("bare", func(r *store.Run) { r.Inputs = nil })
		val(tx.InsertRun(ctx, bare)).must(t)
		bare.Version = 1
		equal(t, "run without inputs", look(tx.Run(ctx, "bare")).found(t), bare)

		sr := fullStageRun()
		stored := insert(ctx, t, tx, sr)
		sr.IdempotencyKey = "r1:draft:3"
		sr.Version = 1
		sr.InsertSeq = stored.InsertSeq
		equal(t, "inserted stage run", stored, sr)
		equal(t, "read stage run", look(tx.StageRun(ctx, "s1")).found(t), sr)
		equal(t, "claimed stage run", look(tx.ClaimStageRun(ctx, "s1")).found(t), sr)

		empty := newStageRun("s2", func(x *store.StageRun) { x.Stage = "other" })
		stored = insert(ctx, t, tx, empty)
		empty.IdempotencyKey = "r1:other:1"
		empty.Version = 1
		empty.InsertSeq = stored.InsertSeq
		equal(t, "stage run with every value absent", look(tx.StageRun(ctx, "s2")).found(t), empty)

		prompt := "ok?"
		g := store.Gate{
			StageRunID: "s1",
			Kind:       "operator",
			WaitingOn:  "operator",
			RemindAt:   ms(5),
			Prompt:     &prompt,
			Outcomes:   []string{"approve", "reject"},
		}
		noErr(t, tx.PutGate(ctx, g))
		equal(t, "gate", look(tx.Gate(ctx, "s1")).found(t), g)
		g2 := store.Gate{
			StageRunID:   "s1",
			Kind:         "poll",
			WaitingOn:    "demo.ready",
			RemindAt:     ms(9),
			ResolvedBy:   "operator",
			ResolvedAt:   ms(8),
			PollAt:       ms(12),
			PollFailures: 2,
			PollError:    "boom",
		}
		noErr(t, tx.PutGate(ctx, g2))
		equal(t, "replaced gate", look(tx.Gate(ctx, "s1")).found(t), g2)
	})
}

func testTokenHash(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		insert(ctx, t, tx, newStageRun("none", func(sr *store.StageRun) { sr.Stage = "none" }))
		sr := insert(ctx, t, tx, newStageRun("s1", func(sr *store.StageRun) { sr.TokenHash = "abc" }))
		equal(t, "by hash", look(tx.StageRunByTokenHash(ctx, "abc")).found(t).ID, "s1")
		look(tx.StageRunByTokenHash(ctx, "")).none(t, "empty hash")
		look(tx.StageRunByTokenHash(ctx, "abd")).none(t, "unknown hash")
		sr.TokenHash = ""
		equal(t, "clear the token", val(tx.UpdateStageRun(ctx, &sr)).must(t), true)
		look(tx.StageRunByTokenHash(ctx, "abc")).none(t, "cleared hash")
	})
}

func testIdempotencyKey(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		given := newStageRun("s1", func(sr *store.StageRun) {
			sr.Attempt = 3
			sr.Ending = store.EndingUsageLimited
			sr.IdempotencyKey = "ignored"
			sr.Version = 7
		})
		first := insert(ctx, t, tx, given)
		equal(t, "derived key", first.IdempotencyKey, "r1:draft:3")
		equal(t, "inserted version", first.Version, int64(1))
		row := look(tx.StageRun(ctx, "s1")).found(t)
		equal(t, "stored key", row.IdempotencyKey, "r1:draft:3")
		equal(t, "stored ending", row.Ending, store.EndingUsageLimited)

		second := insert(ctx, t, tx, newStageRun("s2", func(sr *store.StageRun) { sr.Attempt = 4 }))
		if second.InsertSeq <= first.InsertSeq {
			t.Fatalf("InsertSeq %d after %d, want it to increase", second.InsertSeq, first.InsertSeq)
		}
		equal(t, "no ending", look(tx.StageRun(ctx, "s2")).found(t).Ending, store.Ending(""))
		second.State = store.StateFailed
		second.Ending = store.EndingTimeout
		equal(t, "set the ending", val(tx.UpdateStageRun(ctx, &second)).must(t), true)
		equal(t, "updated ending", look(tx.StageRun(ctx, "s2")).found(t).Ending, store.EndingTimeout)

		cancel := val(tx.InsertStageRun(ctx, newStageRun("c", func(sr *store.StageRun) {
			sr.Stage = "undo"
			sr.Attempt = 5
		}), store.InsertOptions{CancelAction: true})).must(t)
		equal(t, "cancel key", cancel.IdempotencyKey, "r1:cancel")
		equal(t, "stored cancel key", look(tx.StageRun(ctx, "c")).found(t).IdempotencyKey, "r1:cancel")
	})
}

func testListFilters(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		noErr(t, tx.PutDefinition(ctx, definition("other", "h2")))
		seed(ctx, t, tx,
			newRun("a", func(r *store.Run) { r.CreatedAt = ms(3) }),
			newRun("b", func(r *store.Run) { r.CreatedAt = ms(1) }),
			newRun("c", func(r *store.Run) { r.CreatedAt = ms(2); r.Priority = 5 }),
			newRun("d", func(r *store.Run) { r.CreatedAt = ms(0); r.Status = store.RunCompleted }),
			newRun("e", func(r *store.Run) {
				r.PipelineID = "other"
				r.DefHash = "h2"
				r.Status = store.RunFailed
			}),
		)
		list := func(f store.RunFilter) []string { return runIDs(val(tx.ListRuns(ctx, f)).must(t)) }
		equal(t, "every run", list(store.RunFilter{Limit: 10}), []string{"c", "d", "b", "a", "e"})
		equal(t, "working under a limit", list(store.RunFilter{Status: []store.RunStatus{store.RunWorking}, Limit: 2}), []string{"c", "b"})
		equal(t, "two statuses", list(store.RunFilter{Status: []store.RunStatus{store.RunCompleted, store.RunFailed}, Limit: 9}), []string{"d", "e"})
		equal(t, "by pipeline", list(store.RunFilter{PipelineID: "other", Limit: 9}), []string{"e"})
		equal(t, "pipeline and status", list(store.RunFilter{PipelineID: "demo", Status: []store.RunStatus{store.RunCompleted}, Limit: 9}), []string{"d"})
		equal(t, "unknown pipeline", list(store.RunFilter{PipelineID: "zzz", Limit: 9}), []string{})

		insert(ctx, t, tx, newStageRun("x2", func(sr *store.StageRun) { sr.RunID = "a"; sr.CreatedAt = ms(20) }))
		x1 := insert(ctx, t, tx, newStageRun("x1", func(sr *store.StageRun) {
			sr.RunID = "b"
			sr.CreatedAt = ms(10)
			sr.State = store.StateWorking
			sr.DispatchedAt = ms(12)
		}))
		insert(ctx, t, tx, newStageRun("x3", func(sr *store.StageRun) {
			sr.RunID = "b"
			sr.Stage = "check"
			sr.CreatedAt = ms(30)
			sr.WakeAt = ms(40)
		}))
		ls := func(f store.StageRunFilter) []string { return ids(val(tx.ListStageRuns(ctx, f)).must(t)) }
		equal(t, "every stage run", ls(store.StageRunFilter{Limit: 5}), []string{"x1", "x2", "x3"})
		equal(t, "under a limit", ls(store.StageRunFilter{Limit: 2}), []string{"x1", "x2"})
		equal(t, "in flight", ls(store.StageRunFilter{InFlight: true, Limit: 5}), []string{"x1"})
		equal(t, "of one run", ls(store.StageRunFilter{RunID: "b", Limit: 5}), []string{"x1", "x3"})
		equal(t, "no wake", ls(store.StageRunFilter{NoWake: true, Limit: 5}), []string{"x1", "x2"})
		equal(t, "of a run without a wake", ls(store.StageRunFilter{RunID: "b", NoWake: true, Limit: 5}), []string{"x1"})
		equal(t, "submitted", ls(store.StageRunFilter{States: []store.StageRunState{store.StateSubmitted}, Limit: 5}), []string{"x2", "x3"})
		equal(t, "unknown run", ls(store.StageRunFilter{RunID: "zzz", Limit: 5}), []string{})

		x1.DispatchedAt = time.Time{}
		equal(t, "turn read", val(tx.UpdateStageRun(ctx, &x1)).must(t), true)
		equal(t, "nothing in flight", ls(store.StageRunFilter{InFlight: true, Limit: 5}), []string{})

		equal(t, "live stage run", look(tx.LiveStageRun(ctx, "a")).found(t).ID, "x2")
		look(tx.LiveStageRun(ctx, "c")).none(t, "run without a live stage run")
	})
}

func testFindStageRun(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		add := func(id string, mod func(*store.StageRun)) { insert(ctx, t, tx, newStageRun(id, mod)) }
		add("a", func(sr *store.StageRun) { sr.Ending = store.EndingLost })
		add("b", func(sr *store.StageRun) { sr.Attempt = 2; sr.RetryIndex = 1; sr.Ending = store.EndingTimeout })
		add("c", func(sr *store.StageRun) { sr.Attempt = 3; sr.Visit = 2; sr.Ending = store.EndingNoResult })
		add("d", func(sr *store.StageRun) { sr.Stage = "other" })
		find := func(mod func(*store.AttemptKey)) (store.StageRun, bool, error) {
			k := store.AttemptKey{RunID: "r1", Stage: "draft", Visit: 1, RetryIndex: 0}
			mod(&k)
			return tx.FindStageRun(ctx, k)
		}
		equal(t, "first attempt", look(find(func(*store.AttemptKey) {})).found(t).ID, "a")
		equal(t, "retry", look(find(func(k *store.AttemptKey) { k.RetryIndex = 1 })).found(t).ID, "b")
		equal(t, "second visit", look(find(func(k *store.AttemptKey) { k.Visit = 2 })).found(t).ID, "c")
		equal(t, "other stage", look(find(func(k *store.AttemptKey) { k.Stage = "other" })).found(t).ID, "d")
		look(find(func(k *store.AttemptKey) { k.RetryIndex = 2 })).none(t, "no such retry")
		look(find(func(k *store.AttemptKey) { k.Visit = 3 })).none(t, "no such visit")
		look(find(func(k *store.AttemptKey) { k.RunID = "nope" })).none(t, "no such run")
	})
}

func testCounts(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		mk := func(n int, state store.StageRunState, outcome string) {
			insert(ctx, t, tx, newStageRun(fmt.Sprintf("s%d", n), func(sr *store.StageRun) {
				sr.Attempt = n
				sr.Visit = (n + 1) / 2
				sr.State = state
				sr.Outcome = outcome
			}))
		}
		mk(1, store.StateCompleted, "revise")
		mk(2, store.StateFailed, "")
		mk(3, store.StateCompleted, "revise")
		mk(4, store.StateCompleted, "approve")
		mk(5, store.StateFailed, "revise")
		insert(ctx, t, tx, newStageRun("o", func(sr *store.StageRun) {
			sr.Stage = "other"
			sr.State = store.StateCompleted
			sr.Outcome = "revise"
		}))
		equal(t, "revise", val(tx.CountOutcome(ctx, "r1", "draft", "revise")).must(t), 2)
		equal(t, "approve", val(tx.CountOutcome(ctx, "r1", "draft", "approve")).must(t), 1)
		equal(t, "unknown outcome", val(tx.CountOutcome(ctx, "r1", "draft", "nope")).must(t), 0)
		equal(t, "empty outcome", val(tx.CountOutcome(ctx, "r1", "draft", "")).must(t), 0)
		equal(t, "attempts", val(tx.CountAttempts(ctx, "r1", "draft")).must(t), 5)
		equal(t, "attempts of a stage never run", val(tx.CountAttempts(ctx, "r1", "none")).must(t), 0)
		equal(t, "attempts of another run", val(tx.CountAttempts(ctx, "r2", "draft")).must(t), 0)
	})
}

func testAttemptsAndVisits(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		equal(t, "no attempt", val(tx.MaxAttempt(ctx, "r1", "draft")).must(t), 0)
		equal(t, "no visit", val(tx.MaxVisit(ctx, "r1", "draft")).must(t), 0)
		mk := func(n, visit, retryIndex int) {
			insert(ctx, t, tx, newStageRun(fmt.Sprintf("s%d", n), func(sr *store.StageRun) {
				sr.Attempt = n
				sr.Visit = visit
				sr.RetryIndex = retryIndex
			}))
		}
		mk(3, 2, 0)
		mk(1, 1, 0)
		mk(2, 1, 1)
		equal(t, "max attempt", val(tx.MaxAttempt(ctx, "r1", "draft")).must(t), 3)
		equal(t, "max visit", val(tx.MaxVisit(ctx, "r1", "draft")).must(t), 2)
		equal(t, "other stage", val(tx.MaxAttempt(ctx, "r1", "other")).must(t), 0)
		equal(t, "other stage visit", val(tx.MaxVisit(ctx, "r1", "other")).must(t), 0)
	})
}

func testLatestCompleted(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		look(tx.LatestCompleted(ctx, "r1", "draft")).none(t, "none yet")
		mk := func(n int, state store.StageRunState, fields string) {
			insert(ctx, t, tx, newStageRun(fmt.Sprintf("s%d", n), func(sr *store.StageRun) {
				sr.Attempt = n
				sr.State = state
				if fields != "" {
					sr.Fields = json.RawMessage(fields)
				}
				// Created out of attempt order: the attempt decides.
				sr.CreatedAt = ms(int64(100 - n))
			}))
		}
		mk(1, store.StateCompleted, `{"v":1}`)
		mk(2, store.StateCompleted, `{"v":2}`)
		mk(3, store.StateFailed, `{"v":3}`)
		mk(4, store.StateWorking, "")
		equal(t, "latest", string(look(tx.LatestCompleted(ctx, "r1", "draft")).found(t).Fields), `{"v":2}`)
		look(tx.LatestCompleted(ctx, "r1", "other")).none(t, "other stage")
	})
}

func testWakeTimes(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		add := func(id string, wake, created int64) {
			insert(ctx, t, tx, newStageRun(id, func(sr *store.StageRun) {
				sr.Stage = id
				sr.CreatedAt = ms(created)
				if wake > 0 {
					sr.WakeAt = ms(wake)
				}
			}))
		}
		add("a", 0, 1)
		add("late", 50, 2)
		add("soon", 10, 3)
		add("later", 90, 4)
		ls := func(f store.StageRunFilter) []string { return ids(val(tx.ListStageRuns(ctx, f)).must(t)) }
		equal(t, "due by 50", ls(store.StageRunFilter{WakeBy: ms(50), Limit: 10}), []string{"soon", "late"})
		equal(t, "due by 9", ls(store.StageRunFilter{WakeBy: ms(9), Limit: 10}), []string{})
		equal(t, "without a wake", ls(store.StageRunFilter{NoWake: true, Limit: 10}), []string{"a"})
		soon := look(tx.StageRun(ctx, "soon")).found(t)
		soon.WakeAt = time.Time{}
		equal(t, "clear the wake", val(tx.UpdateStageRun(ctx, &soon)).must(t), true)
		equal(t, "due by 100", ls(store.StageRunFilter{WakeBy: ms(100), Limit: 10}), []string{"late", "later"})
		equal(t, "due and submitted", ls(store.StageRunFilter{
			WakeBy: ms(100),
			States: []store.StageRunState{store.StateSubmitted},
			Limit:  1,
		}), []string{"late"})
	})
}

func testDispatchable(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx,
			newRun("low"),
			newRun("high", func(r *store.Run) { r.Priority = 5 }),
			newRun("done", func(r *store.Run) { r.Priority = 9; r.Status = store.RunCompleted }),
			newRun("asks", func(r *store.Run) { r.Priority = 9; r.Status = store.RunInputRequired }),
		)
		add := func(id, runID string, created int64, mod func(*store.StageRun)) {
			insert(ctx, t, tx, newStageRun(id, func(sr *store.StageRun) {
				sr.RunID = runID
				sr.Stage = id
				sr.CreatedAt = ms(created)
				if mod != nil {
					mod(sr)
				}
			}))
		}
		add("old", "low", 1, nil)
		add("hb", "high", 30, nil)
		add("ha", "high", 30, nil)
		add("h0", "high", 40, nil)
		add("ended", "done", 1, nil)
		add("gate", "asks", 1, nil)
		add("waits", "high", 1, func(sr *store.StageRun) { sr.WakeAt = ms(5) })
		add("busy", "high", 1, func(sr *store.StageRun) { sr.State = store.StateWorking })
		page := func(limit, offset int) []string { return ids(val(tx.ListDispatchable(ctx, limit, offset)).must(t)) }
		equal(t, "every candidate", page(10, 0), []string{"ha", "hb", "h0", "old"})
		equal(t, "first page", page(2, 0), []string{"ha", "hb"})
		equal(t, "second page", page(2, 2), []string{"h0", "old"})
		equal(t, "past the end", page(2, 4), []string{})
	})
}

func testWorking(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		add := func(id string, mod func(*store.StageRun)) {
			insert(ctx, t, tx, newStageRun(id, func(sr *store.StageRun) { sr.Stage = id; mod(sr) }))
		}
		add("a", func(sr *store.StageRun) { sr.State = store.StateWorking; sr.CreatedAt = ms(2) })
		add("b", func(sr *store.StageRun) { sr.State = store.StateWorking; sr.CreatedAt = ms(1) })
		add("poll", func(sr *store.StageRun) { sr.State = store.StateWorking; sr.WakeAt = ms(9) })
		add("queued", func(*store.StageRun) {})
		// A turn waiting on a person is still in flight; an operator gate,
		// with no turn, is not.
		add("waiting", func(sr *store.StageRun) {
			sr.State = store.StateInputRequired
			sr.CreatedAt = ms(3)
			sr.DispatchedAt = ms(5)
			sr.AdapterRunID = "h_1"
		})
		add("gate", func(sr *store.StageRun) { sr.State = store.StateInputRequired; sr.CreatedAt = ms(4) })
		equal(t, "working", ids(val(tx.ListWorking(ctx)).must(t)), []string{"b", "a", "waiting"})
	})
}

func testLaneHolders(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		add := func(id string, mod func(*store.StageRun)) {
			insert(ctx, t, tx, newStageRun(id, func(sr *store.StageRun) { sr.Stage = id; mod(sr) }))
		}
		turn := func(sr *store.StageRun) { sr.DispatchedAt = ms(5); sr.AdapterRunID = "h_1" }
		add("done", func(sr *store.StageRun) { sr.State = store.StateCompleted; sr.CreatedAt = ms(2); turn(sr) })
		add("read", func(sr *store.StageRun) { sr.State = store.StateCompleted; sr.AdapterRunID = "h_9" })
		add("unrecorded", func(sr *store.StageRun) { sr.State = store.StateCompleted; sr.DispatchedAt = ms(5) })
		add("abort", func(sr *store.StageRun) { sr.State = store.StateFailed; sr.AbortRunID = "h_2"; sr.CreatedAt = ms(1) })
		add("live", func(sr *store.StageRun) { sr.State = store.StateWorking; turn(sr) })
		add("live-abort", func(sr *store.StageRun) { sr.State = store.StateWorking; sr.AbortRunID = "h_3" })
		add("ended", func(sr *store.StageRun) { sr.State = store.StateFailed; turn(sr) })
		// A waiting turn holds its lane through ListWorking.
		add("waiting", func(sr *store.StageRun) { sr.State = store.StateInputRequired; turn(sr) })
		equal(t, "lane holders", ids(val(tx.ListLaneHolders(ctx)).must(t)), []string{"abort", "done"})
	})
}

// testReserved checks each exclusion of ListReserved and its order.
func testReserved(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		add := func(id string, mod func(*store.StageRun)) {
			insert(ctx, t, tx, newStageRun(id, func(sr *store.StageRun) { sr.Stage = id; mod(sr) }))
		}
		dispatched := func(sr *store.StageRun) { sr.DispatchSeq = 1; sr.DispatchedAt = ms(5) }
		add("late", func(sr *store.StageRun) { dispatched(sr); sr.CreatedAt = ms(30) })
		add("early", func(sr *store.StageRun) { dispatched(sr); sr.CreatedAt = ms(10) })
		add("tie-b", func(sr *store.StageRun) { dispatched(sr); sr.CreatedAt = ms(20) })
		add("tie-a", func(sr *store.StageRun) { dispatched(sr); sr.CreatedAt = ms(20) })
		add("resent", func(sr *store.StageRun) {
			dispatched(sr)
			sr.CreatedAt = ms(40)
			sr.DispatchSeq = 3
			sr.StartError = "boom"
		})
		// A row with any wait reason waits, refused or paused, and is no
		// reservation.
		add("refused-wip", func(sr *store.StageRun) { dispatched(sr); sr.WaitReason = "wip:a" })
		add("refused-lane", func(sr *store.StageRun) { dispatched(sr); sr.WaitReason = "lane_full" })
		add("paused-word", func(sr *store.StageRun) { dispatched(sr); sr.WaitReason = "paused" })
		add("working", func(sr *store.StageRun) { dispatched(sr); sr.State = store.StateWorking })
		add("fresh", func(*store.StageRun) {})
		add("turn", func(sr *store.StageRun) { dispatched(sr); sr.AdapterRunID = "h_1" })
		add("paused", func(sr *store.StageRun) { dispatched(sr); sr.AdapterRunID = "h_2"; sr.WaitReason = "paused:provider:x" })
		add("paused-unturned", func(sr *store.StageRun) { dispatched(sr); sr.WaitReason = "paused:provider:x" })
		add("done", func(sr *store.StageRun) { dispatched(sr); sr.State = store.StateCompleted })
		equal(t, "reserved", ids(val(tx.ListReserved(ctx)).must(t)),
			[]string{"early", "tie-b", "tie-a", "late", "resent"})
	})
}

func testLockDispatch(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		noErr(t, tx.LockDispatch(ctx))
		noErr(t, tx.LockDispatch(ctx))
	})
}

func testInFlightTurnIDs(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		add := func(id string, mod func(*store.StageRun)) {
			insert(ctx, t, tx, newStageRun(id, func(sr *store.StageRun) {
				sr.Stage = id
				sr.State = store.StateWorking
				sr.DispatchedAt = ms(5)
				mod(sr)
			}))
		}
		add("x", func(sr *store.StageRun) { sr.AdapterRunID = "h"; sr.CreatedAt = ms(1) })
		// No harness run: a host stage, or a dispatch not recorded yet.
		add("y", func(*store.StageRun) {})
		add("z", func(sr *store.StageRun) { sr.State = store.StateCompleted; sr.AdapterRunID = "h2" })
		add("w", func(sr *store.StageRun) { sr.AdapterRunID = "h3"; sr.WakeAt = ms(9) })
		add("u", func(sr *store.StageRun) { sr.AdapterRunID = "h4"; sr.DispatchedAt = time.Time{} })
		// A turn waiting on a person is in flight; an operator gate is not.
		add("v", func(sr *store.StageRun) {
			sr.State = store.StateInputRequired
			sr.AdapterRunID = "h5"
			sr.CreatedAt = ms(2)
		})
		add("g", func(sr *store.StageRun) { sr.State = store.StateInputRequired; sr.DispatchedAt = time.Time{} })
		want := []string{"x", "v"}
		for i := range 150 {
			id := fmt.Sprintf("m%03d", i)
			add(id, func(sr *store.StageRun) {
				sr.AdapterRunID = "h" + id
				sr.CreatedAt = ms(int64(10 + i))
			})
			want = append(want, id)
		}
		equal(t, "turns in flight", val(tx.InFlightTurnIDs(ctx)).must(t), want)
	})
}

func testAbortRequests(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		add := func(id string, mod func(*store.StageRun)) {
			insert(ctx, t, tx, newStageRun(id, func(sr *store.StageRun) { sr.Stage = id; mod(sr) }))
		}
		add("a", func(*store.StageRun) {})
		add("b", func(sr *store.StageRun) { sr.AbortRunID = "h_1"; sr.AbortAttempts = 2; sr.AbortNextAt = ms(50) })
		add("c", func(sr *store.StageRun) { sr.AbortRunID = "h_2"; sr.AbortNextAt = ms(10) })
		add("unscheduled", func(sr *store.StageRun) { sr.AbortRunID = "h_3" })
		add("no-run", func(sr *store.StageRun) { sr.AbortNextAt = ms(1) })
		ls := func(by int64) []string {
			return ids(val(tx.ListStageRuns(ctx, store.StageRunFilter{AbortDueBy: ms(by), Limit: 10})).must(t))
		}
		equal(t, "due by 49", ls(49), []string{"c"})
		equal(t, "due by 50", ls(50), []string{"c", "b"})
		b := look(tx.StageRun(ctx, "b")).found(t)
		equal(t, "abort columns", []any{b.AbortRunID, b.AbortAttempts, b.AbortNextAt}, []any{"h_1", 2, ms(50)})
		b.AbortRunID = ""
		b.AbortAttempts = 0
		b.AbortNextAt = time.Time{}
		equal(t, "abort settled", val(tx.UpdateStageRun(ctx, &b)).must(t), true)
		equal(t, "due by 100", ls(100), []string{"c"})
	})
}

func testLimitGuards(t *testing.T, s store.Store) {
	const limitText = "limit must be a positive integer"
	const offsetText = "offset must be a non-negative integer"
	refused := func(what, text string, call func(ctx context.Context, tx store.Tx) error) {
		t.Helper()
		err := txErr(t, s, call)
		if err == nil || !strings.Contains(err.Error(), text) {
			t.Fatalf("%s: got %v, want an error saying %q", what, err, text)
		}
	}
	for _, limit := range []int{0, -1} {
		refused(fmt.Sprintf("ListRuns limit %d", limit), limitText, func(ctx context.Context, tx store.Tx) error {
			_, err := tx.ListRuns(ctx, store.RunFilter{Limit: limit})
			return err
		})
		refused(fmt.Sprintf("ListStageRuns limit %d", limit), limitText, func(ctx context.Context, tx store.Tx) error {
			_, err := tx.ListStageRuns(ctx, store.StageRunFilter{Limit: limit})
			return err
		})
		refused(fmt.Sprintf("ListDispatchable limit %d", limit), limitText, func(ctx context.Context, tx store.Tx) error {
			_, err := tx.ListDispatchable(ctx, limit, 0)
			return err
		})
	}
	refused("Transitions limit -1", limitText, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.Transitions(ctx, "r1", -1)
		return err
	})
	refused("ListDispatchable offset -1", offsetText, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.ListDispatchable(ctx, 2, -1)
		return err
	})
}

func testTransitions(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		insert(ctx, t, tx, newStageRun("s1"))
		insert(ctx, t, tx, newStageRun("s2", func(sr *store.StageRun) { sr.Stage = "other" }))
		equal(t, "empty log", val(tx.Transitions(ctx, "r1", 0)).must(t), []store.Transition{})
		var appended []store.Transition
		for i := range 5 {
			tr := transition("r1", "", fmt.Sprintf("e%d", i), int64(i))
			tr.Detail = json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))
			tr.ID = val(tx.AppendTransition(ctx, tr)).must(t)
			appended = append(appended, tr)
		}
		equal(t, "whole log", val(tx.Transitions(ctx, "r1", 0)).must(t), appended)
		equal(t, "last two", val(tx.Transitions(ctx, "r1", 2)).must(t), appended[3:])
		equal(t, "more than there is", val(tx.Transitions(ctx, "r1", 9)).must(t), appended)
		equal(t, "another run", val(tx.Transitions(ctx, "r2", 0)).must(t), []store.Transition{})

		gate := func(stageRunID string, at int64) store.Transition {
			tr := transition("r1", stageRunID, "gate_reminder", at)
			tr.From = "input_required"
			tr.To = "input_required"
			tr.Outcome = "approve"
			tr.ID = val(tx.AppendTransition(ctx, tr)).must(t)
			return tr
		}
		gate("s1", 10)
		gate("s2", 11)
		last := gate("s1", 12)
		gate("", 13)
		equal(t, "last of the stage run", look(tx.LastTransition(ctx, "s1", "gate_reminder")).found(t), last)
		equal(t, "count of the stage run", val(tx.CountTransitions(ctx, "s1", "gate_reminder")).must(t), 2)
		equal(t, "count of the other", val(tx.CountTransitions(ctx, "s2", "gate_reminder")).must(t), 1)
		look(tx.LastTransition(ctx, "s1", "e1")).none(t, "other event")
		equal(t, "other event count", val(tx.CountTransitions(ctx, "s1", "e1")).must(t), 0)
		look(tx.LastTransition(ctx, "", "gate_reminder")).none(t, "empty stage run id")
		equal(t, "empty stage run id count", val(tx.CountTransitions(ctx, "", "gate_reminder")).must(t), 0)
	})
}

// testAppendOnly checks that no method can update or delete a transition: the
// only methods naming one are the four that append and read.
func testAppendOnly(t *testing.T, s store.Store) {
	allowed := map[string]bool{
		"AppendTransition": true,
		"Transitions":      true,
		"LastTransition":   true,
		"CountTransitions": true,
	}
	check := func(what string, typ reflect.Type) {
		var names []string
		for i := range typ.NumMethod() {
			if name := typ.Method(i).Name; strings.Contains(strings.ToLower(name), "transition") {
				names = append(names, name)
				if !allowed[name] {
					t.Errorf("%s has method %s; the transition log only grows", what, name)
				}
			}
		}
		if len(names) != len(allowed) {
			t.Errorf("%s methods naming transitions: %v, want %d", what, names, len(allowed))
		}
	}
	check("store.Tx", reflect.TypeFor[store.Tx]())
	inTx(t, s, func(_ context.Context, tx store.Tx) {
		check(fmt.Sprintf("%T", tx), reflect.TypeOf(tx))
	})
}

func testLimitsActive(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		put := func(key string, until int64, reason string, set int64) {
			noErr(t, tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: key, PausedUntil: ms(until), Reason: reason, SetAt: ms(set)}))
		}
		put("p", 100, "r", 1)
		put("p", 200, "r2", 2)
		put("q", 50, "r", 1)
		equal(t, "in force at 60", val(tx.Limits(ctx, ms(60))).must(t), []store.Limit{
			{Scope: "provider", Key: "p", PausedUntil: ms(200), Reason: "r2", SetAt: ms(2)},
		})
		noErr(t, tx.ClearLimit(ctx, "provider", "p"))
		noErr(t, tx.ClearLimit(ctx, "provider", "none"))
		equal(t, "after clearing p", val(tx.Limits(ctx, ms(0))).must(t), []store.Limit{
			{Scope: "provider", Key: "q", PausedUntil: ms(50), Reason: "r", SetAt: ms(1)},
		})
	})
}

func testPutLimitLaterEnd(t *testing.T, s store.Store) {
	const day = 86_400_000
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		put := func(until int64, reason string, set int64) {
			noErr(t, tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: "p", PausedUntil: ms(until), Reason: reason, SetAt: ms(set)}))
		}
		want := func(what string, until int64, reason string, set int64) {
			equal(t, what, val(tx.Limits(ctx, ms(0))).must(t), []store.Limit{
				{Scope: "provider", Key: "p", PausedUntil: ms(until), Reason: reason, SetAt: ms(set)},
			})
		}
		put(5*day, "weekly", 1)
		put(2+3_600_000, "hourly", 2)
		want("a shorter pause", 5*day, "weekly", 1)
		put(7*day, "monthly", 3)
		want("a longer pause", 7*day, "monthly", 3)
		put(7*day, "tie", 4)
		want("the same end", 7*day, "monthly", 3)
	})
}

func testLimitsAtNow(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		for i, key := range []string{"before", "at", "after"} {
			noErr(t, tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: key, PausedUntil: ms(int64(999 + i)), Reason: key, SetAt: ms(1)}))
		}
		equal(t, "in force at 1000", val(tx.Limits(ctx, ms(1000))).must(t), []store.Limit{
			{Scope: "provider", Key: "after", PausedUntil: ms(1001), Reason: "after", SetAt: ms(1)},
		})
		equal(t, "in force at 1001", val(tx.Limits(ctx, ms(1001))).must(t), []store.Limit{})
	})
}

// testValuesUnchanged checks that JSON values come back byte for byte and
// times exactly as given. The JSON holds what a reordering or normalising
// column would change: integer-like keys, a duplicate key, raw <>& and
// U+2028, and a JSON null, which is not an absent value.
func testValuesUnchanged(t *testing.T, s store.Store) {
	ls := string(rune(0x2028))
	inputs := json.RawMessage(`{"b":1,"2":2,"10":3,"b":4}`)
	fields := json.RawMessage(`{"z":"<>&` + ls + ` é","a":[1.5,-2,1e+21,null,true,"\"\\"]}`)
	detail := json.RawMessage(`{"10":{"b":[],"a":{}},"2":"x"}`)
	times := []time.Time{ms(0), ms(-86_400_000), ms(1_700_000_000_123), ms(9_000_000_000_000), ms(1)}
	at := func(i int) time.Time { return times[i%len(times)] }

	run := newRun("r1", func(r *store.Run) {
		r.Inputs = inputs
		r.CreatedAt, r.UpdatedAt, r.EndedAt = at(0), at(1), at(2)
	})
	null := newRun("r2", func(r *store.Run) { r.Inputs = json.RawMessage(`null`) })
	sr := fullStageRun()
	sr.Fields = fields
	for i, p := range []*time.Time{
		&sr.DispatchedAt, &sr.ObservedAt, &sr.CreatedAt, &sr.StartedAt, &sr.EndedAt,
		&sr.DeadlineAt, &sr.HeldSince, &sr.WakeAt, &sr.ProgressAt, &sr.AbortNextAt, &sr.ReservedUntil,
	} {
		*p = at(i)
	}
	tr := transition("r1", "s1", "stage_completed", 0)
	tr.At = at(3)
	tr.Detail = detail
	g := store.Gate{StageRunID: "s1", Kind: "operator", WaitingOn: "operator", RemindAt: at(1), ResolvedAt: at(2), PollAt: at(3)}
	l := store.Limit{Scope: "provider", Key: "p", PausedUntil: at(3), Reason: "r", SetAt: at(1)}
	d := definition("demo", "h1")
	d.LoadedAt = at(1)
	d.Source = []byte("format: 1\r\nid: demo # é" + ls + "\n")

	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		noErr(t, tx.PutDefinition(ctx, d))
		val(tx.InsertRun(ctx, run)).must(t)
		val(tx.InsertRun(ctx, null)).must(t)
		sr = insert(ctx, t, tx, sr)
		tr.ID = val(tx.AppendTransition(ctx, tr)).must(t)
		noErr(t, tx.PutGate(ctx, g))
		noErr(t, tx.PutLimit(ctx, l))
	})
	run.Version, null.Version = 1, 1
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		equal(t, "definition", look(tx.Definition(ctx, "demo", "h1")).found(t), d)
		got := look(tx.Run(ctx, "r1")).found(t)
		equal(t, "inputs bytes", string(got.Inputs), string(inputs))
		equal(t, "run", got, run)
		equal(t, "JSON null inputs", look(tx.Run(ctx, "r2")).found(t), null)
		gotSR := look(tx.StageRun(ctx, "s1")).found(t)
		equal(t, "fields bytes", string(gotSR.Fields), string(fields))
		equal(t, "stage run", gotSR, sr)
		gotTr := val(tx.Transitions(ctx, "r1", 0)).must(t)
		equal(t, "transitions", gotTr, []store.Transition{tr})
		equal(t, "detail bytes", string(gotTr[0].Detail), string(detail))
		equal(t, "gate", look(tx.Gate(ctx, "s1")).found(t), g)
		equal(t, "limit", val(tx.Limits(ctx, ms(-1_000_000_000))).must(t), []store.Limit{l})
		equal(t, "a time is UTC", got.CreatedAt.Location(), time.UTC)
	})
}

// testRowsAreCopies checks that no caller can change stored state by holding
// a row: neither the values it passed in, nor those it read back.
func testRowsAreCopies(t *testing.T, s store.Store) {
	prompt := func() *string { p := "ok?"; return &p }
	want := struct {
		def  store.Definition
		run  store.Run
		sr   store.StageRun
		sr2  store.StageRun
		tr   store.Transition
		gate store.Gate
	}{
		def: definition("demo", "h1"),
		run: newRun("r1"),
		sr: newStageRun("s1", func(sr *store.StageRun) {
			sr.Fields = json.RawMessage(`{"a":1}`)
			sr.Runtime = &store.Runtime{Provider: "p", Model: "m"}
		}),
		sr2:  newStageRun("s2", func(sr *store.StageRun) { sr.Stage = "other" }),
		tr:   transition("r1", "s1", "stage_started", 1),
		gate: store.Gate{StageRunID: "s1", Kind: "operator", WaitingOn: "operator", Prompt: prompt(), Outcomes: []string{"approve", "reject"}},
	}
	want.tr.Detail = json.RawMessage(`{"i":1}`)

	// clone makes a fresh copy of every slice, map and pointer in the rows, so
	// that mutating what the store got leaves want alone.
	cloneSR := func(sr store.StageRun) store.StageRun {
		sr.Fields = append(json.RawMessage(nil), sr.Fields...)
		if sr.Runtime != nil {
			rt := *sr.Runtime
			sr.Runtime = &rt
		}
		return sr
	}
	mutateSR := func(sr *store.StageRun) {
		if len(sr.Fields) > 0 {
			sr.Fields[0] = 'X'
		}
		if sr.Runtime != nil {
			sr.Runtime.Provider = "changed"
		}
	}

	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		d := want.def
		d.Source = append([]byte(nil), d.Source...)
		d.Briefs = map[string][]byte{"briefs/a.md": []byte("A")}
		noErr(t, tx.PutDefinition(ctx, d))
		d.Source[0] = 'X'
		d.Briefs["briefs/a.md"][0] = 'X'
		d.Briefs["briefs/new.md"] = []byte("new")

		r := want.run
		r.Inputs = append(json.RawMessage(nil), r.Inputs...)
		got := val(tx.InsertRun(ctx, r)).must(t)
		r.Inputs[0] = 'X'
		got.Inputs[1] = 'Y'

		sr := cloneSR(want.sr)
		gotSR := insert(ctx, t, tx, sr)
		want.sr = gotSR
		want.sr = cloneSR(want.sr)
		mutateSR(&sr)
		mutateSR(&gotSR)

		sr2 := insert(ctx, t, tx, want.sr2)
		sr2.Fields = json.RawMessage(`{"b":2}`)
		sr2.Runtime = &store.Runtime{Provider: "q"}
		equal(t, "update", val(tx.UpdateStageRun(ctx, &sr2)).must(t), true)
		want.sr2 = cloneSR(sr2)
		mutateSR(&sr2)

		tr := want.tr
		tr.Detail = append(json.RawMessage(nil), tr.Detail...)
		want.tr.ID = val(tx.AppendTransition(ctx, tr)).must(t)
		tr.Detail[0] = 'X'

		g := want.gate
		g.Prompt = prompt()
		g.Outcomes = []string{"approve", "reject"}
		noErr(t, tx.PutGate(ctx, g))
		*g.Prompt = "changed"
		g.Outcomes[0] = "changed"
	})

	// Every read hands out its own copy: change what came back.
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		d := look(tx.Definition(ctx, "demo", "h1")).found(t)
		d.Source[0] = 'X'
		d.Briefs["briefs/a.md"][0] = 'X'
		d.Briefs["briefs/new.md"] = []byte("new")
		r := look(tx.Run(ctx, "r1")).found(t)
		r.Inputs[0] = 'X'
		val(tx.ListRuns(ctx, store.RunFilter{Limit: 10})).must(t)[0].Inputs[0] = 'X'
		for _, get := range []func() store.StageRun{
			func() store.StageRun { return look(tx.StageRun(ctx, "s1")).found(t) },
			func() store.StageRun { return look(tx.ClaimStageRun(ctx, "s1")).found(t) },
			func() store.StageRun { return look(tx.LiveStageRun(ctx, "r1")).found(t) },
			func() store.StageRun {
				return look(tx.FindStageRun(ctx, store.AttemptKey{RunID: "r1", Stage: "draft", Visit: 1})).found(t)
			},
			func() store.StageRun { return val(tx.ListStageRuns(ctx, store.StageRunFilter{Limit: 1})).must(t)[0] },
			func() store.StageRun { return val(tx.ListDispatchable(ctx, 1, 0)).must(t)[0] },
		} {
			sr := get()
			mutateSR(&sr)
		}
		tr := val(tx.Transitions(ctx, "r1", 0)).must(t)[0]
		tr.Detail[0] = 'X'
		last := look(tx.LastTransition(ctx, "s1", "stage_started")).found(t)
		last.Detail[1] = 'Y'
		g := look(tx.Gate(ctx, "s1")).found(t)
		*g.Prompt = "changed"
		g.Outcomes[0] = "changed"
	})

	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		equal(t, "definition", look(tx.Definition(ctx, "demo", "h1")).found(t), want.def)
		want.run.Version = 1
		equal(t, "run", look(tx.Run(ctx, "r1")).found(t), want.run)
		equal(t, "stage run", look(tx.StageRun(ctx, "s1")).found(t), want.sr)
		equal(t, "updated stage run", look(tx.StageRun(ctx, "s2")).found(t), want.sr2)
		equal(t, "transition", val(tx.Transitions(ctx, "r1", 0)).must(t), []store.Transition{want.tr})
		equal(t, "gate", look(tx.Gate(ctx, "s1")).found(t), want.gate)
	})
}
