package engine

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// Every body that writes both a gate's stage run and its gate row writes
// the stage run first, so two transactions on one gate never take its two
// rows in opposite order (a deadlock on a database that locks rows): the
// polls that find their fact false or failing, reminders, timeouts,
// resolutions and cancels alike.
func TestGateWriteOrder(t *testing.T) {
	answers := []func() (bool, error){
		func() (bool, error) { return false, nil },
		func() (bool, error) { return false, errors.New("down") },
		func() (bool, error) { return false, errors.New("still down") },
		func() (bool, error) { return false, nil },
		func() (bool, error) { return true, nil },
	}
	var polls atomic.Int32
	r, f := faultRig(t, heldSrc("poll: { fact: demo.ready, every: 1m }, timeout: 1h, "+goOutcome),
		func(reg *host.Registry) {
			_ = reg.RegisterFact("demo.ready", func(context.Context, host.StageCtx) (bool, error) {
				n := int(polls.Add(1)) - 1
				return answers[min(n, len(answers)-1)]()
			})
		})
	polled := r.start(t, "held", nil)
	for range answers {
		r.tick(t)
		r.advance(t, 10*time.Minute)
	}
	if got := r.run(t, polled).Status; got != store.RunCompleted {
		t.Fatalf("the poll gate did not pass: %s %v", got, r.events(t, polled))
	}

	r.addPipeline(t, heldSrc(`who: operator, prompt: "Go?", timeout: 1h, on_timeout: { remind: 10m }, `+goOutcome))
	r.addPipeline(t, strings.Replace(heldSrc(`who: operator, timeout: 1h, on_timeout: { next: late }, `+goOutcome), "id: held", "id: timed", 1))
	resolved, canceled, timed := r.start(t, "held", nil), r.start(t, "held", nil), r.start(t, "timed", nil)
	r.tick(t)
	r.advance(t, 10*time.Minute)
	r.tick(t)
	if err := r.e.ResolveGate(context.Background(), GateAnswer{StageRunID: r.live(t, resolved).ID, Outcome: "go", By: "op"}); err != nil {
		t.Fatal(err)
	}
	if err := r.e.Cancel(context.Background(), canceled, "op"); err != nil {
		t.Fatal(err)
	}
	r.advance(t, time.Hour)
	r.tick(t)
	if got := r.run(t, timed).Status; got != store.RunCanceled {
		t.Fatalf("the gate did not time out: %s %v", got, r.events(t, timed))
	}
	for _, id := range []string{polled, resolved, canceled} {
		if count(r.events(t, id), "gate_reminder")+count(r.events(t, id), "poll_error")+count(r.events(t, id), "gate_resolved")+
			count(r.events(t, id), "gate_passed")+count(r.events(t, id), "stage_canceled") == 0 {
			t.Fatalf("run %s did not reach the gate writes: %v", id, r.events(t, id))
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	both := 0
	for _, writes := range f.writes {
		first := map[string]string{}
		for _, w := range writes {
			kind, id, _ := strings.Cut(w, " ")
			if _, ok := first[id]; !ok {
				first[id] = kind
			}
		}
		for _, w := range writes {
			kind, id, _ := strings.Cut(w, " ")
			if kind == "stage_run" && first[id] == "gate" {
				t.Errorf("the gate of %s was written before its stage run: %q", id, writes)
			}
			if kind == "stage_run" {
				both++
			}
		}
	}
	if both == 0 {
		t.Fatal("no transaction wrote a stage run")
	}
}
