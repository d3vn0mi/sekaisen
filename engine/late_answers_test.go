package engine

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/store"
)

// Answers that arrive after the stage run moved on to a newer dispatch or
// a newer abort request leave that newer one alone.

// While the harness starts a turn, the dispatch is recorded again under a
// newer sequence (another engine, with another secret, re-derived the
// token). The started turn is then superseded and aborted; the row keeps
// waiting for its newer dispatch.
func TestRecordTurnNewerDispatch(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	id := r.start(t, "draft", map[string]any{"topic": "x"})
	r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
		r.h.BeforeStart(nil)
		edit(t, r.st, r.live(t, id).ID, func(sr *store.StageRun) { sr.DispatchSeq = 2 })
		return nil
	})
	r.tick(t)
	sr := r.rows(t, id)[0]
	if sr.State != store.StateSubmitted || sr.DispatchSeq != 2 || sr.AdapterRunID != "" || sr.TurnsUsed != 0 {
		t.Errorf("row: %+v", sr)
	}
	if evs := r.events(t, id); !slices.Contains(evs, "turn_start_superseded") || !reflect.DeepEqual(r.h.Aborted(), []string{"fr_1"}) {
		t.Errorf("events %v, aborted %v", evs, r.h.Aborted())
	}
}

// The harness answers an abort of an older turn after the row got a new
// abort request for another one: the answer, or the failure, does not
// touch the newer request.
func TestLateAbortAnswer(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	id := r.start(t, "draft", map[string]any{"topic": "x"})
	r.dispatched(t, id, "fr_1")
	live := r.live(t, id)
	next := instant(r.clock.Now().Add(time.Minute))
	edit(t, r.st, live.ID, func(sr *store.StageRun) { sr.AbortRunID, sr.AbortAttempts, sr.AbortNextAt = "fr_2", 1, next })
	before, srs, ts := snapshot(t, r.st, id)
	late := abortRequest{stageRunID: live.ID, adapterRunID: "fr_1", key: live.IdempotencyKey}
	for name, body := range map[string]func(c *txc) error{
		"answered": func(c *txc) error { return c.settleAbort(late, true, "") },
		"failed":   func(c *txc) error { return c.failAbort(late, "down") },
	} {
		if err := r.e.commit(context.Background(), body); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if run, srs2, ts2 := snapshot(t, r.st, id); !reflect.DeepEqual(run, before) || !reflect.DeepEqual(srs2, srs) || len(ts2) != len(ts) {
			t.Errorf("%s: the newer request changed: %+v", name, srs2[0])
		}
	}
}
