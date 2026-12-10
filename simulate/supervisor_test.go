package simulate

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/store"
)

const supervisedDir = "../testdata/fixtures/defs/supervised"

// supervisedBriefs gives every stage of a supervised test pipeline a brief.
var supervisedBriefs = map[string]string{
	"briefs/build.md":   "Build.\n",
	"briefs/test.md":    "Test.\n",
	"briefs/operate.md": "Decide.\n",
}

// TestSimulateSupervisorScript: a script answers the supervisor like any
// agent stage. The two $resume edges of operate's first retry branch are
// two edges of the coverage, each taken when the run resumes its stage.
func TestSimulateSupervisorScript(t *testing.T) {
	l, s := loadScript(t, filepath.Join(supervisedDir, "pipeline.yaml"), filepath.Join(supervisedDir, "scripts", "resume.yaml"))
	r, sim, err := simulate(context.Background(), l, s, Options{})
	if err != nil {
		t.Fatal(err)
	}
	// The supervisor's brief reads the hand-off; the stage it resumes reads
	// its note above its own brief.
	var messages []string
	for _, turn := range sim.harness.newTurns() {
		messages = append(messages, turn.message)
	}
	if len(messages) != 6 {
		t.Fatalf("%d turns: %q", len(messages), messages)
	}
	for i, want := range map[int]string{
		1: "build handed off (no_result). Retry it, rewind, cancel or escalate.\n",
		2: "The pipeline's supervisor sent this stage back with a note:\nthe build server was down\n\nBuild the change",
		4: "test handed off (no_result). Retry it, rewind, cancel or escalate.\n",
		5: "The pipeline's supervisor sent this stage back with a note:\nrun the flaky suite again\n\nTest the change",
	} {
		if !strings.HasPrefix(messages[i], want) {
			t.Errorf("turn %d:\n%s\nwant a start of\n%s", i+1, messages[i], want)
		}
	}
	equal(t, "status", r.Status, store.RunCompleted)
	equal(t, "taken", r.Coverage.Taken, []string{
		"build.built", "build.on_exhausted", "test.pass", "test.on_exhausted",
		"operate.retry[0]>build", "operate.retry[0]>test",
	})
	equal(t, "untaken", r.Coverage.Untaken, []string{
		"build.blocked", "test.fail[0]", "test.fail[1]", "operate.retry[1]", "operate.rewind",
		"operate.cancel", "operate.escalate", "ask.retry>build", "ask.retry>test", "ask.abandon",
	})
	b, err := r.JSON()
	if err != nil {
		t.Fatal(err)
	}
	sameGolden(t, filepath.Join("testdata", "supervised", "resume.json"), indentedJSON(t, b))
}

// TestSimulateHandoffLimitTakesNoEdge: past the budget a hand-off goes to
// the failed end, which no edge of the definition leads to, so the edge
// into the supervisor it would have taken stays untaken.
func TestSimulateHandoffLimitTakesNoEdge(t *testing.T) {
	l := defFrom(t, `format: 1
id: limit
version: 1
supervisor: { stage: operate, max: 1 }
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
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`, supervisedBriefs)
	s := parse(t, l, `stages:
  build: [{ outcome: blocked }, { ending: no_result }]
  operate: [{ outcome: rewind }]
`)
	r, err := Simulate(context.Background(), l, s, Options{})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "status", r.Status, store.RunFailed)
	equal(t, "reached end", r.ReachedEnd, true)
	equal(t, "coverage", r.Coverage, Coverage{
		Taken:   []string{"build.blocked", "operate.rewind"},
		Untaken: []string{"build.built", "build.on_exhausted"},
	})
}

// resumable is a small supervised pipeline whose supervisor resumes either
// stage, or gives up.
const resumable = `format: 1
id: resumable
version: 1
supervisor: { stage: operate, max: 2 }
start: build
stages:
  build:
    type: agent
    agent: builder
    brief: briefs/build.md
    outcomes:
      built: { next: test }
  test:
    type: agent
    agent: verifier
    brief: briefs/test.md
    outcomes:
      pass: { next: done }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      retry: { next: $resume }
      give_up: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

// TestExploreExpandsResume: the search follows $resume to each stage that
// hands off, and its coverage counts each expanded edge once.
func TestExploreExpandsResume(t *testing.T) {
	r := explored(t, defFrom(t, resumable, supervisedBriefs), exploreLimits)
	equal(t, "truncated", r.Truncated, false)
	equal(t, "problems", r.Problems, []ExploreProblem{})
	equal(t, "coverage", r.Coverage, Coverage{
		Taken: []string{
			"build.built", "build.on_exhausted", "test.pass", "test.on_exhausted",
			"operate.retry>build", "operate.retry>test", "operate.give_up",
		},
		Untaken: []string{},
	})
}

// TestExplorePruningKeepsResumeTargets: the supervisor met after build
// handed off and after test did is the same decision but for where
// $resume leads, so pruning must not merge the two.
func TestExplorePruningKeepsResumeTargets(t *testing.T) {
	src := `format: 1
id: targets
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
  test:
    type: agent
    agent: verifier
    brief: briefs/test.md
    outcomes:
      pass: { next: done }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      give_up: { next: failed }
      retry: { next: $resume }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	l := defFrom(t, src, supervisedBriefs)
	limits := ExploreOptions{MaxDepth: 4, MaxPaths: 100_000}
	pruned := explored(t, l, limits)
	if !slices.Contains(pruned.Coverage.Taken, "operate.retry>test") {
		t.Errorf("pruning hid the resume of test: %q", pruned.Coverage.Taken)
	}
	limits.noPrune = true
	full := explored(t, l, limits)
	equal(t, "coverage", pruned.Coverage, full.Coverage)
	equal(t, "kinds", kinds(pruned), kinds(full))
}

// TestExploreCountsHandoffs: a stage that hands off by default comes back
// to the same decision after each resume, but with less of the budget
// left, so it is no loop: the run ends at the failed end once the budget
// is spent.
func TestExploreCountsHandoffs(t *testing.T) {
	src := `format: 1
id: budget
version: 1
supervisor: { stage: operate, max: 2 }
start: build
stages:
  build:
    type: agent
    agent: builder
    brief: briefs/build.md
    outcomes:
      stuck: { next: $supervisor }
      built: { next: done }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      retry: { next: $resume }
      give_up: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	r := explored(t, defFrom(t, src, supervisedBriefs), exploreLimits)
	equal(t, "problems", r.Problems, []ExploreProblem{})
	equal(t, "untaken", r.Coverage.Untaken, []string{})
}

// TestExploreSupervisedGolden: the docs' supervised pipeline, searched six
// decisions deep, takes every edge, $resume edges included, and shows no
// problem.
func TestExploreSupervisedGolden(t *testing.T) {
	l := load(t, filepath.Join(supervisedDir, "pipeline.yaml"))
	r := explored(t, l, ExploreOptions{MaxDepth: 6, MaxPaths: 2000})
	equal(t, "untaken", r.Coverage.Untaken, []string{})
	sameGolden(t, filepath.Join("testdata", "supervised", "explore-depth-6.json"), exploreJSON(t, r))
}

// TestExplorePruningKeepsSupervisorFindings: pruning the supervised
// pipeline's search loses no edge and no kind of problem.
func TestExplorePruningKeepsSupervisorFindings(t *testing.T) {
	l := load(t, filepath.Join(supervisedDir, "pipeline.yaml"))
	limits := ExploreOptions{MaxDepth: 3, MaxPaths: 100_000}
	pruned := explored(t, l, limits)
	limits.noPrune = true
	full := explored(t, l, limits)
	equal(t, "truncated", full.Truncated, false)
	if pruned.Paths >= full.Paths {
		t.Errorf("pruned %d paths, unpruned %d", pruned.Paths, full.Paths)
	}
	equal(t, "coverage", pruned.Coverage, full.Coverage)
	equal(t, "kinds", kinds(pruned), kinds(full))
}

// indentedJSON is b indented as the command prints it, with a final
// newline.
func indentedJSON(t *testing.T, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := json.Indent(&out, b, "", "  "); err != nil {
		t.Fatal(err)
	}
	out.WriteByte('\n')
	return out.Bytes()
}
