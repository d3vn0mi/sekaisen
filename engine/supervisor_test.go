package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/checks"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
)

// fullLog is the run's whole log, one transition a line: event, from>to,
// actor, outcome and detail, an absent detail as null. The detail is
// written out by hand: fmt prints a nil json.RawMessage as null with the
// JSON v2 package Go 1.27 enables, and as nothing before it.
func fullLog(t *testing.T, r *rig, runID string) string {
	t.Helper()
	_, _, ts := snapshot(t, r.st, runID)
	var b strings.Builder
	for _, tr := range ts {
		detail := "null"
		if tr.Detail != nil {
			detail = string(tr.Detail)
		}
		fmt.Fprintf(&b, "%s %s>%s %s %s %s\n", tr.Event, tr.From, tr.To, tr.Actor, tr.Outcome, detail)
	}
	return b.String()
}

// unsupervised walks every kind of edge without a supervisor: a branch
// back, a gate timeout, a wait's and an action's next, and a check that
// answers what it does not declare.
const unsupervised = `format: 1
id: plain
version: 1
start: a
stages:
  a:
    type: agent
    agent: builder
    brief: briefs/draft.md
    outcomes:
      go:
        next:
          - { if: "count(a.go) < 2", to: a }
          - { to: g }
  g:
    type: gate
    who: operator
    prompt: "Go on?"
    timeout: 1h
    on_timeout: { next: w }
    outcomes:
      yes: { next: w }
  w: { type: wait, for: 1m, next: act }
  act: { type: action, action: demo.notify, next: c }
  c: { type: check, check: demo.ready, outcomes: { yes: done } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

func supervisedHost(reg *host.Registry) {
	_ = reg.RegisterAction("demo.notify", func(context.Context, host.StageCtx, string) error { return nil })
	_ = reg.RegisterCheck("demo.ready", func(context.Context, host.StageCtx) (string, error) { return "maybe", nil })
}

// dispatch ticks until the run's live agent attempt has a turn in flight.
func dispatch(t *testing.T, r *rig, runID string) store.StageRun {
	t.Helper()
	for range 3 {
		if live := r.live(t, runID); live.AdapterRunID != "" {
			return live
		}
		r.tick(t)
	}
	t.Fatalf("no turn for %+v", r.live(t, runID))
	return store.StageRun{}
}

// outcomeOf completes the run's live agent attempt with outcome, then ends
// its turn and ticks, so the agent's lane is free again.
func outcomeOf(t *testing.T, r *rig, runID, outcome string) {
	t.Helper()
	live := dispatch(t, r, runID)
	completed(t, r, runID, outcome)
	r.h.SetOutcome(live.AdapterRunID, ok)
	r.tick(t)
}

// failTurn ends the turn of the run's live agent attempt with an error.
func failTurn(t *testing.T, r *rig, runID string) store.StageRun {
	t.Helper()
	live := dispatch(t, r, runID)
	r.h.SetOutcome(live.AdapterRunID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError})
	r.tick(t)
	return live
}

// openedGate ticks until the run's live gate waits on the operator.
func openedGate(t *testing.T, r *rig, runID string) store.StageRun {
	t.Helper()
	for range 3 {
		if live := r.live(t, runID); live.State == store.StateInputRequired {
			return live
		}
		r.tick(t)
	}
	t.Fatalf("no open gate: %+v", r.live(t, runID))
	return store.StageRun{}
}

func TestNoSupervisorUnchanged(t *testing.T) {
	r := newRig(t, unsupervised, supervisedHost)
	walked := r.start(t, "plain", nil)
	outcomeOf(t, r, walked, "go")
	outcomeOf(t, r, walked, "go")
	r.tick(t)
	r.advance(t, time.Hour)
	r.tick(t)
	r.advance(t, time.Minute)
	for range 4 {
		r.tick(t)
	}
	if run := r.run(t, walked); run.Status != store.RunFailed {
		t.Fatalf("run: %+v", run)
	}
	exhausted := r.start(t, "plain", nil)
	failTurn(t, r, exhausted)

	// Recorded before the supervisor existed: a definition without one
	// writes exactly this, detail and all.
	const want = `run_created >working api  {"pipeline":"plain","hash":"HASH"}
stage_submitted >submitted api  null
turn_started submitted>working engine  {"adapterRunId":"fr_1","dispatchSeq":1,"idempotencyKey":"r_000000000001:a:1"}
stage_completed working>completed agent:builder go {"next":"a","branch":0}
stage_submitted >submitted engine  null
turn_ended completed>completed engine  {"adapterRunId":"fr_1","ending":"ok"}
turn_started submitted>working engine  {"adapterRunId":"fr_2","dispatchSeq":1,"idempotencyKey":"r_000000000001:a:2"}
stage_completed working>completed agent:builder go {"next":"g","branch":1}
stage_submitted >submitted engine  null
turn_ended completed>completed engine  {"adapterRunId":"fr_2","ending":"ok"}
gate_opened submitted>input_required engine  {"kind":"operator","timeoutAt":1767326645000}
gate_timeout input_required>failed engine  {"timeoutAt":1767326645000,"next":"w"}
stage_submitted >submitted engine  null
wait_started submitted>working engine  {"until":1767326705000}
wait_elapsed working>completed engine  {"next":"act"}
stage_submitted >submitted engine  null
stage_completed submitted>completed action:demo.notify  {"next":"c"}
stage_submitted >submitted engine  null
check_invalid_outcome submitted>failed engine  {"check":"demo.ready","returned":"maybe","declared":["yes"],"exhausted":true,"next":"failed"}
run_ended working>failed engine  {"stage":"failed"}
--
run_created >working api  {"pipeline":"plain","hash":"HASH"}
stage_submitted >submitted api  null
turn_started submitted>working engine  {"adapterRunId":"fr_3","dispatchSeq":1,"idempotencyKey":"r_000000000008:a:1"}
turn_error working>failed engine  {"adapterRunId":"fr_3","ending":"error","exhausted":true,"next":"failed"}
run_ended working>failed engine  {"stage":"failed"}
`
	got := fullLog(t, r, walked) + "--\n" + fullLog(t, r, exhausted)
	if got = strings.ReplaceAll(got, r.src["plain"].Hash, "HASH"); got != want {
		t.Errorf("log:\n%s", got)
	}
}

// supervised is the pipeline id, starting at start, whose supervisor key
// is sup: build (an agent, with the lines given added at four spaces of
// indent) hands off by an outcome, a plain edge to the supervisor and a
// branch; verify hands off on fail; operate is the supervisor and ask the
// gate it escalates to. extra holds more stages (two spaces of indent).
func supervised(id, start, sup, build, extra string) string {
	return "format: 1\nid: " + id + "\nversion: 1\nsupervisor: " + sup + "\nstart: " + start + "\nstages:\n" +
		"  build:\n    type: agent\n    agent: builder\n    brief: briefs/draft.md\n" + build +
		`    outcomes:
      built: { next: verify }
      blocked: { next: $supervisor }
      plain: { next: operate }
      stuck:
        next:
          - { if: "count(build.stuck) < 2", to: build }
          - { to: $supervisor }
      lost_track: { next: $resume }
  verify:
    type: agent
    agent: verifier
    brief: briefs/draft.md
    outcomes:
      pass: { next: done }
      fail: { next: $supervisor }
  operate:
    type: agent
    agent: operator
    brief: briefs/draft.md
    outcomes:
      retry: { next: $resume }
      rewind: { next: build }
      escalate: { next: ask }
  ask:
    type: gate
    who: operator
    prompt: "Decide."
    timeout: 1h
    outcomes:
      retry: { next: $resume }
      rewind: { next: build }
      abandon: { next: failed }
` + extra + "  done: { type: end, status: completed }\n  failed: { type: end, status: failed }\n"
}

// supRig is a rig over supervised with build as the start.
func supRig(t *testing.T, sup, build, extra string) *rig {
	t.Helper()
	return newRig(t, supervised("sup", "build", sup, build, extra), supervisedHost)
}

// handoffOf is the detail's hand-off object for the stage run sr.
func handoffOf(sr store.StageRun, ending, outcome string) string {
	return fmt.Sprintf(`"handoff":{"stage":%q,"stage_run":%q,"ending":%s,"outcome":%s}`, sr.Stage, sr.ID, ending, outcome)
}

// stageRows are the run's stage runs of stage, oldest first.
func stageRows(t *testing.T, r *rig, runID, stage string) []store.StageRun {
	t.Helper()
	var out []store.StageRun
	for _, sr := range r.rows(t, runID) {
		if sr.Stage == stage {
			out = append(out, sr)
		}
	}
	return out
}

// lastDetail is the detail of the run's last transition of event.
func lastDetail(t *testing.T, r *rig, runID, event string) string {
	t.Helper()
	_, _, ts := snapshot(t, r.st, runID)
	for i := len(ts) - 1; i >= 0; i-- {
		if ts[i].Event == event {
			return string(ts[i].Detail)
		}
	}
	t.Fatalf("no %s in %v", event, r.events(t, runID))
	return ""
}

// handoffCount is how many transitions of the run record a hand-off.
func handoffCount(t *testing.T, r *rig, runID string) int {
	t.Helper()
	_, _, ts := snapshot(t, r.st, runID)
	n := 0
	for _, tr := range ts {
		if strings.Contains(string(tr.Detail), `"handoff":`) {
			n++
		}
	}
	return n
}

func TestExhaustedGoesToSupervisor(t *testing.T) {
	r := supRig(t, "operate", "", "")
	id := r.start(t, "sup", nil)
	build := failTurn(t, r, id)
	want := `{"adapterRunId":"fr_1","ending":"error","exhausted":true,"next":"operate",` +
		handoffOf(build, `"turn_error"`, "null") + "}"
	if got := detailOf(t, r, id, "turn_error"); got != want {
		t.Errorf("turn_error:\n got %s\nwant %s", got, want)
	}
	live := r.live(t, id)
	if live.Stage != "operate" || live.Visit != 1 || r.run(t, id).Status != store.RunWorking {
		t.Errorf("live: %+v", live)
	}
	events := r.events(t, id)
	if got := events[len(events)-3:]; strings.Join(got, " ") != "turn_error stage_submitted turn_started" {
		t.Errorf("events: %q", events)
	}

	t.Run("an action", func(t *testing.T) {
		r := newRig(t, supervised("sup", "act", "operate", "",
			"  act: { type: action, action: demo.fail, next: done }\n"), func(reg *host.Registry) {
			_ = reg.RegisterAction("demo.fail", func(context.Context, host.StageCtx, string) error {
				return errors.New("no network")
			})
		})
		id := r.start(t, "sup", nil)
		r.tick(t)
		act := stageRows(t, r, id, "act")[0]
		want := `{"action":"demo.fail","error":"no network","exhausted":true,"next":"operate",` +
			handoffOf(act, `"turn_error"`, "null") + "}"
		if got := detailOf(t, r, id, "turn_error"); got != want {
			t.Errorf("turn_error:\n got %s\nwant %s", got, want)
		}
	})
}

func TestOwnOnExhaustedWins(t *testing.T) {
	r := supRig(t, "operate", "    on_exhausted: done\n", "")
	id := r.start(t, "sup", nil)
	failTurn(t, r, id)
	if got := detailOf(t, r, id, "turn_error"); got != `{"adapterRunId":"fr_1","ending":"error","exhausted":true,"next":"done"}` {
		t.Errorf("turn_error: %s", got)
	}
	if run := r.run(t, id); run.Status != store.RunCompleted {
		t.Errorf("run: %+v", run)
	}

	// An empty on_exhausted keeps its meaning: it names no stage.
	r = supRig(t, "operate", "    on_exhausted: \"\"\n", "")
	id = r.start(t, "sup", nil)
	failTurn(t, r, id)
	if got := r.find(t, id, "unknown_stage"); got != `working>failed engine  {"stage":""}` {
		t.Errorf("unknown_stage: %s", got)
	}
	if handoffCount(t, r, id) != 0 {
		t.Errorf("hand-offs: %s", fullLog(t, r, id))
	}
}

func TestSupervisorFailureNotReentered(t *testing.T) {
	r := supRig(t, "operate", "", "")
	id := r.start(t, "sup", nil)
	outcomeOf(t, r, id, "blocked")
	failTurn(t, r, id)
	if got := detailOf(t, r, id, "turn_error"); got != `{"adapterRunId":"fr_2","ending":"error","exhausted":true,"next":"failed"}` {
		t.Errorf("turn_error: %s", got)
	}
	if run := r.run(t, id); run.Status != store.RunFailed || run.CurrentStage != "failed" {
		t.Errorf("run: %+v", run)
	}
	if n := len(stageRows(t, r, id, "operate")); n != 1 || handoffCount(t, r, id) != 1 {
		t.Errorf("operate rows %d, hand-offs %d", n, handoffCount(t, r, id))
	}
}

func TestOutcomeToSupervisor(t *testing.T) {
	for _, c := range []struct{ name, outcome string }{
		{"by $supervisor", "blocked"},
		{"by the supervisor's id", "plain"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := supRig(t, "operate", "", "")
			id := r.start(t, "sup", nil)
			outcomeOf(t, r, id, c.outcome)
			build := stageRows(t, r, id, "build")[0]
			want := `{"next":"operate",` + handoffOf(build, "null", `"`+c.outcome+`"`) + "}"
			if got := detailOf(t, r, id, "stage_completed"); got != want {
				t.Errorf("stage_completed:\n got %s\nwant %s", got, want)
			}
			if live := r.live(t, id); live.Stage != "operate" {
				t.Errorf("live: %+v", live)
			}
		})
	}

	t.Run("by a check's outcome", func(t *testing.T) {
		r := newRig(t, supervised("sup", "c", "operate", "",
			"  c: { type: check, check: demo.ready, outcomes: { maybe: $supervisor } }\n"), supervisedHost)
		id := r.start(t, "sup", nil)
		r.tick(t)
		c := stageRows(t, r, id, "c")[0]
		want := `{"next":"operate",` + handoffOf(c, "null", `"maybe"`) + "}"
		if got := detailOf(t, r, id, "stage_completed"); got != want {
			t.Errorf("stage_completed:\n got %s\nwant %s", got, want)
		}
	})
}

func TestBranchToSupervisor(t *testing.T) {
	r := supRig(t, "operate", "", "")
	id := r.start(t, "sup", nil)
	outcomeOf(t, r, id, "stuck")
	outcomeOf(t, r, id, "stuck")
	build := stageRows(t, r, id, "build")[1]
	want := `{"next":"operate","branch":1,` + handoffOf(build, "null", `"stuck"`) + "}"
	if got := lastDetail(t, r, id, "stage_completed"); got != want {
		t.Errorf("stage_completed:\n got %s\nwant %s", got, want)
	}
	if got := detailOf(t, r, id, "stage_completed"); got != `{"next":"build","branch":0}` {
		t.Errorf("first: %s", got)
	}
}

// holdGate is a gate that times out to the supervisor.
const holdGate = `  hold:
    type: gate
    who: operator
    prompt: "Hold?"
    timeout: 1h
    on_timeout: { next: $supervisor }
    outcomes:
      yes: { next: done }
`

func TestGateTimeoutToSupervisor(t *testing.T) {
	r := newRig(t, supervised("sup", "hold", "operate", "", holdGate), supervisedHost)
	id := r.start(t, "sup", nil)
	hold := openedGate(t, r, id)
	r.advance(t, time.Hour)
	r.tick(t)
	want := fmt.Sprintf(`{"timeoutAt":%d,"next":"operate",`, t0.Add(time.Hour).UnixMilli()) +
		handoffOf(hold, `"timeout"`, "null") + "}"
	if got := detailOf(t, r, id, "gate_timeout"); got != want {
		t.Errorf("gate_timeout:\n got %s\nwant %s", got, want)
	}
	if live := r.live(t, id); live.Stage != "operate" || r.run(t, id).Status != store.RunWorking {
		t.Errorf("live %+v, run %+v", live, r.run(t, id))
	}

	for _, c := range []struct{ name, failed, next, event string }{
		{"past the budget", "  failed: { type: end, status: failed }\n", `"failed"`, "run_ended"},
		{"past the budget with no failed end", "", "null", "exhausted_no_failed_end"},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := strings.Replace(supervised("sup", "build", "{ stage: operate, max: 1 }", "", holdGate),
				"  failed: { type: end, status: failed }\n", c.failed, 1)
			src = strings.Replace(src, "abandon: { next: failed }", "abandon: { next: done }", 1)
			src = strings.Replace(src, "pass: { next: done }", "pass: { next: hold }", 1)
			r := newRig(t, src, supervisedHost)
			id := r.start(t, "sup", nil)
			outcomeOf(t, r, id, "blocked")
			outcomeOf(t, r, id, "rewind")
			outcomeOf(t, r, id, "built")
			outcomeOf(t, r, id, "pass")
			openedGate(t, r, id)
			r.advance(t, time.Hour)
			r.tick(t)
			opened := stageRows(t, r, id, "hold")[0].DeadlineAt
			want := fmt.Sprintf(`{"timeoutAt":%d,"next":%s,"handoff_limit":true}`, opened.UnixMilli(), c.next)
			if got := detailOf(t, r, id, "gate_timeout"); got != want {
				t.Errorf("gate_timeout:\n got %s\nwant %s", got, want)
			}
			if events := r.events(t, id); events[len(events)-1] != c.event || r.run(t, id).Status != store.RunFailed {
				t.Errorf("events %q", events)
			}
		})
	}
}

func TestActionAndWaitNextToSupervisor(t *testing.T) {
	for _, c := range []struct{ name, stage, event string }{
		{"an action", "  act: { type: action, action: demo.notify, next: $supervisor }\n", "stage_completed"},
		{"a wait", "  act: { type: wait, for: 1m, next: $supervisor }\n", "wait_elapsed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, supervised("sup", "act", "operate", "", c.stage), supervisedHost)
			id := r.start(t, "sup", nil)
			r.tick(t)
			r.advance(t, time.Minute)
			r.tick(t)
			act := stageRows(t, r, id, "act")[0]
			want := `{"next":"operate",` + handoffOf(act, "null", "null") + "}"
			if got := detailOf(t, r, id, c.event); got != want {
				t.Errorf("%s:\n got %s\nwant %s", c.event, got, want)
			}
			if live := r.live(t, id); live.Stage != "operate" {
				t.Errorf("live: %+v", live)
			}
		})
	}
}

func TestResumeIsNewVisit(t *testing.T) {
	r := supRig(t, "operate", "    retry: { max: 1, on: [turn_error] }\n", "")
	id := r.start(t, "sup", nil)
	failTurn(t, r, id)
	failTurn(t, r, id)
	if live := r.live(t, id); live.Stage != "operate" {
		t.Fatalf("live: %+v", live)
	}
	outcomeOf(t, r, id, "retry")
	if got := detailOf(t, r, id, "stage_completed"); got != `{"next":"build","resume":true}` {
		t.Errorf("stage_completed: %s", got)
	}
	failTurn(t, r, id)
	type row struct{ attempt, visit, retry int }
	var got []row
	for _, sr := range stageRows(t, r, id, "build") {
		got = append(got, row{sr.Attempt, sr.Visit, sr.RetryIndex})
	}
	if want := []row{{1, 1, 0}, {2, 1, 1}, {3, 2, 0}, {4, 2, 1}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("build rows %v, want %v", got, want)
	}
	if live := r.live(t, id); live.Stage != "build" || live.RetryIndex != 1 {
		t.Errorf("the resumed visit's retry: %+v", live)
	}
}

func TestResumeFromAskGate(t *testing.T) {
	r := supRig(t, "operate", "", "")
	id := r.start(t, "sup", nil)
	outcomeOf(t, r, id, "blocked")
	outcomeOf(t, r, id, "rewind")
	outcomeOf(t, r, id, "built")
	outcomeOf(t, r, id, "fail")
	outcomeOf(t, r, id, "escalate")
	ask := openedGate(t, r, id)
	note := "try once more"
	if err := resolve(r, ask.ID, "retry", "operator", &note); err != nil {
		t.Fatal(err)
	}
	// The latest hand-off came from verify, so the run resumes there.
	if got := detailOf(t, r, id, "gate_resolved"); got != `{"note":"try once more","next":"verify","resume":true}` {
		t.Errorf("gate_resolved: %s", got)
	}
	verify := stageRows(t, r, id, "verify")
	if live := r.live(t, id); live.Stage != "verify" || len(verify) != 2 || verify[1].Visit != 2 || verify[1].RetryIndex != 0 {
		t.Errorf("live %+v, verify rows %+v", live, verify)
	}
}

func TestHandoffDetailRecorded(t *testing.T) {
	r := supRig(t, "operate", "", "")
	id := r.start(t, "sup", nil)
	outcomeOf(t, r, id, "blocked")
	build := stageRows(t, r, id, "build")[0]
	_, _, ts := snapshot(t, r.st, id)
	var into []string
	for _, tr := range ts {
		if strings.Contains(string(tr.Detail), `"handoff"`) {
			into = append(into, tr.Event+" "+string(tr.Detail))
		}
	}
	want := fmt.Sprintf(`stage_completed {"next":"operate","handoff":{"stage":"build","stage_run":"%s","ending":null,"outcome":"blocked"}}`, build.ID)
	if len(into) != 1 || into[0] != want {
		t.Errorf("hand-offs %q, want %q", into, want)
	}

	for _, c := range []struct{ name, stage, event string }{
		{"a check's invalid outcome", "  act: { type: check, check: demo.ready, outcomes: { yes: done } }\n", "check_invalid_outcome"},
		{"a wait's invalid until", "  act: { type: wait, until: \"soon\", next: done }\n", "wait_invalid_until"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, supervised("sup", "act", "operate", "", c.stage), supervisedHost)
			id := r.start(t, "sup", nil)
			r.tick(t)
			act := stageRows(t, r, id, "act")[0]
			if got := detailOf(t, r, id, c.event); !strings.HasSuffix(got, `"exhausted":true,"next":"operate",`+handoffOf(act, `"`+c.event+`"`, "null")+"}") {
				t.Errorf("%s: %s", c.event, got)
			}
		})
	}
}

func TestHandoffBudgetEndsRun(t *testing.T) {
	r := supRig(t, "{ stage: operate, max: 2 }", "", "")
	id := r.start(t, "sup", nil)
	outcomeOf(t, r, id, "blocked")
	outcomeOf(t, r, id, "rewind")
	outcomeOf(t, r, id, "blocked")
	outcomeOf(t, r, id, "escalate")
	ask := openedGate(t, r, id)
	if err := resolve(r, ask.ID, "rewind", "operator", nil); err != nil {
		t.Fatal(err)
	}
	outcomeOf(t, r, id, "blocked")
	if got := lastDetail(t, r, id, "stage_completed"); got != `{"next":"failed","handoff_limit":true}` {
		t.Errorf("third hand-off: %s", got)
	}
	if run := r.run(t, id); run.Status != store.RunFailed || run.CurrentStage != "failed" {
		t.Errorf("run: %+v", run)
	}
	if n, rows := handoffCount(t, r, id), len(stageRows(t, r, id, "operate")); n != 2 || rows != 2 {
		t.Errorf("hand-offs %d, operate rows %d", n, rows)
	}

	t.Run("a loop through a gate back to the supervisor", func(t *testing.T) {
		src := strings.Replace(supervised("sup", "build", "{ stage: operate, max: 2 }", "", ""),
			"      abandon: { next: failed }\n", "      abandon: { next: failed }\n      again: { next: $supervisor }\n", 1)
		r := newRig(t, src, supervisedHost)
		id := r.start(t, "sup", nil)
		outcomeOf(t, r, id, "blocked")
		outcomeOf(t, r, id, "escalate")
		ask := openedGate(t, r, id)
		if err := resolve(r, ask.ID, "again", "operator", nil); err != nil {
			t.Fatal(err)
		}
		if got, want := detailOf(t, r, id, "gate_resolved"), `{"next":"operate",`+handoffOf(ask, "null", `"again"`)+"}"; got != want {
			t.Errorf("second hand-off:\n got %s\nwant %s", got, want)
		}
		outcomeOf(t, r, id, "escalate")
		ask = openedGate(t, r, id)
		if err := resolve(r, ask.ID, "again", "operator", nil); err != nil {
			t.Fatal(err)
		}
		if got := lastDetail(t, r, id, "gate_resolved"); got != `{"next":"failed","handoff_limit":true}` {
			t.Errorf("third hand-off: %s", got)
		}
		if run, rows := r.run(t, id), len(stageRows(t, r, id, "operate")); run.Status != store.RunFailed || rows != 2 {
			t.Errorf("run %+v, operate rows %d", run, rows)
		}
	})

	t.Run("an exhaustion past the budget", func(t *testing.T) {
		r := supRig(t, "{ stage: operate, max: 1 }", "", "")
		id := r.start(t, "sup", nil)
		failTurn(t, r, id)
		outcomeOf(t, r, id, "rewind")
		failTurn(t, r, id)
		if got := lastDetail(t, r, id, "turn_error"); got != `{"adapterRunId":"fr_3","ending":"error","exhausted":true,"next":"failed","handoff_limit":true}` {
			t.Errorf("turn_error: %s", got)
		}
		if run := r.run(t, id); run.Status != store.RunFailed {
			t.Errorf("run: %+v", run)
		}
	})

	for _, c := range []struct{ name, onExhausted, next, status string }{
		{"to the stage's own on_exhausted", "done", "done", "completed"},
		{"past an on_exhausted of $supervisor", "$supervisor", "failed", "failed"},
		{"past an on_exhausted that names the supervisor", "operate", "failed", "failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := supRig(t, "{ stage: operate, max: 1 }", "    on_exhausted: "+c.onExhausted+"\n", "")
			id := r.start(t, "sup", nil)
			outcomeOf(t, r, id, "blocked")
			outcomeOf(t, r, id, "rewind")
			outcomeOf(t, r, id, "blocked")
			if got := lastDetail(t, r, id, "stage_completed"); got != `{"next":"`+c.next+`","handoff_limit":true}` {
				t.Errorf("stage_completed: %s", got)
			}
			if run := r.run(t, id); string(run.Status) != c.status {
				t.Errorf("run: %+v", run)
			}
		})
	}

	t.Run("with no failed end", func(t *testing.T) {
		src := strings.Replace(supervised("sup", "build", "{ stage: operate, max: 1 }", "", ""),
			"  failed: { type: end, status: failed }\n", "", 1)
		src = strings.Replace(src, "abandon: { next: failed }", "abandon: { next: done }", 1)
		r := newRig(t, src, supervisedHost)
		id := r.start(t, "sup", nil)
		outcomeOf(t, r, id, "blocked")
		outcomeOf(t, r, id, "rewind")
		outcomeOf(t, r, id, "blocked")
		if got := lastDetail(t, r, id, "stage_completed"); got != `{"next":null,"handoff_limit":true}` {
			t.Errorf("stage_completed: %s", got)
		}
		if got := r.find(t, id, "exhausted_no_failed_end"); got != `working>failed engine  {"stage":"build"}` {
			t.Errorf("run: %s", got)
		}
	})
}

func TestResumeWithoutHandoff(t *testing.T) {
	r := supRig(t, "operate", "", "")
	id := r.start(t, "sup", nil)
	outcomeOf(t, r, id, "lost_track")
	if got := detailOf(t, r, id, "stage_completed"); got != `{"next":"$resume"}` {
		t.Errorf("stage_completed: %s", got)
	}
	if got := r.find(t, id, "unknown_stage"); got != `working>failed engine  {"stage":"$resume"}` {
		t.Errorf("unknown_stage: %s", got)
	}
}

func TestSupervisorSelfEdgeKeepsBudget(t *testing.T) {
	// The checker refuses an edge of the supervisor to its own id; the
	// engine still bounds a run whose definition has one.
	src := strings.Replace(supervised("sup", "build", "{ stage: operate, max: 2 }", "", ""),
		"      escalate: { next: ask }\n", "      escalate: { next: ask }\n      think: { next: operate }\n", 1)

	t.Run("resume skips the supervisor's own hand-off", func(t *testing.T) {
		r := newRig(t, src, supervisedHost)
		id := r.start(t, "sup", nil)
		outcomeOf(t, r, id, "blocked")
		outcomeOf(t, r, id, "think")
		operate := stageRows(t, r, id, "operate")[0]
		if got, want := lastDetail(t, r, id, "stage_completed"), `{"next":"operate",`+handoffOf(operate, "null", `"think"`)+"}"; got != want {
			t.Errorf("self hand-off:\n got %s\nwant %s", got, want)
		}
		outcomeOf(t, r, id, "retry")
		if got := lastDetail(t, r, id, "stage_completed"); got != `{"next":"build","resume":true}` {
			t.Errorf("resume: %s", got)
		}
		outcomeOf(t, r, id, "blocked")
		if got := lastDetail(t, r, id, "stage_completed"); got != `{"next":"failed","handoff_limit":true}` {
			t.Errorf("past the budget: %s", got)
		}
		if run, rows := r.run(t, id), len(stageRows(t, r, id, "operate")); run.Status != store.RunFailed || rows != 2 {
			t.Errorf("run %+v, operate rows %d", run, rows)
		}
	})

	t.Run("a self-loop spends the budget", func(t *testing.T) {
		r := newRig(t, src, supervisedHost)
		id := r.start(t, "sup", nil)
		outcomeOf(t, r, id, "blocked")
		outcomeOf(t, r, id, "think")
		outcomeOf(t, r, id, "think")
		if got := lastDetail(t, r, id, "stage_completed"); got != `{"next":"failed","handoff_limit":true}` {
			t.Errorf("past the budget: %s", got)
		}
		if run := r.run(t, id); run.Status != store.RunFailed {
			t.Errorf("run %+v", run)
		}
	})
}

func TestPollGateToSupervisor(t *testing.T) {
	r := newRig(t, supervised("sup", "poll", "operate", "",
		"  poll: { type: gate, poll: { fact: demo.up, every: 1m }, timeout: 1h, outcomes: { up: { next: $supervisor } } }\n"),
		func(reg *host.Registry) {
			supervisedHost(reg)
			_ = reg.RegisterFact("demo.up", func(context.Context, host.StageCtx) (bool, error) { return true, nil })
		})
	id := r.start(t, "sup", nil)
	r.tick(t)
	r.tick(t)
	poll := stageRows(t, r, id, "poll")[0]
	want := `{"next":"operate",` + handoffOf(poll, "null", `"up"`) + "}"
	if got := detailOf(t, r, id, "gate_passed"); got != want {
		t.Errorf("gate_passed:\n got %s\nwant %s", got, want)
	}
}

func TestUnreadableHandoffDetail(t *testing.T) {
	r := supRig(t, "operate", "", "")
	id := r.start(t, "sup", nil)
	err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		_, err := tx.AppendTransition(ctx, store.Transition{
			RunID: id, From: "working", To: "working", Event: "progress", Actor: "engine",
			Detail: []byte(`{"handoff":"build"}`), At: t0,
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	dispatch(t, r, id)
	tok := token.Derive(r.e.secret, r.live(t, id).IdempotencyKey)
	if _, err := r.e.Complete(context.Background(), CompleteParams{Token: tok, Outcome: "blocked"}); err == nil ||
		!strings.Contains(err.Error(), "hand-off") {
		t.Errorf("complete: %v", err)
	}
}

// docsExample is the supervised pipeline of docs/format.md, "The supervisor".
func docsExample(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../docs/format.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	_, after, ok := strings.Cut(doc, "\n## The supervisor\n")
	if !ok {
		t.Fatal("docs/format.md has no supervisor section")
	}
	_, after, ok = strings.Cut(after, "```yaml\n")
	src, _, ok2 := strings.Cut(after, "```\n")
	if !ok || !ok2 {
		t.Fatal("no yaml example in the supervisor section")
	}
	return src
}

func TestDocsSupervisorExample(t *testing.T) {
	briefs := map[string][]byte{
		"briefs/build.md": []byte("Build.\n"), "briefs/test.md": []byte("Test.\n"), "briefs/operate.md": []byte("Operate.\n"),
	}
	l := loadYAML(t, docsExample(t), briefs)
	findings, err := checks.Run(context.Background(), l, checks.Options{Registry: host.NewRegistry()})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		if f.Severity == diag.Error {
			t.Errorf("check: %+v", f)
		}
	}

	r := newRig(t, unsupervised, nil)
	r.src[l.Def.ID] = l
	id := r.start(t, l.Def.ID, nil)
	failTurn(t, r, id)
	if live := r.live(t, id); live.Stage != "operate" {
		t.Fatalf("live: %+v", live)
	}
	live := dispatch(t, r, id)
	tok := token.Derive(r.e.secret, live.IdempotencyKey)
	if res, err := r.e.Complete(context.Background(), CompleteParams{
		Token: tok, Outcome: "retry", Fields: raw(`{"note":"try again"}`),
	}); err != nil || !res.OK || res.Next != "build" {
		t.Fatalf("retry: %+v %v", res, err)
	}
	r.h.SetOutcome(live.AdapterRunID, ok)
	r.tick(t)
	if got := lastDetail(t, r, id, "stage_completed"); got != `{"next":"build","branch":0,"resume":true}` {
		t.Errorf("resume: %s", got)
	}
	outcomeOf(t, r, id, "built")
	outcomeOf(t, r, id, "fail")
	outcomeOf(t, r, id, "built")
	outcomeOf(t, r, id, "pass")
	if run := r.run(t, id); run.Status != store.RunCompleted || handoffCount(t, r, id) != 1 {
		t.Errorf("run %+v, hand-offs %d", run, handoffCount(t, r, id))
	}
}

// TestHandoffsReadsTheRoute: Handoffs counts every hand-off, the
// supervisor's own included, and names the stage $resume leads to, which
// never is the supervisor; a detail that does not parse is an error.
func TestHandoffsReadsTheRoute(t *testing.T) {
	src := strings.Replace(supervised("sup", "build", "{ stage: operate, max: 3 }", "", ""),
		"      escalate: { next: ask }\n", "      escalate: { next: ask }\n      think: { next: operate }\n", 1)
	r := newRig(t, src, supervisedHost)
	id := r.start(t, "sup", nil)
	read := func() (int, string, error) {
		var (
			n      int
			resume string
		)
		err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
			var err error
			n, resume, err = Handoffs(ctx, tx, id, "operate")
			return err
		})
		return n, resume, err
	}
	check := func(wantN int, wantResume string) {
		t.Helper()
		if n, resume, err := read(); err != nil || n != wantN || resume != wantResume {
			t.Errorf("Handoffs = %d, %q, %v; want %d, %q", n, resume, err, wantN, wantResume)
		}
	}
	check(0, "")
	outcomeOf(t, r, id, "blocked")
	check(1, "build")
	outcomeOf(t, r, id, "think")
	check(2, "build")

	err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		_, err := tx.AppendTransition(ctx, store.Transition{
			RunID: id, From: "working", To: "working", Event: "progress", Actor: "engine",
			Detail: []byte(`{"handoff":"build"}`), At: t0,
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := read(); err == nil || !strings.Contains(err.Error(), "hand-off cannot be read") {
		t.Errorf("unreadable detail: %v", err)
	}
}

// handoffEvents are the StageChanged events of new stage runs, by stage.
func handoffEvents(rec *recorder) map[string][]*Handoff {
	out := map[string][]*Handoff{}
	for _, ev := range rec.got() {
		if sc, ok := ev.(StageChanged); ok {
			if sc.From == "" {
				out[sc.Stage] = append(out[sc.Stage], sc.Handoff)
			} else if sc.Handoff != nil {
				out["moved:"+sc.Stage] = append(out["moved:"+sc.Stage], sc.Handoff)
			}
		}
	}
	return out
}

// TestStageChangedCarriesHandoff: the new stage run a hand-off enters
// carries the hand-off its move recorded; no other StageChanged does.
func TestStageChangedCarriesHandoff(t *testing.T) {
	t.Run("an ending", func(t *testing.T) {
		r := supRig(t, "operate", "", "")
		var rec recorder
		r.e.Subscribe(rec.add)
		id := r.start(t, "sup", nil)
		build := failTurn(t, r, id)
		got := handoffEvents(&rec)
		if len(got["operate"]) != 1 || got["operate"][0] == nil ||
			*got["operate"][0] != (Handoff{Stage: "build", StageRun: build.ID, Ending: "turn_error"}) ||
			len(got) != 2 || got["build"][0] != nil {
			t.Fatalf("events %v", got)
		}
	})
	t.Run("an outcome", func(t *testing.T) {
		r := supRig(t, "operate", "", "")
		var rec recorder
		r.e.Subscribe(rec.add)
		id := r.start(t, "sup", nil)
		outcomeOf(t, r, id, "blocked")
		build := stageRows(t, r, id, "build")[0]
		got := handoffEvents(&rec)
		if len(got["operate"]) != 1 || got["operate"][0] == nil ||
			*got["operate"][0] != (Handoff{Stage: "build", StageRun: build.ID, Outcome: "blocked"}) || len(got) != 2 {
			t.Fatalf("events %v", got)
		}
	})
	t.Run("an ordinary move", func(t *testing.T) {
		r := supRig(t, "operate", "", "")
		var rec recorder
		r.e.Subscribe(rec.add)
		id := r.start(t, "sup", nil)
		outcomeOf(t, r, id, "built")
		if got := handoffEvents(&rec); len(got) != 2 || got["build"][0] != nil || got["verify"][0] != nil {
			t.Fatalf("events %v", got)
		}
	})
	t.Run("no supervisor", func(t *testing.T) {
		r := newRig(t, unsupervised, supervisedHost)
		var rec recorder
		r.e.Subscribe(rec.add)
		id := r.start(t, "plain", nil)
		outcomeOf(t, r, id, "go")
		for stage, hs := range handoffEvents(&rec) {
			for _, h := range hs {
				if h != nil {
					t.Fatalf("%s: %+v", stage, h)
				}
			}
		}
	})
}
