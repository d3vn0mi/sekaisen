package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/store"
)

// What the stages the tick runs itself share: the host functions they
// call, the context those functions see, and how a stage run that can
// never make progress is refused.

// callKind is the kind of host function a call is for.
type callKind string

const (
	checkCall  callKind = "check"
	actionCall callKind = "action"
	factCall   callKind = "fact"
)

// hostCall is a host function to call for a stage run, prepared in one
// transaction and called outside any. row is the stage run as the
// preparing transaction left it; the result is recorded only if the stage
// run is still so.
type hostCall struct {
	kind callKind
	name string
	row  store.StageRun
	sc   host.StageCtx
	// cancel marks the definition's cancel action, run once on a canceled
	// run.
	cancel bool
}

// lookup reports whether a host function of a kind is registered. A
// transaction body gets this, never the registry, so it cannot call one.
type lookup func(kind callKind, name string) bool

func (e *Engine) registered(kind callKind, name string) bool {
	var ok bool
	switch kind {
	case checkCall:
		_, ok = e.registry.Check(name)
	case actionCall:
		_, ok = e.registry.Action(name)
	case factCall:
		_, ok = e.registry.Fact(name)
	}
	return ok
}

// errNotRegistered is a host function gone from the registry between the
// transaction that prepared its call and the call.
var errNotRegistered = errors.New("the host function is not registered")

// invoke calls the host function of c, bounded by the call timeout. The
// value is a check's outcome, a fact's answer, or nil for an action.
func (e *Engine) invoke(ctx context.Context, c *hostCall) (any, error) {
	name := string(c.kind) + " " + c.name
	switch c.kind {
	case checkCall:
		if fn, ok := e.registry.Check(c.name); ok {
			return call(ctx, e.callTimeout, name, func(ctx context.Context) (any, error) { return fn(ctx, c.sc) }, e.abandoned)
		}
	case actionCall:
		if fn, ok := e.registry.Action(c.name); ok {
			return call(ctx, e.callTimeout, name, func(ctx context.Context) (any, error) {
				return nil, fn(ctx, c.sc, c.row.IdempotencyKey)
			}, e.abandoned)
		}
	case factCall:
		if fn, ok := e.registry.Fact(c.name); ok {
			return call(ctx, e.callTimeout, name, func(ctx context.Context) (any, error) { return fn(ctx, c.sc) }, e.abandoned)
		}
	}
	return nil, errNotRegistered
}

// callEnding is the ending of a host call that failed: timeout past the
// call timeout, else turn_error.
func callEnding(err error) store.Ending {
	var t *timeoutError
	if errors.As(err, &t) {
		return store.EndingTimeout
	}
	return store.EndingTurnError
}

// callErrorDetail is the detail a failed host call leaves in its
// transition.
func callErrorDetail(c *hostCall, err error) *format.Object {
	return object(string(c.kind), c.name, "error", clip(errorText(err)))
}

// stageFields are the fields each stage of the run last completed with, by
// stage id; a stage whose fields are not an object has none.
func (rc *runc) stageFields() (map[string]any, error) {
	stages := map[string]any{}
	for id := range rc.pin.def.Stages.All() {
		done, ok, err := rc.tx.LatestCompleted(rc.ctx, rc.run.ID, id)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		v, err := decodeValue(done.Fields, "the fields of stage run "+done.ID)
		if err != nil {
			return nil, err
		}
		if o, ok := v.(*format.Object); ok {
			stages[id] = o
		}
	}
	return stages, nil
}

// textData is what a placeholder in a brief, a gate prompt or a wait's
// until can read, the latest hand-off included.
func (rc *runc) textData(outcomes *format.Map[format.Outcome]) (brief.TextData, error) {
	inputs, err := rc.inputs()
	if err != nil {
		return brief.TextData{}, err
	}
	stages, err := rc.stageFields()
	if err != nil {
		return brief.TextData{}, err
	}
	handoff, err := rc.handoffData()
	if err != nil {
		return brief.TextData{}, err
	}
	return brief.TextData{Inputs: inputs, RunID: rc.run.ID, Stages: stages, Outcomes: outcomes, Handoff: handoff}, nil
}

func (rc *runc) inputs() (any, error) {
	return decodeValue(rc.run.Inputs, "the inputs of run "+rc.run.ID)
}

// stageCtx is the context a host function sees. Everything in it is read
// when the call is prepared, so the function sees one consistent picture of
// the run, and it is the function's own: its inputs are decoded afresh and
// every Field and Stages answer is a new copy, so nothing the function
// changes reaches the store, another call, or a later answer.
func (rc *runc) stageCtx(sr store.StageRun) (host.StageCtx, error) {
	inputs, err := rc.inputs()
	if err != nil {
		return host.StageCtx{}, err
	}
	fields, err := rc.stageFields()
	if err != nil {
		return host.StageCtx{}, err
	}
	return host.StageCtx{
		RunID:  rc.run.ID,
		Stage:  sr.Stage,
		Inputs: inputs,
		Now:    rc.now,
		Field: func(stage, name string) (any, bool) {
			v, ok := fields[stage]
			if !ok {
				return nil, false
			}
			if v, ok = descend(v, name); !ok {
				return nil, false
			}
			return cloneValue(v), true
		},
		Stages: func() map[string]any {
			out := make(map[string]any, len(fields))
			for id, v := range fields {
				out[id] = cloneValue(v)
			}
			return out
		},
	}, nil
}

// cloneValue is a deep copy of a decoded JSON value.
func cloneValue(v any) any {
	switch x := v.(type) {
	case *format.Object:
		if x == nil {
			return x
		}
		o := format.NewObject()
		for k, e := range x.All() {
			o.Set(k, cloneValue(e))
		}
		return o
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cloneValue(e)
		}
		return out
	}
	return v
}

// rejectStageRun refuses a stage run that can never make progress (a host
// function that is not registered, a stage the tick does not run), with a
// transition saying why, and fails the run when it still waits on it.
// Without this the row would stay submitted and be tried on every tick.
func (rc *runc) rejectStageRun(sr store.StageRun, reason string) error {
	from := sr.State
	sr.EndedAt = rc.now
	sr.DispatchedAt = time.Time{}
	sr.WaitReason = ""
	sr.WakeAt = time.Time{}
	if err := rc.move(&sr, store.StateRejected); err != nil {
		return err
	}
	if err := rc.appendTransition(stageTransition(sr, from, store.StateRejected, "stage_rejected", engineActor),
		object("reason", reason)); err != nil {
		return err
	}
	if rc.run.Status != store.RunWorking && rc.run.Status != store.RunInputRequired {
		return nil
	}
	return rc.failRun("stage_rejected", engineActor, object("stage", sr.Stage, "reason", reason))
}

// dropResult records that a host call's result arrived after its stage run
// moved on, and drops it.
func (c *txc) dropResult(hc *hostCall, why string) error {
	sr, ok, err := c.tx.StageRun(c.ctx, hc.row.ID)
	if err != nil || !ok {
		return err
	}
	return c.appendTransition(stageTransition(sr, sr.State, sr.State, "host_result_dropped", engineActor),
		object(string(hc.kind), hc.name, "reason", why))
}

// current is the stage run of hc, and a context on its run, when the stage
// run is still as the call found it and its run is live (or the call is
// the cancel action, which runs on a canceled run). Otherwise the result is
// dropped, logged when the stage run moved on, and current returns nil.
func (c *txc) current(hc *hostCall) (*runc, store.StageRun, error) {
	sr, ok, err := c.tx.StageRun(c.ctx, hc.row.ID)
	if err != nil || !ok {
		return nil, store.StageRun{}, err
	}
	if sr.Attempt != hc.row.Attempt || sr.State != hc.row.State {
		return nil, store.StageRun{}, c.dropResult(hc, fmt.Sprintf("the stage run is now %s", sr.State))
	}
	run, ok, err := c.tx.Run(c.ctx, sr.RunID)
	if err != nil || !ok {
		return nil, store.StageRun{}, err
	}
	live := run.Status == store.RunWorking || run.Status == store.RunInputRequired
	if cancelAction := hc.kind == actionCall && hc.cancel; !live && !cancelAction {
		return nil, store.StageRun{}, c.dropResult(hc, fmt.Sprintf("the run is %s", run.Status))
	}
	rc, err := c.runOf(run)
	if err != nil {
		return nil, store.StageRun{}, err
	}
	return rc, sr, nil
}
