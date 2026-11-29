package checks

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
)

// Every check reports, in the reference order (checked against it), and host checks come last, in
// registration order, given the definition and the loaded file.
func TestRunOrder(t *testing.T) {
	p := deployer("p")
	p.Turns = format.Turns{Max: 2}
	p.Deadline = ptr(time.Minute)
	l := loaded(stages("p", p, "z", end("completed")), withProblems("/x: bad"), withBriefs("briefs/b.md", "{{nobody.x}}"))
	p.Brief = "briefs/b.md"
	reg := host.NewRegistry()
	var seen []string
	for _, name := range []string{"first", "second"} {
		reg.AddHostCheck(func(_ context.Context, def *format.Definition, got *format.Loaded) ([]diag.Finding, error) {
			if def != l.Def || got != l {
				t.Errorf("host check %s got another definition", name)
			}
			seen = append(seen, name)
			return []diag.Finding{{Check: "host-" + name, Severity: diag.Warning, Message: name}}, nil
		})
	}
	fs := run(t, l, reg)
	wantEqual(t, fs,
		diag.Finding{Check: "schema", Severity: diag.Error, Message: "/x: bad"},
		refErr("p", "brief briefs/b.md: placeholder {{nobody.x}} names neither inputs nor a stage"),
		graphErr("z", "stage z is not reachable from start"),
		graphErr("p", "no end is reachable from stage p"),
		termErr("p", "cycle p → p is unbounded"),
		fleetInfo,
		policyErr("p", "stage p deploys but can be reached without an operator gate: p"),
		timingErr("p", "stage p deadline 60s is below 2 turn(s) of 60s"),
		noFailedEnd("p"),
		diag.Finding{Check: "host-first", Severity: diag.Warning, Message: "first"},
		diag.Finding{Check: "host-second", Severity: diag.Warning, Message: "second"},
	)
	if !slices.Equal(seen, []string{"first", "second"}) {
		t.Fatalf("host checks ran %v", seen)
	}
}

// A host check that fails stops Run: no findings, its error, and the host
// checks after it never run.
func TestHostCheckErrorStopsRun(t *testing.T) {
	l := loaded(stages("a", withExhausted(agent("briefs/a.md", "ok", to("z")), "z"), "z", end("completed")))
	boom := errors.New("boom")
	reg := host.NewRegistry()
	ran := 0
	reg.AddHostCheck(func(context.Context, *format.Definition, *format.Loaded) ([]diag.Finding, error) {
		ran++
		return []diag.Finding{{Check: "host", Severity: diag.Info, Message: "ok"}}, nil
	})
	reg.AddHostCheck(func(context.Context, *format.Definition, *format.Loaded) ([]diag.Finding, error) {
		ran++
		return nil, boom
	})
	reg.AddHostCheck(func(context.Context, *format.Definition, *format.Loaded) ([]diag.Finding, error) {
		t.Error("a host check after the failing one ran")
		return nil, nil
	})
	fs, err := Run(context.Background(), l, Options{Registry: reg})
	if !errors.Is(err, boom) || fs != nil || ran != 2 {
		t.Fatalf("got %v, %v after %d host checks", fs, err, ran)
	}
}

// A host check gets Run's context.
func TestHostCheckGetsTheContext(t *testing.T) {
	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "v")
	reg := host.NewRegistry()
	reg.AddHostCheck(func(c context.Context, _ *format.Definition, _ *format.Loaded) ([]diag.Finding, error) {
		if c.Value(key{}) != "v" {
			t.Error("the host check got another context")
		}
		return nil, nil
	})
	l := loaded(stages("a", withExhausted(agent("briefs/a.md", "ok", to("z")), "z"), "z", end("completed")))
	if _, err := Run(ctx, l, Options{Registry: reg}); err != nil {
		t.Fatal(err)
	}
}

// A definition without stages gets its schema findings only; host checks do
// not run.
func TestNoStagesSkipsHostChecks(t *testing.T) {
	reg := host.NewRegistry()
	reg.AddHostCheck(func(context.Context, *format.Definition, *format.Loaded) ([]diag.Finding, error) {
		t.Error("a host check ran without stages")
		return nil, nil
	})
	l := loaded(stages(), withProblems("/: bad"))
	wantEqual(t, run(t, l, reg), diag.Finding{Check: "schema", Severity: diag.Error, Message: "/: bad"})
}

// A clean pipeline from the fixtures has the info line only.
func TestReviewLoopHasOnlyTheInfoLine(t *testing.T) {
	l, err := format.Load(reviewLoop)
	if err != nil {
		t.Fatal(err)
	}
	wantEqual(t, run(t, l, fullRegistry(t, l.Def)), fleetInfo)
}
