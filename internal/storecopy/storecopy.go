// Package storecopy copies everything one store holds into another, through
// the store contract alone: PostgreSQL to SQLite, SQLite to PostgreSQL, or
// either to its own kind.
//
// Read takes the source in one transaction; Write puts it into a destination
// that holds no run, in one transaction, then reads the destination back in
// that transaction and compares it with the source, so a copy is either whole
// and checked or not written at all. A row's Version, a stage run's InsertSeq
// and a transition's ID are the destination's own, in the source's order;
// times are compared to the millisecond, what SQLite keeps.
package storecopy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

// ErrNotEmpty is a destination that already holds a run or a limit.
var ErrNotEmpty = errors.New("the destination holds runs or scheduler pauses; copy-store writes only to an empty store")

// everLimits is the time limits are listed after: before any pause, so a
// copy holds every limit, the ended ones too, whatever the clock of the
// machine that copies.
var everLimits = time.Unix(0, 0).UTC()

// Counts is how many rows of each kind a copy holds.
type Counts struct {
	Runs, StageRuns, Transitions, Gates, Limits, Definitions int
}

// Snapshot is what Read read of a store.
type Snapshot struct {
	defs []store.Definition
	// runs in ListRuns order.
	runs []store.Run
	// stageRuns in ListStageRuns order: CreatedAt, then InsertSeq.
	stageRuns []store.StageRun
	// transitions by ID, across the store.
	transitions []store.Transition
	// gates in the order of their stage runs.
	gates  []store.Gate
	limits []store.Limit
}

// Counts is how many rows of each kind s holds.
func (s *Snapshot) Counts() Counts {
	return Counts{
		Runs: len(s.runs), StageRuns: len(s.stageRuns), Transitions: len(s.transitions),
		Gates: len(s.gates), Limits: len(s.limits), Definitions: len(s.defs),
	}
}

// Read reads every run of src, its stage runs with their gates, its
// transitions, the definition version it is pinned to, and every limit, in
// one transaction.
func Read(ctx context.Context, src store.Store) (*Snapshot, error) {
	var s *Snapshot
	err := src.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		s, err = readTx(ctx, tx)
		return err
	})
	return s, err
}

// Empty is ErrNotEmpty when st holds a run or a limit, nil when it holds
// neither: a store Write would copy into.
func Empty(ctx context.Context, st store.Store) error {
	return st.InTx(ctx, emptyTx)
}

func emptyTx(ctx context.Context, tx store.Tx) error {
	runs, err := tx.ListRuns(ctx, store.RunFilter{Limit: 1})
	if err != nil {
		return err
	}
	limits, err := tx.Limits(ctx, everLimits)
	if err != nil {
		return err
	}
	if len(runs) > 0 || len(limits) > 0 {
		return ErrNotEmpty
	}
	return nil
}

func readTx(ctx context.Context, tx store.Tx) (*Snapshot, error) {
	s := &Snapshot{}
	runs, err := tx.ListRuns(ctx, store.RunFilter{Limit: math.MaxInt})
	if err != nil {
		return nil, err
	}
	s.runs = runs
	pinned := map[[2]string]bool{}
	for _, r := range runs {
		pin := [2]string{r.PipelineID, r.DefHash}
		if !pinned[pin] {
			pinned[pin] = true
			d, ok, err := tx.Definition(ctx, r.PipelineID, r.DefHash)
			if err != nil {
				return nil, err
			}
			if ok {
				s.defs = append(s.defs, d)
			}
		}
		ts, err := tx.Transitions(ctx, r.ID, 0)
		if err != nil {
			return nil, err
		}
		s.transitions = append(s.transitions, ts...)
	}
	slices.SortStableFunc(s.transitions, func(a, b store.Transition) int { return compareInt(a.ID, b.ID) })
	if s.stageRuns, err = tx.ListStageRuns(ctx, store.StageRunFilter{Limit: math.MaxInt}); err != nil {
		return nil, err
	}
	for _, sr := range s.stageRuns {
		g, ok, err := tx.Gate(ctx, sr.ID)
		if err != nil {
			return nil, err
		}
		if ok {
			s.gates = append(s.gates, g)
		}
	}
	if s.limits, err = tx.Limits(ctx, everLimits); err != nil {
		return nil, err
	}
	return s, nil
}

// bySeq is the ids of stageRuns in InsertSeq order.
func bySeq(stageRuns []store.StageRun) []string {
	sorted := slices.Clone(stageRuns)
	slices.SortStableFunc(sorted, func(a, b store.StageRun) int { return compareInt(a.InsertSeq, b.InsertSeq) })
	ids := make([]string, len(sorted))
	for i, sr := range sorted {
		ids[i] = sr.ID
	}
	return ids
}

func compareInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Write puts s into dst in one transaction: ErrNotEmpty when dst holds a
// run or a limit, the store's error when a write fails, and an error naming
// the row and the field when dst, read back, does not hold what s holds. On
// any error nothing is written.
func Write(ctx context.Context, dst store.Store, s *Snapshot) error {
	return dst.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		if err := emptyTx(ctx, tx); err != nil {
			return err
		}
		if err := writeTx(ctx, tx, s); err != nil {
			return err
		}
		back, err := readTx(ctx, tx)
		if err != nil {
			return err
		}
		if d := diff(s, back); d != "" {
			return errors.New("the copy differs from the source: " + d)
		}
		return nil
	})
}

func writeTx(ctx context.Context, tx store.Tx, s *Snapshot) error {
	for _, d := range s.defs {
		if err := tx.PutDefinition(ctx, d); err != nil {
			return err
		}
	}
	// An insert keeps the whole row in every store; the check that follows
	// the writes reads it back.
	for _, r := range s.runs {
		if _, err := tx.InsertRun(ctx, r); err != nil {
			return err
		}
	}
	// In the source's insert order, so the destination's InsertSeq breaks
	// ties as the source's did.
	bySeq := slices.Clone(s.stageRuns)
	slices.SortStableFunc(bySeq, func(a, b store.StageRun) int { return compareInt(a.InsertSeq, b.InsertSeq) })
	for _, sr := range bySeq {
		got, err := tx.InsertStageRun(ctx, sr, store.InsertOptions{CancelAction: sr.IdempotencyKey == sr.RunID+":cancel"})
		if err != nil {
			return err
		}
		if got.IdempotencyKey != sr.IdempotencyKey {
			return fmt.Errorf("stage run %s: the destination keys it %q, the source %q", sr.ID, got.IdempotencyKey, sr.IdempotencyKey)
		}
	}
	for _, t := range s.transitions {
		if _, err := tx.AppendTransition(ctx, t); err != nil {
			return err
		}
	}
	for _, g := range s.gates {
		if err := tx.PutGate(ctx, g); err != nil {
			return err
		}
	}
	for _, l := range s.limits {
		if err := tx.PutLimit(ctx, l); err != nil {
			return err
		}
	}
	return nil
}

// diff names the first row and field where b does not hold what a holds,
// or is "" when it holds all of it. Rows are matched by their key, not by
// their place in a listing: times are kept to the millisecond in SQLite, so
// rows another writer created within one millisecond may list in another
// order there. Transitions are matched in order, by ID across the store,
// which the destination numbers in the source's order.
func diff(a, b *Snapshot) string {
	if ca, cb := a.Counts(), b.Counts(); ca != cb {
		return fmt.Sprintf("the destination holds %+v, the source %+v", cb, ca)
	}
	if d := diffRows(a.defs, b.defs, func(d store.Definition) string { return "definition " + d.PipelineID + " " + d.Hash }); d != "" {
		return d
	}
	if d := diffRows(a.runs, b.runs, func(r store.Run) string { return "run " + r.ID }); d != "" {
		return d
	}
	if d := diffRows(a.stageRuns, b.stageRuns, func(sr store.StageRun) string { return "stage run " + sr.ID }); d != "" {
		return d
	}
	// InsertSeq is the store's own, but its order is not: some reads take
	// the first inserted row.
	sa, sb := bySeq(a.stageRuns), bySeq(b.stageRuns)
	for i := range sa {
		if sa[i] != sb[i] {
			return fmt.Sprintf("stage runs in another insert order: %s before %s", sb[i], sa[i])
		}
	}
	for i := range a.transitions {
		if f := field(a.transitions[i], b.transitions[i]); f != "" {
			t := a.transitions[i]
			return fmt.Sprintf("transition %d (run %s, %s): %s", i+1, t.RunID, t.Event, f)
		}
	}
	if d := diffRows(a.gates, b.gates, func(g store.Gate) string { return "gate of stage run " + g.StageRunID }); d != "" {
		return d
	}
	return diffRows(a.limits, b.limits, func(l store.Limit) string { return "limit " + l.Scope + " " + l.Key })
}

// diffRows names the first row of a, in a's order, that b does not hold or
// holds with another value, with the field that differs; rows are matched
// by name, which also names them in the result. a and b hold as many rows.
func diffRows[T any](a, b []T, name func(T) string) string {
	byName := make(map[string]T, len(b))
	for _, row := range b {
		byName[name(row)] = row
	}
	for _, row := range a {
		other, ok := byName[name(row)]
		if !ok {
			return name(row) + ": not in the destination"
		}
		if f := field(row, other); f != "" {
			return name(row) + ": " + f
		}
	}
	return ""
}

// field is the name of the first field of two rows of one struct type whose
// values differ, or "". The store's own numbering (a run's or stage run's
// Version, InsertSeq, a transition's ID) is not compared; times are compared
// in UTC to the millisecond, and an empty slice or map equals a nil one.
func field(a, b any) string {
	va, vb := normal(a), normal(b)
	for i := range va.NumField() {
		name := va.Type().Field(i).Name
		if skipped(va.Type(), name) {
			continue
		}
		if !reflect.DeepEqual(va.Field(i).Interface(), vb.Field(i).Interface()) {
			return name
		}
	}
	return ""
}

var (
	runType        = reflect.TypeFor[store.Run]()
	stageRunType   = reflect.TypeFor[store.StageRun]()
	transitionType = reflect.TypeFor[store.Transition]()
)

// skipped reports whether field name of type t is the store's numbering.
func skipped(t reflect.Type, name string) bool {
	switch t {
	case runType:
		return name == "Version"
	case stageRunType:
		return name == "Version" || name == "InsertSeq"
	case transitionType:
		return name == "ID"
	}
	return false
}

// normal is a copy of the struct v with its times and empty values made
// comparable.
func normal(v any) reflect.Value {
	c := reflect.New(reflect.TypeOf(v)).Elem()
	c.Set(reflect.ValueOf(v))
	normalize(c)
	return c
}

func normalize(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			e := reflect.New(v.Type().Elem())
			e.Elem().Set(v.Elem())
			normalize(e.Elem())
			v.Set(e)
		}
	case reflect.Struct:
		if t, ok := v.Interface().(time.Time); ok {
			v.Set(reflect.ValueOf(t.Truncate(time.Millisecond).UTC()))
			return
		}
		for i := range v.NumField() {
			normalize(v.Field(i))
		}
	case reflect.Slice, reflect.Map:
		if v.Len() == 0 {
			v.Set(reflect.Zero(v.Type()))
		}
	}
}
