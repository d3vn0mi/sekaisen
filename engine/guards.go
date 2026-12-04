package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
	"github.com/d3vn0mi/sekaisen/store"
)

// holds evaluates the guard src, parsed once per pinned version.
func (rc *runc) holds(gr *GuardReader, src string) (bool, error) {
	n, err := rc.pin.guard(src)
	if err != nil {
		return false, err
	}
	return guard.Eval(n, gr)
}

// guards is the run of rc as its guards read it, through rc's transaction.
func (rc *runc) guards() *GuardReader {
	return &GuardReader{ctx: rc.ctx, tx: rc.tx, run: rc.run}
}

// GuardReader is a run as the engine's guards read it, through one
// transaction: it implements guard.Context. The guard language reads
// without errors, so the first error of the store, or of a stored value
// that is not JSON, is kept and the reads after it find nothing; Err
// returns it, and a caller that has one must not trust what was read.
type GuardReader struct {
	ctx context.Context
	tx  store.Tx
	run store.Run
	err error

	inputs     any
	inputsRead bool
}

var _ guard.Context = (*GuardReader)(nil)

// GuardContext is the run runID as its guards read it, through tx, which
// is valid only inside the body of the InTx that opened it, and so is the
// reader. A run tx does not hold wraps ErrUnknownRun; any other error is
// the store's.
func GuardContext(ctx context.Context, tx store.Tx, runID string) (*GuardReader, error) {
	run, ok, err := tx.Run(ctx, runID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, refuse(ErrUnknownRun, "unknown run %s", runID)
	}
	return &GuardReader{ctx: ctx, tx: tx, run: run}, nil
}

// Err is the first error a read met, or nil.
func (g *GuardReader) Err() error { return g.err }

func (g *GuardReader) fail(err error) bool {
	if err != nil && g.err == nil {
		g.err = err
	}
	return g.err != nil
}

// Count is how many times stage completed with outcome in the run.
func (g *GuardReader) Count(stage, outcome string) int {
	if g.err != nil {
		return 0
	}
	n, err := g.tx.CountOutcome(g.ctx, g.run.ID, stage, outcome)
	if g.fail(err) {
		return 0
	}
	return n
}

// Attempts is how many attempts of stage the run has made.
func (g *GuardReader) Attempts(stage string) int {
	if g.err != nil {
		return 0
	}
	n, err := g.tx.CountAttempts(g.ctx, g.run.ID, stage)
	if g.fail(err) {
		return 0
	}
	return n
}

// Field is field path of the latest completed attempt of stage.
func (g *GuardReader) Field(stage, path string) (any, bool) {
	if g.err != nil {
		return nil, false
	}
	sr, ok, err := g.tx.LatestCompleted(g.ctx, g.run.ID, stage)
	if g.fail(err) || !ok {
		return nil, false
	}
	v, err := decodeValue(sr.Fields, "the fields of stage run "+sr.ID)
	if g.fail(err) {
		return nil, false
	}
	return descend(v, path)
}

// Input is the run's input at path.
func (g *GuardReader) Input(path string) (any, bool) {
	if g.err != nil {
		return nil, false
	}
	if !g.inputsRead {
		v, err := decodeValue(g.run.Inputs, "the inputs of run "+g.run.ID)
		if g.fail(err) {
			return nil, false
		}
		g.inputs, g.inputsRead = v, true
	}
	return descend(g.inputs, path)
}

// decodeValue reads a stored JSON value; absent (nil) reads as nil.
func decodeValue(b []byte, what string) (any, error) {
	if b == nil {
		return nil, nil
	}
	v, err := format.DecodeJSON(b)
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read: %w", what, err)
	}
	return v, nil
}

// descend is the value at a dotted path of object keys below v, and whether
// there is one. Arrays are not walked: guards, placeholders and host
// functions read fields by name, never by index.
func descend(v any, path string) (any, bool) {
	for k := range strings.SplitSeq(path, ".") {
		o, ok := v.(*format.Object)
		if !ok || o == nil {
			return nil, false
		}
		if v, ok = o.Get(k); !ok {
			return nil, false
		}
	}
	return v, true
}
