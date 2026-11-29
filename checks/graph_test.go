package checks

import (
	"slices"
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
