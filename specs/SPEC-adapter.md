# Spec: adapter — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). The types land in build step 1, because `checks` reads
`Capabilities`; the OpenClaw adapter is a separate module in step 5.

## Objective

The seam between the engine and the system that runs agent turns, as Go types with no behaviour.
It ports `src/adapter/types.ts`, and stays as provisional as the TypeScript says it is.

## Interface

- `Capabilities`: `TurnCap time.Duration`, `MaxConcurrent int`, `CanAbort bool`,
  `SubscriptionProvider string` (empty when none), and an optional
  `AgentTools func(ctx context.Context, agent string) ([]string, error)` (nil when the harness
  cannot tell), and `ReportsRuntime bool` (build step 5: whether an ended turn's `Runtime` can be
  trusted; a provider policy other than `fleet` is refused when it cannot).
- `StartTurn`: `Agent`, `SessionKey`, `Message`, `Cap time.Duration`, `IdempotencyKey`, `Tools`.
- `RunOutcome`: `State` (`running` | `ended` | `unknown`); when ended, `Ending` (`ok` | `error` |
  `timeout` | `killed` | `lost`), `Error`, and `Runtime` (`Provider`, `Model`) when known. `lost`
  (build step 5) is a turn the harness itself cut, as by its own restart: the engine ends the
  attempt `lost`, at any tick, as start-up reconciliation ends an unknown turn.
- `ToolCall`: `Agent`, `Tool`.
- `Harness`: the interface the engine drives, with `context.Context` on every method:
  `Capabilities`, `OpenSession` (may do nothing), `StartTurn` (returns the harness's run id),
  `ReadRunOutcome`, and `Deliver(sessionKey, message)` for reminders that dispatch no turn.
- The TypeScript optional methods become optional interfaces a harness implements only when it
  can: `Aborter` (`AbortTurn`), `Scheduler` (`Schedule(schedule, fn)` returning a stop function, for a
  host loop when the engine is not ticking itself) and `ToolGuard` (`GuardToolCall(fn)`, where `fn`
  returns allow or a deny reason). The engine finds them with a type assertion.

`ErrMaybeStarted` (build step 5) is the error a harness wraps when a `StartTurn` request may have
reached the harness without its answer arriving (a connection dropped after sending): the engine
treats it as an abandoned call, not as an answered error.

The TypeScript session-key forms (`run:<runId>:<agent>`, `project:<project>:<agent>`) are kept
verbatim; they are part of the design.

## Success Criteria

- Every TypeScript field and method has a Go counterpart, listed in the PR.
- `adapter` imports nothing from the module.
