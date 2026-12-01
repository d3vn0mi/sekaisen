package engine

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store"
)

// heldSrc is the pipeline held: one gate g, written as the YAML keys
// given, between the start and done.
func heldSrc(gate string) string {
	return "format: 1\nid: held\nversion: 1\nstart: g\nstages:\n  g: { type: gate, " + gate + " }\n" +
		"  late: { type: end, status: canceled }\n  done: { type: end, status: completed }\n  failed: { type: end, status: failed }\n"
}

const goOutcome = "outcomes: { go: { next: done } }"

// gateEvents are the GateOpened and GateReminder events r delivers.
type gateEvents struct{ rec recorder }

func watchGates(r *rig) *gateEvents {
	g := &gateEvents{}
	r.e.Subscribe(func(ev Event) {
		switch ev.(type) {
		case GateOpened, GateReminder:
			g.rec.add(ev)
		}
	})
	return g
}

func (g *gateEvents) count() (opened, reminders int) {
	for _, ev := range g.rec.got() {
		if _, ok := ev.(GateOpened); ok {
			opened++
		} else {
			reminders++
		}
	}
	return opened, reminders
}

func resolve(r *rig, id, outcome, by string, note *string) error {
	return r.e.ResolveGate(context.Background(), GateAnswer{StageRunID: id, Outcome: outcome, By: by, Note: note})
}

func TestOperatorGate(t *testing.T) {
	r := newRig(t, `format: 1
id: held
version: 1
start: publish
stages:
  publish:
    type: gate
    who: operator
    prompt: "Publish the draft for {{inputs.topic}}?"
    timeout: 1h
    outcomes: { approve: { next: done }, reject: { next: failed } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`, nil)
	events := watchGates(r)
	// Delivered after the commit: a listener already reads the open gate.
	var atEmit []string
	r.e.Subscribe(func(ev Event) {
		if g, ok := ev.(GateOpened); ok {
			v := mustStatus(t, r.e, g.RunID)
			atEmit = append(atEmit, string(v.Run.Status), string(v.Live.State), v.Gate.ResolvedBy)
		}
	})
	id := r.start(t, "held", map[string]any{"topic": "rust"})
	r.tick(t)
	gate := r.live(t, id)
	prompt := "Publish the draft for rust?"
	want := []Event{GateOpened{RunID: id, StageRunID: gate.ID, Stage: "publish", Prompt: &prompt, Outcomes: []string{"approve", "reject"}}}
	if got := events.rec.got(); gate.State != store.StateInputRequired || !reflect.DeepEqual(got, want) {
		t.Fatalf("live %+v, events %+v", gate, got)
	}
	if !reflect.DeepEqual(atEmit, []string{"input_required", "input_required", ""}) {
		t.Errorf("at the event: %q", atEmit)
	}
	v := mustStatus(t, r.e, id)
	if g := v.Gate; v.Run.Status != store.RunInputRequired || g.Kind != "operator" || *g.Prompt != prompt ||
		!reflect.DeepEqual(g.Outcomes, []string{"approve", "reject"}) || g.ResolvedBy != "" {
		t.Errorf("status: %+v %+v", v.Run, v.Gate)
	}
	if got := r.find(t, id, "gate_opened"); got != "submitted>input_required engine  {\"kind\":\"operator\",\"timeoutAt\":"+msText(t0.Add(time.Hour))+"}" {
		t.Errorf("opened: %s", got)
	}

	err := resolve(r, gate.ID, "ship", "api", nil)
	if !errors.Is(err, ErrInvalid) || err.Error() != `unknown outcome "ship" for gate publish; declared outcomes: approve, reject` {
		t.Errorf("an undeclared outcome: %v", err)
	}
	note := "looks good"
	if err := resolve(r, gate.ID, "approve", "api", &note); err != nil {
		t.Fatal(err)
	}
	if v := mustStatus(t, r.e, id); v.Run.Status != store.RunCompleted || v.Live != nil {
		t.Errorf("after: %+v", v)
	}
	if row := readStageRun(t, r.st, gate.ID); row.State != store.StateCompleted || row.Outcome != "approve" {
		t.Errorf("row: %+v", row)
	}
	if g := r.gate(t, gate.ID); g.ResolvedBy != "api" || !g.ResolvedAt.Equal(t0) {
		t.Errorf("gate: %+v", g)
	}
	if got := r.find(t, id, "gate_resolved"); got != `input_required>completed api approve {"note":"looks good","next":"done"}` {
		t.Errorf("resolved: %s", got)
	}
	err = resolve(r, gate.ID, "reject", "operator:b", nil)
	if !errors.Is(err, ErrGate) || err.Error() != "gate already resolved by api" {
		t.Errorf("resolved twice: %v", err)
	}
}

func TestGateReminders(t *testing.T) {
	r := newRig(t, heldSrc(`who: operator, prompt: "Go?", timeout: 1h, on_timeout: { remind: 10m }, `+goOutcome), nil)
	events := watchGates(r)
	id := r.start(t, "held", nil)
	r.tick(t)
	g := r.live(t, id)
	if got := r.gate(t, g.ID).RemindAt; !got.Equal(t0.Add(time.Hour)) {
		t.Fatalf("first reminder at %v", got)
	}
	step := func(d time.Duration, opened, reminders int) {
		t.Helper()
		r.advance(t, d)
		r.tick(t)
		if o, n := events.count(); o != opened || n != reminders {
			t.Fatalf("after %s: %d opened, %d reminders", d, o, n)
		}
	}
	step(time.Hour-time.Millisecond, 1, 0)
	step(time.Millisecond, 1, 1)
	if got := r.gate(t, g.ID).RemindAt; !got.Equal(t0.Add(70 * time.Minute)) {
		t.Errorf("next reminder at %v", got)
	}
	step(10*time.Minute-time.Millisecond, 1, 1)
	step(time.Millisecond, 1, 2)
	var reminders []int
	for _, ev := range events.rec.got() {
		if rem, ok := ev.(GateReminder); ok {
			reminders = append(reminders, rem.Reminder)
			if rem.StageRunID != g.ID || *rem.Prompt != "Go?" || !reflect.DeepEqual(rem.Outcomes, []string{"go"}) {
				t.Errorf("reminder: %+v", rem)
			}
		}
	}
	if !reflect.DeepEqual(reminders, []int{1, 2}) {
		t.Errorf("numbered %v", reminders)
	}
	if got := r.find(t, id, "gate_reminder"); got != "input_required>input_required engine  {\"nextReminderAt\":"+msText(t0.Add(70*time.Minute))+"}" {
		t.Errorf("reminder: %s", got)
	}
	// Reminding never moves the gate on.
	if r.live(t, id).State != store.StateInputRequired || r.run(t, id).Status != store.RunInputRequired {
		t.Errorf("the gate moved")
	}

	// A long outage sends one reminder, not one per missed interval; a gate
	// without a prompt has none.
	o := newRig(t, heldSrc("who: operator, timeout: 1h, on_timeout: { remind: 10m }, "+goOutcome), nil)
	events = watchGates(o)
	id = o.start(t, "held", nil)
	o.tick(t)
	o.advance(t, 5*time.Hour)
	o.tick(t)
	got := events.rec.got()
	if len(got) != 2 || got[0].(GateOpened).Prompt != nil || got[1].(GateReminder).Reminder != 1 {
		t.Errorf("events: %+v", got)
	}
	if at := o.gate(t, o.live(t, id).ID).RemindAt; !at.Equal(t0.Add(5*time.Hour + 10*time.Minute)) {
		t.Errorf("next reminder at %v", at)
	}
}

func TestGateTimeout(t *testing.T) {
	r := newRig(t, heldSrc("who: operator, timeout: 1h, on_timeout: { next: late }, "+goOutcome), nil)
	events := watchGates(r)
	id := r.start(t, "held", nil)
	r.tick(t)
	g := r.live(t, id)
	r.advance(t, time.Hour-time.Millisecond)
	r.tick(t)
	if r.run(t, id).Status != store.RunInputRequired {
		t.Fatalf("timed out early")
	}
	r.advance(t, time.Millisecond)
	r.tick(t)
	if o, _ := events.count(); o != 1 {
		t.Errorf("%d opened", o)
	}
	if row := readStageRun(t, r.st, g.ID); row.State != store.StateFailed || row.Ending != store.EndingTimeout || !row.WakeAt.IsZero() {
		t.Errorf("row: %+v", row)
	}
	if run := r.run(t, id); run.Status != store.RunCanceled || run.CurrentStage != "late" {
		t.Errorf("run: %+v", run)
	}
	if got := r.find(t, id, "gate_timeout"); got != "input_required>failed engine  {\"timeoutAt\":"+msText(t0.Add(time.Hour))+",\"next\":\"late\"}" {
		t.Errorf("timeout: %s", got)
	}
	if err := resolve(r, g.ID, "go", "api", nil); err == nil || err.Error() != "gate already resolved by timeout" {
		t.Errorf("resolve: %v", err)
	}
}

// A gate first seen at or past its timeout is announced by its timeout
// edge or its first reminder, never by GateOpened as well.
func TestGateFirstSeenLate(t *testing.T) {
	r := newRig(t, heldSrc("who: operator, timeout: 1h, on_timeout: { next: late }, "+goOutcome), nil)
	events := watchGates(r)
	id := r.start(t, "held", nil)
	r.advance(t, 2*time.Hour)
	r.tick(t)
	if got := events.rec.got(); len(got) != 0 || r.run(t, id).CurrentStage != "late" {
		t.Errorf("events %+v, run %+v", got, r.run(t, id))
	}

	m := newRig(t, heldSrc("who: operator, timeout: 1h, on_timeout: { remind: 10m }, "+goOutcome), nil)
	events = watchGates(m)
	id = m.start(t, "held", nil)
	m.advance(t, 2*time.Hour)
	m.tick(t)
	if o, n := events.count(); o != 0 || n != 1 || m.run(t, id).Status != store.RunInputRequired {
		t.Errorf("%d opened, %d reminders, run %+v", o, n, m.run(t, id))
	}
}

func TestResolveGateRefusals(t *testing.T) {
	r := newRig(t, heldSrc("who: operator, timeout: 1h, "+goOutcome), nil)
	id := r.start(t, "held", nil)
	g := r.live(t, id)
	big := string(make([]byte, 64*1024+1))
	for _, c := range []struct {
		a    GateAnswer
		kind error
		text string
	}{
		{GateAnswer{StageRunID: g.ID, Outcome: "go", By: "api"}, ErrGate, "stage run " + g.ID + " is not waiting on a gate"},
		{GateAnswer{StageRunID: "nope", Outcome: "go", By: "api"}, ErrUnknownRun, "unknown stage run nope"},
		{GateAnswer{StageRunID: g.ID, Outcome: "go"}, ErrInvalid, "resolveGate needs who resolved the gate"},
		{GateAnswer{StageRunID: g.ID, Outcome: "go", By: "api", Note: &big}, ErrInvalid, "note is larger than 64 KiB; shorten it"},
	} {
		if err := r.e.ResolveGate(context.Background(), c.a); !errors.Is(err, c.kind) || err.Error() != c.text {
			t.Errorf("%+v: %v", c.a.StageRunID, err)
		}
	}
	r.tick(t)
	// The run's status says the operator is not asked (not something the
	// engine leaves).
	if err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		run, _, _ := tx.Run(ctx, id)
		run.Status = store.RunWorking
		_, err := tx.UpdateRun(ctx, &run)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := resolve(r, g.ID, "go", "api", nil); !errors.Is(err, ErrGate) ||
		err.Error() != "stage run "+g.ID+" is not waiting on the operator (input_required)" {
		t.Errorf("not asked: %v", err)
	}
	if err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		run, _, _ := tx.Run(ctx, id)
		run.Status = store.RunInputRequired
		_, err := tx.UpdateRun(ctx, &run)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := resolve(r, g.ID, "go", "api", nil); err != nil {
		t.Fatal(err)
	}
	if r.run(t, id).Status != store.RunCompleted {
		t.Errorf("run: %+v", r.run(t, id))
	}
}

func TestPollGate(t *testing.T) {
	answers := []error{nil, errors.New("down"), errors.New("down"), errors.New("still down"),
		errors.New("still down"), errors.New("still down"), errors.New("yes")}
	var polled []time.Duration
	var r *rig
	r = newRig(t, heldSrc("poll: { fact: demo.ready, every: 1m }, timeout: 24h, on_timeout: { remind: 24h }, "+goOutcome),
		func(reg *host.Registry) {
			_ = reg.RegisterFact("demo.ready", func(_ context.Context, sc host.StageCtx) (bool, error) {
				polled = append(polled, r.clock.Now().Sub(t0))
				if sc.Stage != "g" {
					t.Errorf("polled for %s", sc.Stage)
				}
				a := answers[0]
				answers = answers[1:]
				switch {
				case a == nil:
					return false, nil
				case a.Error() == "yes":
					return true, nil
				}
				return false, a
			})
		})
	events := watchGates(r)
	id := r.start(t, "held", nil)
	// Tick every 30 s for an hour, or until the gate passes.
	for i := 0; i < 120 && mustStatus(t, r.e, id).Live != nil; i++ {
		r.tick(t)
		if v := mustStatus(t, r.e, id); v.Live != nil && v.Run.Status != store.RunWorking {
			t.Fatalf("run %s while polling", v.Run.Status)
		}
		r.advance(t, 30*time.Second)
	}
	// false, then backoff 2x, 4x, 8x, 8x (capped) after failures.
	var minutes []float64
	for _, d := range polled {
		minutes = append(minutes, d.Minutes())
	}
	if !reflect.DeepEqual(minutes, []float64{0, 1, 3, 7, 15, 23, 31}) {
		t.Errorf("polled at %v", minutes)
	}
	if r.run(t, id).Status != store.RunCompleted {
		t.Fatalf("run: %+v", r.run(t, id))
	}
	_, _, ts := snapshot(t, r.st, id)
	var errs []string
	for _, tr := range ts {
		if tr.Event == "poll_error" {
			errs = append(errs, string(tr.Detail))
		}
	}
	want := []string{
		`{"fact":"demo.ready","error":"down","failures":1,"nextPollAt":` + msText(t0.Add(3*time.Minute)) + `}`,
		`{"fact":"demo.ready","error":"still down","failures":3,"nextPollAt":` + msText(t0.Add(15*time.Minute)) + `}`,
	}
	if !reflect.DeepEqual(errs, want) {
		t.Errorf("poll errors:\n%q\nwant\n%q", errs, want)
	}
	if got := r.find(t, id, "gate_passed"); got != `working>completed fact:demo.ready go {"next":"done"}` {
		t.Errorf("passed: %s", got)
	}
	g := r.rows(t, id)[0]
	if gate := r.gate(t, g.ID); gate.Kind != "poll" || gate.WaitingOn != "fact:demo.ready" || gate.ResolvedBy != "fact:demo.ready" {
		t.Errorf("gate: %+v", gate)
	}
	if got := events.rec.got(); len(got) != 0 {
		t.Errorf("a poll gate announced itself: %+v", got)
	}
	if err := resolve(r, g.ID, "go", "api", nil); err == nil || err.Error() != "gate already resolved by fact:demo.ready" {
		t.Errorf("resolve: %v", err)
	}
}

func TestPollGateTimesOut(t *testing.T) {
	r := newRig(t, heldSrc("poll: { fact: demo.ready, every: 10m }, timeout: 1h, on_timeout: { next: late }, "+goOutcome),
		func(reg *host.Registry) {
			_ = reg.RegisterFact("demo.ready", func(context.Context, host.StageCtx) (bool, error) { return false, nil })
		})
	id := r.start(t, "held", nil)
	r.tick(t)
	g := r.live(t, id)
	if g.State != store.StateWorking {
		t.Fatalf("live: %+v", g)
	}
	if err := resolve(r, g.ID, "go", "api", nil); !errors.Is(err, ErrGate) ||
		err.Error() != "stage run "+g.ID+" is a poll gate; it passes when its fact holds" {
		t.Errorf("resolve: %v", err)
	}
	r.advance(t, time.Hour)
	r.tick(t)
	if run := r.run(t, id); run.Status != store.RunCanceled || run.CurrentStage != "late" {
		t.Errorf("run: %+v", run)
	}
	if got := r.find(t, id, "gate_timeout"); got != "working>failed engine  {\"timeoutAt\":"+msText(t0.Add(time.Hour))+",\"next\":\"late\"}" {
		t.Errorf("timeout: %s", got)
	}

	m := newRig(t, heldSrc("poll: { fact: demo.missing, every: 1m }, timeout: 1h, "+goOutcome), nil)
	id = m.start(t, "held", nil)
	m.tick(t)
	if got := m.find(t, id, "stage_rejected"); got != `submitted>rejected engine  {"reason":"fact demo.missing is not registered"}` {
		t.Errorf("rejected: %s", got)
	}
	if m.run(t, id).Status != store.RunFailed {
		t.Errorf("run: %+v", m.run(t, id))
	}
}

func TestPollGateFactGone(t *testing.T) {
	r := newRig(t, heldSrc("poll: { fact: demo.ready, every: 1m }, timeout: 1h, "+goOutcome),
		func(reg *host.Registry) {
			_ = reg.RegisterFact("demo.ready", func(context.Context, host.StageCtx) (bool, error) { return false, nil })
		})
	id := r.start(t, "held", nil)
	r.tick(t)
	g := r.live(t, id)
	if g.State != store.StateWorking {
		t.Fatalf("live: %+v", g)
	}
	// A restart with a registry that no longer has the fact: the gate already
	// ran, so it fails as a turn error and takes the exhaustion edge.
	r.e = r.engine(t, r.h, func(o *Options) { o.Registry = host.NewRegistry() })
	r.advance(t, time.Minute)
	r.tick(t)
	if got := r.find(t, id, "turn_error"); got != `working>failed engine  {"fact":"demo.ready","error":"the host function is not registered","exhausted":true,"next":"failed"}` {
		t.Errorf("turn_error: %s", got)
	}
	if row := r.rows(t, id)[0]; row.State != store.StateFailed || row.Ending != store.EndingTurnError || !row.WakeAt.IsZero() {
		t.Errorf("row: %+v", row)
	}
	if run := r.run(t, id); run.Status != store.RunFailed || run.CurrentStage != "failed" {
		t.Errorf("run: %+v", run)
	}
	if errs := r.errs.got(); len(errs) != 0 {
		t.Errorf("reported: %q", errs)
	}
	logged := len(r.events(t, id))
	r.advance(t, time.Minute)
	r.tick(t)
	if n := len(r.events(t, id)); n != logged || len(r.errs.got()) != 0 {
		t.Errorf("a later tick logged %d more and reported %q", n-logged, r.errs.got())
	}
}
