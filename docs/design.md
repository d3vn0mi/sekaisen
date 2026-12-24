# sekaisen design overview

This is the design of sekaisen: the ideas, the two state machines, the completion contract and the
interfaces between the engine, its host and the harness. sekaisen is 0.x, so details can still
change between minor versions. The format reference ([`format.md`](format.md)) and the adapter
reference ([`adapter.md`](adapter.md)) hold the details and are the contract; where this overview
and they differ, they win. The Go side is in [embedding the engine](embedding.md), [the
store](store.md) and [the command line](cli.md).

## Contents

- [The problem](#the-problem)
- [Concepts](#concepts)
- [The pipeline definition](#the-pipeline-definition)
- [Two state machines](#two-state-machines)
- [Running a stage](#running-a-stage)
- [Storage](#storage)
- [Checks before a run](#checks-before-a-run)
- [Simulation](#simulation)
- [The scheduler](#the-scheduler)
- [The harness adapter](#the-harness-adapter)
- [The host](#the-host)
- [Conformance](#conformance)
- [Room for later](#room-for-later)

## The problem

Multi-stage work across AI agents is often wired together by the agents themselves. One agent's turn
hands work to another and waits for the reply. The rules about what comes next (retry this, loop at
most three times, ask a person before publishing) live in prompts. That breaks in predictable ways.
A long wait inside a turn dies when the turn hits its time limit. A reply that never comes looks
the same as a reply that said nothing. A verdict written as prose gets misread. A restart loses
every pipeline that was in flight. And nobody can test a pipeline without running it, at full price.

sekaisen moves those rules out of the prompts and into a file the engine reads:

- **A turn never waits on another turn.** The engine dispatches a turn and returns. The pipeline's
  state lives in the engine's store, not in anyone's context window.
- **An agent ends its stage with a typed call**, naming one of the outcomes the stage declares. The
  engine, not the agent, decides what happens next.
- **The rules are data.** Transitions, retries, loop bounds, gates and deadlines are in the
  definition, so they can be checked before a run and simulated without one.

## Concepts

| Term | Meaning |
|---|---|
| **Pipeline** | One YAML file: its stages, the outcomes each stage may end with, and where each outcome leads |
| **Stage** | One step of a pipeline: an agent's work, a gate, a check, an action, a wait or an end |
| **Outcome** | A named way a stage can end, with an optional schema for the fields that come with it |
| **Run** | One execution of a pipeline, with its inputs, moving through the stage graph |
| **Stage run** | One attempt of a run at one stage. Each visit to a stage creates one, and each retry within a visit another |
| **Attempt** | One try at a stage. Each attempt is its own stage run, with its own idempotency key, its own token and its own deadline |
| **Turn** | One unit of agent work in the harness: a prompt in, tool calls, a reply out |
| **Role** | The `agent:` name in a definition. The adapter resolves it to an agent in the harness |
| **Brief** | The Markdown template the engine renders into the message that starts an agent's turn |
| **Host** | The program that embeds the engine. It registers checks, actions and polled facts, and owns the surfaces where people resolve gates |
| **Adapter** | The code that connects the engine to one harness |

## The pipeline definition

A definition declares its `format`, an `id`, a hand-bumped `version`, a JSON Schema for its
`inputs`, optional `defaults`, the `start` stage and the `stages`. The README has a complete
example. A published JSON Schema validates every definition, and keys starting with `x-` are kept
for tools and ignored by the engine.

### Stage types

| Type | What it does | Completes when |
|---|---|---|
| `agent` | Dispatches a turn to a role, with a rendered brief | The agent calls `stage_complete`, or the engine classifies how the turn ended |
| `gate` | Waits for something outside: `who: operator` waits for a person, `poll:` waits for a fact the host checks, such as a merged pull request | A person resolves it, the polled fact turns true, or its timeout edge fires |
| `check` | Runs a deterministic predicate the host registered by name. No model is involved | At once, with one of its declared outcomes |
| `action` | Runs a deterministic side effect the host registered by name, with an idempotency key | When the action resolves. A failure follows the retry policy |
| `wait` | Waits for a duration, or until an instant | When the timer fires |
| `end` | Ends the run, with the status `completed`, `failed` or `canceled` | At once |

`subpipeline` and `parallel` are reserved names. The 0.1 validator refuses them, so a definition
cannot depend on them before they exist.

### Outcomes, transitions and guards

Every `agent`, `gate` and `check` stage declares a closed set of outcomes. Each has an optional
`fields` schema and a `next`. A `next` is either a stage id, or an ordered list of `{ if, to }`
branches that ends with an unconditional one:

```yaml
fail:
  fields: { findings: string }
  next:
    - { if: "count(check.fail) < 3", to: draft }
    - { to: failed }
```

Guards are written in a small, fixed expression language, never in general code:

- `count(<stage>.<outcome>)`: how many times a stage ended with an outcome in this run;
- `attempts(<stage>)`: how many attempts a stage has taken;
- `<stage>.<field>`, the fields of a stage's latest completed visit, and `inputs.<path>`;
- comparisons, `and`, `or`, `not`, parentheses, integers, strings and booleans.

Because the language is fixed, the checks can read the bounds out of a guard, and the simulator can
explore it exactly.

### Deadlines and retries

- `deadline` is the wall-clock budget for one attempt, across all of that attempt's turns. When it
  passes, the attempt ends as `timeout`. A retry gets a fresh deadline.
- `retry: { max, on: [...] }` names which engine-classified endings are retried: `no_result`, `lost`,
  `timeout` and `turn_error`. An outcome the agent chose is never retried automatically: it follows
  its `next`.
- When the retries run out, the stage takes its `on_exhausted` edge, by default the pipeline's
  `failed` end.

### Briefs

A brief is a Markdown template beside the definition. The engine renders it with the run's inputs,
the fields of earlier stages, the stage's declared outcomes and the completion token. It then appends
a fixed footer that tells the agent how to finish: call `stage_complete` with the token and one of the
listed outcomes, or `stage_progress` to save a checkpoint. A placeholder with no value yet renders as
a visible `(unset: stage.field)`, never as an error.

A brief says what this stage needs. How the agent does its job stays with the agent and its harness.

### Versioning

Every run stores the SHA-256 of its definition file and the briefs it references. A run finishes on
the version it started on, even if the file changes while it is in flight. The store keeps the bytes
of the file and its briefs for every version a run has started on, and the engine loads a run's
version again from them, refusing one that no longer hashes the same, so a change applies to new
runs only.

## Two state machines

### The run

A run moves through the pipeline's own graph: the stages and the transitions the definition
declares. Its status is one of `working`, `input_required` (its live stage is an operator gate, or an agent's turn waiting on a person),
`completed`, `failed` or `canceled`. An `end` stage ends a run, and so does a cancellation. The
engine also fails a run it cannot move on: a guard that cannot be evaluated, a stage that can never
run, or an exhausted stage with nowhere to go.

### The stage run

Every stage run, whatever the stage, moves through one fixed lifecycle. Its states are the
[A2A](https://a2a-protocol.org/) task states, so a stage run maps onto an A2A task without
translation:

| State | A2A task state | Meaning |
|---|---|---|
| `submitted` | `submitted` | Created, waiting to be dispatched or run; also between continuation turns |
| `working` | `working` | A turn is in flight, a wait is running, or a poll gate is polling |
| `input_required` | `input-required` | An operator gate, or an agent's turn, is waiting on a person |
| `completed` | `completed` | Ended with one of its declared outcomes |
| `failed` | `failed` | Ended with an engine-classified ending, or a gate timed out. A retry is a new stage run |
| `canceled` | `canceled` | Canceled with its run |
| `rejected` | `rejected` | Refused before it could run, such as a brief that cannot be rendered |

The allowed moves:

| From | To |
|---|---|
| `submitted` | `working`, `input_required`, `completed`, `failed`, `canceled`, `rejected` |
| `working` | `submitted` (a continuation turn is due, or a usage-limit pause holds the attempt), `input_required` (the turn waits on a person), `completed`, `failed`, `canceled` |
| `input_required` | `working` (the waiting turn was answered), `completed`, `failed`, `canceled` |
| `completed`, `failed`, `canceled`, `rejected` | none: these are final |

A retry never moves a stage run back: the failed attempt stays `failed` and the retry is a new stage
run, `submitted`, in the same visit.

Any other move is a bug, and the engine refuses it.

## Running a stage

### Dispatch

When the scheduler admits a `submitted` agent stage run, the engine:

1. takes the attempt's idempotency key, `<run>:<stage>:<attempt>`, fixed when the stage run was
   created;
2. derives the attempt's completion token from the host's secret and that key, so the same attempt
   always gets the same token, and records the dispatch with only the token's hash;
3. renders the brief;
4. calls the adapter's `OpenSession`, then its `StartTurn` with the role, the session, the message,
   the turn cap, the turn's key and the completion tools;
5. records the adapter's run id and moves the stage run to `working`, in one transaction.

Then it returns. Nothing in the engine waits on the turn. The recorded dispatch is a reservation,
held under a lease of three call timeouts. A crash between steps 2 and 5, or a `StartTurn` that
times out or returns an error wrapping `adapter.ErrMaybeStarted`, leaves the reservation in place:
once its lease lapses the same message is sent again under the same key, so a harness that already
started the turn does not start it again.

### The completion contract

An agent finishes its stage with:

```text
stage_complete(token, outcome, fields?, artifacts?)
```

The engine checks, in this order (the [adapter reference](adapter.md#the-completion-contract) has
the limits):

1. a token and an outcome are given, and `fields` and `artifacts` are within their limits;
2. the token belongs to an attempt of a stage run, and that attempt has not ended;
3. the caller is the agent the stage was dispatched to, where the harness reports the caller;
4. the call is not a repeat of the completion already applied (a repeat is answered below);
5. the run is still working;
6. the outcome is one the stage declares;
7. `fields` is an object, within the size limit together with any `artifacts`, and validates against
   that outcome's schema.

On success it commits the transition and advances the run at once, without waiting for the next tick.
On failure it returns a refusal naming precisely what was wrong, such as the declared outcomes, and
changes nothing. The agent can correct itself and call again in the same turn. A second identical
call for an attempt that is already complete returns the applied result again, so an agent that
retries after a slow tool response does no harm. A call with a retired token, such as one from a turn
that outlived its deadline, is refused and logged, never applied.

Inside a turn, `stage_progress(token, note)` saves a checkpoint: what is done, what is next and where
the work is.

### When a turn ends without completing

The engine also learns how each turn ended, from the adapter's `ReadRunOutcome`, and classifies an
ending without `stage_complete`:

| Ending | When |
|---|---|
| `no_result` | The turn ended normally, without completing and without a fresh progress note |
| `continue` | The turn ended normally after `stage_progress`: the stage wants another turn |
| `turn_error` | The turn failed, was killed or hit the harness's turn cap |
| `usage_limited` | The provider refused the turn because a usage limit was hit, or the turn ran on a provider the pipeline does not allow |
| `timeout` | The attempt's deadline passed |
| `lost` | After a restart, the harness no longer knows the turn, or the harness reports that it cut the turn itself (`adapter.EndingLost`), as by its own restart |

Each ending goes to the retry policy, except two. `continue` leads to a continuation turn.
`usage_limited` returns the stage run to `submitted` without using a retry, and pauses that provider,
or the pipeline's provider policy.

When a deadline passes, the engine cannot always stop the turn, since not every harness can abort
one. So it retires the token first: whatever the late turn does, it can no longer complete the stage.
Then it asks the adapter to abort the turn, if the adapter can, and applies the retry policy.

### Stages longer than one turn

A stage can allow several turns with `turns: { max: N }` (the default is 1). When a turn ends after a
fresh progress note, with turns and deadline left, the engine dispatches a continuation turn into the
same session. It carries the same token and the last note. When the turns run out without a
completion, the attempt ends as `no_result`.

### Gates

- **`who: operator`.** The stage run moves to `input_required` and the engine emits an event with the
  rendered prompt and the declared outcomes. The host shows it to a person, with one button per
  outcome for example. The host resolves the gate with the person's choice, and the resolution
  records who made it. Neither completion tool can resolve a gate, so an agent that reaches the
  engine only through them, as through `sekaisen-mcp`, cannot approve its own work. Through
  `sekaisen-mcp`, they hold a caller to its own stage only when it runs with `--agent <id>`; without
  it, they act on whichever stage the presented token belongs to, so any agent that holds a live
  token can complete that stage. The database role `sekaisen-mcp` connects as is broader: it can
  insert and update rows of `runs`, `stage_runs` and `transitions`, so with plain SQL it can move or
  end any run, past a gate included. Its credential must stay out of the agents' reach (see
  [roles and grants](store.md#roles-and-grants)).
- **`poll:`.** The gate names a fact the host registered and an interval. The engine polls it on its
  tick, backing off when the fact fails, and takes the gate's outcome when it turns true.
- **Timeouts.** Every gate has a `timeout` and an `on_timeout`: by default, remind and wait again, or
  take a named edge. A wait for a person never sits inside an agent's turn.

### Restart reconciliation

Everything the engine knows is in its store. On start, before its first tick (`Engine.Reconcile`,
which `Engine.Run` calls first), it reads every agent stage run with a turn in flight from the
harness:

- if the adapter reports that the turn ended, the engine classifies the ending as above;
- if the harness no longer knows the turn, the attempt ends as `lost`, its token is retired and the
  retry policy applies: a retry is a new attempt, with a new idempotency key and a new token. A turn
  dispatched less than one call timeout ago is not lost yet, since an out-of-process harness may not
  list a turn it has just accepted; the ticks read it again;
- a turn still running is kept, and one that cannot be read yet is left to the ticks;
- aborts still due are asked again;
- gates, waits, checks and actions resume from their stored times.

A dispatch the engine recorded without the turn it started is sent again by a tick, under the same
key, once the reservation's lease has lapsed, so the harness can drop a duplicate. Every
reconciliation decision is written to the transition log, with the actor `engine:reconcile`. When
the harness restarts under a running engine, a host calls `Engine.Resettle` to settle the turns in
flight the same way.

### Cancellation

Cancelling a run moves it and its live stage run to `canceled`, retires the token and asks the adapter
to abort the turn, if it can. Nothing is undone automatically. A pipeline that needs clean-up declares
an `on_cancel` action stage, which runs once.

## Storage

The engine talks to its state through the `store.Store` interface: every change runs in one
transaction, and the engine keeps nothing outside the store that it needs for correctness, so a new
engine on the same store carries on where the last one stopped. Two stores implement it:

- **PostgreSQL** (`store/pgstore`, PostgreSQL 15 or later), for runs that outlive the process. Each
  program that runs pipelines gets a schema of its own, and a schema is bound to one harness
  instance. Several engines, in one process or several, may share a schema; they coordinate only
  through it. Each transition, on commit, sends a `NOTIFY` on the channel `<schema>_transitions`, a
  wake-up hint for a host that listens. [The store](store.md) has the details.
- **In memory** (`store/memstore`), for simulation and tests.

The PostgreSQL schema holds these tables, created by the migrations in `store/pgstore/migrations`:

| Table | Holds |
|---|---|
| `meta` | The schema version, the engine version and the harness the schema is bound to |
| `definitions` | One row per definition version a run has started on: its pipeline, hash, version and the file's bytes |
| `briefs` | The bytes of each brief of each stored definition version |
| `runs` | Each run: its pipeline, pinned definition hash, inputs, status, current stage and priority |
| `stage_runs` | Each stage run: attempt, state, token hash, idempotency key, adapter run id, session, turns used, deadline, outcome, fields, progress note and the provider that ran its last turn |
| `transitions` | The append-only log. Every state change of a run or a stage run writes one row, in the same transaction |
| `gates` | Gates that are waiting or resolved, and who resolved them |
| `limits` | Scheduler pauses, such as a provider paused until its usage limit resets |

Every change to a run or a stage run is a compare-and-set update: it applies only if the row is
still at the version the caller read. A change that loses a race is a no-op, and the caller reads
again. The store interface has no way to update or delete a transition, so the log only grows and is
the run's whole history, the world line the project is named after.

## Checks before a run

`checks.Run` runs every check on a definition. The engine does not call it: a host runs it, with
its registry and the harness's capabilities, before it accepts a definition (see [embedding the
engine](embedding.md#the-definition-source)). `sekaisen check <file>` runs it from the command line
with no registry, so it runs the built-in checks only and reports an unregistered name as a
warning. A host adds checks of its own, which run only in its own call.

| Check | What it verifies |
|---|---|
| **Schema** | The file validates against the JSON Schema for its `format`, and every id and name is an identifier |
| **References** | Every `next` target exists. Every `check`, `action` and polled fact is registered by the host. Every brief exists, and every placeholder names an input or a stage |
| **Graph** | Every stage is reachable from `start`, every stage that is not an end has a way out, an end is reachable from every stage, and every outcome has a `next` |
| **Termination** | Every cycle passes through an answered operator gate (a timeout edge or a poll gate does not count), or through a branch whose guard bounds it, such as `count(check.fail) < 3` |
| **Policy** | Every path from `start`, or from the `on_cancel` action, to a stage marked `deploys: true` passes a gate that a person resolves. It also reports the provider policy, and refuses a policy other than `fleet` on a harness that cannot report which provider ran a turn |
| **Timing** | Each stage's turn cap fits within the harness's turn cap, each deadline leaves at least a minute for each turn a stage allows, and no gate reminds more often than once a minute, or later than its timeout |
| **Failure** | Every stage that can fail without one of its outcomes has somewhere to go once its retries run out: its own `on_exhausted`, or a `failed` end. A retry that can never apply is a warning |
| **Host checks** | Whatever the host adds, such as checking that each agent has every tool its stage needs. They run where the host calls `checks.Run` with its registry, never in `sekaisen check` |

## Simulation

`sekaisen simulate <file> --script <script.yaml>` (package `simulate`) runs the real engine and
scheduler against a scripted harness, on a virtual clock and the in-memory store. The script says,
for each stage and each visit, which outcome and fields the "agent" returns, or which ending happens
instead (`no_result`, `lost`, `timeout`, `usage_limited`, `turn_error`). It also gives the answers
of checks and polled facts, and how gates are resolved.

- **Output:** the transition log, the final status and the transition coverage, meaning which
  declared edges were taken and which were not.
- **Time is virtual.** Deadlines, gate timeouts and reminders run on a simulated clock, so a 24-hour
  gate timeout takes no time at all.
- **`--explore`** walks every path up to a bound, through every declared outcome and every engine
  ending. It reports any path that does not reach an end, that never ends, or that breaks a policy.

No turn reaches a real agent and no token is spent: the turns go to the scripted harness.

## The scheduler

Agents in a harness are shared and limited. Several pipelines may want the same agent at once, and
providers have usage limits. The scheduler decides which `submitted` stage run is dispatched next:

- **Per-agent work limit.** By default, at most one working stage run per agent per session, so two
  pipelines never talk over each other in one session.
- **Global lane cap.** Never more turns in flight than the harness allows, as its adapter reports.
- **Priority and fairness.** Higher priority first, first in first out within a priority, so one busy
  pipeline cannot starve another that shares its agent.
- **Usage-limit pause.** A turn the provider refused for a usage limit pauses dispatch to that
  provider until the limit resets, for an hour when the reset time cannot be read, or for five
  minutes when the reset has just passed. The stage run goes back to `submitted` without using a
  retry. A pipeline can also say which providers it accepts, and the engine records the provider of
  every turn, so it is always visible where work ran.

A stage run that waits says why, for example `wip:<agent>`, `lane_full` or `paused:provider:<id>`.

## The harness adapter

The core depends on one interface, never on a harness: `adapter.Harness`. `Capabilities` describes
the harness, and four calls do the work. Three more calls are optional, each an interface of its own
that a harness implements beside `Harness`:

<!-- declaration: adapter -->
```go
// Harness is the interface the engine drives. Every call gets a ctx that
// ends when the engine's call timeout passes, and must return once it ends.
type Harness interface {
	// What the harness allows: its turn cap, how many turns may run at
	// once, whether it can abort one, which provider counts as the
	// subscription, whether it reports the provider a turn ran on, and,
	// where it can say, which tools an agent has.
	Capabilities(ctx context.Context) (Capabilities, error)
	// Prepare a session for an agent. May do nothing.
	OpenSession(ctx context.Context, agent, key string) error
	// Start a turn and return its run id at once. The idempotency key lets
	// the harness drop a duplicate after a restart.
	StartTurn(ctx context.Context, p StartTurn) (string, error)
	// How a turn is doing: still running, ended (and how, and on which
	// provider), or unknown.
	ReadRunOutcome(ctx context.Context, runID string) (RunOutcome, error)
	// Send a message into a session without starting a stage. The engine
	// does not call it; a host may use it for its own notifications.
	Deliver(ctx context.Context, sessionKey, message string) error
}

// Aborter: stop a turn that is still running.
type Aborter interface {
	AbortTurn(ctx context.Context, runID string) (bool, error)
}

// Scheduler: let the host's own loop drive the engine's tick.
type Scheduler interface {
	Schedule(schedule string, fn func()) (stop func(), err error)
}

// ToolGuard: inspect tool calls before they run, for extra hardening.
type ToolGuard interface {
	GuardToolCall(fn func(call ToolCall) (allow bool, denyReason string))
}
```

Three parts of the contract carry the most weight:

- **`ReportsRuntime`**, in `Capabilities`, says whether an ended turn names the provider it really
  ran on. A pipeline that limits its providers is judged on that name, so on a harness that cannot
  report it the checks report such a pipeline as an error and `StartRun` refuses it.
- **`adapter.EndingLost`** is a turn the harness itself cut, as by its own restart. The attempt ends
  `lost`, like a turn the harness no longer knows, and its retry policy applies.
- **`adapter.ErrMaybeStarted`** is what a harness wraps in a `StartTurn` error when the request may
  have reached it without its answer coming back. The engine then treats the turn as possibly live
  under its key, and sends it again under the same key once the reservation's lease lapses.

sekaisen stays 0.x until the format and this interface are settled. The first adapter is for
OpenClaw ([`openclaw.md`](openclaw.md)). A scripted fake harness, internal to the module, drives the
tests, the simulator and the conformance suite. [The adapter reference](adapter.md) has the contract
call by call.

### Completion over MCP

A host with a tool system of its own registers `stage_complete` and `stage_progress` there, from
`completion.Tools(eng)`. For a harness that speaks MCP, `sekaisen-mcp` exposes only those two tools
over stdio, from a completion-only engine on the same PostgreSQL schema:

```text
sekaisen-mcp --store <dsn> --schema <name> --harness <name> --owner <role> [--agent <id>]
```

It holds no token secret: it checks a token by its hash in the store, against the definition pinned
there. Its connection string carries no password, and it refuses to start when `PGPASSWORD` is set.
The completion contract is the same either way. [The command line](cli.md#sekaisen-mcp) has its
flags and exit codes.

## The host

The host is the program that embeds the engine. It gives the engine:

- **A definition source**, from which the engine loads pipelines by id.
- **A registry** of checks, actions and polled facts by name, plus any extra checks of its own,
  which `checks.Run` runs when the host gives it the registry. `sekaisen check` has no registry: it
  runs only the built-in checks and reports a name a host would register as a warning. Names
  usually carry the host's prefix, such as `demo.notify`, which keeps host-specific behaviour out of
  the definitions' format.
- **The surfaces where people resolve gates.** The engine emits gate events. How they reach a person
  (a chat message with buttons, a web page) is the host's business, and so is checking that the person
  may resolve the gate.
- **An adapter** for its harness.
- **A store**: PostgreSQL, or the in-memory store.

The engine gives the host a small surface back: `StartRun`, `Complete` and `Progress`,
`ResolveGate`, `Cancel`, `Status`, and events through `Subscribe`. [Embedding the
engine](embedding.md) walks through a whole host. The CLI's `status` and `runs` commands read the
same store.

## Conformance

The format is the public contract, and `conformance/` pins it. Each case is a definition, its briefs,
a script of outcomes and the expected transition log, one JSON object per line with no timestamps or
random ids, then the final status and the virtual time the run took. The cases are written by hand
from the format's rules, never recorded from the engine. A runtime in any language is conformant if
it reproduces every expected log. The Go test suite runs every case (`go test ./conformance/...`).

## Room for later

- **Cost budgets** per stage and per pipeline, with a transition when a budget runs out.
- **An XState export** of a definition.
- **Crystallization reports** that read the transition log for decision points whose outcome never
  varies, as candidates to replace with a deterministic check.
- **Subpipelines**, a pipeline as one stage of another, and **each pipeline as an A2A agent** with its
  own agent card. Because stage runs already use the A2A task states, that is a mapping, not a
  rewrite.
- **Parallel stages**, as format 2.
- **More adapters**, and more stores behind the `store.Store` interface.
