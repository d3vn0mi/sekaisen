# Spec: simulate — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 2. Ports `src/simulate/script.ts`,
`simulate.ts`, `coverage.ts`, `minimal.ts` and `src/adapter/fake.ts`; `explore.ts` waits for the
CLI (step 6).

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
	Problems   []string // stalled, max_steps, completion_refused, progress_refused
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

## Out of Scope (Deferred)

`--explore`, the decision hook it drives, and the search's pruning move to step 6 with the CLI,
whose `simulate --explore` is their only user. The text report and exit codes of `sekaisen
simulate` are the CLI's (step 6). Scripting a fact that throws or a turn that reports its provider
needs a format change first.

## Decisions

- `--explore` is built with the CLI in step 6, its only user; the conformance cases do not need it.
