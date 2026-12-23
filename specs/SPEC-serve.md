# Spec: serve — V1

Solution status: mandatory (approved by the owner on 2026-12-09)

Adds `sekaisen serve`: a ready-made host program that runs the engine as a service beside an
OpenClaw gateway, configured by one file, so a team can run pipelines without writing Go. It adds a
local control socket that `serve` owns, operator commands on the `sekaisen` command line that use
it, an operator mode of `sekaisen-mcp` that exposes the same commands as MCP tools, and a command
hook for notifications. Lands in `v0.1.0-rc.2` with [the supervisor](SPEC-supervisor.md).

## Objective

Today a host writes its own Go program around the library, as `adapter/openclaw/example_host_test.go`
shows: open the store, build the adapter and the engine, reconcile, run, settle again on reconnect.
Everything a team needs beyond that, starting a run, answering a gate, cancelling, reloading a
changed definition, hearing that a gate is waiting, it writes too. A team that runs OpenClaw but not
Go cannot use the engine at all.

After this step:

- `sekaisen serve --config serve.yaml` runs the engine with the OpenClaw adapter, the PostgreSQL
  store, the default scheduler and every pipeline in a folder, until it is stopped.
- An operator starts, inspects, cancels and answers runs with `sekaisen start | cancel | resolve`, or
  through MCP tools that an agent acting for the operator can hold.
- `serve` runs a command of the host's choosing when a gate opens or reminds, when a run ends, and
  when a run is handed to the supervisor, so the host can notify people its own way.

What a host adds in Go (its own checks, actions and facts) still needs the library; `serve` runs
pipelines whose stages are agents, gates, waits and end stages. Host commands as checks, actions and
facts are the next step (deferred, below).

Users: teams that run agents on OpenClaw and want pipelines without writing Go; the maintainers of
those pipelines, who operate runs.

## Interface

### `sekaisen serve`

```text
sekaisen serve --config <file>
```

Runs until SIGTERM or SIGINT (graceful: stops dispatching, lets the store calls in flight end, exits
0). SIGHUP reloads the pipelines folder. Exit 1 when the configuration, the store, the token secret or
the gateway credentials are unusable at start; exit 2 on a usage error. Logs one line per event to
stderr, `key=value` pairs after a level and a message, never a credential or a connection string.

### The configuration file

YAML, unknown keys refused, every path absolute:

```yaml
store:
  dsn: "host=/run/postgresql dbname=pipelines user=pipelines_owner"   # no password; passfile or peer
  schema: pipelines
  harness: openclaw@main-gateway          # binds the schema to this harness instance
token_secret_file: /var/lib/sekaisen/token-secret       # ≥ 32 bytes, mode 0600
pipelines_dir: /srv/pipelines             # <dir>/<id>/pipeline.yaml with its briefs
gateway:
  url: ws://127.0.0.1:18789
  identity: /var/lib/sekaisen/device.key
  device_token: /var/lib/sekaisen/device.token
  bootstrap_token: /var/lib/sekaisen/gateway.token
  agents: [planner, builder, verifier, operator]
  turn_cap: 90m                           # optional, the adapter's default
  completion_tool: stage_complete         # optional: the name agents see the completion tool under
  resettle_on_reconnect: false            # true only after one live turn showed its ledger row
scheduler:
  wip: { builder: 1, verifier: 1 }          # optional, default 1 per agent
control:
  socket: /run/user/1000/sekaisen/control.sock   # parent folder created 0700, socket 0600
notify:                                   # optional
  command: [/usr/local/bin/pipeline-notify]
  timeout: 30s
```

The file maps one to one onto `engine.Options`, `openclaw.Options`, `pgstore.Options` and
`scheduler.Options`; `docs/serve.md` lists each key with its default.

### The pipelines folder

Every `<pipelines_dir>/<id>/pipeline.yaml` is loaded with `format.Load` and checked with
`checks.Run` against the (empty) host registry and the adapter's capabilities. A definition with an
error is refused: it is logged, with its findings, and `start` refuses its id with the reason; the
others load. A definition's `id` must equal its folder name. Running runs keep the version they
started on (the engine pins it); a reload changes only later starts.

Reload: SIGHUP or the control `reload` call re-reads the folder, and replaces a pipeline only when
the new version passes its checks; a refused new version leaves the last good one in place and
reports why.

### The control socket

HTTP/1.1 with JSON bodies over the Unix socket at `control.socket`. Whoever can connect to the
socket is an operator: the socket is mode 0600 in a folder mode 0700 owned by the user `serve` runs
as. Every call that changes state takes an `actor`, recorded in the transition log.

| Call | Request | Response |
|---|---|---|
| `GET /v1/pipelines` | | every pipeline: id, version, hash, `ready` or `refused` with findings |
| `POST /v1/runs` | `{pipeline, inputs, priority?, actor}` | `{run_id}` |
| `GET /v1/runs?status=&pipeline=&limit=` | | runs, newest first |
| `GET /v1/runs/{id}` | | the run, its live stage, its open gate, the last 20 transitions |
| `POST /v1/runs/{id}/cancel` | `{actor, reason?}` | `{}` |
| `POST /v1/runs/{id}/gate` | `{outcome, actor, note?}` | `{}` — answers the run's open operator gate |
| `POST /v1/reload` | `{actor}` | the pipelines, as `GET /v1/pipelines` |
| `GET /v1/health` | | store, gateway (connected, paired, waiting for approval with the request id), tick age |

Errors are `{error: {kind, message}}` with the engine's error kinds (`invalid`, `unknown_run`,
`run_ended`, `gate`, `refused`); HTTP 400, 404, 409 or 503. A start triggers an immediate tick so the
first stage dispatches without waiting for the next.

### Operator commands

```text
sekaisen pipelines --control <socket> [--json]
sekaisen start <pipeline> --control <socket> [--input key=value]... [--inputs-file <json>] [--actor <name>]
sekaisen cancel <run_id> --control <socket> [--reason <text>] [--actor <name>]
sekaisen resolve <run_id> <outcome> --control <socket> [--note <text>] [--actor <name>]
sekaisen reload --control <socket> [--actor <name>]
```

`--actor` defaults to the OS user name. `runs` and `status` keep reading the store directly, as now.

### `sekaisen-mcp --operator`

```text
sekaisen-mcp --operator --control <socket> --actor <name> [--read-only]
```

Serves MCP tools that call the control socket; it holds no database credential.

| Tool | Arguments | With `--read-only` |
|---|---|---|
| `pipeline_list` | `{}` | yes |
| `pipeline_status` | `{run_id?}` — one run, or the live runs | yes |
| `pipeline_start` | `{pipeline, inputs}` | no |
| `pipeline_cancel` | `{run_id, reason}` | no |
| `gate_resolve` | `{run_id, outcome, note?}` | no |
| `pipeline_reload` | `{}` | no |

`--operator` and the completion mode (`--store`) are exclusive: one entry serves stage tools, another
serves operator tools, so a host can grant them to different agents.

### The notify command

When set, `serve` runs `notify.command` once per event, with the event as one JSON object on stdin
and nothing on the command line:

| Event | When |
|---|---|
| `gate_opened` | an operator gate opens: run, stage, prompt, outcomes, timeout |
| `gate_reminder` | a gate reminds |
| `handoff` | the run enters the supervisor: run, the stage that handed off, ending or outcome, reason |
| `run_ended` | a run ends: status, end stage |

The command runs with the `serve` process's environment minus every variable whose name contains
`TOKEN`, `SECRET`, `PASSWORD` or `KEY`, a working folder of `/`, and the timeout. Its exit status and
the first 2 KiB of its stderr are logged; a failure never stops or slows the engine, and events are
not retried. Commands run one at a time, in event order, from a queue of at most 1000 events; when the
queue is full the oldest is dropped and logged.

## Behaviour

### Start-up order

1. Read and validate the configuration; refuse a password in `store.dsn`, a set `PGPASSWORD`, or a
   credential file readable by group or other.
2. Open the pool and the store with `pgstore.Open` (creates or migrates the schema, binds the
   harness).
3. Load the pipelines folder.
4. Build the adapter and the engine; `Reconcile`.
5. Open the control socket.
6. Run the adapter and the engine; when `resettle_on_reconnect` is true, call `Resettle` on every
   value of `Reconnected()`. When it is false, log once per reconnect that turns in flight were not
   settled again, and why.

### The rollout check, in `serve`

`serve` logs, for the first turn it reads after start, whether the outcome came from a task-ledger
row (`ledger row seen for <idempotency key>`) or read `unknown`. `GET /v1/health` reports the same.
That is the evidence the operator needs before setting `resettle_on_reconnect: true`
([docs/openclaw.md](../docs/openclaw.md#run-reconnected-and-engineresettle)).

### The completion tool's name

A host can expose `sekaisen-mcp`'s tools under other names, for instance because the harness prefixes
MCP tools with the server name, or because another plugin already owns `stage_complete`.
`gateway.completion_tool` (and `completion_progress_tool`) sets the names the engine writes in the
brief's footer; a new `engine.Options.CompletionTools` carries them, defaulting to `stage_complete`
and `stage_progress`. `docs/format.md` "The footer" says the footer names the host's completion tool,
`stage_complete` by default.

### Security

- `serve` runs as the owner role of the schema; agents complete stages through `sekaisen-mcp` as the
  agent role, which cannot write gates, definitions or limits.
- The control socket is the only way to start, cancel or answer runs besides the library. A host that
  runs agents as the same OS user as `serve` gives them that power through the socket, as it would
  through the owner's database credential; `docs/serve.md` says so and shows the separate-user
  set-up (systemd `User=`, the socket folder's group).
- `sekaisen-mcp --operator` holds no credential; its power is the socket's.

## Tests

- Configuration: every key, defaults, refusals (unknown key, relative path, password in DSN, set
  `PGPASSWORD`, readable credential file, missing pipelines folder).
- Pipelines folder: load, refuse with findings, id ≠ folder refused, reload keeps the last good
  version, running runs keep their pin.
- Control API: each call against an engine on memstore with the fake harness, including the error
  kinds; socket and folder modes; a start dispatches without waiting for the tick.
- `sekaisen start | cancel | resolve | pipelines | reload` against a test socket; their usage errors.
- `sekaisen-mcp --operator`: tools list with and without `--read-only`, each tool's call, refusal of
  `--operator` with `--store`.
- Notify: event payloads, environment filtering, timeout, failure logged and not retried, queue
  overflow.
- End to end (PostgreSQL in testcontainers, a fake gateway): `serve` starts, a run goes through an
  agent stage completed with `sekaisen-mcp` and an operator gate answered with `sekaisen resolve`;
  SIGHUP reload; SIGTERM shutdown; restart resumes the run.

## Success Criteria

- A team runs a pipeline of agent and gate stages on OpenClaw with `serve`, `sekaisen-mcp` and a
  configuration file, without writing Go.
- Every operator action is possible from the command line and from MCP, and each is recorded with its
  actor.
- `docs/serve.md` covers configuration, the socket, the commands, the MCP entries, notify, the
  rollout check and the separate-user set-up; the README's quick start shows `serve`.

## Out of Scope (Deferred)

- Host commands as checks, actions and facts (`hooks:` in the configuration, JSON in and out). The
  next step: [serve hooks](SPEC-serve-hooks.md).
- Schedules (start a pipeline at a time) in `serve`; a host can call `sekaisen start` from a timer.
  Taken up by [serve schedules](SPEC-serve-schedules.md).
- Harnesses other than OpenClaw in `serve`.
- A web interface; Prometheus metrics.
- Remote control over TCP.

## Decisions

1. **A generic program in the public repository.**
   - (a) **Chosen:** `sekaisen serve`, configured by file. OpenClaw users run pipelines without Go,
     and every host gets the same tested wiring. Approved by the owner on 2026-12-09.
   - Not chosen: (b) every host writes its own program from the example: the wiring is subtle
     (reconcile order, resettle gate) and each copy drifts.
2. **How operator calls reach the engine.**
   - (a) **Chosen:** a control socket owned by `serve`. One process loads the definitions and writes
     gates and definitions, under the owner role; the command line and the MCP tools are thin clients
     with no database credential.
   - Not chosen: (b) `sekaisen-mcp` writes directly with a new operator database role and a
     non-dispatching engine: a second process loading definitions, and a role with gate and
     definition writes in the agents' MCP configuration. (c) Operator calls only through the library.
3. **The control transport.**
   - (a) **Chosen:** HTTP with JSON over a Unix socket, permissions from the file system.
   - Not chosen: (b) TCP on loopback with a bearer token: reachable by every local user, and a token
     file to manage; (c) gRPC: a new dependency for six calls.
4. **Reloading definitions.**
   - (a) **Chosen:** on SIGHUP and the `reload` call; a new version replaces the old only when it
     passes its checks.
   - Not chosen: (b) watching the folder: a half-written file would be loaded.
5. **Notifications.**
   - (a) **Chosen:** one command hook with the event as JSON on stdin. The host decides the channel.
   - Not chosen: (b) a webhook URL: needs a listener; (c) built-in chat integrations.
6. **Settling turns again on reconnect.**
   - (a) **Chosen:** off by default, switched on in the configuration after the first live turn shows
     its ledger row; `serve` logs the evidence.
   - Not chosen: (b) on by default: on a gateway whose ledger does not show the turns, every reconnect
     would end every turn in flight `lost`.
