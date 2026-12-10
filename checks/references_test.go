package checks

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
)

func TestReviewLoopIsClean(t *testing.T) {
	l, err := format.Load(reviewLoop)
	if err != nil {
		t.Fatal(err)
	}
	reg := host.NewRegistry()
	for _, name := range []string{"demo.ready"} {
		if err := reg.RegisterCheck(name, func(context.Context, host.StageCtx) (string, error) { return "", nil }); err != nil {
			t.Fatal(err)
		}
	}
	var noisy []diag.Finding
	for _, f := range run(t, l, reg) {
		if f.Severity != diag.Info {
			noisy = append(noisy, f)
		}
	}
	wantEqual(t, noisy)
}

func TestSchemaProblemsAreSchemaErrors(t *testing.T) {
	l := loaded(stages("a", end("completed")), withProblems("/id: must be string"))
	wantContains(t, run(t, l), diag.Finding{Check: "schema", Severity: diag.Error, Message: "/id: must be string"})
}

func TestNoStagesReportsOnlySchemaProblems(t *testing.T) {
	l := loaded(stages(), withProblems("yaml: bad"), withStart(""))
	wantEqual(t, run(t, l), diag.Finding{Check: "schema", Severity: diag.Error, Message: "yaml: bad"})
}

func TestRunStopsOnACanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fs, err := Run(ctx, loaded(stages("z", end("completed"))), Options{})
	if !errors.Is(err, context.Canceled) || fs != nil {
		t.Fatalf("got %v, %v", fs, err)
	}
}

func TestMissingNextTarget(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("ghost")), "z", end("completed")))
	wantContains(t, only(run(t, l), "references"),
		refErr("a", "stage a outcome ok: next target ghost does not exist"))
}

func TestMissingBranchTarget(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", branches(when("attempts(a) < 2", "ghost"), always("z"))),
		"z", end("completed"),
	))
	wantContains(t, only(run(t, l), "references"),
		refErr("a", "stage a outcome ok branch 0: next target ghost does not exist"))
}

func TestStartOnCancelOnTimeoutOnExhaustedMustExist(t *testing.T) {
	g := &format.GateStage{Timeout: time.Second, OnTimeout: format.OnTimeout{Next: "g1"}, Outcomes: outs("go", to("z"))}
	a := agent("briefs/a.md", "ok", to("z"))
	a.OnExhausted = ptr("g2")
	x := &format.ActionStage{Action: "demo.notify", Next: "g5", OnExhausted: ptr("g6")}
	l := loaded(stages("g", g, "a", a, "x", x, "z", end("completed")), withOnCancel("g3"), withStart("g4"))
	reg := host.NewRegistry()
	if err := reg.RegisterAction("demo.notify", func(context.Context, host.StageCtx, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	wantEqual(t, only(run(t, l, reg), "references"),
		refErr("", "start: stage g4 does not exist"),
		refErr("", "onCancel: target g3 does not exist"),
		refErr("g", "stage g onTimeout: next target g1 does not exist"),
		refErr("a", "stage a onExhausted: next target g2 does not exist"),
		refErr("x", "stage x outcome next: next target g5 does not exist"),
		refErr("x", "stage x onExhausted: next target g6 does not exist"),
	)
}

func unregistered() *format.Loaded {
	return loaded(stages(
		"c", &format.CheckStage{Check: "demo.ready", Outcomes: func() format.Map[string] {
			var m format.Map[string]
			m.Set("yes", "x")
			return m
		}()},
		"x", &format.ActionStage{Action: "demo.notify", Next: "g"},
		"g", &format.GateStage{Poll: &format.Poll{Fact: "demo.fact", Every: time.Second}, Timeout: time.Second,
			OnTimeout: format.OnTimeout{Remind: time.Second}, Outcomes: outs("go", to("z"))},
		"z", end("completed"),
	))
}

func TestUnregisteredNamesAreErrors(t *testing.T) {
	want := []diag.Finding{
		refErr("c", "check demo.ready is not registered by the host"),
		refErr("x", "action demo.notify is not registered by the host"),
		refErr("g", "fact demo.fact is not registered by the host"),
	}
	wantEqual(t, only(run(t, unregistered()), "references"), want...)
	// A nil registry is an empty one, and an unknown severity means error.
	fs, err := Run(context.Background(), unregistered(), Options{UnregisteredAs: diag.Info})
	if err != nil {
		t.Fatal(err)
	}
	wantEqual(t, only(fs, "references"), want...)
}

func TestUnregisteredNamesAsWarnings(t *testing.T) {
	fs, err := Run(context.Background(), unregistered(), Options{UnregisteredAs: diag.Warning})
	if err != nil {
		t.Fatal(err)
	}
	wantEqual(t, only(fs, "references"),
		refWarn("c", "check demo.ready is not registered by the host"),
		refWarn("x", "action demo.notify is not registered by the host"),
		refWarn("g", "fact demo.fact is not registered by the host"),
	)
}

func TestRegisteredNamesAreAccepted(t *testing.T) {
	reg := host.NewRegistry()
	errs := []error{
		reg.RegisterCheck("demo.ready", func(context.Context, host.StageCtx) (string, error) { return "yes", nil }),
		reg.RegisterAction("demo.notify", func(context.Context, host.StageCtx, string) error { return nil }),
		reg.RegisterFact("demo.fact", func(context.Context, host.StageCtx) (bool, error) { return true, nil }),
	}
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	wantEqual(t, only(run(t, unregistered(), reg), "references"))
}

func TestMissingBrief(t *testing.T) {
	l := loaded(stages("a", agent("briefs/none.md", "ok", to("z")), "z", end("completed")))
	wantEqual(t, only(run(t, l), "references"), refErr("a", "brief briefs/none.md does not exist"))
}

func TestPlaceholderNamingNeitherInputsNorAStage(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("z")), "z", end("completed")),
		withBriefs("briefs/a.md", "hello {{nope.x}} and {{inputs.topic}} {{inputs}} {{}} {{a}}"))
	wantEqual(t, only(run(t, l), "references"),
		refErr("a", "brief briefs/a.md: placeholder {{nope.x}} names neither inputs nor a stage"),
		refErr("a", "brief briefs/a.md: placeholder {{inputs}} names neither inputs nor a stage"),
		refErr("a", "brief briefs/a.md: placeholder {{}} names neither inputs nor a stage"),
		refErr("a", "brief briefs/a.md: placeholder {{a}} names neither inputs nor a stage"),
	)
}

func TestEngineFilledPlaceholdersAreAccepted(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("z")), "z", end("completed")),
		withBriefs("briefs/a.md", "run {{run.id}}: {{ stage.outcomes }}"))
	wantEqual(t, only(run(t, l), "references"))
}

// A placeholder is matched as JavaScript matches it: the braces hold no
// brace, the name is trimmed of JavaScript's whitespace (U+00A0 and U+FEFF
// included, U+0085 not), and each name is reported once per text.
func TestPlaceholderScanning(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("z")), "z", end("completed")),
		withBriefs("briefs/a.md", "{{{ nope.a }}} {{\u00a0\ufeffrun.id\u3000}} {{\u0085run.id}} {{nope.a}} {{ x {{ y }} }} {{inputs.\n t}}"))
	wantEqual(t, only(run(t, l), "references"),
		refErr("a", "brief briefs/a.md: placeholder {{nope.a}} names neither inputs nor a stage"),
		refErr("a", "brief briefs/a.md: placeholder {{\u0085run.id}} names neither inputs nor a stage"),
		refErr("a", "brief briefs/a.md: placeholder {{y}} names neither inputs nor a stage"),
	)
}

func TestPlaceholderOffSomePathIsAWarning(t *testing.T) {
	l := loaded(stages(
		"s", agent("briefs/s.md", "a", to("x"), "b", to("y")),
		"x", agent("briefs/x.md", "ok", to("m")),
		"y", agent("briefs/y.md", "ok", to("m")),
		"m", agent("briefs/m.md", "ok", to("z")),
		"z", end("completed"),
		"orphan", agent("briefs/m.md", "ok", to("z")),
	), withBriefs(
		"briefs/s.md", "{{s.v}}",
		"briefs/x.md", "{{x.v}} {{s.v}}",
		"briefs/y.md", "",
		"briefs/m.md", "{{x.v}} {{s.v}} {{m.v}}",
	))
	// The orphan reads the same brief, but a stage that cannot be reached
	// has no paths to be off.
	wantEqual(t, only(run(t, l), "references"),
		refWarn("m", "brief briefs/m.md: placeholder {{x.v}} names stage x, which is not on every path to m"))
}

func TestGuardSyntaxError(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", branches(when("count(", "z"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "references"),
		refErr("a", `stage a outcome ok branch 0: expected a stage name (column 7)`))
}

// An empty guard is still a guard: it is parsed and refused.
func TestEmptyGuard(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", branches(when("", "z"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "references"),
		refErr("a", "stage a outcome ok branch 0: expected a value (column 1)"))
}

func TestGuardNamingAnUnknownStage(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", branches(when("count(ghost.x) < 2 and inputs.n > 1", "z"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "references"),
		refErr("a", "stage a outcome ok branch 0: guard names unknown stage ghost"))
}

func gatePrompt(prompt string) *format.GateStage {
	return gate(&prompt, "yes", to("z"))
}

func TestGatePromptUnknownName(t *testing.T) {
	l := loaded(stages("g", gatePrompt("Ship {{nothing}}?"), "z", end("completed")))
	wantEqual(t, only(run(t, l), "references"),
		refErr("g", "gate prompt: placeholder {{nothing}} names neither inputs nor a stage"))
}

func TestGatePromptStageOffSomePath(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "x", to("g"), "y", to("b")),
		"b", agent("briefs/a.md", "ok", to("g")),
		"g", gatePrompt("Result {{b.pr}}"),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "references"),
		refWarn("g", "gate prompt: placeholder {{b.pr}} names stage b, which is not on every path to g"))
}

func TestGatePromptInputsAndDominatingStagesPass(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("g")),
		"g", gatePrompt("{{inputs.topic}} {{a.pr}} {{g.x}}"),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "references"))
}

func TestGuardCountsAnUndeclaredOutcome(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", branches(when("count(a.nope) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "references"),
		refErr("a", "stage a outcome ok branch 0: guard counts undeclared outcome a.nope"))
}

func TestGuardAttemptsOfAStageThatIsNotAnAgentOrAction(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", branches(when("attempts(z) < 3", "a"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "references"),
		refErr("a", "stage a outcome ok branch 0: guard attempts names stage z, which is not an agent or action stage"))
}

// Each term is reported where it occurs, repeats included, counts and
// attempts interleaved; unknown stages follow, once each. Field terms are
// only checked for their stage.
func TestGuardFindingsOrder(t *testing.T) {
	g := "count(z.a) < 1 and attempts(z) < 2 and ghost.f == 1 and count(z.a) < 3 and count(c.yes) < 1 and count(c.no) < 1 and count(other.x) < 1 and ghost.g == 2"
	c := &format.CheckStage{Check: "demo.ready"}
	c.Outcomes.Set("yes", "z")
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", branches(when(g, "a"), always("c"))),
		"c", c,
		"z", end("completed"),
	))
	where := "stage a outcome ok branch 0: "
	wantEqual(t, only(run(t, l), "references"),
		refErr("a", where+"guard counts undeclared outcome z.a"),
		refErr("a", where+"guard attempts names stage z, which is not an agent or action stage"),
		refErr("a", where+"guard counts undeclared outcome z.a"),
		refErr("a", where+"guard counts undeclared outcome c.no"),
		refErr("a", where+"guard names unknown stage ghost"),
		refErr("a", where+"guard names unknown stage other"),
		refErr("c", "check demo.ready is not registered by the host"),
	)
}

// The reference implementation looks stage ids up with JavaScript's `in`,
// which also finds Object.prototype's names, so a target named constructor
// "exists" there. That is not ported: only declared stages exist.
func TestPrototypeNamesAreNotStages(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", branches(when("count(constructor.x) < 1", "constructor"), always("z"))),
		"z", end("completed"),
	), withBriefs("briefs/a.md", "{{constructor.name}}"))
	wantEqual(t, only(run(t, l), "references"),
		refErr("a", "stage a outcome ok branch 0: next target constructor does not exist"),
		refErr("a", "stage a outcome ok branch 0: guard names unknown stage constructor"),
		refErr("a", "brief briefs/a.md: placeholder {{constructor.name}} names neither inputs nor a stage"),
	)
}

func TestGuardCountsAGateOutcome(t *testing.T) {
	l := loaded(stages(
		"g", gate(nil, "yes", branches(when("count(g.yes) < 2 and count(g.no) < 2", "g"), always("z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "references"),
		refErr("g", "stage g outcome yes branch 0: guard counts undeclared outcome g.no"))
}

// supervised is a pipeline whose supervisor, operate, can resume the stage
// that handed off, rewind to build or escalate to the gate ask, which can
// resume too.
const supervised = `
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
      built: { next: test }
      blocked: { next: $supervisor }
  test:
    type: agent
    agent: verifier
    brief: briefs/test.md
    outcomes:
      pass: { next: done }
      fail:
        next:
          - { if: "count(test.fail) < 3", to: build }
          - { to: $supervisor }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      retry:
        fields: { note: string }
        next:
          - { if: "count(operate.retry) < 3", to: $resume }
          - { to: ask }
      rewind: { fields: { note: string }, next: build }
      cancel: { next: canceled }
      escalate: { next: ask }
  ask:
    type: gate
    who: operator
    prompt: "{{handoff.stage}} needs a decision: {{operate.note}}"
    timeout: 24h
    outcomes:
      retry: { next: $resume }
      abandon: { next: failed }
  done: { type: end, status: completed }
  canceled: { type: end, status: canceled }
  failed: { type: end, status: failed }
`

func TestSupervisedPipelineIsClean(t *testing.T) {
	l := loadYAML(t, supervised, "briefs/operate.md",
		"{{handoff.stage}} {{handoff.ending}} {{handoff.outcome}} {{handoff.reason}} {{handoff.attempts}} {{handoff.fields}}")
	var noisy []diag.Finding
	for _, f := range run(t, l) {
		if f.Severity != diag.Info {
			noisy = append(noisy, f)
		}
	}
	wantEqual(t, noisy)
}

// A supervisor that names no agent stage is reported once: no $resume is
// measured against its reach.
func TestSupervisorMustBeAnAgentStageOfTheDefinition(t *testing.T) {
	missing := strings.Replace(supervised, "supervisor: operate", "supervisor: ghost", 1)
	wantEqual(t, only(run(t, loadYAML(t, missing)), "references"),
		refErr("", "supervisor: stage ghost does not exist"))
	gated := strings.Replace(supervised, "supervisor: operate", "supervisor: { stage: ask, max: 2 }", 1)
	wantEqual(t, only(run(t, loadYAML(t, gated)), "references"),
		refErr("", "supervisor: stage ask is not an agent stage"),
		refWarn("ask", "gate prompt: placeholder {{operate.note}} names stage operate, which is not on every path to ask"))
}

func TestDollarTargetsNeedASupervisor(t *testing.T) {
	src := strings.Replace(supervised, "supervisor: operate\n", "", 1)
	src = strings.Replace(src, "{{handoff.stage}} needs", "it needs", 1)
	wantEqual(t, only(run(t, loadYAML(t, src)), "references"),
		refErr("build", "stage build outcome blocked: next target $supervisor, but the pipeline has no supervisor"),
		refErr("test", "stage test outcome fail branch 1: next target $supervisor, but the pipeline has no supervisor"),
		refErr("operate", "stage operate outcome retry branch 0: next target $resume, but the pipeline has no supervisor"),
		refErr("ask", "stage ask outcome retry: next target $resume, but the pipeline has no supervisor"))
}

func TestResumeOnlyWithinTheSupervisorsReach(t *testing.T) {
	// fix is an agent after the supervisor, so its gate review is outside
	// the reach; build's own $resume is too.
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
      again: { next: $resume }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      fix: { next: fix }
      ask: { next: ask }
      lost: { next: ghost }
  fix:
    type: agent
    agent: builder
    brief: briefs/fix.md
    outcomes:
      fixed: { next: review }
  review:
    type: gate
    who: operator
    timeout: 1h
    outcomes:
      again: { next: $resume }
  ask:
    type: gate
    who: operator
    timeout: 1h
    on_timeout: { next: $resume }
    outcomes:
      again: { next: $resume }
      more: { next: wait }
  wait:
    type: gate
    who: operator
    timeout: 1h
    outcomes:
      again: { next: $resume }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	wantEqual(t, only(run(t, loadYAML(t, src)), "references"),
		refErr("build", "stage build outcome again: next target $resume is outside the supervisor's reach"),
		refErr("operate", "stage operate outcome lost: next target ghost does not exist"),
		refErr("review", "stage review outcome again: next target $resume is outside the supervisor's reach"),
		refErr("ask", "stage ask onTimeout: next target $resume is allowed only on an outcome"))
}

func TestSupervisorCannotHandOffToItself(t *testing.T) {
	src := strings.Replace(supervised, "cancel: { next: canceled }", "cancel: { next: $supervisor }", 1)
	src = strings.Replace(src, "agent: operator\n", "agent: operator\n    on_exhausted: $supervisor\n", 1)
	wantEqual(t, only(run(t, loadYAML(t, src)), "references"),
		refErr("operate", "stage operate outcome cancel: next target $supervisor is the supervisor itself"),
		refErr("operate", "stage operate onExhausted: next target $supervisor is the supervisor itself"))
}

func TestSupervisorCannotNameItself(t *testing.T) {
	src := strings.Replace(supervised, "cancel: { next: canceled }", "cancel: { next: operate }", 1)
	src = strings.Replace(src, "- { to: ask }", "- { to: operate }", 1)
	src = strings.Replace(src, "agent: operator\n", "agent: operator\n    on_exhausted: operate\n", 1)
	wantEqual(t, only(run(t, loadYAML(t, src)), "references"),
		refErr("operate", "stage operate outcome retry branch 1: next target operate is the supervisor itself"),
		refErr("operate", "stage operate outcome cancel: next target operate is the supervisor itself"),
		refErr("operate", "stage operate onExhausted: next target operate is the supervisor itself"))
}

func TestHandoffPlaceholders(t *testing.T) {
	brief := "{{handoff.stage}} {{ handoff.ending }} {{handoff.outcome}} {{handoff.reason}} {{handoff.attempts}} {{handoff.fields}} {{handoff.nope}} {{handoff}}"
	wantEqual(t, only(run(t, loadYAML(t, supervised, "briefs/build.md", brief)), "references"),
		refErr("build", "brief briefs/build.md: placeholder {{handoff.nope}} is not a hand-off value"),
		refErr("build", "brief briefs/build.md: placeholder {{handoff}} names neither inputs nor a stage"))

	// Without a supervisor there is no hand-off to read.
	src := strings.Replace(supervised, "supervisor: operate\n", "", 1)
	src = strings.ReplaceAll(src, "$supervisor", "operate")
	src = strings.ReplaceAll(src, "$resume", "build")
	wantEqual(t, only(run(t, loadYAML(t, src, "briefs/build.md", "{{handoff.stage}}")), "references"),
		refErr("build", "brief briefs/build.md: placeholder {{handoff.stage}} names neither inputs nor a stage"),
		refErr("ask", "gate prompt: placeholder {{handoff.stage}} names neither inputs nor a stage"))
}

func TestDollarNamesInCheckOutcomes(t *testing.T) {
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
    outcomes: { yes: done, no: $supervisor, later: $resume, odd: $foo }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      retry: { next: $resume }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	wantEqual(t, only(run(t, loadYAML(t, src), demoRegistry(t)), "references"),
		refErr("ready", "stage ready outcome later: next target $resume is outside the supervisor's reach"),
		refErr("ready", "stage ready outcome odd: next target $foo does not exist"))
}

func TestStartAndOnCancelAreNeverDollarNames(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("z")),
		"z", end("completed"),
		"f", end("failed"),
	), withSupervisor("a"), withStart(format.TargetSupervisor), withOnCancel(format.TargetResume))
	wantEqual(t, only(run(t, l), "references"),
		refErr("", "start: stage $supervisor does not exist"),
		refErr("", "onCancel: target $resume does not exist"))
}

func TestFieldAvailabilityIgnoresResume(t *testing.T) {
	// build reads a field of check; the only way to build that misses check
	// is operate's $resume, which returns only to a stage already reached.
	src := `
format: 1
id: deliver
version: 1
supervisor: operate
start: plan
stages:
  plan:
    type: agent
    agent: planner
    brief: briefs/plan.md
    outcomes:
      planned: { next: check }
  check:
    type: agent
    agent: verifier
    brief: briefs/check.md
    outcomes:
      ok: { fields: { x: string }, next: build }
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
      rewind: { next: plan }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	wantEqual(t, only(run(t, loadYAML(t, src, "briefs/build.md", "{{check.x}}")), "references"))

	// An ordinary edge out of the supervisor is followed.
	src = strings.Replace(src, "rewind: { next: plan }", "rewind: { next: build }", 1)
	wantEqual(t, only(run(t, loadYAML(t, src, "briefs/build.md", "{{check.x}}")), "references"),
		refWarn("build", "brief briefs/build.md: placeholder {{check.x}} names stage check, which is not on every path to build"))
}

func TestResumeOnlyWhereTheSupervisorDominates(t *testing.T) {
	// ask is a gate after the supervisor, but build also leads to it
	// without one: a run there may have no hand-off to resume.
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
      unsure: { next: ask }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      retry: { next: $resume }
      escalate: { next: ask }
  ask:
    type: gate
    who: operator
    timeout: 1h
    outcomes:
      retry: { next: $resume }
      abandon: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	outside := refErr("ask", "stage ask outcome retry: next target $resume is outside the supervisor's reach")
	wantEqual(t, only(run(t, loadYAML(t, src)), "references"), outside)

	// Only the supervisor leads to ask: it may resume.
	dominated := strings.Replace(src, "      unsure: { next: ask }\n", "", 1)
	wantEqual(t, only(run(t, loadYAML(t, dominated)), "references"))

	// The cancel path is a way in too.
	canceled := strings.Replace(dominated, "start: build\n", "start: build\non_cancel: ask\n", 1)
	wantEqual(t, only(run(t, loadYAML(t, canceled)), "references"), outside)
}

func TestSupervisorCannotBeTheStartStage(t *testing.T) {
	// A run that started at the supervisor would have no hand-off to read
	// or resume.
	src := strings.Replace(supervised, "start: build", "start: operate", 1)
	wantEqual(t, only(run(t, loadYAML(t, src)), "references"),
		refErr("", "supervisor: stage operate cannot be the start stage"))
}

func TestResumeReachStopsAtStagesThatHandOff(t *testing.T) {
	// review is an agent after the supervisor that never hands off: it
	// names its own on_exhausted.
	agentAfter := `
format: 1
id: deliver
version: 1
supervisor: operate
start: build
stages:
  build: { type: agent, agent: builder, brief: briefs/build.md, outcomes: { built: { next: done } } }
  operate: { type: agent, agent: operator, brief: briefs/operate.md, outcomes: { review: { next: review } } }
  review:
    type: agent
    agent: verifier
    brief: briefs/r.md
    on_exhausted: failed
    outcomes: { ok: { next: $resume } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	wantEqual(t, only(run(t, loadYAML(t, agentAfter)), "references"))

	// ask hands off on its timeout, so neither it nor the gate after it is
	// in the reach.
	gateAfter := `
format: 1
id: deliver
version: 1
supervisor: operate
start: build
stages:
  build: { type: agent, agent: builder, brief: briefs/build.md, outcomes: { built: { next: done } } }
  operate: { type: agent, agent: operator, brief: briefs/operate.md, outcomes: { ask: { next: ask } } }
  ask:
    type: gate
    who: operator
    timeout: 1h
    on_timeout: { next: $supervisor }
    outcomes: { more: { next: more }, back: { next: $resume } }
  more:
    type: gate
    who: operator
    timeout: 1h
    outcomes: { again: { next: $resume }, stop: { next: failed } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	wantEqual(t, only(run(t, loadYAML(t, gateAfter)), "references"),
		refErr("ask", "stage ask outcome back: next target $resume is outside the supervisor's reach"),
		refErr("more", "stage more outcome again: next target $resume is outside the supervisor's reach"))
}

func TestSupervisorCannotBeTheOnCancelStage(t *testing.T) {
	src := strings.Replace(supervised, "start: build", "start: build\non_cancel: operate", 1)
	wantEqual(t, only(run(t, loadYAML(t, src)), "references"),
		refErr("", "supervisor: stage operate cannot be the on_cancel stage"))
}
