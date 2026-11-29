package checks

import (
	"context"
	"errors"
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
