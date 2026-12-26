# The harness adapter

The first adapter, for the OpenClaw gateway, is described in [`openclaw.md`](openclaw.md).

The engine never runs an agent and never imports a harness. It talks to the system that does, a
coding agent, an agent gateway, anything that can take a turn and call a tool, through one Go
interface, `adapter.Harness` (package `github.com/d3vn0mi/sekaisen/adapter`). This page is the
reference for that interface and for the completion contract an agent uses to report back.

> [!NOTE]
> sekaisen is 0.x, and stays 0.x until the format and the adapter interface are settled: expect
> changes between minor versions. The OpenClaw adapter has been checked against a live gateway
> read-only (pairing, protocol 4, the two operator scopes, `sessions.list` and `sessions.describe`);
> no live turn has run through it. A host confirms one live turn's ledger row before it wires
> `Engine.Resettle` (see [the OpenClaw adapter](openclaw.md#run-reconnected-and-engineresettle)).

## The calls

`Capabilities` describes the harness, and the other calls do the work. `Harness` holds the required
ones; each optional call is an interface of its own, which a harness implements beside it.

<!-- declaration: adapter -->
```go
// Harness is the interface the engine drives. Every call is made with a
// ctx that ends when the engine's call timeout passes, and must return once
// it ends.
type Harness interface {
	Capabilities(ctx context.Context) (Capabilities, error)
	// OpenSession may do nothing.
	OpenSession(ctx context.Context, agent, key string) error
	// StartTurn returns the harness's run id.
	StartTurn(ctx context.Context, p StartTurn) (string, error)
	ReadRunOutcome(ctx context.Context, runID string) (RunOutcome, error)
	// Deliver tells a session something without dispatching a turn.
	Deliver(ctx context.Context, sessionKey, message string) error
}

// Aborter is implemented by a harness that can abort a turn.
type Aborter interface {
	// AbortTurn reports whether the turn was aborted.
	AbortTurn(ctx context.Context, runID string) (bool, error)
}

// Responder is implemented by a harness that can give a turn waiting on a
// person that person's answer.
type Responder interface {
	// Respond gives the turn runID the answer. It returns an error when the
	// turn is not waiting or the answer did not reach it; the turn then
	// still waits.
	Respond(ctx context.Context, runID, answer string) error
}

// Scheduler is implemented by a harness that offers a host loop.
type Scheduler interface {
	// Schedule runs fn on schedule and returns a function that stops it.
	Schedule(schedule string, fn func()) (stop func(), err error)
}

// ToolGuard is implemented by a harness that can decide each tool call.
type ToolGuard interface {
	GuardToolCall(fn func(call ToolCall) (allow bool, denyReason string))
}

// ToolCall is one tool call a harness is about to make.
type ToolCall struct {
	Agent string
	Tool  string
}
```

| Call | Required | What it does |
|---|---|---|
| `Capabilities` | yes | Reports the harness's limits, below |
| `OpenSession` | yes | Prepares a session for an agent under an engine-chosen key. May do nothing |
| `StartTurn` | yes | Starts one turn and returns its run id at once |
| `ReadRunOutcome` | yes | Says whether a turn is running, waiting on a person, ended (and how), or unknown |
| `Deliver` | yes | Tells a session something without starting a stage. The engine does not call it; see below |
| `Aborter.AbortTurn` | no | Stops a turn that is still running; returns whether it did |
| `Responder.Respond` | no | Gives a turn waiting on a person that person's answer |
| `Scheduler.Schedule` | no | Lets the host's own loop drive the engine's tick; returns a function that stops it |
| `ToolGuard.GuardToolCall` | no | Hardening: receives a function that decides each tool call |

The engine calls `Capabilities`, `OpenSession`, `StartTurn`, `ReadRunOutcome` and `AbortTurn`, and
`Respond` when a host calls `Engine.AnswerTurn`. It
does not call `Deliver`, `Schedule` or `GuardToolCall`, nor `Capabilities.AgentTools`; these are for
the host's own wiring (see below). A harness without `AbortTurn` loses only that feature; see
[`AbortTurn`](#abortturn-optional).

Every call gets a `ctx` that ends when the engine's call timeout passes, and must return once it
ends. Go cannot stop a call that does not: the engine stops waiting for it, reports it once through
`engine.Options.OnError`, and the call's goroutine runs on until it returns. The engine calls the
harness from several goroutines at once, so an adapter guards its own state.

### `Capabilities`

<!-- declaration: adapter -->
```go
// Capabilities is what a harness can do, read once at start-up and by the
// checks.
type Capabilities struct {
	// TurnCap is the longest a single turn may run.
	TurnCap time.Duration
	// MaxConcurrent is how many turns can run at the same time.
	MaxConcurrent int
	// CanAbort is whether AbortTurn works.
	CanAbort bool
	// SubscriptionProvider is the provider that counts as the subscription
	// for the subscription policy; empty when there is none.
	SubscriptionProvider string
	// AgentTools returns the tools an agent holds. It is nil when the
	// harness cannot tell.
	AgentTools func(ctx context.Context, agent string) ([]string, error)
	// ReportsRuntime is whether an ended turn's Runtime can be trusted to
	// name the provider it ran on.
	ReportsRuntime bool
	// LanePools, when not empty, share MaxConcurrent out among groups of
	// agents.
	LanePools []LanePool
}

// LanePool is a share of a harness's lanes.
type LanePool struct {
	// Agents are the agents whose turns take the pool's lanes; none for
	// every agent no other pool names.
	Agents []string
	// MaxConcurrent is how many of their turns can run at the same time.
	MaxConcurrent int
}
```

The engine reads these lazily, once per engine, the first time it needs them. Callers at the same
time share one read. A failed read is not kept, so the next caller reads again; a change after a
successful read is not picked up. Field by field:

- `TurnCap` is the cap of a turn whose stage sets no `turns.cap` of its own, and the timing check
  reports a stage whose `turns.cap` is above it. The default scheduler also lets a completed turn
  hold one of the `MaxConcurrent` lanes until `TurnCap` has passed since its dispatch, since the
  harness may still be running it.
- `MaxConcurrent` is the lane cap: the default scheduler never has more turns in flight.
- `CanAbort` says whether `AbortTurn` works. The engine aborts only when it is true and the harness
  implements `Aborter`.
- `SubscriptionProvider` is the provider name the `providers: subscription` policy compares against
  each turn's reported `Runtime.Provider`, and the provider a usage-limit refusal pauses when the turn
  names none. Leave it empty when the harness has no such notion.
- `AgentTools`, when set, lets the host verify that an agent holds the completion tools; the engine
  does not call it.
- `LanePools`, when not empty, shares the lanes out: the default scheduler starts at most a pool's
  `MaxConcurrent` turns of its agents at once, as well as at most `MaxConcurrent` in all. An agent is
  in the first pool that names it, else in the first pool that names no agent, else in none. A
  harness over several harnesses reports a pool for each, so each keeps its own lanes. A stage run
  refused because its pool is full waits with the reason `lane_full`, as one refused because every
  lane is taken. A scheduler of the host's own sees the pools in `AdmitInput.Capabilities` and
  enforces them only if it reads them.
- `ReportsRuntime` says whether the `Runtime` of an ended turn names the provider it really ran on.
  A pipeline with `providers: subscription` or `providers: allow` is judged on that provider, so on a
  harness that reports `false` the checks report it as an error and `Engine.StartRun` refuses it,
  with a message saying why. `providers: fleet` pipelines run on any harness.

### `OpenSession` and the session keys

The engine, not the adapter, chooses session keys, and a key is stable for a stage's session policy:

- `run:<runId>:<agent>` for `session: run`, one session per run and agent;
- `project:<project>:<agent>` for `session: project`, shared across runs of a project. The project
  is the run's `project` input when it is a string or a number, and the run id otherwise.

Treat a key as opaque. The adapter maps a key to a session of its own. **The same key must reach the
same session**, so a continuation turn and a later stage of the same run see what the agent already
did.

### `StartTurn`

<!-- declaration: adapter -->
```go
// StartTurn asks the harness to run one turn.
type StartTurn struct {
	// Agent is the role named by the stage's agent:.
	Agent string
	// SessionKey is chosen by the engine; see above.
	SessionKey string
	// Message is the rendered brief, whose footer carries the completion
	// token.
	Message string
	// Cap is the turn cap for this turn.
	Cap time.Duration
	// IdempotencyKey is repeated only for a turn the harness may already
	// have accepted; it must not start twice.
	IdempotencyKey string
	// Tools are the completion tools, for a harness that grants tools per
	// turn.
	Tools []string
}

// ErrMaybeStarted is what a harness wraps in a StartTurn error when the
// request may have reached the harness without its answer coming back.
var ErrMaybeStarted = errors.New("the turn may have started")
```

`StartTurn` starts the turn and returns its run id without waiting for the turn to end; an empty run
id is an error. The `Message` already carries the token in its footer
(`Your completion token is: …`); the adapter passes it on unread. The OpenClaw adapter does not send
`Tools`: the gateway grants an agent's tools from its own configuration. See
[the OpenClaw adapter](openclaw.md).

The **idempotency key** is `<runId>:<stage>:<attempt>` for the first turn of an attempt and
`<runId>:<stage>:<attempt>:<n>` for the `n`-th dispatch on the same attempt (a continuation turn, or a
re-dispatch after a usage limit). The engine repeats a key only for a turn the harness may already
have accepted, for instance after a crash between the call and the engine's record of it. **A key
the adapter has seen must return the original turn's run id and must not start a second turn.**

When the request may have reached the harness without its answer coming back, as when the
connection dropped after sending, wrap `adapter.ErrMaybeStarted` in the error. The engine then
treats the call as abandoned rather than refused, as it treats a call past its timeout: the turn may
be live under its key, so the stage run keeps its reservation until the lease lapses (three call
timeouts), and no engine sends it again before then. Any other error is recorded on the stage run,
and the next tick sends the same message under the same key.

### `ReadRunOutcome`

<!-- declaration: adapter -->
```go
// RunState is where a turn stands.
type RunState string

const (
	StateRunning RunState = "running"
	StateEnded   RunState = "ended"
	StateUnknown RunState = "unknown"
	// StateInputRequired is a turn waiting on a person; RunOutcome.Question
	// says what it asks. A harness that reports it implements Responder, so
	// the person's answer can reach the turn.
	StateInputRequired RunState = "input_required"
)

// Ending is how an ended turn finished.
type Ending string

const (
	EndingOK      Ending = "ok"
	EndingError   Ending = "error"
	EndingTimeout Ending = "timeout"
	EndingKilled  Ending = "killed"
	// EndingLost is a turn the harness itself cut, as by its own restart.
	EndingLost Ending = "lost"
)

// Runtime names the provider and model a turn ran on.
type Runtime struct {
	Provider string
	Model    string
}

// RunOutcome is what a harness reports about a run. Ending, Error and
// Runtime are meaningful only when State is StateEnded, Question only when
// it is StateInputRequired.
type RunOutcome struct {
	State   RunState
	Ending  Ending
	Error   string
	Runtime *Runtime // nil when unknown
	// Question is what a turn waiting on a person asks.
	Question string
}
```

- `StateRunning`: the turn is still going.
- `StateEnded`: `EndingOK` means the agent's turn finished normally (the stage may or may not have
  completed: completion arrives through `stage_complete`, not here); `EndingError`, `EndingTimeout`
  and `EndingKilled` mean it did not. `EndingLost` is a turn the harness itself cut, as by its own
  restart: the attempt ends `lost`, as one the harness no longer knows does, and the stage's retry
  policy applies. `Runtime` reports the provider and model the turn ran on, when the harness knows;
  the engine records it per attempt and uses it for the provider policy.
- `StateInputRequired`: the turn is waiting on a person, and `Question` says what it asks. The
  stage run and its run move to `input_required` and the engine sends `engine.TurnInputRequired`
  from `Engine.Subscribe`; a later read of the same question changes nothing, and one of another
  question is recorded as the turn going on and waiting again, announced again. The host asks a
  person and calls `Engine.AnswerTurn`, which reads the turn, refuses the answer unless the turn
  still asks the question the log holds, gives it to `Responder.Respond` and, once that returned
  without an error, moves the stage run back to `working`. An engine gives one answer to a turn
  at a time: another `AnswerTurn` for it meanwhile is refused until the first is recorded and its
  `Respond` has returned, even past the call timeout, so `Respond` is never called twice at once for one turn by one
  engine. Keep `Question` stable while the turn
  waits on the same question. A turn read as running again
  moves back too, as answered outside sekaisen. The attempt's deadline keeps running while the turn
  waits, and the turn keeps its lane, so a stage whose agent may ask needs a deadline if a question
  nobody answers must not hold a lane for ever; a turn that ends while it waits is never continued
  or paused (see "Turns that wait for a person" in
  [`format.md`](format.md#turns-that-wait-for-a-person)). The question is kept in the log with the
  attempt's token replaced, and cut past 64 KiB. Report this state only from a harness that
  implements `Responder`, or nobody can answer.
- `StateUnknown`: the harness does not know this run id. At start-up (`Engine.Reconcile`) and after
  a harness restart (`Engine.Resettle`), the engine ends such an attempt `lost` and applies the
  stage's retry policy. A turn read as unknown less than one call timeout after its dispatch is not
  lost yet, since an out-of-process harness may not list a turn it has just accepted. Outside those
  two calls, an unknown turn is left to its deadline.

  A retried attempt is sent the stage's brief again, usually into the same session, which may still
  hold the earlier attempt cut off. So the first turn of a retry opens with a note saying that an
  earlier attempt was interrupted and why (see "The footer" in [`format.md`](format.md));
  continuation turns and first attempts are unchanged.

**Usage limits.** When a provider refuses a turn because a usage limit was hit, report
`EndingError` (or `EndingTimeout` or `EndingKilled`) with the refusal text in `Error`. A refusal on an
`EndingOK` turn is never recognised. The engine looks for a line of the form

```text
You've hit your (session |usage |weekly )?limit …
```

and, **on the same line**, a `resets <time>` phrase. The accepted forms of `<time>`:

- an ISO instant with a zone: `2026-11-22T18:00:00Z`, `2026-11-22T19:00:00+01:00`;
- a time of day: `7pm`, `7:30pm` (its next occurrence);
- a date and time: `Nov 1, 7pm` (the nearest such date).

A clock time without a zone is read as UTC. Append the IANA zone in parentheses, as in
`7pm (Europe/Berlin)`, or emit an ISO instant. A reset that passed within the last hour is about to
take effect and pauses for five minutes; one the engine cannot read, or that lies further in the
past, pauses for one hour.

The paused provider is `Runtime.Provider`, else the capabilities' `SubscriptionProvider`, else
`default`. A refused turn is not a failure: the stage run returns to `submitted`, no retry is
spent, and it is dispatched again once the pause lifts.

- **Under `providers: fleet` (the default)**, any live refusal holds every fleet run. Report a
  refusal only when the harness's whole fallback chain failed, and always set `Runtime` on it.
- **Under `providers: subscription` or `{ allow: [...] }`**, `Runtime.Provider` on every ended turn
  must be accurate, and the harness reports `ReportsRuntime: true`. Every turn that ended `ok` on a
  provider outside the allowed set pauses later dispatches through a policy limit for one hour,
  whether or not it completed. One that called `stage_complete` is still accepted, and the run moves
  on. One that did not is `usage_limited`: it costs no retry and waits for the pause. If that turn
  left a fresh `stage_progress` note, and the stage has turns and time left, it keeps its turn count
  and continues from the note once the pause lifts; otherwise the turn is not counted, the attempt's
  deadline starts again, and the same turn is dispatched again once the pause lifts.

### `AbortTurn` (optional)

Stops a turn that is still running and reports whether it did. The engine calls it after retiring
the turn's token (on a deadline, a retry or a cancel), so a late turn cannot complete the stage even
when the abort fails. After a failed abort it asks again after a minute, doubling to at most 30
minutes, and gives the request up after five failed calls. A harness
without `Aborter`, or one that reports `CanAbort: false`, has its timed-out turns retired by their
token and left to finish.

### `Respond` (optional)

Gives a turn waiting on a person the answer, text of at most 64 KiB. Return an error when the turn
is not waiting or the answer did not reach it: the engine then records nothing and the caller of
`AnswerTurn` gets the error, with the attempt's token replaced. Returning without an error means the
turn has the answer; the engine records it as given.

### `Deliver`

Sends a message into a session without starting a stage run. The engine does not call it: a gate
reminder is a `gate_reminder` transition in the log and, for an operator gate, an
`engine.GateReminder` event from `Engine.Subscribe`, which the host can show however it likes.
`engine.GateOpened` fires once, when an operator gate is entered before its timeout; each reminder
then fires `GateReminder`. An operator gate first seen already past its timeout has no
`GateOpened`: its first `GateReminder` announces it, or it takes its timeout edge. A poll gate has
nobody to remind, so its reminder is the transition alone. A host may use `Deliver` for its own
notifications, such as relaying those events into a session. A harness that cannot do it returns an
error.

### `Schedule` and `GuardToolCall` (optional)

The engine calls neither of these itself, and it does not call `Capabilities.AgentTools` either.
They are hooks for the host's wiring code.

`Schedule` lets a host whose harness already has a scheduler drive the engine's tick (`Engine.Tick`
is safe to call at any time, and a call made while a pass is in flight shares it): the host calls
`Engine.Reconcile` once, then `Schedule(spec, func() { _ = eng.Tick(ctx) })` instead of
`Engine.Run`, and calls the returned `stop` to end it. `Run` reconciles before its first tick and a
tick does not, so without the `Reconcile` call a turn that was in flight when the engine last
stopped, and that the harness no longer knows, is left to its deadline. `GuardToolCall` receives a
function that answers allow, or a deny reason, for a pending `ToolCall`, so a harness with tool
hooks can refuse a call a stage does not allow.

### Call timeouts

Every harness call, and every host function, is cut off after `engine.Options.CallTimeout` (30
seconds by default). Go cannot stop a call that ignores its `ctx`: the engine stops waiting and drops
the late result. A `StartTurn` that timed out is sent again under the same idempotency key once its
lease lapses, because the turn may already be running. So the idempotency dedupe above is
load-bearing, and `StartTurn` must return at once and never wait for the turn.

## The completion contract

An agent finishes a stage by calling two tools. The adapter exposes them to the harness (natively,
or through the MCP server below) and forwards each call to the engine's `Complete` and `Progress`.

```text
stage_complete({ token, outcome, fields?, artifacts? })
stage_progress({ token, note })
```

Package `completion` holds both tools as handlers over an engine, with no harness in them
(`completion.Tools(eng)`); a host with a tool system of its own registers them there, and
`mcpserver.Serve` serves them over MCP. Underneath are these calls:

<!-- declaration: engine -->
```go
// CompleteParams are what an agent passes to stage_complete.
type CompleteParams struct {
	Token   string
	Outcome string
	// CallerAgent is the agent the harness says is calling; empty when the
	// harness does not say.
	CallerAgent string
	// Fields is the outcome's fields as JSON text; nil is read as {}.
	Fields json.RawMessage
	// Artifacts name where large results live.
	Artifacts []string
}

// ProgressParams are what an agent passes to stage_progress.
type ProgressParams struct {
	Token string
	// Note is the checkpoint a later turn starts from.
	Note        string
	CallerAgent string
}

// Result is the answer to a completion or a progress note. A refusal has
// OK false and Error saying why.
type Result struct {
	OK bool
	// Next is the stage the run moved to.
	Next string
	// Applied is "now" for a change made by this call and "already" for a
	// repeat of the completion that was applied.
	Applied string
	Error   string
	// Retry is true on a refusal of a call that lost a race to another
	// transaction: the same call may go through when made again.
	Retry bool
}

func (e *Engine) Complete(ctx context.Context, p CompleteParams) (Result, error)

func (e *Engine) Progress(ctx context.Context, p ProgressParams) (Result, error)
```

`stage_complete` takes the completion token from the brief, one of the outcomes the stage declares,
that outcome's `fields` (an object; leave out when the outcome declares none) and, optionally,
`artifacts`: a list of at most 64 strings, of at most 1024 characters each, naming where large
results live. The engine checks, in this order:

1. the arguments: a token and an outcome are given, `artifacts` is within its limits, and the
   `fields` text is at most 1 MiB (checked before it is decoded);
2. the token belongs to an attempt of a stage run;
3. the attempt has not ended (a refusal here is logged as `completion_refused`, once per stage run
   and again when the reason changes);
4. the caller is the agent the stage was dispatched to, when the harness reports the caller (pass it
   as `CallerAgent`);
5. a repeat of the completion already applied is answered again, changing nothing (below);
6. the run is still working;
7. the outcome is one the stage declares;
8. `fields` is an object that validates against the outcome's schema, and `fields` and
   `artifacts` together are at most 64 KiB as JSON.

On success the transition is committed and the run advances at once. On failure the `Result` has
`OK` false and a precise `Error` (it names the declared outcomes, the missing field and so on), and
nothing changes, so the agent can correct itself and call again within the same turn. A refusal is
a `Result`, never a Go error; the error is for what the engine could not carry out, such as a store
failure.

- **Idempotent repeat.** A second call for an attempt that is already completed, with the same outcome
  and the same fields, succeeds again with `Applied` `already`. A repeat with a different outcome or
  different fields is refused.
- **Dead tokens.** A token from an earlier attempt, or from one past its deadline, is refused and
  never applied. The refusal is logged once per stage run, and again only when its reason changes.

`stage_progress` saves a checkpoint (what is done, what is next, where the work lives, up to 64 KiB)
when the agent cannot finish in this turn. If the turn then ends normally and the stage has turns
left (`turns: { max: N }`), the engine dispatches a continuation turn into the same session with
the same token and the last note. Only a note written during the turn that just ended earns a
continuation; an older note does not.

### The token secret

Each attempt's token is derived from `engine.Options.TokenSecret`: at least 32 bytes, with only the
token's hash stored. **Only the dispatching host holds the secret.** Keep it out of the store, for
example in a file readable only by the host's user. A process that only takes completions never needs
it: it hashes the token it is handed and looks the hash up in the shared store. Without a
`TokenSecret` a dispatching engine uses a random one held in memory, so a turn resent after a restart
carries a new token under a new turn key. Engines that share one schema must be given the same
secret.

## Completion-only mode and the MCP server

A harness may take turns in one process while completions arrive in another. Build the engine with
`engine.Options{Store: st, CompletionOnly: true}` and it starts no turns, runs no tick and derives no
tokens; it needs no harness, no definitions and no secret, and only commits completions to the
shared store, checked against the definitions pinned there. `sekaisen-mcp` is that engine behind a
stdio MCP server that exposes only `stage_complete` and `stage_progress`:

```text
sekaisen-mcp --store <dsn> --schema <name> --harness <name> --owner <role> [--agent <id>]
```

- `--store` is a PostgreSQL connection string, `--schema` the schema the dispatching engine opened,
  `--harness` the harness name that schema is bound to, and `--owner` the role that owns it (see
  [the store](store.md)). `sekaisen-mcp` attaches to the schema; it never creates or migrates it,
  and refuses one at another version than its own.
- `--agent` names the agent the connection belongs to, so the engine refuses a completion for
  another agent's stage. Without it, any agent that holds the token may complete.
- **No password.** An agent-facing process must not hold a database secret in its arguments or its
  environment: `sekaisen-mcp` exits 2 when `--store` carries a password or `PGPASSWORD` is set. Give
  the credentials through peer authentication or a passfile (`PGPASSFILE`), for example
  `--store "host=/run/postgresql dbname=demo user=demo_agent"`.
- Its role needs only `USAGE` on the schema, `SELECT` on its tables, and `INSERT` and `UPDATE` on
  `stage_runs`, `runs` and `transitions`. Through `sekaisen-mcp` a caller can complete, or report
  progress on, only the stage whose live token it presents, and only its own stage when `--agent` is
  given (above). The role itself is broader: it can insert and update rows of `runs`, `stage_runs`
  and `transitions` with plain SQL, and so move or end any run of the schema. Keep its credential
  out of the agents' reach: run `sekaisen-mcp` as an operating-system user the agents' own tools do
  not run as, and connect with peer authentication mapped to the role (`pg_ident.conf`) or a
  passfile only that user can read. See [roles and grants](store.md#roles-and-grants).
- It exits 0 when its input ends or its output closes, 1 when the store cannot be opened or serving
  fails, and 2 on a bad flag, a `--store` that cannot be read as a connection string, a password in
  `--store` or `PGPASSWORD`. `sekaisen-mcp --version`
  prints its version.

A harness that speaks MCP but has no plugin system needs nothing else for completion; it still needs
an adapter for the required calls. An operator reads the same schema with
`sekaisen runs --store <dsn>` and `sekaisen status <run_id> --store <dsn>` (with `--schema` and
`--owner` as above), which open it read-only.

## Several harnesses: `route` and `command`

The engine takes one harness. Two packages let that one harness be several.

`adapter/route` is a harness over others. `route.New(route.Options{Default, Backends, Agents})`
takes a default harness, named harnesses (a name matches `^[a-z][a-z0-9_-]{0,31}$`) and a map from
an agent to the name of the harness that runs it. The router sends:

- `OpenSession` and `StartTurn` to the agent's harness, and every agent `Agents` does not list to
  the default. A turn's cap is cut to that harness's own `TurnCap`;
- `ReadRunOutcome`, `AbortTurn` and `Respond` to the harness that gave the run id. A named harness's
  run ids carry the prefix `<name>/`; the default's carry none, so ids it gave before the router
  existed still reach it. The default's own ids must therefore never start with a harness's name
  and a `/` (OpenClaw's start with `agent:`, which no name can);
- `Deliver` to the harness of the agent the session key ends with.

It implements `Aborter` and `Responder`: a harness that does not answers `AbortTurn` with false and
refuses `Respond`. Its capabilities merge the harnesses': the longest `TurnCap`, the sum of
`MaxConcurrent`, shared out in a `LanePool` per harness (its agents, and the default's for every
other agent) so each harness keeps its own lanes, `CanAbort` when any can,
`ReportsRuntime` only when all do, the default's `SubscriptionProvider`, and an `AgentTools` that
asks the agent's harness.

`adapter/command` is a harness that runs each turn as one run of a command.
`command.New(command.Options{Command, Dir, PassEnv, TurnCap, MaxConcurrent, Stdout, OnTurnEnd})`
starts the program (an absolute path, no shell) for each turn, with the turn as one JSON object on
stdin, in its own process group. `StartTurn` returns at once; the process is not bound to the call's
context. The turn ends `ok` on exit 0, `error` on another exit, `timeout` past its cap and `killed`
on `AbortTurn` or `Close`; the group is killed in each case, and when the process exits. A repeated
idempotency key returns the run id it got before. Run ids hold a nonce drawn by `New`, so another
`Harness` value, as after a restart, reads them unknown. With `Stdout: "result"` the process may
print `{"outcome", "fields", "artifacts"}`; the harness passes it, with the token read from the
brief and the turn's agent, to the `Completer` set with `SetCompleter`, and reads the turn as ended
only after that. `Deliver` is refused and there is no `Respond`. `serve` builds both from its
[`harnesses`](serve.md#command-harnesses) section.

## A minimal adapter

This in-memory harness is the whole interface with `AbortTurn` included. It starts no real agent: a
turn runs until `Finish` is called. The file is `adapter/example_memory_test.go`; its `Example` runs
a pipeline on it against the engine with an in-memory store, playing the agent, and `go test` checks
its output.

<!-- example: adapter/example_memory_test.go -->
```go
// A minimal adapter.Harness that keeps everything in memory, and a run of a
// pipeline on it. The harness starts no real agent: a turn runs until the
// host calls Finish. Replace the bodies with calls to your harness.
package adapter_test

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// MemoryHarness is the whole adapter interface, the optional AbortTurn
// included. The engine calls it from several goroutines, so a mutex guards
// its state.
type MemoryHarness struct {
	mu sync.Mutex
	// turns holds each turn by its harness run id, and order the run ids
	// in the order the turns started.
	turns map[string]*memoryTurn
	order []string
	// byKey holds run ids by idempotency key: a key seen again returns its
	// turn and starts nothing.
	byKey map[string]string
	// delivered is what Deliver was asked to tell each session.
	delivered []string
}

type memoryTurn struct {
	start   adapter.StartTurn
	outcome adapter.RunOutcome
}

var (
	_ adapter.Harness = (*MemoryHarness)(nil)
	_ adapter.Aborter = (*MemoryHarness)(nil)
)

// NewMemoryHarness returns a harness with no turns.
func NewMemoryHarness() *MemoryHarness {
	return &MemoryHarness{turns: map[string]*memoryTurn{}, byKey: map[string]string{}}
}

// Capabilities says what the harness can do.
func (h *MemoryHarness) Capabilities(context.Context) (adapter.Capabilities, error) {
	return adapter.Capabilities{
		TurnCap:              10 * time.Minute,
		MaxConcurrent:        2,
		CanAbort:             true,
		SubscriptionProvider: "demo-subscription",
	}, nil
}

// OpenSession has nothing to prepare: a session here is just a key.
func (h *MemoryHarness) OpenSession(context.Context, string, string) error {
	return nil
}

// StartTurn starts a turn, or returns the one already started under the
// same idempotency key.
func (h *MemoryHarness) StartTurn(_ context.Context, p adapter.StartTurn) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if runID, ok := h.byKey[p.IdempotencyKey]; ok {
		return runID, nil
	}
	runID := fmt.Sprintf("turn-%d", len(h.order)+1)
	h.byKey[p.IdempotencyKey] = runID
	h.turns[runID] = &memoryTurn{start: p, outcome: adapter.RunOutcome{State: adapter.StateRunning}}
	h.order = append(h.order, runID)
	return runID, nil
}

// ReadRunOutcome reports where a turn stands; one the harness never
// started is unknown.
func (h *MemoryHarness) ReadRunOutcome(_ context.Context, runID string) (adapter.RunOutcome, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.turns[runID]; ok {
		return t.outcome, nil
	}
	return adapter.RunOutcome{State: adapter.StateUnknown}, nil
}

// AbortTurn kills a running turn.
func (h *MemoryHarness) AbortTurn(_ context.Context, runID string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.turns[runID]
	if !ok || t.outcome.State != adapter.StateRunning {
		return false, nil
	}
	t.outcome = adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingKilled}
	return true, nil
}

// Deliver records a message for a session.
func (h *MemoryHarness) Deliver(_ context.Context, sessionKey, message string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.delivered = append(h.delivered, sessionKey+": "+message)
	return nil
}

// Finish is what a real harness does when the agent's turn ends.
func (h *MemoryHarness) Finish(runID string, ending adapter.Ending) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.turns[runID]; ok {
		t.outcome = adapter.RunOutcome{State: adapter.StateEnded, Ending: ending}
	}
}

// Last returns the turn started last, and false when none has started.
func (h *MemoryHarness) Last() (runID string, start adapter.StartTurn, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.order) == 0 {
		return "", adapter.StartTurn{}, false
	}
	runID = h.order[len(h.order)-1]
	return runID, h.turns[runID].start, true
}

// oneDefinition is the engine's definition source for a single pipeline.
type oneDefinition struct{ loaded *format.Loaded }

func (d oneDefinition) Current(pipelineID string) (*format.Loaded, bool) {
	return d.loaded, pipelineID == d.loaded.Def.ID
}

// tokenOf reads the completion token from the footer the engine appends to
// every brief. An agent passes it to stage_complete; here the example plays
// the agent.
func tokenOf(message string) string {
	const prefix = "Your completion token is: "
	lines := strings.Split(message, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if token, ok := strings.CutPrefix(lines[i], prefix); ok {
			return token
		}
	}
	return ""
}

func Example() {
	ctx := context.Background()
	loaded, err := format.Load("../testdata/fixtures/defs/fix-loop/pipeline.yaml")
	if err != nil {
		log.Fatal(err)
	}
	if len(loaded.Problems) > 0 {
		log.Fatal(loaded.Problems)
	}
	registry := host.NewRegistry()
	err = registry.RegisterAction("demo.publish", func(context.Context, host.StageCtx, string) error { return nil })
	if err != nil {
		log.Fatal(err)
	}
	harness := NewMemoryHarness()
	var ids atomic.Int64
	eng, err := engine.New(engine.Options{
		Store:       memstore.New(),
		Harness:     harness,
		Registry:    registry,
		Definitions: oneDefinition{loaded},
		Clock:       engine.NewManualClock(time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)),
		// Counted ids, so the output below is the same on every run.
		NewID: func(prefix string) string { return fmt.Sprintf("%s_%d", prefix, ids.Add(1)) },
	})
	if err != nil {
		log.Fatal(err)
	}
	runID, err := eng.StartRun(ctx, "fix-loop", map[string]any{"topic": "rust"}, engine.StartOptions{})
	if err != nil {
		log.Fatal(err)
	}

	// Each tick starts the turn the run waits on; the agent then completes it.
	for _, outcome := range []string{"drafted", "pass"} {
		if err := eng.Tick(ctx); err != nil {
			log.Fatal(err)
		}
		turnID, turn, ok := harness.Last()
		if !ok {
			log.Fatal("no turn started")
		}
		fmt.Println(turn.Agent, turn.SessionKey, turn.IdempotencyKey)
		res, err := eng.Complete(ctx, engine.CompleteParams{Token: tokenOf(turn.Message), Outcome: outcome})
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(outcome, "->", res.Next, res.OK)
		harness.Finish(turnID, adapter.EndingOK)
	}

	// The publish action runs on a tick and the run reaches its end.
	view, err := eng.Status(ctx, runID)
	for range 3 {
		if err != nil || view.Run.Status != store.RunWorking {
			break
		}
		if err = eng.Tick(ctx); err == nil {
			view, err = eng.Status(ctx, runID)
		}
	}
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(view.Run.Status)
	// Output:
	// drafter run:r_1:drafter r_1:draft:1
	// drafted -> check true
	// checker run:r_1:checker r_1:check:1
	// pass -> publish true
	// completed
}
```

Replace the bodies with calls to your harness, and the in-memory store with
[the PostgreSQL store](store.md) for runs that outlive the process.
