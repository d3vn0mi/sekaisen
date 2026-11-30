// Package memstore is a store.Store held in memory: what simulations, the
// conformance runner and unit tests use.
//
// One mutex serialises transactions, so a body sees its own writes and
// nothing else changes under it. A body that returns an error, panics or
// exits through runtime.Goexit leaves the store exactly as it was: every
// write records how to undo itself, and the log is replayed backwards.
// Rows are copied on every read and write, including their byte, map, slice
// and pointer fields, so no caller can change stored state by holding a row.
package memstore

import (
	"bytes"
	"context"
	"slices"
	"sync"

	"github.com/d3vn0mi/sekaisen/store"
)

// Store is an in-memory store. The zero value is not ready; use New.
type Store struct {
	mu sync.Mutex
	st *state
}

var _ store.Store = (*Store)(nil)

// New returns an empty store.
func New() *Store {
	return &Store{st: newState()}
}

// txKey marks a ctx that carries a memstore transaction.
type txKey struct{}

// InTx runs fn once in one transaction. It returns store.ErrNested without
// running fn when ctx already carries a transaction of any memstore, and
// ctx's error when ctx is done by the time the transaction starts.
func (s *Store) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) (err error) {
	if ctx.Value(txKey{}) != nil {
		return store.ErrNested
	}
	s.mu.Lock()
	tx := &Tx{st: s.st}
	finished := false
	// No recover: a panic goes on up once the deferred rollback has run, and
	// runtime.Goexit takes the same path.
	defer func() {
		if !finished || err != nil {
			tx.undo.rollback()
		}
		tx.done.Store(true)
		s.mu.Unlock()
	}()
	// Checked once the store is held, so a ctx that ended while InTx waited
	// is refused too.
	if err := ctx.Err(); err != nil {
		finished = true
		return err
	}
	err = fn(context.WithValue(ctx, txKey{}, tx), tx)
	finished = true
	return err
}

// Close releases nothing: the store lives as long as it is referenced.
func (s *Store) Close() error { return nil }

func copyDefinition(d store.Definition) store.Definition {
	d.Source = bytes.Clone(d.Source)
	if d.Briefs != nil {
		briefs := make(map[string][]byte, len(d.Briefs))
		for rel, b := range d.Briefs {
			briefs[rel] = bytes.Clone(b)
		}
		d.Briefs = briefs
	}
	return d
}

func copyRun(r store.Run) store.Run {
	r.Inputs = bytes.Clone(r.Inputs)
	return r
}

func copyStageRun(sr store.StageRun) store.StageRun {
	sr.Fields = bytes.Clone(sr.Fields)
	if sr.Runtime != nil {
		rt := *sr.Runtime
		sr.Runtime = &rt
	}
	return sr
}

func copyTransition(t store.Transition) store.Transition {
	t.Detail = bytes.Clone(t.Detail)
	return t
}

func copyGate(g store.Gate) store.Gate {
	if g.Prompt != nil {
		p := *g.Prompt
		g.Prompt = &p
	}
	g.Outcomes = slices.Clone(g.Outcomes)
	return g
}
