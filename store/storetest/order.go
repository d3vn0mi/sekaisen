package storetest

import (
	"context"
	"testing"

	"github.com/d3vn0mi/sekaisen/store"
)

// The ids below are chosen so that byte order differs from a locale's
// collation: "B" < "a" < "z" < "é" by bytes.

// testOrderStageRuns checks the plain order, CreatedAt then InsertSeq, of
// ListStageRuns, ListWorking, InFlightTurnIDs and ListLaneHolders.
func testOrderStageRuns(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		// Inserted out of every other order: by id, by stage, by creation.
		for _, r := range []struct {
			id      string
			created int64
		}{{"c", 2}, {"é", 1}, {"a", 2}, {"B", 1}, {"z", 0}} {
			insert(ctx, t, tx, newStageRun(r.id, func(sr *store.StageRun) {
				sr.Stage = "stage-" + r.id
				sr.State = store.StateWorking
				sr.CreatedAt = ms(r.created)
				sr.DispatchedAt = ms(5)
				sr.AdapterRunID = "h-" + r.id
			}))
		}
		want := []string{"z", "é", "B", "c", "a"}
		equal(t, "ListStageRuns", ids(val(tx.ListStageRuns(ctx, store.StageRunFilter{Limit: 10})).must(t)), want)
		equal(t, "ListStageRuns of a state", ids(val(tx.ListStageRuns(ctx, store.StageRunFilter{
			States: []store.StageRunState{store.StateWorking}, NoWake: true, RunID: "r1", Limit: 10,
		})).must(t)), want)
		equal(t, "ListWorking", ids(val(tx.ListWorking(ctx)).must(t)), want)
		equal(t, "InFlightTurnIDs", val(tx.InFlightTurnIDs(ctx)).must(t), want)

		for _, id := range want {
			sr := look(tx.StageRun(ctx, id)).found(t)
			sr.State = store.StateCompleted
			equal(t, "complete "+id, val(tx.UpdateStageRun(ctx, &sr)).must(t), true)
		}
		equal(t, "ListLaneHolders", ids(val(tx.ListLaneHolders(ctx)).must(t)), want)
	})
}

// testOrderInFlight checks ObservedAt first, never-observed rows before any,
// then CreatedAt and InsertSeq.
func testOrderInFlight(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		for _, r := range []struct {
			id                string
			observed, created int64 // observed 0: never
		}{
			{"seen", 50, 1},
			{"never-late", 0, 5},
			{"stale-b", 10, 2},
			{"never-early", 0, 3},
			{"stale-a", 10, 2},
			{"never-tie", 0, 3},
			{"oldest-seen", 10, 1},
		} {
			insert(ctx, t, tx, newStageRun(r.id, func(sr *store.StageRun) {
				sr.Stage = r.id
				sr.State = store.StateWorking
				sr.DispatchedAt = ms(1)
				sr.CreatedAt = ms(r.created)
				if r.observed > 0 {
					sr.ObservedAt = ms(r.observed)
				}
			}))
		}
		insert(ctx, t, tx, newStageRun("not-in-flight", func(sr *store.StageRun) { sr.Stage = "x"; sr.CreatedAt = ms(0) }))
		equal(t, "in flight", ids(val(tx.ListStageRuns(ctx, store.StageRunFilter{InFlight: true, Limit: 10})).must(t)),
			[]string{"never-early", "never-tie", "never-late", "oldest-seen", "stale-b", "stale-a", "seen"})
		equal(t, "in flight under a limit", ids(val(tx.ListStageRuns(ctx, store.StageRunFilter{InFlight: true, Limit: 2})).must(t)),
			[]string{"never-early", "never-tie"})
	})
}

// testOrderWakeAndAbort checks WakeAt and AbortNextAt first, then CreatedAt
// and InsertSeq, and that WakeBy decides the order over InFlight.
func testOrderWakeAndAbort(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		rows := []struct {
			id                     string
			due, created, observed int64
		}{
			{"d", 20, 1, 1},
			{"c", 10, 3, 2},
			{"b", 10, 2, 3},
			{"a", 10, 3, 4},
			{"late", 90, 0, 5},
		}
		for _, r := range rows {
			insert(ctx, t, tx, newStageRun(r.id, func(sr *store.StageRun) {
				sr.Stage = r.id
				sr.State = store.StateWorking
				sr.CreatedAt = ms(r.created)
				sr.WakeAt = ms(r.due)
				sr.AbortRunID = "h-" + r.id
				sr.AbortNextAt = ms(r.due)
				sr.DispatchedAt = ms(1)
				sr.ObservedAt = ms(r.observed)
			}))
		}
		ls := func(f store.StageRunFilter) []string { return ids(val(tx.ListStageRuns(ctx, f)).must(t)) }
		want := []string{"b", "c", "a", "d"}
		equal(t, "by wake time", ls(store.StageRunFilter{WakeBy: ms(50), Limit: 10}), want)
		equal(t, "by abort time", ls(store.StageRunFilter{AbortDueBy: ms(50), Limit: 10}), want)
		equal(t, "by wake time over in flight", ls(store.StageRunFilter{WakeBy: ms(50), InFlight: true, Limit: 10}), want)
		equal(t, "in flight alone", ls(store.StageRunFilter{InFlight: true, Limit: 10}), []string{"d", "c", "b", "a", "late"})
		equal(t, "every wake", ls(store.StageRunFilter{WakeBy: ms(90), Limit: 3}), []string{"b", "c", "a"})
	})
}

// testOrderDispatchable checks run Priority descending, then CreatedAt, then
// the stage run's id by bytes (not InsertSeq).
func testOrderDispatchable(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx, newRun("low"), newRun("high", func(r *store.Run) { r.Priority = 5 }))
		add := func(id, runID string, created int64) {
			insert(ctx, t, tx, newStageRun(id, func(sr *store.StageRun) {
				sr.RunID = runID
				sr.Stage = "stage-" + id
				sr.CreatedAt = ms(created)
			}))
		}
		add("old", "low", 1)
		add("z", "high", 30)
		add("h0", "high", 40)
		add("é", "high", 30)
		add("a", "high", 30)
		add("B", "high", 30)
		equal(t, "admission order", ids(val(tx.ListDispatchable(ctx, 10, 0)).must(t)),
			[]string{"B", "a", "z", "é", "h0", "old"})
		equal(t, "a page in the middle", ids(val(tx.ListDispatchable(ctx, 2, 2)).must(t)), []string{"z", "é"})
	})
}

// testOrderNewest checks that LiveStageRun and FindStageRun take the newest
// row: CreatedAt descending, then InsertSeq descending.
func testOrderNewest(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		add := func(id string, mod func(*store.StageRun)) { insert(ctx, t, tx, newStageRun(id, mod)) }
		add("z1", func(sr *store.StageRun) { sr.Stage = "a"; sr.CreatedAt = ms(5) })
		add("a1", func(sr *store.StageRun) { sr.Stage = "b"; sr.CreatedAt = ms(5); sr.State = store.StateWorking })
		add("old", func(sr *store.StageRun) { sr.Stage = "c"; sr.CreatedAt = ms(3); sr.State = store.StateInputRequired })
		add("done", func(sr *store.StageRun) { sr.Stage = "d"; sr.CreatedAt = ms(9); sr.State = store.StateCompleted })
		equal(t, "live stage run", look(tx.LiveStageRun(ctx, "r1")).found(t).ID, "a1")

		// One attempt key, three rows: the newest is the one found.
		key := func(id string, attempt int, created int64) {
			add(id, func(sr *store.StageRun) {
				sr.Stage = "e"
				sr.Attempt = attempt
				sr.CreatedAt = ms(created)
			})
		}
		key("x9", 1, 7)
		key("x1", 2, 7)
		key("x0", 3, 6)
		equal(t, "found stage run", look(tx.FindStageRun(ctx, store.AttemptKey{RunID: "r1", Stage: "e", Visit: 1})).found(t).ID, "x1")
	})
}

// testOrderRuns checks the queue order (Priority descending, CreatedAt, ID)
// and the recent order (UpdatedAt, CreatedAt and ID, all descending).
func testOrderRuns(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		run := func(id string, priority int, created, updated int64) store.Run {
			return newRun(id, func(r *store.Run) {
				r.Priority = priority
				r.CreatedAt = ms(created)
				r.UpdatedAt = ms(updated)
			})
		}
		seed(ctx, t, tx,
			run("z", 0, 1, 20),
			run("B", 0, 1, 20),
			run("p", 5, 9, 10),
			run("é", 0, 1, 20),
			run("old", 0, 0, 20),
			run("a", 0, 1, 20),
		)
		list := func(f store.RunFilter) []string { return runIDs(val(tx.ListRuns(ctx, f)).must(t)) }
		equal(t, "queue order", list(store.RunFilter{Limit: 10}), []string{"p", "old", "B", "a", "z", "é"})
		equal(t, "recent order", list(store.RunFilter{Recent: true, Limit: 10}), []string{"é", "z", "a", "B", "old", "p"})
		equal(t, "recent under a limit", list(store.RunFilter{Recent: true, Limit: 2}), []string{"é", "z"})
	})
}

// testOrderLimits checks Scope then Key, by bytes.
func testOrderLimits(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		for _, k := range [][2]string{{"provider", "z"}, {"policy", "é"}, {"provider", "B"}, {"provider", "a"}, {"policy", "a"}, {"provider", "é"}} {
			noErr(t, tx.PutLimit(ctx, store.Limit{Scope: k[0], Key: k[1], PausedUntil: ms(100), Reason: "r", SetAt: ms(1)}))
		}
		var got [][2]string
		for _, l := range val(tx.Limits(ctx, ms(0))).must(t) {
			got = append(got, [2]string{l.Scope, l.Key})
		}
		equal(t, "limits", got, [][2]string{
			{"policy", "a"}, {"policy", "é"}, {"provider", "B"}, {"provider", "a"}, {"provider", "z"}, {"provider", "é"},
		})
	})
}

// testOrderTransitions checks that transitions come by ID, which increases
// across the store in the order they were appended, whatever their times.
func testOrderTransitions(t *testing.T, s store.Store) {
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx, newRun("r1"), newRun("r2"))
		var last int64
		var want1 []string
		for i, at := range []int64{50, 40, 30, 20, 10, 0} {
			runID := "r1"
			if i%2 == 1 {
				runID = "r2"
			}
			event := "e" + string(rune('a'+i))
			id := val(tx.AppendTransition(ctx, transition(runID, "", event, at))).must(t)
			if id <= last {
				t.Fatalf("transition id %d after %d, want it to increase", id, last)
			}
			last = id
			if runID == "r1" {
				want1 = append(want1, event)
			}
		}
		events := func(limit int) []string {
			var out []string
			for _, tr := range val(tx.Transitions(ctx, "r1", limit)).must(t) {
				out = append(out, tr.Event)
			}
			return out
		}
		equal(t, "log of r1", events(0), want1)
		equal(t, "last two of r1", events(2), want1[1:])
	})
}
