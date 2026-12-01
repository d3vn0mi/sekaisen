package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

func testCompareAndSet(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		insert(ctx, t, tx, newStageRun("s1"))
	})
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		r := look(tx.Run(ctx, "r1")).found(t)
		equal(t, "inserted run version", r.Version, int64(1))
		stale := r
		r.Status = store.RunInputRequired
		r.CurrentStage = "review"
		r.Priority = 3
		r.Inputs = json.RawMessage(`{"topic":"y"}`)
		r.UpdatedAt = ms(2000)
		r.EndedAt = ms(2001)
		equal(t, "run update wins", val(tx.UpdateRun(ctx, &r)).must(t), true)
		equal(t, "version bumped in the caller's row", r.Version, int64(2))
		equal(t, "whole run written", look(tx.Run(ctx, "r1")).found(t), r)

		stale.CurrentStage = "other"
		equal(t, "stale run update loses", val(tx.UpdateRun(ctx, &stale)).must(t), false)
		equal(t, "lost update leaves the caller's version", stale.Version, int64(1))
		equal(t, "lost update changes nothing", look(tx.Run(ctx, "r1")).found(t), r)

		r.Priority = 4
		equal(t, "second run update wins", val(tx.UpdateRun(ctx, &r)).must(t), true)
		equal(t, "second bump", r.Version, int64(3))

		unknown := newRun("nope")
		unknown.Version = 1
		equal(t, "unknown run", val(tx.UpdateRun(ctx, &unknown)).must(t), false)
		look(tx.Run(ctx, "nope")).none(t, "unknown run after the update")

		sr := look(tx.StageRun(ctx, "s1")).found(t)
		equal(t, "inserted stage run version", sr.Version, int64(1))
		staleSR := sr
		full := fullStageRun()
		full.ID, full.Attempt, full.Visit, full.RetryIndex = sr.ID, sr.Attempt, sr.Visit, sr.RetryIndex
		full.IdempotencyKey, full.InsertSeq, full.Version = sr.IdempotencyKey, sr.InsertSeq, sr.Version
		equal(t, "stage run update wins", val(tx.UpdateStageRun(ctx, &full)).must(t), true)
		equal(t, "stage run version bumped", full.Version, int64(2))
		equal(t, "whole stage run written", look(tx.StageRun(ctx, "s1")).found(t), full)

		staleSR.State = store.StateFailed
		equal(t, "stale stage run update loses", val(tx.UpdateStageRun(ctx, &staleSR)).must(t), false)
		equal(t, "lost stage run update leaves the caller's version", staleSR.Version, int64(1))
		equal(t, "lost stage run update changes nothing", look(tx.StageRun(ctx, "s1")).found(t), full)

		// Back to every value absent: the whole row is written, zero values too.
		back := sr
		back.Version = full.Version
		equal(t, "clearing update wins", val(tx.UpdateStageRun(ctx, &back)).must(t), true)
		equal(t, "values cleared", look(tx.StageRun(ctx, "s1")).found(t), back)

		unknownSR := newStageRun("nope")
		unknownSR.Version = 1
		equal(t, "unknown stage run", val(tx.UpdateStageRun(ctx, &unknownSR)).must(t), false)
		look(tx.StageRun(ctx, "nope")).none(t, "unknown stage run after the update")
	})
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		equal(t, "committed run version", look(tx.Run(ctx, "r1")).found(t).Version, int64(3))
		equal(t, "committed stage run version", look(tx.StageRun(ctx, "s1")).found(t).Version, int64(3))
	})
}

func testImmutable(t *testing.T, s store.Store) {
	var run store.Run
	var sr store.StageRun
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx, newRun("r1"), newRun("r2"))
		insert(ctx, t, tx, newStageRun("s1"))
		run = look(tx.Run(ctx, "r1")).found(t)
		sr = look(tx.StageRun(ctx, "s1")).found(t)
	})
	refused := func(what string, call func(ctx context.Context, tx store.Tx) error) {
		t.Helper()
		if err := txErr(t, s, call); !errors.Is(err, store.ErrImmutable) {
			t.Fatalf("%s: got %v, want ErrImmutable", what, err)
		}
	}
	runChanges := map[string]func(*store.Run){
		"PipelineID": func(r *store.Run) { r.PipelineID = "other" },
		"DefHash":    func(r *store.Run) { r.DefHash = "h2" },
		"CreatedAt":  func(r *store.Run) { r.CreatedAt = ms(1001) },
	}
	for _, name := range []string{"PipelineID", "DefHash", "CreatedAt"} {
		for _, version := range []int64{run.Version, run.Version + 5} {
			refused(fmt.Sprintf("run %s at version %d", name, version), func(ctx context.Context, tx store.Tx) error {
				r := run
				r.Version = version
				runChanges[name](&r)
				_, err := tx.UpdateRun(ctx, &r)
				if r.Version != version {
					t.Errorf("run %s: a refused update moved the caller's version to %d", name, r.Version)
				}
				return err
			})
		}
	}
	srChanges := map[string]func(*store.StageRun){
		"RunID":          func(x *store.StageRun) { x.RunID = "r2" },
		"Stage":          func(x *store.StageRun) { x.Stage = "other" },
		"Attempt":        func(x *store.StageRun) { x.Attempt = 9 },
		"Visit":          func(x *store.StageRun) { x.Visit = 9 },
		"RetryIndex":     func(x *store.StageRun) { x.RetryIndex = 9 },
		"IdempotencyKey": func(x *store.StageRun) { x.IdempotencyKey = "r1:draft:9" },
		"CreatedAt":      func(x *store.StageRun) { x.CreatedAt = ms(1001) },
		"InsertSeq":      func(x *store.StageRun) { x.InsertSeq++ },
	}
	for _, name := range []string{"RunID", "Stage", "Attempt", "Visit", "RetryIndex", "IdempotencyKey", "CreatedAt", "InsertSeq"} {
		for _, version := range []int64{sr.Version, sr.Version + 5} {
			refused(fmt.Sprintf("stage run %s at version %d", name, version), func(ctx context.Context, tx store.Tx) error {
				x := sr
				x.Version = version
				x.State = store.StateWorking
				srChanges[name](&x)
				_, err := tx.UpdateStageRun(ctx, &x)
				if x.Version != version {
					t.Errorf("stage run %s: a refused update moved the caller's version to %d", name, x.Version)
				}
				return err
			})
		}
	}
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		equal(t, "run after the refusals", look(tx.Run(ctx, "r1")).found(t), run)
		equal(t, "stage run after the refusals", look(tx.StageRun(ctx, "s1")).found(t), sr)
	})
}

func testDuplicate(t *testing.T, s store.Store) {
	var run store.Run
	var sr store.StageRun
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		sr = insert(ctx, t, tx, newStageRun("s1"))
		val(tx.InsertStageRun(ctx, newStageRun("c1", func(x *store.StageRun) { x.Stage = "undo" }),
			store.InsertOptions{CancelAction: true})).must(t)
		run = look(tx.Run(ctx, "r1")).found(t)
	})
	refused := func(what string, call func(ctx context.Context, tx store.Tx) error) {
		t.Helper()
		if err := txErr(t, s, call); !errors.Is(err, store.ErrDuplicate) {
			t.Fatalf("%s: got %v, want ErrDuplicate", what, err)
		}
	}
	refused("a run id used twice", func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertRun(ctx, newRun("r1", func(r *store.Run) { r.Priority = 9 }))
		return err
	})
	refused("a stage-run id used twice", func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertStageRun(ctx, newStageRun("s1", func(x *store.StageRun) { x.Attempt = 2 }), store.InsertOptions{})
		return err
	})
	refused("an idempotency key used twice", func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertStageRun(ctx, newStageRun("s2"), store.InsertOptions{})
		return err
	})
	refused("a second cancel action of a run", func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertStageRun(ctx, newStageRun("c2", func(x *store.StageRun) { x.Stage = "undo2"; x.Attempt = 2 }),
			store.InsertOptions{CancelAction: true})
		return err
	})
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		equal(t, "run after the refusals", look(tx.Run(ctx, "r1")).found(t), run)
		equal(t, "stage run after the refusals", look(tx.StageRun(ctx, "s1")).found(t), sr)
		look(tx.StageRun(ctx, "s2")).none(t, "refused stage run")
		look(tx.StageRun(ctx, "c2")).none(t, "refused cancel action")
		equal(t, "attempts of draft", val(tx.CountAttempts(ctx, "r1", "draft")).must(t), 1)
		// Another run has a cancel action of its own.
		val(tx.InsertRun(ctx, newRun("r2"))).must(t)
		c := val(tx.InsertStageRun(ctx, newStageRun("c3", func(x *store.StageRun) { x.RunID = "r2"; x.Stage = "undo" }),
			store.InsertOptions{CancelAction: true})).must(t)
		equal(t, "cancel key of another run", c.IdempotencyKey, "r2:cancel")
	})
}

// snapshot is every committed row the rollback tests write to.
type snapshot struct {
	Definition store.Definition
	Run        store.Run
	StageRun   store.StageRun
	Gate       store.Gate
	Limits     []store.Limit
	Log        []store.Transition
	Runs       []store.Run
	StageRuns  []store.StageRun
}

func seedForRollback(t *testing.T, s store.Store) snapshot {
	t.Helper()
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		insert(ctx, t, tx, newStageRun("s1"))
		prompt := "ok?"
		noErr(t, tx.PutGate(ctx, store.Gate{StageRunID: "s1", Kind: "operator", WaitingOn: "operator", Prompt: &prompt}))
		noErr(t, tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: "p", PausedUntil: ms(100), Reason: "r", SetAt: ms(1)}))
		noErr(t, tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: "c", PausedUntil: ms(100), Reason: "r", SetAt: ms(1)}))
		val(tx.AppendTransition(ctx, transition("r1", "", "run_started", 1))).must(t)
	})
	return read(t, s)
}

func read(t *testing.T, s store.Store) snapshot {
	t.Helper()
	var snap snapshot
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		snap = snapshot{
			Definition: look(tx.Definition(ctx, "demo", "h1")).found(t),
			Run:        look(tx.Run(ctx, "r1")).found(t),
			StageRun:   look(tx.StageRun(ctx, "s1")).found(t),
			Gate:       look(tx.Gate(ctx, "s1")).found(t),
			Limits:     val(tx.Limits(ctx, ms(0))).must(t),
			Log:        val(tx.Transitions(ctx, "r1", 0)).must(t),
			Runs:       val(tx.ListRuns(ctx, store.RunFilter{Limit: 100})).must(t),
			StageRuns:  val(tx.ListStageRuns(ctx, store.StageRunFilter{Limit: 100})).must(t),
		}
		look(tx.Definition(ctx, "demo", "h9")).none(t, "rolled back definition")
		look(tx.Gate(ctx, "s2")).none(t, "rolled back gate")
	})
	return snap
}

// writeAll changes every kind of row: inserts, updates, replacements and a
// deletion.
func writeAll(ctx context.Context, t *testing.T, tx store.Tx) {
	t.Helper()
	noErr(t, tx.PutDefinition(ctx, definition("demo", "h9")))
	val(tx.InsertRun(ctx, newRun("r2"))).must(t)
	insert(ctx, t, tx, newStageRun("s2", func(x *store.StageRun) { x.Stage = "other" }))
	r := look(tx.Run(ctx, "r1")).found(t)
	r.Priority = 9
	equal(t, "run update", val(tx.UpdateRun(ctx, &r)).must(t), true)
	sr := look(tx.StageRun(ctx, "s1")).found(t)
	sr.State = store.StateWorking
	sr.Fields = json.RawMessage(`{"a":1}`)
	equal(t, "stage run update", val(tx.UpdateStageRun(ctx, &sr)).must(t), true)
	noErr(t, tx.PutGate(ctx, store.Gate{StageRunID: "s1", Kind: "poll", WaitingOn: "demo.ready"}))
	noErr(t, tx.PutGate(ctx, store.Gate{StageRunID: "s2", Kind: "operator", WaitingOn: "operator"}))
	noErr(t, tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: "p", PausedUntil: ms(500), Reason: "r2", SetAt: ms(2)}))
	noErr(t, tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: "q", PausedUntil: ms(500), Reason: "r", SetAt: ms(2)}))
	noErr(t, tx.ClearLimit(ctx, "provider", "c"))
	val(tx.AppendTransition(ctx, transition("r1", "s1", "stage_started", 2))).must(t)
	val(tx.AppendTransition(ctx, transition("r2", "", "run_started", 3))).must(t)
	// The body sees its own writes.
	equal(t, "own run update", look(tx.Run(ctx, "r1")).found(t).Priority, 9)
	equal(t, "own log", len(val(tx.Transitions(ctx, "r1", 0)).must(t)), 2)
}

// afterRollback checks that the store is as it was and that the ids and keys
// the rolled-back body used are free again.
func afterRollback(t *testing.T, s store.Store, before snapshot) {
	t.Helper()
	equal(t, "state after the rollback", read(t, s), before)
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		look(tx.Run(ctx, "r2")).none(t, "rolled back run")
		look(tx.StageRun(ctx, "s2")).none(t, "rolled back stage run")
		equal(t, "rolled back log of r2", val(tx.Transitions(ctx, "r2", 0)).must(t), []store.Transition{})
		val(tx.InsertRun(ctx, newRun("r2"))).must(t)
		insert(ctx, t, tx, newStageRun("s2", func(x *store.StageRun) { x.Stage = "other" }))
	})
}

func testRollbackOnError(t *testing.T, s store.Store) {
	before := seedForRollback(t, s)
	boom := errors.New("boom")
	err := txErr(t, s, func(ctx context.Context, tx store.Tx) error {
		writeAll(ctx, t, tx)
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("InTx returned %v, want the body's error", err)
	}
	afterRollback(t, s, before)
}

func testRollbackOnPanic(t *testing.T, s store.Store) {
	before := seedForRollback(t, s)
	boom := &struct{ msg string }{"boom"}
	func() {
		defer func() {
			if got := recover(); got != boom {
				t.Fatalf("recovered %v, want the body's panic re-raised", got)
			}
		}()
		err := s.InTx(t.Context(), func(ctx context.Context, tx store.Tx) error {
			writeAll(ctx, t, tx)
			panic(boom)
		})
		t.Fatalf("InTx returned %v, want the body's panic re-raised", err)
	}()
	afterRollback(t, s, before)
}

func testNested(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		ran := false
		inner := func(context.Context, store.Tx) error {
			ran = true
			return nil
		}
		if err := s.InTx(ctx, inner); !errors.Is(err, store.ErrNested) {
			t.Fatalf("InTx in a transaction's ctx: got %v, want ErrNested", err)
		}
		derived, cancel := context.WithTimeout(ctx, time.Hour)
		defer cancel()
		if err := s.InTx(derived, inner); !errors.Is(err, store.ErrNested) {
			t.Fatalf("InTx in a ctx derived from a transaction's: got %v, want ErrNested", err)
		}
		if ran {
			t.Fatal("a refused nested transaction ran its body")
		}
		// The outer transaction goes on and commits.
		insert(ctx, t, tx, newStageRun("s1"))
	})
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		look(tx.Run(ctx, "r1")).found(t)
		look(tx.StageRun(ctx, "s1")).found(t)
	})
}

// testConcurrentTransactions runs read-modify-write transactions from several
// goroutines. A body that loses its compare-and-set returns an error and is
// run again, so every increment lands exactly once.
func testConcurrentTransactions(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) { seed(ctx, t, tx) })
	const workers, each, maxTries = 8, 25, 1000
	errLost := errors.New("lost the compare-and-set")
	bump := func(ctx context.Context, tx store.Tx) error {
		r, ok, err := tx.Run(ctx, "r1")
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("run r1 not found")
		}
		r.Priority++
		won, err := tx.UpdateRun(ctx, &r)
		if err != nil {
			return err
		}
		if !won {
			return errLost
		}
		_, err = tx.AppendTransition(ctx, transition("r1", "", "bump", int64(r.Priority)))
		return err
	}
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for range each {
				for try := 1; ; try++ {
					err := s.InTx(t.Context(), bump)
					if err == nil {
						break
					}
					if !errors.Is(err, errLost) && !errors.Is(err, store.ErrConflict) {
						errs <- fmt.Errorf("worker %d: %w", w, err)
						return
					}
					if try == maxTries {
						errs <- fmt.Errorf("worker %d: lost %d races in a row", w, maxTries)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		r := look(tx.Run(ctx, "r1")).found(t)
		equal(t, "priority after every increment", r.Priority, workers*each)
		equal(t, "version after every increment", r.Version, int64(workers*each+1))
		log := val(tx.Transitions(ctx, "r1", 0)).must(t)
		equal(t, "one transition per increment", len(log), workers*each)
		for i, tr := range log {
			if want := ms(int64(i + 1)); !tr.At.Equal(want) {
				t.Fatalf("transition %d records priority %d, want %d: an increment was lost or doubled",
					i, tr.At.UnixMilli(), i+1)
			}
		}
	})
}

// txCalls calls every Tx method once, by name. The writes would visibly land
// in a live transaction: run r9, stage run s9, a transition, a gate on s9,
// limit provider/p9, definition demo/h9.
func txCalls() map[string]func(ctx context.Context, tx store.Tx) error {
	two := func(_ any, err error) error { return err }
	three := func(_ any, _ bool, err error) error { return err }
	return map[string]func(ctx context.Context, tx store.Tx) error{
		"PutDefinition": func(ctx context.Context, tx store.Tx) error {
			return tx.PutDefinition(ctx, definition("demo", "h9"))
		},
		"Definition": func(ctx context.Context, tx store.Tx) error { return three(tx.Definition(ctx, "demo", "h1")) },
		"InsertRun":  func(ctx context.Context, tx store.Tx) error { return two(tx.InsertRun(ctx, newRun("r9"))) },
		"Run":        func(ctx context.Context, tx store.Tx) error { return three(tx.Run(ctx, "r1")) },
		"ListRuns": func(ctx context.Context, tx store.Tx) error {
			return two(tx.ListRuns(ctx, store.RunFilter{Limit: 10}))
		},
		"UpdateRun": func(ctx context.Context, tx store.Tx) error {
			r := newRun("r1", func(r *store.Run) { r.Priority = 9; r.Version = 1 })
			return two(tx.UpdateRun(ctx, &r))
		},
		"InsertStageRun": func(ctx context.Context, tx store.Tx) error {
			return two(tx.InsertStageRun(ctx, newStageRun("s9", func(x *store.StageRun) { x.Stage = "late" }), store.InsertOptions{}))
		},
		"StageRun":      func(ctx context.Context, tx store.Tx) error { return three(tx.StageRun(ctx, "s1")) },
		"ClaimStageRun": func(ctx context.Context, tx store.Tx) error { return three(tx.ClaimStageRun(ctx, "s1")) },
		"LiveStageRun":  func(ctx context.Context, tx store.Tx) error { return three(tx.LiveStageRun(ctx, "r1")) },
		"FindStageRun": func(ctx context.Context, tx store.Tx) error {
			return three(tx.FindStageRun(ctx, store.AttemptKey{RunID: "r1", Stage: "draft", Visit: 1}))
		},
		"StageRunByTokenHash": func(ctx context.Context, tx store.Tx) error { return three(tx.StageRunByTokenHash(ctx, "abc")) },
		"ListStageRuns": func(ctx context.Context, tx store.Tx) error {
			return two(tx.ListStageRuns(ctx, store.StageRunFilter{Limit: 10}))
		},
		"ListDispatchable": func(ctx context.Context, tx store.Tx) error { return two(tx.ListDispatchable(ctx, 10, 0)) },
		"ListWorking":      func(ctx context.Context, tx store.Tx) error { return two(tx.ListWorking(ctx)) },
		"ListLaneHolders":  func(ctx context.Context, tx store.Tx) error { return two(tx.ListLaneHolders(ctx)) },
		"ListReserved":     func(ctx context.Context, tx store.Tx) error { return two(tx.ListReserved(ctx)) },
		"LockDispatch":     func(ctx context.Context, tx store.Tx) error { return tx.LockDispatch(ctx) },
		"InFlightTurnIDs":  func(ctx context.Context, tx store.Tx) error { return two(tx.InFlightTurnIDs(ctx)) },
		"UpdateStageRun": func(ctx context.Context, tx store.Tx) error {
			sr := newStageRun("s1", func(x *store.StageRun) {
				x.IdempotencyKey = "r1:draft:1"
				x.InsertSeq = 1
				x.State = store.StateFailed
				x.Version = 1
			})
			return two(tx.UpdateStageRun(ctx, &sr))
		},
		"AppendTransition": func(ctx context.Context, tx store.Tx) error {
			return two(tx.AppendTransition(ctx, transition("r1", "s1", "late", 9)))
		},
		"Transitions":    func(ctx context.Context, tx store.Tx) error { return two(tx.Transitions(ctx, "r1", 0)) },
		"LastTransition": func(ctx context.Context, tx store.Tx) error { return three(tx.LastTransition(ctx, "s1", "late")) },
		"CountTransitions": func(ctx context.Context, tx store.Tx) error {
			return two(tx.CountTransitions(ctx, "s1", "late"))
		},
		"PutGate": func(ctx context.Context, tx store.Tx) error {
			return tx.PutGate(ctx, store.Gate{StageRunID: "s1", Kind: "poll", WaitingOn: "demo.late"})
		},
		"Gate":   func(ctx context.Context, tx store.Tx) error { return three(tx.Gate(ctx, "s1")) },
		"Limits": func(ctx context.Context, tx store.Tx) error { return two(tx.Limits(ctx, ms(0))) },
		"PutLimit": func(ctx context.Context, tx store.Tx) error {
			return tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: "p9", PausedUntil: ms(100), Reason: "late", SetAt: ms(1)})
		},
		"ClearLimit": func(ctx context.Context, tx store.Tx) error { return tx.ClearLimit(ctx, "provider", "p") },
		"LatestCompleted": func(ctx context.Context, tx store.Tx) error {
			return three(tx.LatestCompleted(ctx, "r1", "draft"))
		},
		"MaxAttempt": func(ctx context.Context, tx store.Tx) error { return two(tx.MaxAttempt(ctx, "r1", "draft")) },
		"MaxVisit":   func(ctx context.Context, tx store.Tx) error { return two(tx.MaxVisit(ctx, "r1", "draft")) },
		"CountOutcome": func(ctx context.Context, tx store.Tx) error {
			return two(tx.CountOutcome(ctx, "r1", "draft", "approve"))
		},
		"CountAttempts": func(ctx context.Context, tx store.Tx) error { return two(tx.CountAttempts(ctx, "r1", "draft")) },
	}
}

// testTxDone checks that a Tx kept past the end of its InTx refuses every
// call with ErrTxDone, after a commit and after a rollback, and that none of
// its writes lands.
func testTxDone(t *testing.T, s store.Store) {
	calls := txCalls()
	typ := reflect.TypeFor[store.Tx]()
	for i := range typ.NumMethod() {
		if _, ok := calls[typ.Method(i).Name]; !ok {
			t.Fatalf("no call for Tx method %s", typ.Method(i).Name)
		}
	}
	if len(calls) != typ.NumMethod() {
		t.Fatalf("%d calls for %d Tx methods", len(calls), typ.NumMethod())
	}
	names := make([]string, 0, len(calls))
	for i := range typ.NumMethod() {
		names = append(names, typ.Method(i).Name)
	}

	var before snapshot
	refused := func(when string, tx store.Tx) {
		t.Helper()
		for _, name := range names {
			if err := calls[name](t.Context(), tx); !errors.Is(err, store.ErrTxDone) {
				t.Errorf("%s after %s: got %v, want ErrTxDone", name, when, err)
			}
		}
		equal(t, "state after the calls on an ended transaction ("+when+")", read(t, s), before)
	}

	var committed store.Tx
	before = seedForRollback(t, s)
	inTx(t, s, func(_ context.Context, tx store.Tx) { committed = tx })
	refused("a commit", committed)

	var rolledBack store.Tx
	boom := errors.New("boom")
	if err := txErr(t, s, func(_ context.Context, tx store.Tx) error {
		rolledBack = tx
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("InTx returned %v, want the body's error", err)
	}
	refused("a rollback", rolledBack)

	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		look(tx.Run(ctx, "r9")).none(t, "run inserted by an ended transaction")
		look(tx.StageRun(ctx, "s9")).none(t, "stage run inserted by an ended transaction")
		look(tx.Gate(ctx, "s9")).none(t, "gate put by an ended transaction")
		// The calls are refused, not merely lost: the same writes work in a
		// live transaction.
		for _, name := range []string{"InsertRun", "InsertStageRun", "AppendTransition", "PutLimit"} {
			noErr(t, calls[name](ctx, tx))
		}
		look(tx.Run(ctx, "r9")).found(t)
	})
}
