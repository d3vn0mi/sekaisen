package memstore

import (
	"slices"
	"strings"

	"github.com/d3vn0mi/sekaisen/store"
)

type defKey struct{ pipelineID, hash string }

// state is everything the store holds. Rows are kept in insertion order,
// which is also their InsertSeq (stage runs) and ID (transitions) order, so
// no listing depends on the order of a map. A stored row is never changed in
// place: a write puts a new copy where the old one was, so an undo can put
// the old one back.
type state struct {
	defs map[defKey]store.Definition

	runs   []store.Run
	runIdx map[string]int

	stageRuns []store.StageRun
	stageIdx  map[string]int
	keys      map[string]bool // idempotency keys in use

	log []store.Transition

	gates map[string]store.Gate
	// limits is ordered by Scope, then Key.
	limits []store.Limit
}

func newState() *state {
	return &state{
		defs:     map[defKey]store.Definition{},
		runIdx:   map[string]int{},
		stageIdx: map[string]int{},
		keys:     map[string]bool{},
		gates:    map[string]store.Gate{},
	}
}

// undoLog holds, for every write of a transaction, how to take it back.
type undoLog []func()

func (u *undoLog) add(f func()) { *u = append(*u, f) }

// rollback takes back every write, newest first.
func (u *undoLog) rollback() {
	for i := len(*u) - 1; i >= 0; i-- {
		(*u)[i]()
	}
	*u = nil
}

// The writes below are the only code that changes state; each records its
// undo.

func (tx *Tx) putDefinition(k defKey, d store.Definition) {
	st := tx.st
	st.defs[k] = d
	tx.undo.add(func() { delete(st.defs, k) })
}

func (tx *Tx) appendRun(r store.Run) {
	st := tx.st
	n := len(st.runs)
	st.runIdx[r.ID] = n
	st.runs = append(st.runs, r)
	tx.undo.add(func() {
		delete(st.runIdx, r.ID)
		st.runs = st.runs[:n]
	})
}

func (tx *Tx) setRun(i int, r store.Run) {
	st := tx.st
	old := st.runs[i]
	st.runs[i] = r
	tx.undo.add(func() { st.runs[i] = old })
}

func (tx *Tx) appendStageRun(sr store.StageRun) {
	st := tx.st
	n := len(st.stageRuns)
	st.stageIdx[sr.ID] = n
	st.keys[sr.IdempotencyKey] = true
	st.stageRuns = append(st.stageRuns, sr)
	tx.undo.add(func() {
		delete(st.stageIdx, sr.ID)
		delete(st.keys, sr.IdempotencyKey)
		st.stageRuns = st.stageRuns[:n]
	})
}

func (tx *Tx) setStageRun(i int, sr store.StageRun) {
	st := tx.st
	old := st.stageRuns[i]
	st.stageRuns[i] = sr
	tx.undo.add(func() { st.stageRuns[i] = old })
}

func (tx *Tx) appendTransition(t store.Transition) {
	st := tx.st
	n := len(st.log)
	st.log = append(st.log, t)
	tx.undo.add(func() { st.log = st.log[:n] })
}

func (tx *Tx) putGate(g store.Gate) {
	st := tx.st
	old, had := st.gates[g.StageRunID]
	st.gates[g.StageRunID] = g
	tx.undo.add(func() {
		if had {
			st.gates[g.StageRunID] = old
		} else {
			delete(st.gates, g.StageRunID)
		}
	})
}

// setLimits replaces the limits with next, a slice that shares no array with
// the current one.
func (tx *Tx) setLimits(next []store.Limit) {
	st := tx.st
	old := st.limits
	st.limits = next
	tx.undo.add(func() { st.limits = old })
}

// findLimit is the position of (scope, key) in the ordered limits, and
// whether it is there.
func (st *state) findLimit(scope, key string) (int, bool) {
	return slices.BinarySearchFunc(st.limits, [2]string{scope, key}, func(l store.Limit, k [2]string) int {
		if l.Scope != k[0] {
			return strings.Compare(l.Scope, k[0])
		}
		return strings.Compare(l.Key, k[1])
	})
}
