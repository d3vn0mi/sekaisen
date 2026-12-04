# Spec: simulate — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 2. Ports `src/simulate/script.ts`,
`simulate.ts`, `coverage.ts`, `minimal.ts` and `src/adapter/fake.ts`. Build step 6 ports
`explore.ts`, the decision hook of `simulate.ts` it drives, and `test/unit/simulate/explore.test.ts`:
see [Explore](#explore-build-step-6).

## Objective

Run the real engine against a scripted harness, on a virtual clock and an in-memory store, and
return the run's transition log, final status, virtual time and edge coverage. The procedure is
[Running a case](../conformance/README.md#running-a-case): that text is the contract, and this
module is its Go implementation.

## Interface

```go
var Start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
const Actor = "simulator"

func ParseScript(data []byte, def *format.Definition) (*Script, error) // a *ScriptError lists every problem
type ScriptError struct{ Problems []string }

type Script struct {
	Inputs  any                        // decoded; an empty object when absent
	Stages  *format.Map[[]Visit]       // by stage id, in file order
	Checks  *format.Map[[]string]      // by check name: each call's outcome
	Actions *format.Map[[]bool]        // by action name: whether each call succeeds
	Facts   *format.Map[[]bool]        // by fact name: each poll's answer
	Cancel  *time.Duration             // cancel this long after the start
}
type Visit struct {
	Kind    string          // "outcome" | "progress" | "ending" | "resolve"
	Outcome string          // outcome, resolve
	Fields  *format.Object  // outcome; empty when absent
	Note    string          // progress
	Ending  string          // no_result | lost | timeout | usage_limited | turn_error
	After   time.Duration
	Resets  *time.Duration  // usage_limited only
}

type Options struct{ MaxSteps int } // 1000 when zero
func Simulate(ctx context.Context, l *format.Loaded, s *Script, o Options) (*Result, error)

type Result struct {
	Status     store.RunStatus
	ReachedEnd bool
	Log        []LogLine
	Coverage   Coverage // edge ids in definition order, on_cancel left out
	Problems   []string // stalled, max_steps, completion_refused, progress_refused; stopped (step 6)
	Notes      []string // overtaken entries
	Elapsed    time.Duration
}
type LogLine struct { Seq int; RunStage, From, To, Event, Outcome, Actor string }
type Coverage struct{ Taken, Untaken []string }
```

`LogLine` marshals to the conformance line, keys `seq, run_stage, from, to, event, outcome,
actor` in that order, `from` null when empty and `outcome` left out when empty. `Result` marshals
with the reference's keys and order (`status, reachedEnd, log, coverage, problems, notes,
elapsedMs`), which the CLI's `--json` prints in step 6. A definition with problems is an error
with the reference's text.

## Script

`ParseScript` reads YAML with `format.DecodeYAML`, so scalars read as the loader reads them, and
checks the script against the definition with the reference's rules and messages: the top-level
and entry keys, one kind per entry, outcomes the stage declares, `fields` valid for the outcome
(the completion's field check, `internal/fields`), endings a stage can have, host names the definition calls, durations,
`resets` only with `usage_limited`, and inputs valid for the definition's. Problems come in file
order, all at once. A YAML syntax error is `yaml: ` and the parser's own text, as in `format`.

## The scripted world

- **Harness.** `internal/fakeharness` ports `FakeAdapter`: run ids `fr_1`, `fr_2`, …, one turn per
  idempotency key, outcomes set by the test, aborts that succeed. It reports a turn cap of 10
  minutes, 8 concurrent turns, that it can abort, and no subscription provider. The engine tests
  use it too.
- **Engine.** A `memstore`, a `ManualClock` at `Start`, a token secret of 32 zero bytes,
  `Concurrency: 1` and sequential ids, so a simulation is deterministic, as the reference's is.
  The simulation owns the clock, the harness, the registry and one id generator, and hands the
  same ones to every engine it builds, so the engine built after a lost turn never reuses an id.
  Host functions answer from the script, then by default (the stage's first outcome, success, a
  fact that holds).
- **Turns.** Each turn the harness starts for the first time takes the stage's next entry. The
  token is read back from the footer's token line of the turn's message (`internal/brief`). `outcome` calls `Complete`,
  `progress` calls `Progress`, then the turn ends `ok`; `no_result` ends `ok`; `turn_error` ends
  with `the simulated turn failed`; `usage_limited` ends with `You've hit your usage limit`, plus `
  · resets <instant>` (ISO 8601 UTC with milliseconds) when `resets` is given; `lost` makes the
  harness forget the turn, then a new engine on the same store and harness reconciles; `timeout`
  never ends.
- **Defaults.** Once a stage's list runs out, a turn completes with the first outcome and the
  smallest fields its schema accepts (`minimal.go`, ported from `minimal.ts` with its messages),
  and a gate is resolved with its first outcome, both at once.
- **The loop** is the README's step: cancel when due, one tick, take new turns and gates, play
  every due entry earliest first (ties in the order they were taken), step again at the same time
  when anything was written or played, else move the clock to the earliest future wake (entries,
  wake times, deadlines not held by a pause, abort backoffs, gate reminders and polls, pause ends,
  the cancel). It stops when the run has ended and none of its stage runs is live, when nothing is
  due (`stalled`), or after `MaxSteps` ticks (`max_steps`).
- **Coverage** maps each transition to the edge it followed (`stage_completed`, `gate_resolved`,
  `gate_passed`, `wait_elapsed`, `gate_timeout`, an exhaustion), with the branch index from its
  detail, over `checks.Edges`.

## Success Criteria

- The intent of `test/unit/simulate/simulate.test.ts` and `minimal.test.ts`, and of the script
  cases in `test/unit/cli/simulate.test.ts`, is ported; the PR lists them.
- Goldens from the reference (`scripts/ts-golden.mjs`, extended in this step): for every
  conformance case and every fixture script, the whole `Result` as JSON, every transition row
  without its detail (ids and times normalised) and the messages sent to the harness (tokens and
  run ids masked); and the problems of a set of broken scripts. The Go output reproduces them.
  Details are not compared; the reasons they carry are messages, pinned by the engine's tables.
- Two runs of one simulation give identical results under `-race`.
- `simulate` imports `engine`, `checks`, `store`, `store/memstore`, `format`, `internal/brief`,
  `internal/fields`, `internal/fakeharness`, `internal/jstext`, and `host` and `adapter` for
  the engine's options, from the module.

## Explore (build step 6)

`sekaisen simulate <file> --explore` walks a definition's paths up to a bound and reports every path
that does not reach an end, runs for ever, or deploys without an operator's answer
([design](../docs/design.md#simulation)). Each path is a fresh `Simulate` whose open choices are
answered through a decision hook. This section ports `src/simulate/explore.ts` and the hook of
`simulate.ts`, as written; the text report and exit codes of the command are at the end.

### Interface

```go
// Options gains the decision hook.
type Options struct {
	MaxSteps int // 1000 when zero
	// Decide answers each decision the script has no entry for; nil, or false from it, keeps the
	// default (the first outcome with minimal fields, success, a fact that holds). An error ends
	// the simulation: Simulate returns it unchanged.
	Decide func(d Decision) (Answer, bool, error)
}

// The kinds of Decision.
const (
	DecisionTurn   = "turn"   // an agent turn started
	DecisionGate   = "gate"   // an operator gate opened
	DecisionPoll   = "poll"   // a polling gate polled for the first time in an opening
	DecisionCheck  = "check"  // a check called
	DecisionAction = "action" // an action called
)

type Decision struct {
	Kind       string
	Stage      string
	StageRunID string
	RetryIndex int           // 0 for the first attempt of a visit, plus one per retry
	TurnsUsed  int           // turns dispatched on this attempt so far
	Guard      guard.Context // what the run's guards read now; each read in a transaction of its own
	Stop       func()        // end the simulation once this decision is answered
}

// The kinds of Answer that are not visits.
const (
	AnswerCheck  = "check"
	AnswerAction = "action"
	AnswerPoll   = "poll"
)

type Answer struct {
	// Kind is KindOutcome or KindEnding for a turn, KindResolve or KindEnding ("timeout") for a
	// gate, else AnswerCheck, AnswerAction or AnswerPoll.
	Kind    string
	Visit   Visit  // for the visit kinds; Visit.Kind is Kind
	Outcome string // AnswerCheck
	OK      bool   // AnswerAction: the action succeeds
	Holds   bool   // AnswerPoll: the fact holds, for every poll of this opening
}

const ExploreMaxSteps = 200

type ExploreOptions struct {
	MaxDepth int // decisions a path may branch at; past them every decision takes its default
	MaxPaths int // most paths simulated before the search stops
	MaxSteps int // most ticks one path runs; ExploreMaxSteps when zero
}

func Explore(ctx context.Context, l *format.Loaded, o ExploreOptions) (*ExploreResult, error)

type ExploreResult struct {
	Paths     int  // paths simulated
	Truncated bool // MaxPaths stopped the search with paths left to try
	Problems  []ExploreProblem
	Coverage  Coverage // edges taken on any path, and those taken on none
}

// The kinds of ExploreProblem.
const (
	ProblemNoEnd     = "no_end"     // the run stopped short of an end stage
	ProblemPolicy    = "policy"     // a deploying stage was entered before any operator answer
	ProblemStepLimit = "step_limit" // the run would never end
)

type ExploreProblem struct {
	Path    []string // the choice made at each decision, as <stage>:<choice>
	Problem string
	Stage   string
}

func (r *ExploreResult) JSON() ([]byte, error)
```

`ExploreResult.JSON` writes `paths, truncated, problems, coverage` in that order, each problem as
`path, problem, stage`, and coverage as `taken, untaken`, as `JSON.stringify` writes the reference's
object. Every list is an array, never null: a path with no decisions is `[]`. Two options of the reference are `@internal` and stay unexported, for the package's tests:
turning pruning off, and a hook that sees each path's store and run id before it is dropped.

### The decision hook

- **When.** A turn the harness starts for the first time, whose stage has no script entry left: a
  `turn` decision. An operator gate opened with no entry left: `gate`. A check or an action called
  with no entry left: `check`, `action`. The first poll of a gate's opening with no fact entry left:
  `poll`; its answer holds for every later poll of that stage run (a cache by stage run id, which
  the step-2 code lacks). A script entry always comes first.
- **The row.** A `turn` or `gate` decision names the stage run `take` already holds; `visitOf`
  takes that row, not only the stage id. A `check`, `action` or `poll` decision names the run's live
  stage run when its stage is the decision's (the reference's `liveRow`); when it is not, the
  default is kept and the hook is not called.
- **Errors.** An error from `Decide` ends the simulation, and `Simulate` returns it unchanged; the
  engine's host call that asked is abandoned with it. Explore uses this for the errors of building a
  stage's choices (a minimal value that cannot be made), which the reference throws from inside its
  hook at the first decision that meets the stage.
- **The guard view** is the engine's own guard reader, exported for this (`engine` gains a function
  that returns the `guard.Context` its guards evaluate against, over one transaction), so a
  pruning key reads exactly what a guard would. Each read opens its own transaction on the
  simulation's store, as in the reference. The engine calls host functions outside any transaction
  (`engine/hostcalls.go`), so a read from a check, action or fact decision cannot nest; a test pins
  that. A store error in a read makes later reads find nothing; `Simulate` returns it once the
  decision is answered, as it returns a `Decide` error.
- **Concurrency.** The engine runs host functions in their own goroutine, so `Decide` may be called
  from a goroutine other than `Simulate`'s caller, but never from two at once.
- **Wrong kinds.** A turn answered with anything but an outcome or an ending, a gate with anything
  but a resolve or the ending `timeout`, a check, action or poll with another kind: `Simulate` fails
  with `decide answered a <decision kind> at <stage> with a <answer kind>`, the reference's message.
- **Stop.** After a decision called `Stop`, the loop ends before its next tick with the problem
  `stopped: a decision ended the simulation`. The order of the loop's tests is the reference's: the
  run finished, then stopped, then `max_steps`.

### The search

Ported exactly; the number of paths, their order and the problems' order are compared with goldens.

- **Choices**, default first, labelled `<stage>:<label>`, built once per kind and stage the first
  time a decision of that kind meets that stage (all outcomes at once):
  - `turn`: each declared outcome in order, with the minimal fields of its schema (`minimalFields`)
    and no delay; then the engine endings `~no_result`, `~turn_error`, `~timeout` (only when the
    stage has a deadline), `~lost`, `~usage_limited` (no `resets`), in that order, which is not the
    script's order of endings.
  - `gate`: each outcome as a resolve, marked as an operator's answer; then `~timeout` when the gate's
    `on_timeout` has a `next`.
  - `poll`: the first outcome as a fact that holds, then `~timeout` as one that does not, when
    `on_timeout` has a `next`; nothing for a gate with no outcome.
  - `check`: each outcome in order. `action`: `ok`, `~fail`.
- **A path** runs `Simulate` with an empty script (inputs: the minimal value of the definition's
  `inputs` schema, or an empty object), `MaxSteps`, and a `Decide` that answers decision `i` with
  choice `prefix[i]` while `i` is below the prefix's length, then with choice 0. A decision whose
  choice list has no entry at that index keeps the default and is not recorded. Every decision
  answered is recorded as a step: its choices, the index chosen, and its state key.
- **Depth first.** A stack starts with the empty prefix. Pop a prefix; if `MaxPaths` paths have run,
  set `Truncated` and stop. Run the path; count it; merge its taken edges; record its problems with
  its labels. Then, for each depth from the prefix's length up to `min(len(steps), MaxDepth)`
  (exclusive): with pruning, stop at the first step whose state was already branched at the same or
  a shallower depth, else record it at this depth; add one child prefix per other choice of that
  step (the chosen indices of the steps before it, then that choice), in choice order. Push the
  children in reverse, so the first is popped next.
- **Pruning.** Two decisions with the same state key have the same future. The key is the JSON array
  `[kind, stage, retryIndex, turnsUsed, values, answered, ungated]`: `values` is the value now of
  every `count`, `attempts` and `field` term any agent or gate branch guard of the definition reads
  (from `guard.References`, once each in first-seen order; an absent field is
  `{"undefined":true}`); `answered` is whether an operator answered a gate earlier on the path;
  `ungated` lists, in definition order, the deploying stages entered (attempts above 0) before any
  operator answer. A guard that does not parse adds no term. Only equality of keys matters; they are
  written with `format.EncodeJSON`. Within one path, once past the prefix, a default decision whose
  key the path has already met calls `Stop`: defaults from a state already left come back to it for
  ever.
- **Problems of a path**, in this order: one `policy` per deploying agent stage submitted before any
  operator gate was resolved, in the order first entered; then `step_limit` when the result has a
  `max_steps:` or `stopped:` problem, else `no_end` when the run did not reach an end. The stage of a
  `step_limit` or `no_end` is where the run is stuck: list the stages entered (`stage_submitted`, not
  the run's, a retry of the same stage not counted again); the loop is everything entered after the
  last stage's previous entry; the stage is the loop's first stage in definition order, or the last
  stage entered when it was not looping, or `""` when none was entered.
- **Errors.** A negative option is an error. A minimal value that cannot be made is
  `inputs: <message>` or `<stage>:<outcome>: <message>`. A path whose result has a
  `completion_refused` problem fails the search with `explore: a generated answer was refused:
  <problem>`. A definition with problems fails as `Simulate` does. `MaxPaths` 0 simulates nothing
  and is truncated; `MaxDepth` 0 runs the all-defaults path only. `MaxSteps` 0 means 200 (in the
  reference it meant 0; the CLI never passes 0).

### Output and exit codes of `sekaisen simulate --explore`

Flags: `--max-depth N` (default 40, `0` allowed), `--max-paths N` (default 2000), `--max-steps N`
(default 200), `--json`. Their validation and the usage errors are in
[`SPEC-cli.md`](SPEC-cli.md#simulate).

- `--json`: `ExploreResult.JSON()` indented as `JSON.stringify(result, null, 2)`, and a newline.
- Text:

  ```text
  explore: <paths> paths, <n> problems
  explore: truncated at <paths> paths                       (when truncated)
  problem: <kind> at <stage> (<1 path | N paths>): <path>  (one line per kind and stage)
  edges: <taken>/<total>
  untaken: <ids joined by ", ">                             (when any edge is untaken)
  ```

  Problems are grouped by `<kind> at <stage>`, groups in first-seen order. Each line shows the
  group's shortest path: a strictly shorter path replaces it, a tie keeps the first. The path's
  labels are joined by ` → `; an empty path is `(no decisions)`. The annotations in brackets are not
  printed; `paths` and `problems` are never singular on the first line.
- Exit 0 when there is no problem (a truncated search only warns), 1 when there is one. An error of
  the search is `<file>: error explore <message>` on Err, exit 1.

### Tests

- The intent of `explore.test.ts`, case for case: review-loop clean with every edge; unbounded's
  `step_limit at a` with its all-defaults path; check-cycle names `c1` with and without pruning and
  at 200 and 201 steps; deploy-ungated's `policy` paths, all skipping the gate; a guard that fails
  gives `no_end`; a gate timeout is not an operator's answer and is labelled `~timeout`; deploy-merge
  reports both deploys and keeps the clean route apart; `MaxSteps` 1; unsatisfiable fields name the
  stage and outcome; `MaxPaths` truncates; `MaxDepth` 0; pruning changes neither coverage nor the
  problems found, on six fixtures. The three cases the reference builds by editing a definition in
  memory are hand-written files under `testdata/ts-golden-src/explore/`, so they get goldens too.
- The explore case of `test/unit/engine/replay.test.ts`: the stored rows of 50 explored paths of
  review-loop replay from their logs (the step-2 replay test, through the unexported store hook).
- The hook: each decision kind is asked once per occasion and its answer is played; a wrong kind
  fails with the reference's message; `Stop` ends with `stopped`; a check decision's guard reads do
  not nest; a poll's answer holds for the whole opening.
- Two explores of one definition give identical results under `-race`.

### Goldens

`scripts/ts-golden.mjs` records, under `testdata/ts-golden/cli/explore/<source>/<name>.json`, the
command's `{argv, code, stdout, stderr}` for `--explore` and `--explore --json` at the defaults, for
every conformance case and fixture pipeline and the hand-written definitions (three for the reference's own cases, two that pin the search's pruning); and for the seven
fixtures also with `--max-depth 0`, `--max-paths 3` and `--max-steps 1`, text and JSON. Under
`testdata/ts-golden/simulate/explore/<name>-noprune.json` it records the library's result with
pruning off (`maxDepth` 3, `maxPaths` 100000) for the six fixtures of the pruning test, which the Go
test reproduces through its unexported switch. The Go output reproduces every file byte for byte.

### Success criteria (step 6)

- The tests and goldens above pass with `-race`; conformance 9/9; the step-2 goldens unchanged.
- `simulate` adds `guard` to its imports; `engine`'s new export is its guard reader only.
- The explore goldens run within the task-end budget of `CONSTRAINTS.md`; if they do not, the
  default-limit cases of the conformance pipelines move behind `testing.Short`, and CI runs them.

## Out of Scope (Deferred)

Scripting a fact that throws or a turn that reports its provider needs a format change first.
Exploring with a host's registry (real checks instead of every outcome), a parallel search, and
exploring from a script's prefix are not in the reference.

## Decisions

- `--explore` was built with the CLI in step 6, its only user; the conformance cases do not need it.
- The search is ported as written, order included, rather than redesigned: the path count and the
  order of problems are what the goldens compare, and the reference's pruning is shown by its own
  test to lose no coverage and no problem kind.
- The guard view reuses the engine's reader rather than a copy in `simulate`: a field read that
  differed by one case would change state keys and hide paths without any test failing.
- The answer of a poll is cached per stage run, as in the reference; the step-2 code needed no cache
  because its default always holds.
