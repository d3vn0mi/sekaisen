package checks

import (
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
)

func termErr(stage, msg string) diag.Finding {
	return diag.Finding{Check: "termination", Severity: diag.Error, Stage: stage, Message: msg}
}

// retryGate is an operator gate whose retry outcome goes to next and whose
// stop outcome ends the run.
func retryGate(next string) *format.GateStage {
	return gate(nil, "retry", to(next), "stop", to("z"))
}

func withExhausted(a *format.AgentStage, target string) *format.AgentStage {
	a.OnExhausted = &target
	return a
}

func TestUnboundedFixLoop(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("b")),
		"b", agent("briefs/a.md", "bad", to("a"), "good", to("z")),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → b → a is unbounded"))
}

func TestBoundedByCount(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("b")),
		"b", agent("briefs/a.md", "bad", branches(when("count(b.bad) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"))
}

func TestBoundedByAttemptsOnTheCycle(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "again", branches(when("attempts(a) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"))
}

func TestBoundOnAStageOffTheCycle(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("b")),
		"b", agent("briefs/a.md", "bad", branches(when("attempts(z2) < 3", "a"), always("z"))),
		"z2", agent("briefs/a.md", "ok", to("z")),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → b → a is unbounded"))
}

func TestBoundThatASecondCycleAvoids(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("b")),
		"b", agent("briefs/a.md", "bad", branches(when("count(b.bad) < 3", "a"), always("c"))),
		"c", agent("briefs/a.md", "again", to("a"), "done", to("z")),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → b → c → a is unbounded"))
}

func TestCycleThroughAGate(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("g")),
		"g", retryGate("a"),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"))
}

func TestBranchThatCanNeverBeTaken(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "again", branches(when("count(a.again) < 0", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"))
	// Whatever it counts, even a stage off the cycle.
	l = loaded(stages(
		"a", agent("briefs/a.md", "again", branches(when("attempts(z2) < 0", "a"), always("z2"))),
		"z2", agent("briefs/a.md", "ok", to("z")),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"))
}

func TestSelfLoopReportedOnce(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "again", to("a"), "done", to("z")),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → a is unbounded"))
}

func TestBoundOnOnExhaustedIsNoBound(t *testing.T) {
	l := loaded(stages(
		"a", withExhausted(agent("briefs/a.md", "ok", to("z")), "b"),
		"b", agent("briefs/a.md", "ok", branches(when("count(a.on_exhausted) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → b → a is unbounded"))
}

func TestBoundOnAWaitsNextIsNoBound(t *testing.T) {
	l := loaded(stages(
		"w", &format.WaitStage{For: ptr(time.Second), Next: "a"},
		"a", agent("briefs/a.md", "ok", branches(when("count(w.next) < 3", "w"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("w", "cycle w → a → w is unbounded"))
}

func TestBoundedLoopNotUndoneByALoopThroughAGate(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("b"), "alt", to("g")),
		"g", retryGate("b"),
		"b", agent("briefs/a.md", "again", branches(when("count(a.ok) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"))
}

func TestLoopThroughAGatesTimeout(t *testing.T) {
	g := &format.GateStage{Who: "operator", Timeout: time.Second, OnTimeout: format.OnTimeout{Next: "a"},
		Outcomes: outs("stop", to("z"))}
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("g")), "g", g, "z", end("completed")))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → g → a is unbounded"))
}

func TestLoopThroughAPollGate(t *testing.T) {
	g := &format.GateStage{Poll: &format.Poll{Fact: "demo.ready", Every: time.Second}, Timeout: time.Second,
		OnTimeout: format.OnTimeout{Remind: time.Second}, Outcomes: outs("retry", to("a"), "stop", to("z"))}
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("g")), "g", g, "z", end("completed")))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → g → a is unbounded"))
	// A poll gate stays one even if it also names the operator.
	g.Who = "operator"
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → g → a is unbounded"))
}

func TestDeclaredOutcomeNamedOnTimeoutIsNoAnswer(t *testing.T) {
	g := &format.GateStage{Who: "operator", Timeout: time.Second, OnTimeout: format.OnTimeout{Next: "a"},
		Outcomes: outs("on_timeout", to("z"))}
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("g")), "g", g, "z", end("completed")))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → g → a is unbounded"))
}

func TestDeclaredOutcomeNamedOnExhaustedIsNotTheLabel(t *testing.T) {
	l := loaded(stages(
		"a", withExhausted(agent("briefs/a.md", "on_exhausted", to("z")), "b"),
		"b", agent("briefs/a.md", "ok", branches(when("count(a.on_exhausted) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → b → a is unbounded"))
}

// A check stage's outcomes are declared, so a count of one bounds a loop.
func TestBoundedByACheckOutcome(t *testing.T) {
	var outcomes format.Map[string]
	outcomes.Set("fail", "a")
	outcomes.Set("pass", "z")
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("c")),
		"c", &format.CheckStage{Check: "demo.ready", Outcomes: outcomes},
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → c → a is unbounded"))

	l = loaded(stages(
		"a", agent("briefs/a.md", "ok", branches(when("count(c.fail) < 3", "c"), always("z"))),
		"c", &format.CheckStage{Check: "demo.ready", Outcomes: outcomes},
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"))
}

// attempts() of an action bounds a loop through it; of a gate it bounds
// nothing.
func TestAttemptsOfAnActionOrAGate(t *testing.T) {
	l := loaded(stages(
		"x", &format.ActionStage{Action: "demo.notify", Next: "a"},
		"a", agent("briefs/a.md", "ok", branches(when("attempts(x) < 3", "x"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"))

	l = loaded(stages(
		"g", gate(nil, "yes", to("a")),
		"a", agent("briefs/a.md", "ok", branches(when("attempts(g) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → a is unbounded"))
}

// attempts() of the stage the edge leaves bounds the loop even when the way
// back does not reach it through the edge's target.
func TestAttemptsOfTheStageTheEdgeLeaves(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("b")),
		"b", agent("briefs/a.md", "bad", branches(when("attempts(b) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"))
}

// A way back that goes through the stage attempts() counts passes it; one
// that goes round it does not.
func TestAttemptsOfAStageOnOneWayBack(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("m")),
		"m", agent("briefs/a.md", "ok", to("b")),
		"b", agent("briefs/a.md", "bad", branches(when("attempts(m) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"))

	l = loaded(stages(
		"a", agent("briefs/a.md", "ok", to("m"), "skip", to("b")),
		"m", agent("briefs/a.md", "ok", to("b")),
		"b", agent("briefs/a.md", "bad", branches(when("attempts(m) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → m → b → a is unbounded"))
}

// Only a bound in the guard's top-level and counts, and a guard that does
// not parse bounds nothing.
func TestBoundsOnlyFromATopLevelAnd(t *testing.T) {
	for guard, bounded := range map[string]bool{
		"count(b.bad) < 3 and attempts(b) <= 9": true,
		"count(b.bad) < 3 or attempts(b) > 1":   false,
		"not count(b.bad) >= 3":                 false,
		"3 > count(b.bad)":                      true,
		"count(b.bad) < (":                      false,
	} {
		l := loaded(stages(
			"a", agent("briefs/a.md", "ok", to("b")),
			"b", agent("briefs/a.md", "bad", branches(when(guard, "a"), always("z"))),
			"z", end("completed"),
		))
		var want []diag.Finding
		if !bounded {
			want = append(want, termErr("a", "cycle a → b → a is unbounded"))
		}
		t.Run(guard, func(t *testing.T) { wantEqual(t, only(run(t, l), "termination"), want...) })
	}
}

// Findings come in stage order, one per cycle, each starting at its first
// stage in definition order, even when the search finds them in another.
func TestCyclesInStageOrder(t *testing.T) {
	l := loaded(stages(
		"s", agent("briefs/a.md", "x", to("q"), "y", to("b")),
		"b", agent("briefs/a.md", "ok", to("c")),
		"q", agent("briefs/a.md", "ok", to("q"), "done", to("z")),
		"c", agent("briefs/a.md", "ok", to("b"), "done", to("z")),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"),
		termErr("b", "cycle b → c → b is unbounded"),
		termErr("q", "cycle q → q is unbounded"),
	)
}

// The cycle shown is the first one found along the edges in order, inside
// the component.
func TestCycleShownFollowsTheEdgeOrder(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "x", to("c"), "y", to("b")),
		"b", agent("briefs/a.md", "ok", to("a")),
		"c", agent("briefs/a.md", "ok", to("b"), "done", to("z")),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → c → b → a is unbounded"))
}

// A poll gate's outcome is declared, so a count of it bounds a loop through
// the gate.
func TestBoundedByAPollGateOutcome(t *testing.T) {
	g := &format.GateStage{Poll: &format.Poll{Fact: "demo.ready", Every: time.Second}, Timeout: time.Second,
		OnTimeout: format.OnTimeout{Remind: time.Second},
		Outcomes:  outs("retry", branches(when("count(g.retry) < 3", "a"), always("z")), "stop", to("z"))}
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("g")), "g", g, "z", end("completed")))
	wantEqual(t, only(run(t, l), "termination"))
}

// The way back is searched once per stage, however many ways lead to it.
func TestWayBackThroughADiamond(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "l", to("x"), "r", to("y")),
		"x", agent("briefs/a.md", "ok", to("w")),
		"y", agent("briefs/a.md", "ok", to("w")),
		"w", agent("briefs/a.md", "ok", to("m")),
		"m", agent("briefs/a.md", "ok", to("b")),
		"b", agent("briefs/a.md", "bad", branches(when("attempts(m) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"))
}

// The cycle shown leaves out a side loop the search tried first.
func TestCycleShownBacksOutOfASideLoop(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("b")),
		"b", agent("briefs/a.md", "side", to("d"), "on", to("c")),
		"d", agent("briefs/a.md", "back", to("b"), "done", to("z")),
		"c", agent("briefs/a.md", "ok", to("a"), "done", to("z")),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "termination"), termErr("a", "cycle a → b → c → a is unbounded"))
}

func TestRewindCycleThroughSupervisorBounded(t *testing.T) {
	src := `
format: 1
id: deliver
version: 1
supervisor: operate
start: build
stages:
  build:
    type: agent
    agent: builder
    brief: briefs/build.md
    outcomes:
      built: { next: done }
      blocked: { next: $supervisor }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      rewind: { next: build }
      retry: { next: $resume }
      again: { next: operate }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	wantEqual(t, only(run(t, loadYAML(t, src)), "termination"))
}

func TestCycleNotThroughSupervisorNeedsItsGuard(t *testing.T) {
	// fix and test loop apart from the supervisor.
	apart := `
format: 1
id: deliver
version: 1
supervisor: operate
start: fix
stages:
  fix:
    type: agent
    agent: builder
    brief: briefs/fix.md
    outcomes:
      fixed: { next: test }
  test:
    type: agent
    agent: verifier
    brief: briefs/test.md
    outcomes:
      fail: { next: fix }
      pass: { next: done }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    on_exhausted: failed
    outcomes:
      stop: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	wantEqual(t, only(run(t, loadYAML(t, apart)), "termination"), termErr("fix", "cycle fix → test → fix is unbounded"))

	// The same loop shares its component with the supervisor, which test
	// hands off to and which rewinds to fix; the loop itself still passes
	// no bound.
	shared := strings.Replace(apart, "pass: { next: done }", "pass: { next: done }\n      stuck: { next: $supervisor }", 1)
	shared = strings.Replace(shared, "stop: { next: failed }", "stop: { next: failed }\n      rewind: { next: fix }", 1)
	wantEqual(t, only(run(t, loadYAML(t, shared)), "termination"), termErr("fix", "cycle fix → test → fix is unbounded"))
}
