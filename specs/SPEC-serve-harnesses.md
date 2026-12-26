# Spec: serve harnesses — V1

Solution status: implemented 2026-12-24; the owner chose a router that picks a harness per agent, with
a command harness as its second backend, and asked for defaults

Lets `sekaisen serve` run some agents' turns through a command instead of the OpenClaw gateway. A
`harnesses:` section in its configuration names commands and the agents they run; a router sends
each turn to the gateway or to its agent's command. Follows [serve](SPEC-serve.md), whose deferred
list names harnesses other than OpenClaw.

## Objective

Today one engine drives one harness, and `serve` builds only the OpenClaw adapter, so every agent of
every pipeline must be an OpenClaw agent. An agent that is a command-line program (a coding agent's
CLI, a script around another agent system) needs a Go host of its own.

After this step:

- `serve.yaml` maps a harness name to a command and the agents it runs. Each turn of such an agent
  is one run of the command, which `serve` starts, watches, caps and kills.
- The command finishes its stage either by calling `stage_complete` through `sekaisen-mcp`, as an
  OpenClaw agent does, or by printing the result on stdout, which `serve` completes for it.
- Agents not named there run through the gateway, as today. A store that already holds turns keeps
  reading them.

The pipeline format, the schema, the conformance suite and the goldens do not change: a harness only
runs turns that format 1 already describes.

## Interface

### Packages

- `adapter/route`: `route.New(route.Options{Default, Backends, Agents})` returns an
  `adapter.Harness` that sends each call to one backend.
  - `Default` is the harness of every agent not listed, and the harness of every run id without a
    backend prefix.
  - `Backends` maps a name (`^[a-z][a-z0-9_-]{0,31}$`) to a harness, and `Agents` maps an agent to one
    of those names.
  - The run ids of a named backend carry the prefix `<name>/`. The default backend's run ids carry
    none, so a run id stored before the router existed still reaches the gateway.
- `adapter/command`: `command.New(command.Options{...})` returns a harness that runs one process per
  turn. It also implements `adapter.Aborter`. `Close` kills every turn it runs. `SetCompleter` gives it
  the function that records a result printed on stdout. Its fields:
  - `Command` (absolute program path first);
  - `Dir` (working folder, `/` when empty);
  - `PassEnv` (names kept although the filter would drop them);
  - `TurnCap` (90 minutes when zero);
  - `MaxConcurrent` (1 when zero);
  - `Stdout` (`ignore` or `result`);
  - `OnTurnEnd` (told how each turn ended, for the log).

Both packages are usable by a Go host as well as by `serve`.

### The configuration file

A new optional top-level key:

```yaml
harnesses:
  local:
    command: [/usr/local/bin/agent-turn]
    agents: [reviewer, checker]
    stdout: result           # or ignore (the default)
    turn_cap: 30m            # optional; 90m by default
    max_concurrent: 2        # optional; 1 by default
    dir: /srv/work           # optional; / by default
    pass_env: [AGENT_API_KEY]
```

- A harness name matches `^[a-z][a-z0-9_-]{0,31}$`.
- `command` is a non-empty list whose first element is an absolute path, checked as a hook's is.
  Nothing passes through a shell.
- `agents` is not empty. An agent appears in at most one harness, and in none if `gateway.agents`
  lists it.
- `dir`, when given, is an absolute path to a folder that exists.
- `pass_env` lists environment variable names. Each is kept in the command's environment even when
  its name holds `TOKEN`, `SECRET`, `PASSWORD` or `KEY`. Every other such name is removed, as for a
  hook.
- `turn_cap` and `max_concurrent` are not negative; zero, or left out, keeps the default (90m, 1).
- The `gateway` section stays required: the router's default backend is the OpenClaw adapter.

### What a turn's command reads

One JSON object and a newline on stdin:

```json
{"agent":"reviewer","session_key":"run:r_4QJ7WZ2K9M1X:reviewer","idempotency_key":"r_4QJ7WZ2K9M1X:review:1","message":"…the brief…","cap_ms":1800000,"tools":["stage_complete","stage_progress"]}
```

- `message` is the brief, with its footer and completion token, exactly as an OpenClaw agent gets it.
- The token appears nowhere else: not on the command line and not in the environment.
- The environment also has `SEKAISEN_AGENT` and `SEKAISEN_TURN` (the idempotency key).

### What a turn's command answers

- With `stdout: ignore`, its stdout is discarded. The command finishes the stage through
  `stage_complete` (`sekaisen-mcp --agent <agent>`), or its turn ends without a result, which the
  engine records as `no_result`.
- With `stdout: result`, its stdout is empty or one JSON object
  `{"outcome": "<declared outcome>", "fields": {…}, "artifacts": ["…"]}`, at most 64 KiB.
  - `fields` and `artifacts` are optional.
  - When the command exits 0 with a result, `serve` completes the stage with the token taken from
    the brief, the agent as the caller, and the outcome, fields and artifacts. The turn reads as
    ended only after that.
  - A refused result ends the turn as `error`, its text `the result was refused: <reason>`.
  - Stdout that is not empty and not one such object also ends the turn as `error`.
  - Empty stdout is no result, as with `ignore`.
- Exit 0 is the ending `ok`, and any other exit is `error`. The error's text is the exit status and
  the first line of stderr, without control characters and at most 200 bytes.
- A turn past its cap is killed with its process group and ends `timeout`. An aborted turn is
  killed the same way and ends `killed`.

### Capabilities through the router

- `TurnCap` is the longest of the backends'; the router cuts each turn's cap to its own backend's.
- `MaxConcurrent` is the sum of the backends'. The scheduler counts lanes in one pool, and
  `scheduler.wip` bounds an agent only within one session, so nothing bounds one backend's turns
  across runs beyond the pool; the documentation says so. (Later: the router reports a lane pool
  per backend, `adapter.Capabilities.LanePools`, which the scheduler enforces.)
- `CanAbort` is true if any backend can abort.
- `ReportsRuntime` is true only if every backend reports it. The command harness does not report it,
  so pipelines whose provider policy is not `fleet` stay refused, as with the OpenClaw adapter today.
- `SubscriptionProvider` is the default backend's.
- `AgentTools` asks the agent's backend. The command harness cannot tell, so it answers nil.

## Behaviour

- **Routing.**
  - `StartTurn` and `OpenSession` go to the agent's backend. An agent no backend lists goes to the
    default, which refuses an agent it does not know, as today.
  - `ReadRunOutcome`, `AbortTurn` and `Respond` go to the backend that the run id's prefix names, and
    a run id without a known prefix goes to the default.
  - `Deliver` goes to the backend of the agent that ends the session key.
  - A backend without `AbortTurn` answers false, and one without `Respond` refuses the answer.
- **A turn's process.**
  - `StartTurn` starts the process and returns at once. The process does not run on the call's
    context.
  - Its run id is `<boot nonce>-<n>`, so an id from before a restart of `serve` reads `unknown`,
    which the engine settles as `lost` and retries.
  - A repeated idempotency key returns the run id it was given the first time.
  - The process runs in its own process group. When it exits, the group is killed, so nothing it
    started runs on.
- **Stopping.** When `serve` stops, it kills every turn it runs, after the engine has stopped. Those
  turns read `unknown` at the next start, then `lost`. A `serve` that crashes cannot kill them: they
  run on until their own end, and the completion of an attempt that was reconciled as `lost` is
  refused.
- **Sessions.** A command has no conversation, so every turn is a new process with its message.
  Continuation turns work, but the command sees only the continuation's message, so `turns.max: 1`
  suits a command agent.
- **Log.** `serve` logs each command turn's end: the harness, the turn key, the ending, and the exit
  status or error. Nothing from stdout is logged.

### Security

- A command runs as `serve`'s user, with what that user can reach: the token secret file (so it
  can make a token for any attempt) and the control socket (so it acts as an operator). The token in
  its brief is not a boundary. The documentation tells operators to run an agent that reads
  untrusted text as another user, through a wrapper command.
- In-process completion passes the turn's agent as the caller, so a result cannot complete a stage
  of another agent.
- Secret-named environment variables are removed unless `pass_env` names them. `serve`'s own token
  secret is read from a file and is never in its environment.
- `SPEC-serve-hooks` refused long-running hook processes, because a hook is a host function bound by
  the call timeout. A turn is different: it is bounded by its cap, killed on abort and on stop, and
  watched by `serve`.

## Tests

- **route:**
  - routing by agent and by run id prefix;
  - a bare run id goes to the default;
  - the capability merge;
  - `AbortTurn` and `Respond` through a backend with the method and through one without it;
  - `Deliver` by session key;
  - a duplicate agent and a bad name are refused.
- **command:**
  - `StartTurn` returns while the process runs, and a repeated key gives the same id;
  - exit 0 reads `ok` and exit 1 reads `error` with the stderr line;
  - the cap reads `timeout` and an abort reads `killed`, with the process group gone;
  - stdin carries the turn and the environment is filtered, with `pass_env` kept;
  - `stdout: result` completes with the token, the agent and the result;
  - a refused result, bad stdout and stdout over 64 KiB each read `error`;
  - an unknown id reads `unknown`;
  - `Close` kills every running turn.
- **serve config:** each refusal above.
- **serve e2e:** one run whose agent stage goes through the gateway and whose next agent stage goes
  through a shell-script command printing its result, both to `completed`. A run id stored without a
  prefix is still read through the gateway.

## Success Criteria

- A pipeline whose agents are split between the gateway and a command runs to its end under `serve`.
- A configuration without `harnesses:` behaves as before, byte for byte in the store.

## Out of Scope (Deferred)

- `serve` without a gateway, every agent a command's.
- A command turn that waits on a person (`Responder`): it needs a protocol while the process runs.
- Per-backend lanes in the scheduler.
- Runtime reports from a command.
- Start-and-poll hooks (issue #24) and a NOCA adapter.

## Decisions

1. A command can print its result as well as complete through MCP. A plain CLI agent cannot call a
   tool, and an outer system (such as a computer-use agent) reports a result, not a tool call.
2. Only a named backend's run ids carry a prefix. Run ids that OpenClaw stored before this step
   carry none and keep reaching it. Every OpenClaw run id begins `agent:`, which no `<name>/` prefix
   can match.
3. Lanes are pooled; a backend's own share is not enforced. Refusing a start when a backend is
   full would turn into a `turn_start_failed` on every tick; per-backend lanes are out of scope.
   (Done later in the scheduler, through lane pools, so no start is refused.)
4. The gateway stays required, to keep this step to one new backend.
