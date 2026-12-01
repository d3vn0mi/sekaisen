package storetest

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/store"
)

// testIDLength checks the bound on ids: a run id and a stage-run id (and the
// run id it names) of store.MaxIDBytes bytes are stored and found, with the
// longest stage name an identifier may have; one byte more is refused at
// insert, naming the length, and nothing is stored. Length is counted in
// bytes, not characters.
func testIDLength(t *testing.T, s store.Store) {
	of := func(prefix string, n int) string { return prefix + strings.Repeat("x", n-len(prefix)) }
	runID := of("r", store.MaxIDBytes)
	stageRunID := strings.Repeat("é", store.MaxIDBytes/2)
	stage := "a" + strings.Repeat("b", 63)
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx, newRun("r1"), newRun(runID))
		insert(ctx, t, tx, newStageRun(stageRunID, func(sr *store.StageRun) { sr.RunID = runID; sr.Stage = stage }))
		val(tx.InsertStageRun(ctx, newStageRun("c1", func(sr *store.StageRun) { sr.RunID = runID; sr.Stage = stage }),
			store.InsertOptions{CancelAction: true})).must(t)
	})
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		equal(t, "run id", look(tx.Run(ctx, runID)).found(t).ID, runID)
		sr := look(tx.StageRun(ctx, stageRunID)).found(t)
		equal(t, "stage run", []string{sr.ID, sr.RunID, sr.IdempotencyKey}, []string{stageRunID, runID, runID + ":" + stage + ":1"})
	})

	over := store.MaxIDBytes + 1
	long := of("r", over)
	refused := func(what string, call func(ctx context.Context, tx store.Tx) error) {
		t.Helper()
		err := txErr(t, s, call)
		if err == nil || errors.Is(err, store.ErrDuplicate) || !strings.Contains(err.Error(), strconv.Itoa(over)) {
			t.Fatalf("%s of %d bytes: got %v, want a refusal naming the length", what, over, err)
		}
	}
	refused("a run id", func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertRun(ctx, newRun(long))
		return err
	})
	refused("a stage-run id", func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertStageRun(ctx, newStageRun(stageRunID+"x"), store.InsertOptions{})
		return err
	})
	refused("the run id of a stage run", func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertStageRun(ctx, newStageRun("s2", func(sr *store.StageRun) { sr.RunID = long }), store.InsertOptions{})
		return err
	})
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		look(tx.Run(ctx, long)).none(t, "the refused run")
		look(tx.StageRun(ctx, stageRunID+"x")).none(t, "the refused stage run")
		look(tx.StageRun(ctx, "s2")).none(t, "the stage run of the refused run id")
	})
}

// testLimitKeyLength checks that a limit key has no length bound: a key of
// 3,000 bytes round-trips, and two keys that agree for their first 2,800
// bytes are two pauses, each cleared on its own.
func testLimitKeyLength(t *testing.T, s store.Store) {
	long := strings.Repeat("語", 1000)
	a, b := long+"a", long+"b"
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		for i, k := range []string{long, a, b} {
			noErr(t, tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: k, PausedUntil: ms(100), Reason: "r", SetAt: ms(int64(i))}))
		}
		got := val(tx.Limits(ctx, ms(0))).must(t)
		var keys []string
		for _, l := range got {
			keys = append(keys, l.Key)
		}
		equal(t, "keys", keys, []string{long, a, b})
		equal(t, "key bytes", len(got[0].Key), 3000)
		noErr(t, tx.ClearLimit(ctx, "provider", a))
		keys = nil
		for _, l := range val(tx.Limits(ctx, ms(0))).must(t) {
			keys = append(keys, l.Key)
		}
		equal(t, "after clearing a", keys, []string{long, b})
	})
}
