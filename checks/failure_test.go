package checks

import (
	"context"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
)

func noFailedEnd(stage string) diag.Finding {
	return diag.Finding{Check: "failure", Severity: diag.Error, Stage: stage,
		Message: "stage " + stage + " can fail but the pipeline has no failed end"}
}

func failureWarn(stage, msg string) diag.Finding {
	return diag.Finding{Check: "failure", Severity: diag.Warning, Stage: stage, Message: msg}
}

func errorsOf(fs []diag.Finding) []diag.Finding {
	out := []diag.Finding{}
	for _, f := range fs {
		if f.Severity == diag.Error {
			out = append(out, f)
		}
	}
	return out
}

// demoRegistry knows the check demo.ready and the action demo.notify.
func demoRegistry(t *testing.T) *host.Registry {
	t.Helper()
	reg := host.NewRegistry()
	if err := reg.RegisterCheck("demo.ready", func(context.Context, host.StageCtx) (string, error) { return "yes", nil }); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterAction("demo.notify", func(context.Context, host.StageCtx, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestAgentWithNoFailedEndAndNoOnExhausted(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("z")), "z", end("completed")))
	wantEqual(t, only(run(t, l), "failure"), noFailedEnd("a"))
}

func TestOnExhaustedOrAFailedEndSatisfiesFailure(t *testing.T) {
	l := loaded(stages("a", withExhausted(agent("briefs/a.md", "ok", to("z")), "z"), "z", end("completed")))
	wantEqual(t, only(run(t, l), "failure"))
	// A failed end reached only when a stage exhausts is reachable: the graph
	// check counts the edge the file does not write, so Run finds nothing.
	l = loaded(stages("a", agent("briefs/a.md", "ok", to("z")), "z", end("completed"), "failed", end("failed")))
	wantEqual(t, errorsOf(run(t, l)))
}

func TestChecksActionsAndWaitsUntilCanFail(t *testing.T) {
	var outcomes format.Map[string]
	outcomes.Set("yes", "n")
	l := loaded(stages(
		"c", &format.CheckStage{Check: "demo.ready", Outcomes: outcomes},
		"n", &format.ActionStage{Action: "demo.notify", Next: "w"},
		"w", &format.WaitStage{Until: "2030-01-01T00:00:00Z", Next: "f"},
		"f", &format.WaitStage{For: ptr(time.Minute), Next: "g"},
		"g", gate(nil, "yes", to("z")),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l, demoRegistry(t)), "failure"), noFailedEnd("c"), noFailedEnd("n"), noFailedEnd("w"))
}

func TestRetryThatCanNeverApply(t *testing.T) {
	a := agent("briefs/a.md", "ok", to("z"))
	a.Retry = format.RetryPolicy{Max: 2, On: []format.RetryEnding{}}
	l := loaded(stages("a", a, "z", end("completed"), "failed", end("failed")))
	wantEqual(t, only(run(t, l), "failure"), failureWarn("a", "stage a: retry.max > 0 but retry.on is empty"))
}

func TestActionRetryingOnlyEndingsItNeverHas(t *testing.T) {
	action := func(maxRetries int, on ...format.RetryEnding) *format.ActionStage {
		return &format.ActionStage{Action: "demo.notify", Next: "z", Retry: format.RetryPolicy{Max: maxRetries, On: on}}
	}
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("n")),
		"n", action(1, format.RetryNoResult, format.RetryLost),
		"m", action(1, format.RetryNoResult, format.RetryTimeout),
		"o", action(0, format.RetryLost),
		"z", end("completed"),
		"failed", end("failed"),
	))
	wantEqual(t, only(run(t, l, demoRegistry(t)), "failure"), failureWarn("n",
		"stage n: retry.on lists only no_result, lost, which an action stage never ends with; an action ends turn_error or timeout"))
}

// The findings come stage by stage, each stage's warnings before its error.
func TestFailureFindingsInStageOrder(t *testing.T) {
	a := agent("briefs/a.md", "ok", to("b"))
	a.Retry = format.RetryPolicy{Max: 1}
	b := agent("briefs/a.md", "ok", to("z"))
	b.Retry = format.RetryPolicy{Max: 1, On: []format.RetryEnding{"bogus"}}
	l := loaded(stages("a", a, "b", b, "z", end("completed")))
	wantEqual(t, only(run(t, l), "failure"),
		failureWarn("a", "stage a: retry.max > 0 but retry.on is empty"),
		noFailedEnd("a"),
		failureWarn("b", "stage b: retry.on lists only bogus, which an agent stage never ends with; an agent ends no_result or lost or timeout or turn_error"),
		noFailedEnd("b"),
	)
}

var noFailedEndForSupervisor = diag.Finding{Check: "failure", Severity: diag.Error,
	Message: "the pipeline has a supervisor but no failed end"}

func TestStagesDefaultToTheSupervisor(t *testing.T) {
	// No stage but the supervisor needs a failed end of its own: build and
	// ready go to operate, which names its on_exhausted. The pipeline still
	// needs a failed end for hand-offs past the budget.
	src := `
format: 1
id: deliver
version: 1
supervisor: operate
start: ready
stages:
  ready:
    type: check
    check: demo.ready
    outcomes: { yes: build }
  build:
    type: agent
    agent: builder
    brief: briefs/build.md
    outcomes:
      built: { next: done }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    on_exhausted: done
    outcomes:
      retry: { next: $resume }
  done: { type: end, status: completed }
`
	wantEqual(t, only(run(t, loadYAML(t, src), demoRegistry(t)), "failure"), noFailedEndForSupervisor)

	// With a failed end nothing is missing.
	src += "  failed: { type: end, status: failed }\n"
	wantEqual(t, only(run(t, loadYAML(t, src), demoRegistry(t)), "failure"))
}

func TestSupervisorItselfStillNeedsAFailedEnd(t *testing.T) {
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
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      retry: { next: $resume }
  done: { type: end, status: completed }
`
	wantEqual(t, only(run(t, loadYAML(t, src)), "failure"), noFailedEndForSupervisor, noFailedEnd("operate"))
}

func TestEmptyOnExhaustedKeepsItsMeaningUnderASupervisor(t *testing.T) {
	a := agent("briefs/a.md", "ok", to("z"))
	a.OnExhausted = ptr("")
	l := loaded(stages("a", a, "s", agent("briefs/a.md", "ok", to("z")), "z", end("completed"), "f", end("failed")),
		withSupervisor("s"))
	for _, e := range Edges(l.Def) {
		if e.From == "a" && e.Default {
			t.Errorf("a has a default edge %+v", e)
		}
	}
	wantEqual(t, only(run(t, l), "failure"))
}
