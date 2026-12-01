package engine

import (
	"fmt"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
)

// holds evaluates the guard src, parsed once per pinned version.
func (rc *runc) holds(gc *guardCtx, src string) (bool, error) {
	n, err := rc.pin.guard(src)
	if err != nil {
		return false, err
	}
	return guard.Eval(n, gc)
}

// guardCtx is the run a guard reads, through the transaction. The guard
// language reads without errors, so the first error of the store, or of a
// stored value that is not JSON, is kept in err and the reads after it
// find nothing; the caller returns it instead of the guard's result.
type guardCtx struct {
	rc  *runc
	err error

	inputs     any
	inputsRead bool
}

func (g *guardCtx) fail(err error) bool {
	if err != nil && g.err == nil {
		g.err = err
	}
	return g.err != nil
}

func (g *guardCtx) Count(stage, outcome string) int {
	if g.err != nil {
		return 0
	}
	n, err := g.rc.tx.CountOutcome(g.rc.ctx, g.rc.run.ID, stage, outcome)
	if g.fail(err) {
		return 0
	}
	return n
}

func (g *guardCtx) Attempts(stage string) int {
	if g.err != nil {
		return 0
	}
	n, err := g.rc.tx.CountAttempts(g.rc.ctx, g.rc.run.ID, stage)
	if g.fail(err) {
		return 0
	}
	return n
}

func (g *guardCtx) Field(stage, path string) (any, bool) {
	if g.err != nil {
		return nil, false
	}
	sr, ok, err := g.rc.tx.LatestCompleted(g.rc.ctx, g.rc.run.ID, stage)
	if g.fail(err) || !ok {
		return nil, false
	}
	v, err := decodeValue(sr.Fields, "the fields of stage run "+sr.ID)
	if g.fail(err) {
		return nil, false
	}
	return descend(v, path)
}

func (g *guardCtx) Input(path string) (any, bool) {
	if g.err != nil {
		return nil, false
	}
	if !g.inputsRead {
		v, err := decodeValue(g.rc.run.Inputs, "the inputs of run "+g.rc.run.ID)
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
