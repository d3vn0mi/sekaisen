package simulate

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
)

var exploreLimits = ExploreOptions{MaxDepth: 40, MaxPaths: 2000}

func exploreFixture(t *testing.T, name string) *format.Loaded {
	t.Helper()
	return load(t, filepath.Join("..", "testdata", "fixtures", "defs", name, "pipeline.yaml"))
}

// handwritten is one of the definitions the reference's tests build by
// editing a fixture in memory, written out as a file.
func handwritten(t *testing.T, name string) *format.Loaded {
	t.Helper()
	return load(t, filepath.Join("..", "testdata", "ts-golden-src", "explore", name, "pipeline.yaml"))
}

func explored(t *testing.T, l *format.Loaded, o ExploreOptions) *ExploreResult {
	t.Helper()
	r, err := Explore(context.Background(), l, o)
	if err != nil {
		t.Fatalf("Explore: %v", err)
	}
	return r
}

// kinds is each problem as "<problem> at <stage>", once each, in
// first-seen order.
func kinds(r *ExploreResult) []string {
	var out []string
	for _, p := range r.Problems {
		if k := p.Problem + " at " + p.Stage; !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

func hasProblem(r *ExploreResult, want ExploreProblem) bool {
	return slices.ContainsFunc(r.Problems, func(p ExploreProblem) bool { return reflect.DeepEqual(p, want) })
}

func TestExploreReviewLoopClean(t *testing.T) {
	r := explored(t, exploreFixture(t, "review-loop"), exploreLimits)
	equal(t, "problems", r.Problems, []ExploreProblem{})
	equal(t, "truncated", r.Truncated, false)
	equal(t, "untaken", r.Coverage.Untaken, []string{})
	equal(t, "taken", r.Coverage.Taken, []string{
		"draft.drafted", "draft.blocked", "check.pass", "check.fail[0]", "check.fail[1]", "publish.approve", "publish.reject",
	})
	if r.Paths <= 10 {
		t.Errorf("%d paths, want more than 10", r.Paths)
	}
}

func TestExploreUnboundedStepLimit(t *testing.T) {
	r := explored(t, exploreFixture(t, "unbounded"), exploreLimits)
	equal(t, "truncated", r.Truncated, false)
	// All defaults: a answers ok, b answers bad, and a is back where it began.
	if want := (ExploreProblem{Path: []string{"a:ok", "b:bad", "a:ok"}, Problem: ProblemStepLimit, Stage: "a"}); !hasProblem(r, want) {
		t.Errorf("no %+v in %+v", want, r.Problems)
	}
	// Every looping path is stuck in the same a-b loop, named by its first stage.
	equal(t, "kinds", kinds(r), []string{"step_limit at a"})
	equal(t, "untaken", r.Coverage.Untaken, []string{})
}

func TestExploreCheckCycleNamesC1(t *testing.T) {
	l := exploreFixture(t, "check-cycle")
	for _, o := range []ExploreOptions{
		{},
		{noPrune: true},
		{noPrune: true, MaxSteps: 200},
		{noPrune: true, MaxSteps: 201},
		{MaxSteps: 201},
	} {
		o.MaxDepth, o.MaxPaths = 3, 2000
		equal(t, "kinds", kinds(explored(t, l, o)), []string{"step_limit at c1"})
	}
}

func TestExploreDeployUngatedPolicy(t *testing.T) {
	r := explored(t, exploreFixture(t, "deploy-ungated"), exploreLimits)
	var policy, other []ExploreProblem
	for _, p := range r.Problems {
		if p.Problem == ProblemPolicy {
			policy = append(policy, p)
		} else {
			other = append(other, p)
		}
	}
	if len(policy) == 0 {
		t.Fatal("no policy problem")
	}
	// Every such path skips the gate; the gated way in is never reported.
	for _, p := range policy {
		if p.Path[0] != "check:ready" {
			t.Errorf("policy path %q does not skip the gate", p.Path)
		}
	}
	if want := (ExploreProblem{Path: []string{"check:ready", "release:released"}, Problem: ProblemPolicy, Stage: "release"}); !hasProblem(r, want) {
		t.Errorf("no %+v", want)
	}
	equal(t, "other problems", len(other), 0)
	equal(t, "untaken", r.Coverage.Untaken, []string{})
}

func TestExploreFailedGuardNoEnd(t *testing.T) {
	// findings is a string: comparing it with a number fails the guard.
	r := explored(t, handwritten(t, "review-loop-no-end"), exploreLimits)
	if want := (ExploreProblem{Path: []string{"draft:drafted", "check:fail"}, Problem: ProblemNoEnd, Stage: "check"}); !hasProblem(r, want) {
		t.Errorf("no %+v in %+v", want, r.Problems)
	}
	for _, p := range r.Problems {
		if p.Problem != ProblemNoEnd {
			t.Errorf("unexpected %+v", p)
		}
	}
}

func TestExploreGateTimeoutIsNoAnswer(t *testing.T) {
	r := explored(t, handwritten(t, "deploy-ungated-timeout"), exploreLimits)
	want := ExploreProblem{Path: []string{"check:unsure", "review:~timeout", "release:released"}, Problem: ProblemPolicy, Stage: "release"}
	if !hasProblem(r, want) {
		t.Errorf("no %+v in %+v", want, r.Problems)
	}
	for _, p := range r.Problems {
		if slices.Contains(p.Path, "review:approve") {
			t.Errorf("an operator's answer reported: %+v", p)
		}
	}
}

func TestExploreDeployMerge(t *testing.T) {
	r := explored(t, exploreFixture(t, "deploy-merge"), exploreLimits)
	// Through rel, both deploys on the path are reported.
	both := []string{"c:go", "rel:shipped", "m:bad", "rel2:shipped"}
	for _, want := range []ExploreProblem{
		{Path: both, Problem: ProblemPolicy, Stage: "rel"},
		{Path: both, Problem: ProblemPolicy, Stage: "rel2"},
		// The route around rel reaches m in the same counters, but clean: it
		// is explored on its own and its deploy reported.
		{Path: []string{"c:alt", "x:ok", "m:bad", "rel2:shipped"}, Problem: ProblemPolicy, Stage: "rel2"},
	} {
		if !hasProblem(r, want) {
			t.Errorf("no %+v", want)
		}
	}
}

func TestExploreMaxSteps1(t *testing.T) {
	r := explored(t, exploreFixture(t, "review-loop"), ExploreOptions{MaxDepth: 0, MaxPaths: 10, MaxSteps: 1})
	if len(r.Problems) != 1 || r.Problems[0].Problem != ProblemStepLimit {
		t.Errorf("problems %+v, want one step_limit", r.Problems)
	}
}

func TestExploreMaxPaths(t *testing.T) {
	r := explored(t, exploreFixture(t, "review-loop"), ExploreOptions{MaxDepth: 40, MaxPaths: 3})
	equal(t, "paths", r.Paths, 3)
	equal(t, "truncated", r.Truncated, true)

	// None at all: nothing simulated, every edge untaken.
	r = explored(t, exploreFixture(t, "review-loop"), ExploreOptions{MaxDepth: 40})
	equal(t, "paths", r.Paths, 0)
	equal(t, "truncated", r.Truncated, true)
	equal(t, "taken", r.Coverage.Taken, []string{})
	equal(t, "untaken", len(r.Coverage.Untaken), 7)
}

func TestExploreMaxDepth0(t *testing.T) {
	r := explored(t, exploreFixture(t, "review-loop"), ExploreOptions{MaxDepth: 0, MaxPaths: 2000})
	equal(t, "paths", r.Paths, 1)
	equal(t, "truncated", r.Truncated, false)
	equal(t, "taken", r.Coverage.Taken, []string{"draft.drafted", "check.pass", "publish.approve"})
}

func TestExploreMaxStepsDefault(t *testing.T) {
	l := exploreFixture(t, "unbounded")
	zero := explored(t, l, ExploreOptions{MaxDepth: 0, MaxPaths: 1, noPrune: true})
	limit := explored(t, l, ExploreOptions{MaxDepth: 0, MaxPaths: 1, noPrune: true, MaxSteps: ExploreMaxSteps})
	equal(t, "zero", zero, limit)
	more := explored(t, l, ExploreOptions{MaxDepth: 0, MaxPaths: 1, noPrune: true, MaxSteps: ExploreMaxSteps + 2})
	if len(more.Problems[0].Path) <= len(zero.Problems[0].Path) {
		t.Errorf("a longer limit took %d decisions, the default %d", len(more.Problems[0].Path), len(zero.Problems[0].Path))
	}
}

// pruneFixtures are the fixtures the pruning test explores both ways.
var pruneFixtures = []string{"review-loop", "fix-loop", "deploy-ungated", "deploy-merge", "check-cycle", "unbounded"}

func TestExplorePruningKeepsFindings(t *testing.T) {
	for _, name := range pruneFixtures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := exploreFixture(t, name)
			limits := ExploreOptions{MaxDepth: 3, MaxPaths: 100_000}
			pruned := explored(t, l, limits)
			limits.noPrune = true
			full := explored(t, l, limits)
			equal(t, "truncated", full.Truncated, false)
			if pruned.Paths > full.Paths {
				t.Errorf("pruned %d paths, unpruned %d", pruned.Paths, full.Paths)
			}
			equal(t, "coverage", pruned.Coverage, full.Coverage)
			equal(t, "kinds", slices.Sorted(slices.Values(kinds(pruned))), slices.Sorted(slices.Values(kinds(full))))
		})
	}
}

// TestExplorePruningAfterAnAnswer: a deploy entered after an operator's
// answer is not ungated, so it does not split the state where the two ways
// into m meet. The reference explores gated-merge in 36 paths.
func TestExplorePruningAfterAnAnswer(t *testing.T) {
	r := explored(t, handwritten(t, "gated-merge"), exploreLimits)
	equal(t, "paths", r.Paths, 36)
	equal(t, "problems", r.Problems, []ExploreProblem{})
	equal(t, "untaken", r.Coverage.Untaken, []string{})
}

// TestExplorePruningBranchedOnce: a state branched once is not branched
// again, even by a later path that reaches it with ticks to spare. The
// slow way into m (a poll gate's two hours) is explored first; the fast
// way reaches the same state later. The reference explores slow-merge in
// 20 paths at these bounds.
func TestExplorePruningBranchedOnce(t *testing.T) {
	r := explored(t, handwritten(t, "slow-merge"), ExploreOptions{MaxDepth: 8, MaxPaths: 2000, MaxSteps: 15})
	equal(t, "paths", r.Paths, 20)
	equal(t, "truncated", r.Truncated, false)
}

func TestExploreErrors(t *testing.T) {
	ctx := context.Background()
	l := exploreFixture(t, "review-loop")
	for _, c := range []struct {
		o    ExploreOptions
		want string
	}{
		{ExploreOptions{MaxDepth: -1, MaxPaths: 1}, "explore: ExploreOptions.MaxDepth must not be negative (-1)"},
		{ExploreOptions{MaxPaths: -1}, "explore: ExploreOptions.MaxPaths must not be negative (-1)"},
		{ExploreOptions{MaxPaths: 1, MaxSteps: -2}, "explore: ExploreOptions.MaxSteps must not be negative (-2)"},
	} {
		if _, err := Explore(ctx, l, c.o); err == nil || err.Error() != c.want {
			t.Errorf("%+v: %v, want %s", c.o, err, c.want)
		}
	}
	if _, err := Explore(ctx, nil, exploreLimits); err == nil || err.Error() != "explore: no definition" {
		t.Errorf("nil definition: %v", err)
	}

	t.Run("fields no minimal value satisfies name the stage and outcome", func(t *testing.T) {
		_, err := Explore(ctx, handwritten(t, "review-loop-unsatisfiable"), exploreLimits)
		want := "check:fail: field url: no minimal string matches pattern ^https://"
		if err == nil || err.Error() != want {
			t.Errorf("%v, want %s", err, want)
		}
	})

	t.Run("inputs no minimal value satisfies", func(t *testing.T) {
		src := reviewLoopWith(t, "    topic: { type: string }", `    topic: { type: string, pattern: "^https://" }`)
		// Before anything is simulated, even with no path to run.
		_, err := Explore(ctx, src, ExploreOptions{})
		want := "inputs: field topic: no minimal string matches pattern ^https://"
		if err == nil || err.Error() != want {
			t.Errorf("%v, want %s", err, want)
		}
	})

	t.Run("a generated answer the engine refuses", func(t *testing.T) {
		// Minimal fields larger than a completion may carry.
		src := reviewLoopWith(t, `fields: { pr_url: string, summary: "string?" }`,
			`fields: { type: object, properties: { pr_url: { type: string, minLength: 70000 } }, required: [pr_url] }`)
		_, err := Explore(ctx, src, exploreLimits)
		if err == nil || !strings.HasPrefix(err.Error(), "explore: a generated answer was refused: completion_refused: draft: fields") {
			t.Errorf("%v", err)
		}
	})

	t.Run("a definition with problems fails as Simulate does", func(t *testing.T) {
		broken := *l
		broken.Problems = []string{"something is wrong"}
		_, want := Simulate(ctx, &broken, &Script{}, Options{})
		_, err := Explore(ctx, &broken, exploreLimits)
		if err == nil || want == nil || err.Error() != want.Error() {
			t.Errorf("%v, want %v", err, want)
		}
	})

	t.Run("an error of the simulation ends the search", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		// unbounded has no inputs: the first simulation meets the error.
		if _, err := Explore(cancelled, exploreFixture(t, "unbounded"), exploreLimits); !errors.Is(err, context.Canceled) || strings.HasPrefix(err.Error(), "inputs") {
			t.Errorf("%v, want context.Canceled", err)
		}
	})
}

// reviewLoopWith is review-loop with old replaced by replacement in its
// pipeline file, with the same briefs.
func reviewLoopWith(t *testing.T, old, replacement string) *format.Loaded {
	t.Helper()
	src := readFile(t, filepath.Join(reviewLoopDir, "pipeline.yaml"))
	if !strings.Contains(src, old) {
		t.Fatalf("review-loop has no %q", old)
	}
	briefs := map[string]string{}
	for _, name := range []string{"draft.md", "check.md"} {
		briefs["briefs/"+name] = readFile(t, filepath.Join(reviewLoopDir, "briefs", name))
	}
	return defFrom(t, strings.Replace(src, old, replacement, 1), briefs)
}

// TestExploreNoChoiceKeepsTheDefault: a decision with no choice at the
// prefix's index keeps its default and is not recorded.
func TestExploreNoChoiceKeepsTheDefault(t *testing.T) {
	l := exploreFixture(t, "review-loop")
	e, err := newExplorer(context.Background(), l, exploreLimits)
	if err != nil {
		t.Fatal(err)
	}
	steps, r, err := e.runPath([]int{99})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "steps", len(steps), 0)
	equal(t, "status", string(r.Status), "completed")
	equal(t, "taken", r.Coverage.Taken, []string{"draft.drafted", "check.pass", "publish.approve"})
}

func TestExploreStuckAt(t *testing.T) {
	l := exploreFixture(t, "review-loop")
	submitted := func(stages ...string) *Result {
		r := &Result{}
		for _, s := range stages {
			r.Log = append(r.Log, LogLine{RunStage: s, Event: "stage_submitted"}, LogLine{RunStage: "run", Event: "stage_submitted"})
		}
		return r
	}
	for _, c := range []struct {
		entered []string
		want    string
	}{
		{nil, ""},
		{[]string{"publish"}, "publish"},
		{[]string{"draft", "draft", "check"}, "check"},
		// One round: everything since the last stage's previous entry.
		{[]string{"publish", "check", "draft", "check"}, "draft"},
		{[]string{"draft", "check", "publish", "check"}, "check"},
		{[]string{"check", "draft", "check", "publish", "draft"}, "draft"},
	} {
		if got := stuckAt(l.Def, submitted(c.entered...)); got != c.want {
			t.Errorf("%q: stuck at %q, want %q", c.entered, got, c.want)
		}
	}
}

func TestExploreJSONEmpty(t *testing.T) {
	r := &ExploreResult{Problems: []ExploreProblem{{Problem: ProblemNoEnd}}}
	b, err := r.JSON()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"paths":0,"truncated":false,"problems":[{"path":[],"problem":"no_end","stage":""}],"coverage":{"taken":[],"untaken":[]}}`
	equal(t, "JSON", string(b), want)
}

// TestExploreDeterministic: two explores of one definition at once give
// the same result.
func TestExploreDeterministic(t *testing.T) {
	for _, name := range []string{"review-loop", "deploy-merge"} {
		l := exploreFixture(t, name)
		var wg sync.WaitGroup
		out := make([][]byte, 2)
		errs := make([]error, 2)
		for i := range out {
			wg.Go(func() {
				r, err := Explore(context.Background(), l, exploreLimits)
				if err != nil {
					errs[i] = err
					return
				}
				out[i], errs[i] = r.JSON()
			})
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out[0], out[1]) {
			t.Errorf("%s: two explores differ\n%s\n%s", name, out[0], out[1])
		}
	}
}

func readFile(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file) //nolint:gosec // a fixture of this repository
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestExploreGuardTerms: the state key reads every count, attempts and
// field term of the branch guards once each, in first-seen order.
func TestExploreGuardTerms(t *testing.T) {
	l := reviewLoopWith(t, `if: "count(check.fail) < 3"`,
		`if: "count(check.fail) < 3 and attempts(draft) < 4 and (count(check.fail) < 9 or check.findings == \"x\")"`)
	equal(t, "terms", guardTerms(l.Def), []guard.Term{
		{Kind: guard.KindCount, Stage: "check", Name: "fail"},
		{Kind: guard.KindAttempts, Stage: "draft"},
		{Kind: guard.KindField, Stage: "check", Name: "findings"},
	})
	if r := explored(t, l, ExploreOptions{MaxDepth: 3, MaxPaths: 2000}); r.Paths < 2 {
		t.Errorf("%d paths", r.Paths)
	}
}
