package engine

import (
	"context"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store"
)

// A poll gate whose fact holds but which declares no outcome cannot be
// passed. The loader never pins such a definition; one built by hand
// fails the gate as a turn error, as a fact gone from the registry does,
// rather than rejecting a stage run that has already run.
func TestPollGateWithoutOutcome(t *testing.T) {
	r := newRig(t, heldSrc("poll: { fact: demo.ready, every: 1m }, timeout: 1h, "+goOutcome),
		func(reg *host.Registry) {
			_ = reg.RegisterFact("demo.ready", func(context.Context, host.StageCtx) (bool, error) { return true, nil })
		})
	id := r.start(t, "held", nil)
	for _, pin := range r.e.pins.m {
		st, _ := pin.def.Stages.Get("g")
		st.(*format.GateStage).Outcomes = format.Map[format.Outcome]{}
	}
	r.tick(t)
	if got := r.find(t, id, "turn_error"); got != `working>failed engine  {"fact":"demo.ready","error":"poll gate g declares no outcome","exhausted":true,"next":"failed"}` {
		t.Errorf("turn_error: %s", got)
	}
	if row := r.rows(t, id)[0]; row.State != store.StateFailed || row.Ending != store.EndingTurnError {
		t.Errorf("row: %+v", row)
	}
	if run := r.run(t, id); run.Status != store.RunFailed || run.CurrentStage != "failed" {
		t.Errorf("run: %+v", run)
	}
	if errs := r.errs.got(); len(errs) != 0 {
		t.Errorf("reported: %q", errs)
	}
}
