package checks

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
)

func TestGraphCleanPipeline(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", branches(when("attempts(a) < 2", "a"), always("g"))),
		"g", gate(nil, "yes", to("z"), "no", to("f")),
		"z", end("completed"),
		"f", end("failed"),
	))
	wantEqual(t, only(run(t, l), "graph"))
}

func TestUnreachableStage(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("z")), "z", end("completed"), "orphan", end("completed")))
	wantEqual(t, only(run(t, l), "graph"), graphErr("orphan", "stage orphan is not reachable from start"))
}

func TestOnCancelTargetIsReachable(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md", "ok", to("z")), "z", end("completed"), "c", end("failed")),
		withOnCancel("c"))
	wantEqual(t, only(run(t, l), "graph"))
}

func TestAgentAndGateWithoutOutcomesHaveNoExit(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md"), "z", end("completed")))
	wantContains(t, only(run(t, l), "graph"), graphErr("a", "stage a has no exit"))

	l = loaded(stages("a", agent("briefs/a.md", "ok", to("g")), "g", gate(nil), "z", end("completed")))
	wantEqual(t, only(run(t, l), "graph"),
		graphErr("g", "stage g has no exit"),
		graphErr("z", "stage z is not reachable from start"),
		graphErr("a", "no end is reachable from stage a"),
		graphErr("g", "no end is reachable from stage g"),
	)
}

func TestLoopWithNoWayToAnEnd(t *testing.T) {
	l := loaded(stages(
		"s", agent("briefs/a.md", "ok", to("a"), "done", to("z")),
		"a", agent("briefs/a.md", "ok", to("b")),
		"b", agent("briefs/a.md", "ok", to("a")),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "graph"),
		graphErr("a", "no end is reachable from stage a"),
		graphErr("b", "no end is reachable from stage b"),
	)
}

// A stage that can fail leads to the first failed end unless it has its own
// on_exhausted; a stage that cannot fail does not.
func TestFailingLeadsToTheFailedEnd(t *testing.T) {
	l := loaded(stages(
		"s", agent("briefs/a.md", "ok", to("a"), "done", to("z")),
		"a", agent("briefs/a.md", "ok", to("b")),
		"b", agent("briefs/a.md", "ok", to("a")),
		"z", end("completed"),
		"f", end("failed"),
	))
	wantEqual(t, only(run(t, l), "graph"))

	// s fails to f; b, with its own on_exhausted, does not; a wait for a
	// span cannot fail.
	b := agent("briefs/a.md", "ok", to("s"))
	b.OnExhausted = ptr("s")
	w := &format.WaitStage{For: ptr(time.Minute), Next: "w"}
	l = loaded(stages(
		"s", agent("briefs/a.md", "ok", to("b"), "done", to("w")),
		"b", b,
		"w", w,
		"z", end("completed"),
		"f", end("failed"),
	))
	wantEqual(t, only(run(t, l), "graph"),
		graphErr("z", "stage z is not reachable from start"),
		graphErr("w", "no end is reachable from stage w"),
	)

	w.For, w.Until = nil, "count(s.ok) > 0"
	l.Def.Stages.Set("w", w)
	wantEqual(t, only(run(t, l), "graph"),
		graphErr("z", "stage z is not reachable from start"),
	)

	// A stage with its own on_exhausted has no edge to the failed end, so
	// a failed end nothing else leads to is not reachable.
	b = agent("briefs/a.md", "ok", to("z"))
	b.OnExhausted = ptr("z")
	l = loaded(stages(
		"b", b,
		"z", end("completed"),
		"f", end("failed"),
	), withStart("b"))
	wantEqual(t, only(run(t, l), "graph"),
		graphErr("f", "stage f is not reachable from start"),
	)
}

func TestOutcomeWithoutNext(t *testing.T) {
	l := loaded(stages("a", agent("briefs/a.md", "ok", to(""), "bad", branches()), "z", end("completed")))
	wantContains(t, only(run(t, l), "graph"),
		graphErr("a", "stage a outcome ok has no next"),
		graphErr("a", "stage a outcome bad has no next"),
	)
}

func TestLastBranchMustBeUnconditional(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", branches(when("attempts(a) < 2", "a"), when("attempts(a) < 5", "z"))),
		"z", end("completed"),
	))
	wantEqual(t, only(run(t, l), "graph"),
		graphErr("a", "stage a outcome ok: the last branch must be unconditional"))
}

func TestEdges(t *testing.T) {
	g := &format.GateStage{Timeout: time.Millisecond, OnTimeout: format.OnTimeout{Next: "z"},
		Outcomes: outs("go", branches(when("attempts(g) < 2", "g"), always("z")))}
	a := agent("briefs/a.md", "ok", to("g"), "none", to(""))
	a.OnExhausted = ptr("z")
	c := &format.CheckStage{Check: "k"}
	c.Outcomes.Set("yes", "z")
	c.Outcomes.Set("no", "")
	l := loaded(stages(
		"a", a,
		"g", g,
		"c", c,
		"x", &format.ActionStage{Action: "n", Next: "z"},
		"w", &format.WaitStage{For: ptr(time.Millisecond), Next: "z"},
		"r", gate(nil, "yes", to("z")),
		"z", end("completed"),
	), withOnCancel("z"))
	edges := Edges(l.Def)
	ids := make([]string, len(edges))
	for i, e := range edges {
		ids[i] = e.ID()
	}
	want := []string{"a.ok", "a.on_exhausted", "g.go[0]", "g.go[1]", "g.on_timeout", "c.yes", "x.next", "w.next", "r.yes", "*.on_cancel"}
	if !slices.Equal(ids, want) {
		t.Fatalf("ids %q, want %q", ids, want)
	}
	if e := edges[2]; e.From != "g" || e.Outcome != "go" || e.Branch != 0 || e.To != "g" || e.Guard == nil || *e.Guard != "attempts(g) < 2" || e.Synthetic {
		t.Errorf("edge %+v", e)
	}
	if e := edges[3]; e.Guard != nil || e.Branch != 1 {
		t.Errorf("edge %+v", e)
	}
	synthetic := []bool{false, true, false, false, true, false, true, true, false, true}
	for i, e := range edges {
		if e.Synthetic != synthetic[i] {
			t.Errorf("%s synthetic %v", e.ID(), e.Synthetic)
		}
	}
	if Edges(&format.Definition{}) != nil {
		t.Error("an empty definition has edges")
	}
}

func TestDefaultFailureEdgesReachTheSupervisor(t *testing.T) {
	// operate is reached only when build fails; its own failure goes to the
	// failed end.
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
      loop: { next: operate }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	wantEqual(t, only(run(t, loadYAML(t, src)), "graph"))

	// Without the default edge operate is out of reach.
	src = strings.Replace(src, "supervisor: operate\n", "", 1)
	wantEqual(t, only(run(t, loadYAML(t, src)), "graph"), graphErr("operate", "stage operate is not reachable from start"))
}

func TestSupervisorsFailureLeadsToTheFailedEndOnly(t *testing.T) {
	// operate's only outcome loops; its failure, not a default edge to
	// itself, is the way to an end.
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("z")),
		"s", agent("briefs/a.md", "loop", to("s")),
		"z", end("completed"),
		"f", end("failed"),
	), withSupervisor("s"))
	wantEqual(t, only(run(t, l), "graph"))
	for _, e := range Edges(l.Def) {
		if e.From == "s" && e.Default {
			t.Errorf("the supervisor defaults to itself: %+v", e)
		}
	}
}

func TestEdgesExpandTheSupervisor(t *testing.T) {
	g := gate(nil, "back", to(format.TargetResume), "stop", to("f"))
	g.OnTimeout.Next = format.TargetSupervisor
	c := &format.CheckStage{Check: "k"}
	c.Outcomes.Set("yes", "z")
	s := agent("briefs/a.md", "retry", branches(when("count(s.retry) < 2", format.TargetResume), always("g")))
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("c"), "stuck", to(format.TargetSupervisor)),
		"c", c,
		"x", &format.ActionStage{Action: "n", Next: "w", OnExhausted: ptr("f")},
		"w", &format.WaitStage{Until: "{{inputs.at}}", Next: "z"},
		"v", &format.WaitStage{For: ptr(time.Millisecond), Next: "z"},
		"s", s,
		"g", g,
		"z", end("completed"),
		"f", end("failed"),
	), withSupervisor("s"), withOnCancel("z"))

	if got, want := handoffStages(l.Def), []string{"a", "c", "w", "g"}; !slices.Equal(got, want) {
		t.Fatalf("handoffStages %q, want %q", got, want)
	}
	type row struct {
		id, to        string
		resume, deflt bool
	}
	var got []row
	for _, e := range Edges(l.Def) {
		got = append(got, row{e.ID(), e.To, e.Resume, e.Default})
	}
	want := []row{
		{"a.ok", "c", false, false},
		{"a.stuck", "s", false, false},
		{"a.on_exhausted", "s", false, true},
		{"c.yes", "z", false, false},
		{"c.on_exhausted", "s", false, true},
		{"x.next", "w", false, false},
		{"x.on_exhausted", "f", false, false},
		{"w.next", "z", false, false},
		{"w.on_exhausted", "s", false, true},
		{"v.next", "z", false, false},
		{"s.retry[0]", "a", true, false},
		{"s.retry[0]", "c", true, false},
		{"s.retry[0]", "w", true, false},
		{"s.retry[0]", "g", true, false},
		{"s.retry[1]", "g", false, false},
		{"g.back", "a", true, false},
		{"g.back", "c", true, false},
		{"g.back", "w", true, false},
		{"g.back", "g", true, false},
		{"g.stop", "f", false, false},
		{"g.on_timeout", "s", false, false},
		{"*.on_cancel", "z", false, false},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("edges\n%v\nwant\n%v", got, want)
	}
	for _, e := range Edges(l.Def) {
		if e.ID() == "s.retry[0]" && (e.Guard == nil || *e.Guard != "count(s.retry) < 2") {
			t.Errorf("expanded edge lost its guard: %+v", e)
		}
		if e.Default && (!e.Synthetic || e.Outcome != "on_exhausted" || e.Branch != NoBranch) {
			t.Errorf("default edge %+v", e)
		}
	}

	// Without a supervisor nothing is expanded or added.
	l.Def.Supervisor = nil
	if got := handoffStages(l.Def); got != nil {
		t.Errorf("handoffStages without a supervisor: %q", got)
	}
	for _, e := range Edges(l.Def) {
		if e.Resume || e.Default || e.To == "s" {
			t.Errorf("edge %+v without a supervisor", e)
		}
	}
}

// TestEdgeKeyNamesEachExpandedEdge: the $resume edges of one branch share
// an ID, so the key adds the stage each leads to; every other key is the
// ID, and every key of a definition is distinct.
func TestEdgeKeyNamesEachExpandedEdge(t *testing.T) {
	l := loaded(stages(
		"a", agent("briefs/a.md", "ok", to("b"), "stuck", to(format.TargetSupervisor)),
		"b", agent("briefs/a.md", "ok", to("z")),
		"s", agent("briefs/a.md", "retry", branches(when("count(s.retry) < 2", format.TargetResume), always("f"))),
		"z", end("completed"),
		"f", end("failed"),
	), withSupervisor("s"))
	var got []string
	for _, e := range Edges(l.Def) {
		got = append(got, e.Key())
	}
	want := []string{
		"a.ok", "a.stuck", "a.on_exhausted", "b.ok", "b.on_exhausted",
		"s.retry[0]>a", "s.retry[0]>b", "s.retry[1]",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("keys %q, want %q", got, want)
	}
	if e := (Edge{From: "a-b", Outcome: "go", Branch: NoBranch, To: "c-d", Resume: true}); e.Key() != "a-b.go>c-d" {
		t.Errorf("key %q", e.Key())
	}
}

func TestResumeDoesNotMakeAStageReachable(t *testing.T) {
	// zombie can hand off, so operate's $resume has an edge to it, but
	// $resume returns only to a stage the run has already reached.
	src := `
format: 1
id: deliver
version: 1
supervisor: operate
start: build
stages:
  build: { type: agent, agent: builder, brief: briefs/build.md, outcomes: { built: { next: done } } }
  zombie: { type: agent, agent: builder, brief: briefs/z.md, outcomes: { ok: { next: done } } }
  operate: { type: agent, agent: operator, brief: briefs/operate.md, outcomes: { retry: { next: $resume } } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	wantEqual(t, only(run(t, loadYAML(t, src)), "graph"), graphErr("zombie", "stage zombie is not reachable from start"))
}

func TestPlainEntryIntoTheSupervisorIsAHandoff(t *testing.T) {
	l := loaded(stages(
		"a", withExhausted(agent("briefs/a.md", "stuck", to("s"), "ok", to("z")), "f"),
		"s", agent("briefs/a.md", "again", to("s"), "retry", to(format.TargetResume)),
		"z", end("completed"),
		"f", end("failed"),
	), withSupervisor("s"))
	if got, want := handoffStages(l.Def), []string{"a"}; !slices.Equal(got, want) {
		t.Fatalf("handoffStages %q, want %q", got, want)
	}
}
