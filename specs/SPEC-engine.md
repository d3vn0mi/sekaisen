# Spec: engine — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 2. Ports `src/engine/` (all files) and the
admission rules of `src/scheduler/scheduler.ts`.

## Objective

The interpreter behind [the format reference](../docs/format.md): it starts runs, dispatches turns,
classifies their endings, retries, continues, pauses for usage limits, runs checks, actions, waits
and gates, cancels, and settles a restart, writing every change to the store's transition log.
The format reference is the contract; where this spec and it differ, the reference wins and this
spec is wrong. Its sections [Order](../docs/format.md#order), [Events](../docs/format.md#events)
and [Actors](../docs/format.md#actors) define what the log holds and are not restated here.

## Interface

```go
type DefinitionSource interface {
	Current(pipelineID string) (*format.Loaded, bool) // the version a new run starts on
}

type Clock interface{ Now() time.Time }
func SystemClock() Clock
func NewManualClock(t time.Time) *ManualClock // Now, Set, Advance (a negative step is an error)

type Options struct {
	Store          store.Store
	Harness        adapter.Harness
	Registry       *host.Registry
	Definitions    DefinitionSource
	Clock          Clock          // SystemClock() when nil
	TickInterval   time.Duration  // 5s when zero
	CompletionOnly bool           // no tick, no turns, no token secret
	TokenSecret    []byte         // at least 32 bytes; a random one when nil (dispatching only)
	CallTimeout    time.Duration  // 30s when zero
	Concurrency    int            // calls in flight in one tick pass; 4 when zero
	Scheduler      Scheduler      // scheduler.Default() when nil (build step 4)
	NewID          func(prefix string) string // "r" or "s"; random ids when nil
	OnError        func(msg string, err error) // stderr, prefixed "sekaisen: ", when nil
}

func New(o Options) (*Engine, error)
func (e *Engine) Run(ctx context.Context) error       // Reconcile, then Tick every interval until ctx ends
func (e *Engine) Tick(ctx context.Context) error      // one pass; a concurrent call shares the pass in flight
func (e *Engine) Reconcile(ctx context.Context) error
func (e *Engine) StartRun(ctx context.Context, pipelineID string, inputs any, o StartOptions) (string, error)
func (e *Engine) Complete(ctx context.Context, p CompleteParams) (Result, error)
func (e *Engine) Progress(ctx context.Context, p ProgressParams) (Result, error)
func (e *Engine) Cancel(ctx context.Context, runID, actor string) error
func (e *Engine) ResolveGate(ctx context.Context, a GateAnswer) error
func (e *Engine) Status(ctx context.Context, runID string) (StatusView, error) // run, live, gate, last 20
func (e *Engine) Subscribe(fn func(Event)) (cancel func())

type StartOptions struct { Priority *int; Actor string } // Actor "api" when empty
type CompleteParams struct {
	Token, Outcome, CallerAgent string // CallerAgent empty: the harness does not say
	Fields    json.RawMessage           // nil: not given, read as {}
	Artifacts []string                  // nil: not given; empty: given
}
type ProgressParams struct{ Token, Note, CallerAgent string }
type GateAnswer struct { StageRunID, Outcome, By string; Note *string }
type Result struct { OK bool; Next string; Applied string; Error string } // Applied "now" | "already"

type Event interface{ isEvent() } // StageChanged, RunEnded, GateOpened, GateReminder

// Since build step 4 the admission types live in package scheduler (SPEC-scheduler.md); engine
// keeps aliases: Scheduler, AdmitInput, Slot, Candidate, Verdict, HoldsLane.
```

A refusal of `Complete` or `Progress` is a `Result` with `OK` false, never an error; an error means
the store failed. `StartRun`, `Cancel`, `ResolveGate` and `Status` return errors that wrap
`ErrUnknownRun`, `ErrRunEnded`, `ErrGate` or `ErrInvalid`, with the reference's text. Events are
delivered after their transaction commits, in order, on the goroutine that committed; the events
of transactions committed at once by different goroutines may interleave. A listener that panics
is recovered and reported through `OnError`.

## Layout

`engine.ts` is 1,360 lines because the tick lives in the facade. The Go package is split by the
tick's seams from the start, and no file passes about 400 lines:

| File | Holds |
|---|---|
| `engine.go`, `api.go` | `Options`, `New`, `Run`, `Tick`, `Reconcile`; the public calls |
| `tx.go` | the commit helper, the transaction context, the one `move` that enforces the lifecycle |
| `advance.go`, `endings.go` | entering stages, guards, ending the run; retry, exhaustion, continue, pause |
| `pass_turns.go`, `pass_stages.go`, `gates.go`, `pass_dispatch.go`, `pass_aborts.go` | the four passes of a tick, and gates |
| `reconcile.go`, `cancel.go`, `completion.go` | start-up settling, cancellation, `stage_complete` and `stage_progress` |
| `schedule.go`, `events.go`, `clock.go`, `calls.go`, `pinned.go` | admission, events, time, call timeouts, the pinned definitions |

Pure helpers sit in the module's `internal/`, so `simulate` and the step-4 scheduler can use them
too: `internal/brief` (rendering, the footer, reading the token back from a message's footer
line), `internal/fields` (the field and artifact checks of a completion), `internal/limits`
(refusal, reset, pause scopes and holds) and `internal/token` (derivation, hash, comparison).

Transaction bodies are functions of the transaction context, not `Engine` methods, so a body
cannot reach the harness or a host function.

## Transactions and state

- **Commit.** Every change runs through one helper: a fresh event queue, `Store.InTx`, and the
  queue emitted only when `InTx` returned nil. Harness and host calls happen between transactions,
  never inside one, as in the reference (prepare, call, record).
- **Re-read.** A body re-reads every row it writes and compares it with what the earlier
  transaction saw (attempt, dispatch sequence, adapter run id, state), as `current()` and
  `submittedNow()` do. A compare-and-set lost inside a body that must not continue returns
  `store.ErrConflict`, which rolls the body back; the next tick reads again. `Complete` and
  `Progress` turn a lost race into the refusal `the stage changed meanwhile; call again`.
- **Lifecycle.** `move` refuses any change of state outside
  [the allowed moves](../docs/design.md#the-stage-run) with an error. The reference declares the
  table and never checks it; the port does.
- **Nothing outside the store is needed for correctness.** The engine keeps caches (capabilities,
  pinned definitions) and progress markers (start-up turns not yet settled, aborts in flight) that
  a new engine on the same store rebuilds. The simulator relies on it: a lost turn restarts the
  engine.
- **One pass at a time.** `Tick` is single-flight within a process. Calls inside a pass run up to
  `Concurrency` at once and each records its result when it arrives.

## Time

The engine reads `Clock.Now()` once per transaction, truncated to the millisecond, and stores only
that. Deadlines, gate timeouts, reminders, polls, waits, pauses and abort backoffs are stored wake
times compared with it on a tick; the engine sets no timer of its own besides `Run`'s interval.
Call timeouts run on real time, through a ctx deadline, also under simulation, as in the
reference. A call that passes its timeout is abandoned: the engine does not wait for it and drops
whatever it returns later. Whether a call timed out is read from the engine's own call ctx, not
from the error the call returned. The abort budget of a pass runs on the engine's clock.

## Dispatch and tokens

Dispatch is the reference's three steps: record the dispatch (dispatch sequence and token hash),
call `OpenSession` and `StartTurn` outside any transaction, record the turn. Step one claims the
row (`ClaimStageRun`); a row another engine holds is skipped. A dispatch recorded without its
turn is resent under the same turn key (`<key>` for the first, `<key>:<n>` after), so the harness
drops a duplicate. The token is `base64url` without padding of HMAC-SHA256(secret,
`sekaisen-token-v1\x00` + idempotency key); only its SHA-256 hex is stored, compared in constant
time, and the secret never reaches the store. A changed secret is logged `token_rederived` and
resent under a new turn key. Messages are rendered as
[Briefs and placeholders](../docs/format.md#briefs-and-placeholders) states: the footer, the
continuation text, the retry note and the outcome lines are the reference's text exactly.

## Usage limits

The pause is the engine's, not the scheduler's
([Usage limits](../docs/format.md#usage-limits-and-provider-policy)):

- `internal/limits` classifies a refused turn (the regex on the error), reads the reset, names the
  scope (`provider:<p>`, `policy:<key>`) and decides whether a stage run is held, all as pure
  functions ported from `classify.ts`, `providers.ts` and `pauseReason`.
- The reset is read as the reference reads it, by porting its two-pass wall-clock conversion
  literally (Go's `time.Date` does not promise which side of a daylight-saving gap it picks); the
  JavaScript patterns compile with `regexp2` in ECMAScript mode, so `.`, `$`, `\s` and `i` mean
  what they mean there. A reset equal to now is just past: five minutes.
- The dispatch pass applies pauses before it asks the scheduler: a held candidate records
  `paused:<scope>:<key>` and `HeldSince`, and is never offered to `Admit`; since build step 4 the pauses, `Admit`
  and the reservation of every admitted stage run are one transaction (`SPEC-scheduler.md`), so a
  reserved stage run was not paused when it was reserved. No scheduler can admit past a
  pause.

## Admission

`Admit` decides the candidates the engine did not hold or time out, which reach it in the
reference's admission order (run priority, then creation, then id). A refused verdict's reason is
the wait reason the engine records, such as `wip:<agent>` or `lane_full`. The dispatch pass pages
candidates as the reference does (100 a page, at most 10 pages) and gives `Admit` what it needs
for per-agent limits and lanes (`Working`, `Holding`, `HoldsLane`), so the step-4 scheduler, which
adds those limits and fairness, needs no new input. (Build step 4 adds `Reserved` to the input
and makes the real rules the default; see `SPEC-scheduler.md`.) `DefaultScheduler` admitted every candidate in
order (see Decisions).

## Values

- Inputs and fields are JSON values decoded by `format.DecodeJSON` into `nil`, `bool`, `float64`,
  `string`, `[]any` and `*format.Object`, whose key order is JavaScript's. `StartRun` also accepts a
  plain Go value and normalises it once, as `format.ValidateJSON` reads one. Any value written to
  the store, a brief or a size check is written by `format.EncodeJSON`, which writes what
  `JSON.stringify` writes; `encoding/json` would escape `<`, `>`, `&`, U+2028 and U+2029.
- A host function gets a deep copy of the inputs and of the fields it can read, taken when the
  call is prepared.
- Lengths the reference counts with JavaScript's `length` count UTF-16 code units: an artifact's
  1,024 and the 1,000 at which error texts are clipped. A clip never splits a surrogate pair.
- A wait's `until` is a placeholder template that must render to an ISO 8601 instant with an
  offset; the step-1 doc comment on `format.WaitStage.Until` that calls it a guard is wrong and is
  corrected in this step.

## Messages

Every message a caller, an agent or a host sees matches the reference word for word: the refusals
of `Complete` and `Progress`, the errors of `StartRun`, `Cancel`, `ResolveGate` and `Status`, the
texts sent to the harness, the reasons and details in the log (`stage_rejected`, `poll_error`,
`host_result_dropped`, `usage_limited`), and the call-timeout text `<name> timed out after <ms>
ms`. Literal texts, the reasons inside details among them, are pinned by tables ported from the
TypeScript tests; rendered briefs by the simulate goldens. New messages, such as fields that are not JSON, are listed
in the PR. Option errors of `New` are Go's own.

## Pinned values

| Value | |
|---|---|
| Tick interval, call timeout, concurrency | 5 s, 30 s, 4 |
| Rows per pass, candidate pages | 100, 10 |
| Abort | at most 5 failed calls, backoff 1 min doubling to 30 min, 10 s of starts per pass |
| Start-up grace for an unreadable turn past its deadline | 10 call timeouts |
| Poll backoff after the n-th failure in a row | `every` × min(2ⁿ, 8) |
| Pause without a readable reset; after a reset just past | 1 h; 5 min |
| Fields and artifacts; one artifact; artifacts; a note | 64 KiB of JSON; 1,024 units; 64; 64 KiB |
| Validation problems shown; status transitions | the first 10, joined `; `; the last 20 |
| Token secret; token | at least 32 bytes; 43 characters |
| Ids | `r_` and `s_`, then 12 Crockford base-32 characters |

Token vector: a secret of 32 zero bytes and the key `r_0000000000AA:draft:1` give
`4I8SGLtYwvrzSyjHX83ChwtLUyVBJxgjgJ2DOQklnJg`.

## Needs from step-1 packages

- `format`: `DecodeJSON` (JSON into the value model above, duplicate keys as `JSON.parse` takes
  them), `DecodeYAML` (a YAML value as the loader reads one, for scripts) and `EncodeJSON`
  (`JSON.stringify` for a decoded or plain value); a way to keep a definition's source bytes for
  pinning; the bound on the validator's problem list (see Decisions).
- `host`, `adapter`, `guard`, `checks`: used as they are.

## Out-of-process harnesses (build step 5)

- `Engine.Resettle(ctx context.Context) error` takes a fresh stock of the turns in flight and
  settles them as start-up reconciliation does (actor `engine:reconcile`: ended turns classified,
  unknown ones ended `lost`, running ones kept). It waits for a reconciliation in progress and then
  takes its own stock, so a turn read before the harness restarted is read again. A host calls it when its harness says it restarted under a running engine.
- A settling turn (start-up reconciliation or `Resettle`) read `unknown` less than one
  `CallTimeout` after it was dispatched stays pending and is read again: an out-of-process harness
  may not list a turn it has just accepted. Past that it is ended `lost`.
- An ended outcome with ending `lost` ends the attempt `lost` at any tick (actor
  `engine:reconcile` when the turn is a start-up turn, else the engine's), with the retry policy.
- A `StartTurn` error that wraps `adapter.ErrMaybeStarted` is handled as an abandoned call: its
  start error is recorded and its reservation keeps its lease until it lapses.
- `StartRun` refuses a run whose pipeline's providers policy is `subscription` or `allow` when the
  harness's `Capabilities.ReportsRuntime` is false, with a message saying the harness cannot report
  which provider ran; the policy check in `checks` reports the same.

## Success Criteria

Each engine rule of the umbrella, and the rulings it rests on, is pinned by a named test:

| Rule | Test |
|---|---|
| One row per attempt, by visit and retry index; key `run:stage:attempt`; cancel key `run:cancel` once | `TestAttemptRows` |
| Default retries: agent `{max 1, on [lost]}`, action none; `retry.on` defaults per type | `TestDefaultRetry` |
| Token: the vector; hash only in the store; same token across turns, new on retry; constant-time compare | `TestToken` |
| A dispatch recorded without its turn is resent under the same key; a changed secret is `token_rederived` | `TestDispatchResend` |
| Pauses scoped by provider or policy; a pipeline on one provider is not held by another's | `TestPauseScope` |
| A pause is never shortened; it spends no retry and no turn; the deadline restarts or moves by the held span | `TestPauseKeepsBudget` |
| Reset phrases, the DST gap and unknown zones read as the reference reads them | `TestParseReset` (golden) |
| A run finishes on the definition version it was pinned to | `TestPinnedDefinition` |
| Events only after commit; a rolled-back body emits nothing | `TestEventsAfterCommit` |
| A move outside the lifecycle is refused | `TestLifecycle` |
| Restart reconciliation: lost, ended, still running, grace, `engine:reconcile` | `TestReconcile` |

- The intent of every file under `test/unit/engine/`, and of the pause cases of
  `test/unit/scheduler/scheduler.test.ts`, is ported; the PR lists them. Its WIP and lane cases
  wait for the step-4 scheduler.
- Brief, continuation and retry-note texts match the blocks quoted in `docs/format.md`, read from
  that file by the test.
- The engine has no data race under `-race`, with `Complete` racing a tick.
- `engine` imports `format`, `guard`, `host`, `adapter`, `store`, `scheduler` (from build step 4)
  and the module's `internal/` helpers, and nothing that imports it.

## Out of Scope (Deferred)

Per-agent limits, the lane cap and fairness: the step-4 scheduler. Public store reads on the
engine and an API to lift a pause (after parity). `Harness.Deliver` stays uncalled.

## Decisions

- The step-2 default admission admitted every candidate in order (replaced in build step 4); per-agent limits and the lane cap
  come with the step-4 scheduler, which needs no new input from the engine.
- The validator's problem list is bounded by counting each problem as a validation step, with the
  text of `enum` and `const` values computed once; output changes only on extreme inputs.
- `StartRun` on a completion-only engine is refused, with an error that says so.
- Only the CLI binary embeds time-zone data; the library reads the system's zone data, and a zone
  it cannot find makes a reset unreadable (a one-hour pause).
- A pinned definition is kept as [the store spec](SPEC-store.md#decisions) says.
