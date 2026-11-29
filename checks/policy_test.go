package checks

import (
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
)

func policyErr(stage, msg string) diag.Finding {
	return diag.Finding{Check: "policy", Severity: diag.Error, Stage: stage, Message: msg}
}

var fleetInfo = diag.Finding{Check: "policy", Severity: diag.Info, Message: "providers: fleet"}

func deployer(next string) *format.AgentStage {
	a := agent("briefs/a.md", "ok", to(next))
	a.Deploys = ptr(true)
	return a
}

// answerGate is a gate with one outcome, yes; who is "operator" or empty.
func answerGate(who, next string) *format.GateStage {
	return &format.GateStage{Who: format.Who(who), Timeout: 2 * time.Minute, OnTimeout: format.OnTimeout{Remind: time.Minute},
		Outcomes: outs("yes", to(next))}
}

func TestDeployWithoutAnOperatorGate(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("p")), "p", deployer("z"), "z", end("completed")))
	wantEqual(t, only(run(t, l), "policy"), fleetInfo,
		policyErr("p", "stage p deploys but can be reached without an operator gate: a → p"))
}

func TestOperatorGateOnEveryPath(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("g")),
		"g", answerGate("operator", "p"),
		"p", deployer("z"),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "policy"), fleetInfo)
}

func TestGateNobodyAnswersDoesNotProtect(t *testing.T) {
	l := loaded(stages("g", answerGate("", "p"), "p", deployer("z"), "z", end("completed")))
	wantEqual(t, only(run(t, l), "policy"), fleetInfo,
		policyErr("p", "stage p deploys but can be reached without an operator gate: g → p"))
}

func TestOneUnguardedPathAmongGuardedOnes(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "x", to("g"), "y", to("p")),
		"g", answerGate("operator", "p"),
		"p", deployer("z"),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "policy"), fleetInfo,
		policyErr("p", "stage p deploys but can be reached without an operator gate: a → p"))
}

func TestProviderPolicyIsReported(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("z")), "z", end("completed")))
	wantEqual(t, only(run(t, l), "policy"), fleetInfo)
	l.Def.Providers = format.Providers{Policy: format.PolicyAllow, Allow: []string{"x", "y"}}
	wantEqual(t, only(run(t, l), "policy"), diag.Finding{Check: "policy", Severity: diag.Info, Message: "providers: allow [x, y]"})
	l.Def.Providers = format.Providers{Policy: format.PolicySubscription}
	wantEqual(t, only(run(t, l), "policy"), diag.Finding{Check: "policy", Severity: diag.Info, Message: "providers: subscription"})
}

func TestOperatorGatesTimeoutIsFollowed(t *testing.T) {
	g := &format.GateStage{Who: "operator", Timeout: 2 * time.Minute, OnTimeout: format.OnTimeout{Next: "p"},
		Outcomes: outs("yes", to("z"))}
	l := loaded(stages("g", g, "p", deployer("z"), "z", end("completed")))
	wantEqual(t, only(run(t, l), "policy"), fleetInfo,
		policyErr("p", "stage p deploys but can be reached without an operator gate: g → p"))
}

func TestOnCancelTargetIsARoot(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("z")), "c", deployer("z"), "z", end("completed")),
		withOnCancel("c"))
	wantEqual(t, only(run(t, l), "policy"), fleetInfo,
		policyErr("c", "stage c deploys but can be reached without an operator gate: c"))
}

// The way shown is the first one found breadth first, the shortest, even
// when the edge to the longer one comes later in the file.
func TestDeployPathIsTheFirstFoundBreadthFirst(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "short", to("c"), "long", to("b")),
		"b", agent("briefs/a.md", "ok", to("d")),
		"c", agent("briefs/a.md", "ok", to("p")),
		"d", agent("briefs/a.md", "ok", to("p")),
		"p", deployer("z"),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "policy"), fleetInfo,
		policyErr("p", "stage p deploys but can be reached without an operator gate: a → c → p"))
}

// A declared outcome that happens to be named on_timeout passes an operator
// gate as its timeout edge does; deploys: false and a stage nobody reaches
// are not reported; a start that is not a stage gets the info line only.
func TestPolicyEdgeCases(t *testing.T) {
	g := &format.GateStage{Who: "operator", Timeout: 2 * time.Minute, OnTimeout: format.OnTimeout{Remind: time.Minute},
		Outcomes: outs("on_timeout", to("p"))}
	quiet := agent("briefs/a.md", "ok", to("z"))
	quiet.Deploys = ptr(false)
	l := loaded(stages("g", g, "p", deployer("z"), "q", quiet, "o", deployer("z"), "z", end("completed")))
	wantEqual(t, only(run(t, l), "policy"), fleetInfo,
		policyErr("p", "stage p deploys but can be reached without an operator gate: g → p"))

	l = loaded(stages("p", deployer("z"), "z", end("completed")), withStart("nowhere"))
	wantEqual(t, only(run(t, l), "policy"), fleetInfo)
}

// A start that is not a declared stage ends the policy walk, even when the
// name is one a JavaScript object inherits, such as constructor: the
// deploying cancel target is not reported.
func TestPolicyStartNamedLikeAPrototypeMember(t *testing.T) {
	l := loaded(stages("c", deployer("z"), "z", end("completed")), withStart("constructor"), withOnCancel("c"))
	wantEqual(t, only(run(t, l), "policy"), fleetInfo)
}
