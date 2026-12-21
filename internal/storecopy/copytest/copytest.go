// Package copytest holds a store with every kind of row and every field set,
// and a reading of a store to compare two of them, for the tests of copies
// between stores.
package copytest

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

// MS is the time n milliseconds after the epoch, in UTC.
func MS(n int64) time.Time { return time.UnixMilli(n).UTC() }

// Now is when the copies are made: after the ended limit, before the one in
// force ends.
var Now = MS(1_700_000_500_000)

// InTx runs fn in a transaction of st and fails t on its error.
func InTx(t *testing.T, st store.Store, fn func(ctx context.Context, tx store.Tx) error) {
	t.Helper()
	if err := st.InTx(context.Background(), fn); err != nil {
		t.Fatal(err)
	}
}

func str(s string) *string { return &s }

// Fill writes every kind of row into st, every field of a stage run set on
// one of them: three runs whose stage runs and transitions are interleaved
// across the store, two stage runs created at the same time (InsertSeq breaks
// the tie), an operator gate, a poll gate, a cancel action, a pending abort,
// a reserved row, a limit in force and one that has ended, and two
// definitions, one of them pinned by no run.
func Fill(t *testing.T, st store.Store) {
	t.Helper()
	InTx(t, st, func(ctx context.Context, tx store.Tx) error {
		for _, d := range []store.Definition{
			{PipelineID: "p", Hash: "h1", Version: 1, Source: []byte("format: 1\n"), Briefs: map[string][]byte{"b.md": {0xff, 'x'}}, LoadedAt: MS(1_700_000_000_000)},
			{PipelineID: "q", Hash: "h2", Version: 3, Source: []byte("format: 1\nid: q\n"), LoadedAt: MS(1_700_000_000_001)},
			{PipelineID: "p", Hash: "unpinned", Version: 2, Source: []byte("x"), LoadedAt: MS(1_700_000_000_002)},
		} {
			if err := tx.PutDefinition(ctx, d); err != nil {
				return err
			}
		}
		for _, r := range []store.Run{
			{ID: "r1", PipelineID: "p", DefHash: "h1", Inputs: json.RawMessage(`{"topic":"rust","n":[1,2]}`), Status: store.RunCompleted,
				CurrentStage: "done", Priority: 2, CreatedAt: MS(1_700_000_000_100), UpdatedAt: MS(1_700_000_000_900), EndedAt: MS(1_700_000_000_900)},
			{ID: "r2", PipelineID: "p", DefHash: "h1", Inputs: json.RawMessage(`{}`), Status: store.RunInputRequired, CurrentStage: "review",
				CreatedAt: MS(1_700_000_000_200), UpdatedAt: MS(1_700_000_000_300)},
			{ID: "r3", PipelineID: "q", DefHash: "h2", Inputs: json.RawMessage(`{"a":"\u00e9"}`), Status: store.RunCanceled, CurrentStage: "work",
				Priority: -1, CreatedAt: MS(1_700_000_000_200), UpdatedAt: MS(1_700_000_000_400), EndedAt: MS(1_700_000_000_400)},
		} {
			if _, err := tx.InsertRun(ctx, r); err != nil {
				return err
			}
		}
		full := store.StageRun{
			ID: "s_full", RunID: "r3", Stage: "work", Attempt: 2, Visit: 1, RetryIndex: 1,
			State: store.StateCanceled, Outcome: "", Ending: store.Ending("timeout"), Fields: json.RawMessage(`{"k":"v"}`),
			TokenHash: strings.Repeat("ab", 32), AdapterRunID: "turn-9", SessionKey: "sess-1", TurnsUsed: 3, DispatchSeq: 2,
			DispatchedAt: MS(1_700_000_000_250), ObservedAt: MS(1_700_000_000_260), StartError: "once refused",
			Runtime: &store.Runtime{Provider: "prov", Model: "mod"}, CreatedAt: MS(1_700_000_000_210), StartedAt: MS(1_700_000_000_220),
			EndedAt: MS(1_700_000_000_400), DeadlineAt: MS(1_700_000_003_000), HeldSince: MS(1_700_000_000_215),
			WakeAt: MS(1_700_000_000_500), ReservedUntil: MS(1_700_000_000_600), ProgressNote: "half way", ProgressAt: MS(1_700_000_000_270),
			ProgressSeq: 2, WaitReason: "provider paused", AbortRunID: "turn-9", AbortAttempts: 2, AbortNextAt: MS(1_700_000_000_700),
		}
		// Inserted in this order: InsertSeq is not the CreatedAt order.
		for _, sr := range []struct {
			sr     store.StageRun
			cancel bool
		}{
			{store.StageRun{ID: "s_r2a", RunID: "r2", Stage: "draft", Attempt: 1, Visit: 1, State: store.StateCompleted, Outcome: "drafted",
				Fields: json.RawMessage(`{"summary":"ok"}`), CreatedAt: MS(1_700_000_000_200), EndedAt: MS(1_700_000_000_250)}, false},
			{store.StageRun{ID: "s_r1a", RunID: "r1", Stage: "draft", Attempt: 1, Visit: 1, State: store.StateCompleted, Outcome: "drafted",
				CreatedAt: MS(1_700_000_000_100), Runtime: &store.Runtime{}}, false},
			{full, false},
			{store.StageRun{ID: "s_r2g", RunID: "r2", Stage: "review", Attempt: 1, Visit: 1, State: store.StateInputRequired,
				CreatedAt: MS(1_700_000_000_200)}, false},
			{store.StageRun{ID: "s_r3c", RunID: "r3", Stage: "undo", Attempt: 1, Visit: 1, State: store.StateSubmitted,
				CreatedAt: MS(1_700_000_000_400), ReservedUntil: MS(1_700_000_090_400), DispatchSeq: 1}, true},
			{store.StageRun{ID: "s_r1p", RunID: "r1", Stage: "poll", Attempt: 1, Visit: 1, State: store.StateCompleted, Outcome: "merged",
				CreatedAt: MS(1_700_000_000_150)}, false},
		} {
			if _, err := tx.InsertStageRun(ctx, sr.sr, store.InsertOptions{CancelAction: sr.cancel}); err != nil {
				return err
			}
		}
		for _, g := range []store.Gate{
			{StageRunID: "s_r2g", Kind: "operator", WaitingOn: "operator", RemindAt: MS(1_700_000_001_000), Prompt: str("ship it?"),
				Outcomes: []string{"approve", "reject"}},
			{StageRunID: "s_r1p", Kind: "poll", WaitingOn: "pr.merged", ResolvedBy: "fact:pr.merged", ResolvedAt: MS(1_700_000_000_800),
				PollAt: MS(1_700_000_000_790), PollFailures: 2, PollError: "exit status 1", Outcomes: []string{}},
		} {
			if err := tx.PutGate(ctx, g); err != nil {
				return err
			}
		}
		for _, tr := range []store.Transition{
			{RunID: "r1", To: "working", Event: "run_created", Actor: "api", At: MS(1_700_000_000_100), Detail: json.RawMessage(`{"inputs":{}}`)},
			{RunID: "r2", To: "working", Event: "run_created", Actor: "api", At: MS(1_700_000_000_200)},
			{RunID: "r1", StageRunID: "s_r1a", From: "working", To: "completed", Event: "stage_completed", Outcome: "drafted", Actor: "agent:d", At: MS(1_700_000_000_140)},
			{RunID: "r3", To: "working", Event: "run_created", Actor: "api", At: MS(1_700_000_000_200)},
			{RunID: "r2", StageRunID: "s_r2a", From: "working", To: "completed", Event: "stage_completed", Outcome: "drafted", Actor: "agent:d", At: MS(1_700_000_000_250)},
			{RunID: "r3", StageRunID: "s_full", From: "working", To: "canceled", Event: "stage_canceled", Actor: "operator:ann", At: MS(1_700_000_000_400)},
			{RunID: "r1", From: "working", To: "completed", Event: "run_completed", Actor: "engine", At: MS(1_700_000_000_900), Detail: json.RawMessage(`{"why":"\u0000 ok"}`)},
			{RunID: "r3", StageRunID: "s_full", From: "canceled", To: "canceled", Event: "abort_requested", Actor: "engine", At: MS(1_700_000_000_400)},
		} {
			if _, err := tx.AppendTransition(ctx, tr); err != nil {
				return err
			}
		}
		for _, l := range []store.Limit{
			{Scope: "provider", Key: "prov", PausedUntil: MS(1_700_001_000_000), Reason: "429", SetAt: MS(1_700_000_000_300)},
			{Scope: "provider", Key: "old", PausedUntil: MS(1_700_000_400_000), Reason: "ended", SetAt: MS(1_700_000_000_300)},
		} {
			if err := tx.PutLimit(ctx, l); err != nil {
				return err
			}
		}
		return nil
	})
}

// Contents is what a test reads of a store, in each listing's order, with
// what the store assigns blanked and every time in UTC to the millisecond.
type Contents struct {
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

// Read reads what st holds, in each listing's order, as Contents says.
func Read(t *testing.T, st store.Store) Contents {
	t.Helper()
	var c Contents
	InTx(t, st, func(ctx context.Context, tx store.Tx) error {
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
		c.Limits, err = tx.Limits(ctx, Now)
		return err
	})
	blankTimes(reflect.ValueOf(&c).Elem())
	return c
}

// Same fails t when b does not hold what a holds.
func Same(t *testing.T, a, b Contents) {
	t.Helper()
	av, bv := reflect.ValueOf(a), reflect.ValueOf(b)
	for i := range av.NumField() {
		if !reflect.DeepEqual(av.Field(i).Interface(), bv.Field(i).Interface()) {
			t.Errorf("%s differ:\n%+v\nwant\n%+v", av.Type().Field(i).Name, bv.Field(i).Interface(), av.Field(i).Interface())
		}
	}
}
