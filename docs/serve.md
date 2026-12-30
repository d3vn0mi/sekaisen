# Running pipelines with `serve`

`sekaisen serve` runs the engine as a service beside an [OpenClaw](openclaw.md) gateway, configured
by one file, so a team can run pipelines without writing a Go program. It opens the PostgreSQL
store, loads every pipeline in a folder, drives the gateway through the OpenClaw adapter, and owns a
local control socket. Operators start, inspect, cancel and answer runs through that socket, with the
`sekaisen` operator commands or with the operator tools of `sekaisen-mcp`. A command of the host's
choosing hears when a gate waits, when a run is handed to its supervisor and when a run ends.
Commands of the host's choosing can also be its [checks, actions and facts](#hooks), or
[jobs](#jobs) that outlast one call, and [schedules](#schedules) start pipelines at set times.

A host that registers its own checks, actions or facts in Go embeds the engine instead (see
[embedding the engine](embedding.md)); `serve` runs the same engine with the wiring of
[the host example](openclaw.md#the-host-wiring), and nothing more.

## What it runs

`serve` checks each pipeline against a host registry that holds its [hooks](#hooks) and against the
adapter's capabilities. It runs pipelines whose stages are `agent` stages, operator gates, `wait`
stages and `end` stages, with a [supervisor](format.md#the-supervisor) if they name one, and `check`
stages, `action` stages and poll gates whose names are hooks. A pipeline is refused, with its
findings, when:

- it has a `check` or `action` stage, or a poll gate, whose check, action or fact is not a hook of
  that kind;
- it sets `providers: subscription` or `providers: allow`, which the OpenClaw adapter cannot hold
  (see [provider policy](openclaw.md#provider-policy));
- any other check reports an error, as `sekaisen check` would, with the turn cap compared against
  `gateway.turn_cap`, or the longest of it and the [command harnesses'](#command-harnesses)
  `turn_cap`.

## The configuration

`serve` reads one YAML file, named with `--config`. Unknown keys are refused, the file holds one
document, and every path is absolute. The example is at `~/.config/sekaisen/serve.yaml` for a
user named `demo`, who owns `/srv/demo`:

```yaml
store:
  dsn: "host=/run/postgresql dbname=demo user=demo_owner"   # no password: peer or a passfile
  schema: demo
  harness: openclaw@demo
token_secret_file: /srv/demo/sekaisen/token-secret
pipelines_dir: /srv/demo/pipelines
gateway:
  url: ws://127.0.0.1:18789
  identity: /srv/demo/sekaisen/device.key
  device_token: /srv/demo/sekaisen/device.token
  bootstrap_token: /srv/demo/sekaisen/gateway.token
  agents: [planner, builder, verifier, operator]
  turn_cap: 90m
  completion_tool: stage_complete
  resettle_on_reconnect: false
scheduler:
  wip: { builder: 1, verifier: 1 }
control:
  socket: /run/user/1000/sekaisen/control.sock
notify:
  command: [/usr/local/bin/pipeline-notify]
  timeout: 30s
hooks:
  checks:
    ci.green: { command: [/srv/demo/hooks/ci-green] }
  actions:
    demo.publish: { command: [/srv/demo/hooks/publish], timeout: 10s }
  facts:
    pr.merged: { command: [/srv/demo/hooks/pr-merged] }
  state_dir: /var/lib/sekaisen/jobs
  jobs:
    deploy:
      start: { command: [/srv/demo/hooks/deploy-start], timeout: 20s }
      poll: { command: [/srv/demo/hooks/deploy-poll] }
      cancel: { command: [/srv/demo/hooks/deploy-cancel] }
schedules:
  nightly-release:
    pipeline: release
    cron: "0 3 * * 1-5"
    timezone: Europe/Athens
    inputs: { topic: nightly }
harnesses:
  local:
    command: [/srv/demo/agents/checker-turn]
    agents: [checker]
    stdout: result
    turn_cap: 30m
```

| Key | Default | Meaning |
|---|---|---|
| `store.dsn` | required | The PostgreSQL connection string `serve` connects with, as the role that owns the schema. It must not carry a password (or an `sslpassword`), and `PGPASSWORD` must not be set: the credentials come from peer authentication or a passfile (`PGPASSFILE`). `sqlite:<path>` with an absolute path selects a SQLite store instead: `sqlitestore.Open` creates or migrates the file at start and binds it to `store.harness`; the password rules do not apply |
| `store.schema` | `sekaisen` | The schema; `pgstore.Open` creates or migrates it at start (see [the store](store.md)). Not allowed with a `sqlite:` store |
| `store.harness` | required | The harness instance the schema is bound to, such as `openclaw@demo` |
| `token_secret_file` | required | The file the completion tokens are derived from (`engine.Options.TokenSecret`). It must exist, be a regular file closed to group and others, and hold at least 32 bytes. It is read once, at start |
| `pipelines_dir` | required | The [pipelines folder](#the-pipelines-folder); it must exist |
| `gateway.url` | required | The gateway's WebSocket address: `ws://` on a loopback host, else `wss://` |
| `gateway.identity` | required | The device identity file, created on the first run |
| `gateway.device_token` | required | The device token file, written once the gateway issues one after pairing |
| `gateway.bootstrap_token` | required | The gateway token file, used only while there is no device token |
| `gateway.agents` | required | The agents the gateway runs; at least one, none empty |
| `gateway.turn_cap` | `90m` | The longest turn (`openclaw.Options.TurnCap`); a duration such as `90m` |
| `gateway.completion_tool` | `stage_complete` | The name the brief's footer gives the completion tool, as the agent sees it (see [the completion tools' names](#the-completion-tools-names)) |
| `gateway.completion_progress_tool` | `stage_progress` | The same for the progress tool |
| `gateway.resettle_on_reconnect` | `false` | Settle the turns in flight again on each reconnect; set it only after [the rollout check](#the-rollout-check) |
| `scheduler.wip` | 1 per agent | How many stage runs of each agent may work at once, by agent; each at least 1 |
| `control.socket` | required | The path of the [control socket](#the-control-socket) |
| `notify` | none | The [notify command](#the-notify-command); left out, nothing is run |
| `notify.command` | required with `notify` | The program and its arguments, as a list; the program is an absolute path |
| `notify.timeout` | `30s` | How long one run of the command may take; `0s` is the default too |
| `hooks` | none | The [hooks](#hooks); left out, `serve` has no check, action or fact |
| `hooks.checks`, `hooks.actions`, `hooks.facts` | none | Each a mapping from a name, as a pipeline names it, to a hook; a name is not empty and holds no control character |
| `hooks.<kind>.<name>.command` | required | The program and its arguments, as a list; the program is an absolute path |
| `hooks.<kind>.<name>.timeout` | none | How long one call may take, at most `28s`: the hook's end, a timeout too, is then reported before the engine's call timeout (30s) ends the call; `0s` or none leaves the call timeout alone |
| `hooks.jobs` | none | The [jobs](#jobs), a mapping from a job name, with the rule of a hook name, to its commands |
| `hooks.jobs.<name>.start`, `.poll` | required | Each a hook, with `command` and `timeout` as above: the command that starts the job, and the one that reports whether it is done |
| `hooks.jobs.<name>.cancel` | none | A hook that cancels the job |
| `hooks.state_dir` | required with `jobs` | An absolute path: where `serve` keeps the jobs' handles. Made with mode 0700 when missing; `serve` refuses to start when it cannot write there when it is a link, another user's, or open to other users |
| `schedules` | none | The [schedules](#schedules), by name; a name matches `^[A-Za-z0-9_.-]{1,64}$` |
| `schedules.<name>.pipeline` | required | The id of the pipeline the schedule starts |
| `schedules.<name>.cron` | required | When: a [cron expression](#schedules) of five fields |
| `schedules.<name>.timezone` | `UTC` | The IANA time zone the expression is read in, such as `Europe/Athens` |
| `schedules.<name>.inputs` | none | The run's inputs, a mapping; left out, the run has none |
| `schedules.<name>.priority` | the pipeline's | The run's priority, an integer |
| `harnesses` | none | The [command harnesses](#command-harnesses), by name; a name matches `^[a-z][a-z0-9_-]{0,31}$`. Left out, every turn goes through the gateway |
| `harnesses.<name>.command` | required | The program run once per turn and its arguments, as a list; the program is an absolute path |
| `harnesses.<name>.agents` | required | The agents whose turns it runs; at least one, none empty, none in `gateway.agents` or in another harness |
| `harnesses.<name>.stdout` | `ignore` | `ignore`, or `result` to complete the stage with the result the command prints |
| `harnesses.<name>.turn_cap` | `90m` | The longest turn; a stage's `turns.cap`, when shorter, applies |
| `harnesses.<name>.max_concurrent` | `1` | How many of its turns run at once; they take none of the gateway's lanes |
| `harnesses.<name>.dir` | `/` | The turns' working folder, an absolute path that exists |
| `harnesses.<name>.pass_env` | none | Variables kept in the command's environment although their name holds `TOKEN`, `SECRET`, `PASSWORD` or `KEY` |

The three gateway files are the [credential files](openclaw.md#pairing-and-the-credential-files) of
the adapter. Their keys are required, but a file need not exist yet: the adapter writes the identity
and the device token itself, so their folder must be writable by `serve`. A credential file that
exists must be a regular file closed to group and others (mode 0600); a link to an open file is
refused too. `serve` checks these files by their type and mode, and the token secret also by its
size; it never reads one into a message.

The two tool names match `^[A-Za-z0-9_.:-]{1,64}$` and must differ. A configuration that is
refused prints every problem in one line, `sekaisen: serve: the configuration is refused: <problem>;
<problem>`, and exits 1. A file that cannot be decoded (an unknown key, a value of the wrong type,
YAML that does not parse) is `sekaisen: serve: the configuration: <error>`, an empty one
`sekaisen: serve: the configuration is empty`, and one with several documents
`sekaisen: serve: the configuration holds more than one document`, each exit 1. No message quotes
the connection string, a credential, or a value of the wrong type from the file; names that are not
secrets, such as a refused completion tool name or a `scheduler.wip` agent, are quoted.

What the file does not set keeps its default: the engine ticks every 5 seconds with a call timeout of
30 seconds, and the adapter allows 8 turns at once, counts `claude-cli` as the subscription
provider, waits 10 seconds for a gateway answer and reconnects with a backoff from 1 to 30 seconds.
The configuration is read once, at start; a change to it needs a restart.

## Starting and stopping

```text
sekaisen serve --config <file>
```

`serve` starts in this order, and a step that fails stops the start before the next one, with exit 1:

1. It reads and checks the configuration (above).
2. It reads the token secret.
3. It opens the connection pool and the store with `pgstore.Open`, which creates or migrates the
   schema and binds it to `store.harness`.
4. It builds the OpenClaw adapter, which connects to nothing yet, and reads its capabilities.
5. It loads the pipelines folder against those capabilities, and logs each pipeline as `ready` or
   `refused`.
6. It starts the adapter, which connects to the gateway and keeps reconnecting from then on.
7. It builds the engine, and subscribes the notify command to its events.
8. It reconciles the turns that were in flight when it last stopped (`Engine.Reconcile`).
9. It opens the control socket.
10. It runs the engine until it is stopped, and watches the adapter's reconnects.

The adapter connects before the engine reconciles, so a turn in flight is read from the gateway at
once rather than waited on. A gateway that cannot be reached does not stop the start: the adapter
keeps trying, the health call reports it, and a turn that cannot be read is left to the engine's
ticks. A gateway credential file that cannot be used, or a gateway that speaks another protocol
version, stops `serve` with `serve: the gateway: <error>` and exit 1.

**Signals.** `SIGTERM` or `SIGINT` stops `serve`: the engine stops dispatching, the control calls in
flight get up to 10 seconds to finish, the notify command in flight runs to its end or its timeout,
events still waiting are dropped with a line in the log, a hook in flight is killed with its process
group (not logged as a failure), and `serve` exits 0 once the store calls and hook processes in
flight have ended. Its longest stop is therefore 10 seconds + 2 × `notify.timeout` + 1 second (71
seconds with the default timeout): the event in flight may first read the store, then run the
command, each bounded by the timeout. A second `SIGTERM` or `SIGINT` during the stop ends the process
at once, without that cleanup. `SIGHUP` reloads the pipelines folder, and nothing else.

| Code | When |
|---|---|
| 0 | Stopped by `SIGTERM` or `SIGINT`; also `--help` |
| 1 | The configuration, the token secret, the store, the pipelines folder or the control socket is unusable at start; reconciling failed; the gateway adapter or the control socket stopped on an error it cannot mend |
| 2 | A usage error: no `--config`, an unknown option or an extra argument |

**The log.** `serve` writes one line per event to stderr: the time, the level and the message, then
`key=value` pairs:

```text
time=2026-12-10T09:00:00.000Z level=INFO msg="pipelines loaded: release v1 ready, review refused"
time=2026-12-10T09:00:00.000Z level=WARN msg="pipeline review: action demo.publish is not registered by the host" ready=false
time=2026-12-10T09:00:00.120Z level=INFO msg=serving control=/run/user/1000/sekaisen/control.sock
time=2026-12-10T09:00:12.480Z level=INFO msg="ledger row seen for r_4QJ7WZ2K9M1X:draft:1"
```

No line holds a credential, the connection string or any part of it the database driver quotes.
An error the engine or the adapter carried on past is a `WARN` line, the adapter's prefixed
`openclaw: `.

## The pipelines folder

Each pipeline is a folder of `pipelines_dir`, named by the pipeline's id, with its `pipeline.yaml`
and the briefs it names:

```text
pipelines/
  release/
    pipeline.yaml
    briefs/
      build.md
      verify.md
```

Each `pipeline.yaml` is loaded with `format.Load` and checked with `checks.Run` (see
[what it runs](#what-it-runs)). A pipeline with an error finding is refused: it is logged with its
findings, the control API lists it as `refused`, and a start of it is refused with the findings'
messages. The others load. Folders whose name starts with `.` and plain files in `pipelines_dir`
are ignored. A pipeline is also refused, with a finding of the check `folder`, when its folder has
no `pipeline.yaml`, when its folder or its `pipeline.yaml` is a link that leads outside the
pipelines folder or its own folder, or when its `id` is not its folder's name.

**Reloading.** `SIGHUP`, `sekaisen reload` and the control call `POST /v1/reload` read the folder
again. A pipeline whose new version passes its checks replaces the old one for runs that start from
then on. A run already started keeps the version it started on: the engine pinned it in the store.
A new version that fails its checks leaves the last good version in place; the pipeline stays
`ready`, and its findings start with `a newer version was refused; version <n> stays in place`,
followed by the new version's own. A folder that was removed takes its pipeline out of the list,
and a start of it is then `invalid` (`no pipeline <id> in the pipelines folder`); its runs already
started go on. The folder is never watched: a
half-written file is read only when someone asks.

A pipeline's `version` in the control API counts the versions `serve` has made current since it
started, from 1; a reload that finds the same file does not count. A pipeline whose sub-folder is
removed and added back counts on from its last number, and has none (0) until a version of it passes
its checks again. It is not the `version:` field of the file. The hash names the version exactly.

## The control socket

`serve` answers HTTP/1.1 with JSON bodies on the Unix socket `control.socket`. **Whoever can connect
to the socket is an operator:** they can start, cancel and answer every run of every pipeline. So:

- The socket's folder must belong to the user `serve` runs as, and be closed to group and others
  (mode 0700); it must not be a link. A folder that does not exist is created with mode 0700. A
  folder that is open, owned by another user, or a link is refused, never changed.
- The socket itself is mode 0600, so only that user and root can connect.
- `serve` holds an exclusive lock on `<socket>.lock` while it runs. A second `serve` on the same
  socket is refused (`another process holds the control socket's lock …; is serve already
  running?`). A socket file left by a `serve` that was killed is removed at the next start; one that
  another process answers on, or a file that is not a socket, is refused and left alone. The socket is
  removed when `serve` stops; the lock file stays.

Every call that changes something takes an `actor`, which the engine records in the run's
transition log. The socket does not check it: an actor is what the caller says it is, so it names
who asked, not who may ask. A reload writes no transition; its actor is in the log line
`reload by <actor>: …` (`sighup` for the signal).

| Call | Request body | Answer |
|---|---|---|
| `GET /v1/pipelines` | | `{"pipelines": [{id, version, hash, state, findings}]}`, `state` being `ready` or `refused` |
| `POST /v1/runs` | `{pipeline, inputs?, priority?, actor}` | `{"run_id": "r_…"}` |
| `GET /v1/runs?status=&pipeline=&limit=` | | `{"runs": [...]}`, newest first |
| `GET /v1/runs/{id}` | | `{run, live, gate, question, transitions}`: the run, its live stage run, that stage run's gate or the question its turn waits on a person with, and its last 20 transitions, oldest first |
| `POST /v1/runs/{id}/cancel` | `{actor, reason?}` | `{}` |
| `POST /v1/runs/{id}/gate` | `{outcome, actor, note?}` | `{}`; answers the run's open operator gate |
| `POST /v1/runs/{id}/answer` | `{text, question, actor}` | `{}`; answers the question the run's agent turn waits on ([turns that wait for a person](format.md#turns-that-wait-for-a-person)) |
| `POST /v1/reload` | `{actor}` | The pipelines, as `GET /v1/pipelines` |
| `GET /v1/health` | | `{store, gateway, tick_age_ms}` (below) |
| `POST /v1/stages/complete` | `{token, agent?, outcome, fields?, artifacts?}` | `{ok, next?, applied?, error?, retry?}`: the engine's answer to a completion |
| `POST /v1/stages/progress` | `{token, agent?, note}` | The same, for a progress note |

- A start wakes the engine, so the first stage goes out at once rather than at the next tick; so
  does a gate's answer, for the stage it enters. The `inputs` must validate against the pipeline's
  input schema.
- `status` takes `working`, `input_required`, `completed`, `failed` or `canceled`, repeated or
  joined by commas; `limit` is 50 when absent, and from 1 to 200.
- A cancel's `reason` is at most 4096 bytes and is kept as `reason` in the detail of `run_canceled`.
  A gate's `note` is at most 64 KiB, and so is an answer's `text`, which must not be blank.
- An answer goes to the harness's turn and is kept as `answer` in the detail of `turn_input_given`.
  `question` is required: the question as the run's view showed it, `""` for a turn that asked
  without words. The answer is refused when the turn has asked something else since, so an answer
  read for one question never reaches another, even one the agent asked to catch it. Before it is
  given, the engine reads the turn from the harness, and refuses the answer when the turn no longer
  waits or asks something other than the question the log holds. While one answer to a turn is
  being given, another to the same turn is refused, so two operators answering at once never both
  reach the harness. A harness that cannot take an answer refuses it too: the OpenClaw adapter is
  one.
- A completion or a progress note is checked by its token, as `sekaisen-mcp --store` checks it,
  and with `agent` the stage must be that agent's. The engine's refusal, such as a wrong token, is
  a 200 with `ok: false` and the reason in `error`; `retry` is true when the call lost a race and
  may go through when made again. A repeat of the completion that was applied answers
  `applied: "already"`.
- A body is one JSON object of at most 1 MiB, with no field the call does not take.
- Stage runs show no token hash and no harness session or turn key.
- A turn that waits for an answer keeps its lane until it is answered, ends or reaches its stage's
  `deadline`: its harness still holds the turn open. Without a deadline, questions nobody answers
  can take every lane and leave other stages waiting as `lane_full`, so give a stage whose agent may
  ask a `deadline`.

A refusal is `{"error": {"kind", "message"}}`:

| Kind | Status | When |
|---|---|---|
| `invalid` | 400 | A bad body or query, no actor, an unknown pipeline or call, inputs that do not validate, an outcome the gate does not declare |
| `unknown_run` | 404 | No run with that id |
| `run_ended` | 409 | The run has ended |
| `gate` | 409 | The run has no open operator gate |
| `turn` | 409 | The run has no turn waiting on an answer, the turn asks something else or no longer waits, or the harness refused or cannot take the answer |
| `refused` | 503 | The pipeline is refused, or the store failed. A store failure answers `the store is unavailable`, and its error goes to the log as `control <call>: <error>` |
| `forbidden` | 403 | The [shared socket](#the-shared-socket) does not answer this call |

A fault of `serve` itself answers 500 with the kind `refused` and `the server could not answer;
see serve's log`.

`curl` reaches the socket directly, which is the way to read the health:

```sh
curl --unix-socket /run/user/1000/sekaisen/control.sock http://serve/v1/health
```

```json
{"store":{"ok":true},"gateway":{"connected":true,"paired":true,"first_read":{"idempotency_key":"r_4QJ7WZ2K9M1X:draft:1","ledger_row":true}},"tick_age_ms":1840}
```

- `store.ok` is whether the store answered within 2 seconds; when it did not, `store.error` says so
  and the log has the detail.
- `gateway.connected` is whether the adapter holds a live connection, `gateway.paired` whether the
  gateway has accepted the device, and `gateway.pairing_request` the request id to approve with
  `openclaw devices approve <id>` while the pairing waits.
- `gateway.first_read` is [the rollout check](#the-rollout-check), once there is a read to report.
- `tick_age_ms` is how long ago the engine's last pass ended, by the wall clock; -1 before the first.
  A value that keeps growing past a few tick intervals means the engine is stuck.

## The shared socket

The control socket admits only `serve`'s own user. A host that runs `serve` as a user of its own
(see [a separate user](#a-separate-user-for-serve)) still needs the gateway's user to reach some
calls: its agents complete their stages, and an operator answering through a chat channel answers
gates. `control.shared` names a second socket for a group, with only the calls it lists:

```yaml
control:
  socket: /run/sekaisen/control.sock
  shared:
    socket: /run/sekaisen-shared/shared.sock
    group: agents
    calls: [read, complete, progress, gate, answer, cancel]
```

| Call | What it answers |
|---|---|
| `read` | `GET /v1/pipelines`, `GET /v1/runs`, `GET /v1/runs/{id}`, `GET /v1/health` |
| `complete` | `POST /v1/stages/complete` |
| `progress` | `POST /v1/stages/progress` |
| `gate` | `POST /v1/runs/{id}/gate` |
| `answer` | `POST /v1/runs/{id}/answer` |
| `cancel` | `POST /v1/runs/{id}/cancel` |
| `start` | `POST /v1/runs` |
| `reload` | `POST /v1/reload` |

- `calls` names at least one call, each once. A call it does not list is refused with `forbidden`
  (403) before the engine sees it.
- `group` must exist, and `serve`'s user must be a member of it.
- The socket's folder must be another folder than `control.socket`'s. It must exist, not be a link,
  belong to `serve`'s user, have the group `group` and mode exactly 0750; `serve` never makes or
  changes it, and refuses to start otherwise, naming what is wrong. The folders above it must not be
  writable by other users either, as for the control socket. With systemd, make it with a
  `tmpfiles.d` line, such as `d /run/sekaisen-shared 0750 sekaisen agents -`.
- The socket is mode 0660 with the group `group`. `serve` binds it in a fresh staging folder of its
  own, mode 0700, beside it, sets its group and mode there, and moves it into place, so it never
  sits in the folder with the mode the umask left. It holds `<socket>.lock`, removes a socket a
  killed `serve` left, and removes the socket when it stops, as for the control socket.
- On this socket a completion or a progress note must name its `agent`, and each call that changes
  something is logged at info level as `shared socket call`, with the call and, as it applies, the
  run, the pipeline, the actor or agent, and the outcome. A completion or a progress note is logged
  once the engine has answered, with the run and stage it applied to, or why it was refused. No
  token or inputs are logged.

**What it does not protect.** Every process of every member of the group can make every call the
socket lists: with `gate` and `cancel` listed, it can answer any operator gate, including the gate a
`deploys: true` policy counts on a person answering, and cancel any run. The `agent` and `actor` it
sends are its own word: they keep a mistake from finishing another agent's stage and name who asked
in the log, but a caller that lies is not caught. A completion still needs the stage's live token.
List only the calls the group needs, and leave `start` and `reload` to the control socket.

## The operator commands

The `sekaisen` command line calls the socket; it holds no database credential. Every flag and
output is in [the command line](cli.md#the-operator-commands).

```text
sekaisen pipelines --control <socket> [--json]
sekaisen start <pipeline> --control <socket> [--input key=value]... [--inputs-file <json>|-] [--actor <name>]
sekaisen cancel <run_id> --control <socket> [--reason <text>] [--actor <name>]
sekaisen resolve <run_id> <outcome> --control <socket> [--note <text>] [--actor <name>]
sekaisen answer <run_id> --text <text> --question <text> --control <socket> [--actor <name>]
sekaisen reload --control <socket> [--actor <name>]
```

`--actor` is the OS user's name when absent. `sekaisen runs` and `sekaisen status` read the store
directly and need no `serve`; with `--control <socket>` in place of the store flags they read
through a running `serve` instead (see [through a running serve](cli.md#through-a-running-serve)).

## MCP entries for an OpenClaw gateway

`sekaisen-mcp` serves one of two sets of tools, never both, so a host can give them to different
agents:

- **The stage tools**, `stage_complete` and `stage_progress`, for the agents that run stages. This
  entry connects to the store as the agent-facing role, and needs no socket (see
  [`sekaisen-mcp`](openclaw.md#completion-through-sekaisen-mcp)). Its `--schema` and `--harness`
  are `serve`'s `store.schema` and `store.harness`, and its `--owner` is the role `serve` connects
  as.
- **The stage tools through a socket**, with `--socket <path> --agent <id>`: the same two tools,
  through `serve`'s [shared socket](#the-shared-socket), with no database credential. Use it when
  `serve` runs as a user of its own: the agent role's credential then need not be on the gateway's
  side at all.
- **The operator tools**, with `--operator`, for an agent that acts for an operator. This entry
  calls the control socket and holds no database credential: its power is the socket's, so it works
  only when it runs as a user that can connect (see [a separate user](#a-separate-user-for-serve)).
- **The read-only operator tools**, with `--operator --read-only`: only `pipeline_list` and
  `pipeline_status`.

In the gateway's configuration, under `mcp.servers`, the three entries read as below. The shape is
the gateway's own (`mcp.servers` in OpenClaw's configuration reference); check it against the
version you run.

```json
{
  "mcp": {
    "servers": {
      "sekaisen": {
        "command": "/usr/local/bin/sekaisen-mcp",
        "args": ["--store", "host=/run/postgresql dbname=demo user=demo_agent",
                 "--schema", "demo", "--harness", "openclaw@demo", "--owner", "demo_owner"]
      },
      "sekaisen-operator": {
        "command": "/usr/local/bin/sekaisen-mcp",
        "args": ["--operator", "--control", "/run/user/1000/sekaisen/control.sock", "--actor", "operator"]
      },
      "sekaisen-watch": {
        "command": "/usr/local/bin/sekaisen-mcp",
        "args": ["--operator", "--control", "/run/user/1000/sekaisen/control.sock", "--actor", "operator",
                 "--read-only"]
      }
    }
  }
}
```

A stage tools entry through the shared socket reads:

```json
"sekaisen": {
  "command": "/usr/local/bin/sekaisen-mcp",
  "args": ["--socket", "/run/sekaisen-shared/shared.sock", "--agent", "builder"]
}
```

and an operator entry points its `--control` at the shared socket the same way; a call the shared
socket does not list is then the tool error `forbidden: …`.

Which agent holds which entry is the gateway's own configuration. Add `--agent <id>` to a stage
tools entry that serves one agent, so it cannot complete another agent's stage. An agent that holds
the full operator entry can answer the operator gates of its own runs, including the gate a
`deploys: true` policy counts on a person answering, and answer the question its own turn asks with
`turn_answer`: give that entry only to an agent that acts for a person, and a stage agent at most
`--read-only`.

| Tool | Arguments | With `--read-only` |
|---|---|---|
| `pipeline_list` | `{}` | yes |
| `pipeline_status` | `{run_id?}`: one run, or the live runs (`working` and `input_required`, at most 200) | yes |
| `pipeline_start` | `{pipeline, inputs}`, `inputs` an object | no |
| `pipeline_cancel` | `{run_id, reason}`, `reason` not blank | no |
| `gate_resolve` | `{run_id, outcome, note?}` | no |
| `turn_answer` | `{run_id, text, question}`: the question as `pipeline_status` shows it | no |
| `pipeline_reload` | `{}` | no |

No tool takes an actor: every change is recorded as the entry's `--actor`. A refusal of the control
API is a tool error, `<kind>: <message>`. A socket that cannot be reached, or an answer that cannot
be read, is the fixed tool error `the control socket did not give a usable answer; read the run's
status before repeating a call that changes it`: a start or a cancel may have taken effect. The
socket is dialled for each call, so a restart of `serve` needs no restart of `sekaisen-mcp`. A host
with a tool system of its own gets the same tools from package `completion/operator`
(`operator.Tools(serve.NewClient(socket), actor, readOnly)`), apart from package `completion`, so that
the stage tools do not link `serve`.

### The completion tools' names

The brief's footer tells the agent which tool to call, `stage_complete` by default (see
[the footer](format.md#the-footer)). If the gateway shows an MCP server's tools to the agent under
other names, for instance prefixed with the server's name, set `gateway.completion_tool` and
`gateway.completion_progress_tool` to the names the agent sees, such as `sekaisen__stage_complete`
and `sekaisen__stage_progress`. `openclaw mcp probe <name>` lists a server's tools. `sekaisen-mcp`
itself always serves `stage_complete` and `stage_progress`; only the names in the brief change.

## The notify command

When `notify` is set, `serve` runs `notify.command` once per event, with the event as one JSON
object and a newline on its stdin, and nothing added to its command line:

| Event | When |
|---|---|
| `gate_opened` | An operator gate opens. A gate first seen at or past its timeout is not announced: without `on_timeout.next` its first reminder announces it, and with one it takes that edge |
| `gate_reminder` | An operator gate without `on_timeout.next` is still open at its timeout, then every `on_timeout.remind` (else every `timeout`) |
| `handoff` | A hand-off enters the [supervisor](format.md#the-supervisor); a retry of the supervisor is not one |
| `run_ended` | A run ends: completed, failed or canceled |
| `turn_input_required` | An agent's turn waits on a person, or, while it waits, asks another question |

```json
{"event":"gate_opened","run":"r_4QJ7WZ2K9M1X","stage":"approve","stage_run":"s_8D2NFX0QK7TB","prompt":"Ship release 1.0?","outcomes":["approved","rejected"],"timeout_at":"2026-12-11T09:00:00Z"}
{"event":"gate_reminder","run":"r_4QJ7WZ2K9M1X","stage":"approve","stage_run":"s_8D2NFX0QK7TB","prompt":"Ship release 1.0?","outcomes":["approved","rejected"],"timeout_at":"2026-12-11T09:00:00Z","reminder":1}
{"event":"handoff","run":"r_4QJ7WZ2K9M1X","stage":"build","stage_run":"s_1M5RJ3WC6P0H","supervisor":"operate","outcome":"blocked","reason":"the build server is down"}
{"event":"run_ended","run":"r_4QJ7WZ2K9M1X","stage":"done","status":"completed"}
{"event":"turn_input_required","run":"r_4QJ7WZ2K9M1X","stage":"build","stage_run":"s_1M5RJ3WC6P0H","question":"Which branch?"}
```

| Key | Events | Value |
|---|---|---|
| `event` | all | The event's name |
| `run` | all | The run's id |
| `stage` | all | The gate's stage; for `handoff`, the stage that handed off; for `turn_input_required`, the stage whose turn waits; for `run_ended`, the stage the run ended in: its end stage, or the live stage of a run canceled or failed outside an end |
| `stage_run` | gates, `handoff`, `turn_input_required` | The gate's stage run; for `handoff`, the stage run that handed off; for `turn_input_required`, the waiting stage run |
| `prompt`, `outcomes` | gates | The gate's rendered prompt, when it has one, and its outcomes |
| `timeout_at` | gates | When the gate times out, or reminds first, as an RFC 3339 time in UTC; on `gate_reminder`, the gate's deadline as of the notification |
| `reminder` | `gate_reminder` | Which reminder this is, from 1 |
| `supervisor` | `handoff` | The supervisor's stage |
| `ending`, `outcome` | `handoff` | The ending or the outcome the stage handed off with; at most one is present |
| `reason` | `handoff` | The outcome's `reason` field when it has one, else the error the move recorded |
| `status` | `run_ended` | `completed`, `failed` or `canceled` |
| `question` | `turn_input_required` | The question, the attempt's token replaced, at most 64 KiB; answer it with `sekaisen answer` |

A key without a value is left out. Before the command runs, `serve` reads `timeout_at` or `reason`
from the store, within `notify.timeout`; when that read fails, the event is sent without them and
the log says so.

The command runs with:

- `serve`'s environment, minus every variable whose name holds `TOKEN`, `SECRET`, `PASSWORD` or
  `KEY`, in any case;
- `/` as its working folder;
- its own process group. At `notify.timeout` the whole group is killed, and so is anything the
  command left running in its group when it exits.

Commands run one at a time, in the order of the events, never slowing the engine: an event waits in
a queue of at most 1000, and when the queue is full the oldest is dropped. Each run is logged, as
`notify ran` or `notify failed`, with the event, the run, how long it took, its exit status (`timed
out after <timeout>; its process group was killed` past the timeout) and the first 2 KiB of its
stderr. A failed command is not retried. Dropped events are logged at most once a minute, with the
count and the oldest dropped event and run.

## Hooks

A hook is a command `serve` runs as one of the host's checks, actions or facts, under the name the
configuration gives it: a `check` stage's `check`, an `action` stage's `action`, a poll gate's
`fact`. `serve` runs the command once per call, with one JSON object and a newline on its stdin, and
nothing added to its command line:

```json
{"kind":"action","name":"demo.publish","run":"r_4QJ7WZ2K9M1X","stage":"publish","now":"2026-12-21T09:00:00.000Z","inputs":{"topic":"release 1.0"},"stages":{"build":{"summary":"ready","pr_url":"https://example.test/pr/7"}},"idempotency_key":"…"}
```

| Key | Value |
|---|---|
| `kind` | `check`, `action` or `fact`; `job` for a [job](#jobs)'s commands |
| `name` | The hook's name, or the job's |
| `step` | Jobs only: `start`, `poll` or `cancel` |
| `run`, `stage` | The run, and the stage the call is for |
| `now` | The engine's clock for the call, an RFC 3339 time in UTC |
| `inputs` | The run's inputs, `null` when it has none |
| `stages` | For each stage that has completed in the run, the fields of its latest completion, by stage id |
| `handle` | Jobs only, for `poll` and `cancel`: what `start` printed |
| `idempotency_key` | Actions and jobs only: `<run>:<stage>:<attempt>`, or `<run>:cancel` for the pipeline's `on_cancel` action. It is the same when an attempt's call is made again (after a restart, say), so the hook can recognise a repeat. Each retry is a new attempt with its own key: an action killed at its timeout and retried must still be safe to run twice |

`inputs` and the fields keep the key order they were stored with. The hook answers with its exit
status and, for a check or a fact, one JSON object on stdout:

| Kind | Answer |
|---|---|
| check | `{"outcome": "<one of the stage's outcomes>"}`, exit 0 |
| action | exit 0; stdout is ignored |
| fact | `{"holds": true}` or `{"holds": false}`, exit 0 |

Anything else fails the call: a non-zero exit (even after a valid answer), stdout of more than
64 KiB, stdout that is not exactly one JSON object of that shape, an unknown key (keys match exactly,
case included), a key given twice, or a missing or `null` value. The call's error names the hook and
carries the exit status and the first line of the hook's stderr that is not blank (at most 200
bytes, control characters removed); `serve` logs it as `hook failed`, with the kind, the name, the
run, the stage and the first 2 KiB of the hook's stderr. The engine then treats it as it treats a
failing host function ([checks, actions and waits](format.md#checks-actions-and-waits)):

- a check or an action ends its attempt as `turn_error`, and the stage's `retry` decides what
  follows. A check that names an outcome its stage does not declare ends it as
  `check_invalid_outcome`;
- a fact is polled again after the poll gate's backoff, and writes `poll_error`.

Every call is bounded by the engine's call timeout, 30s: past it the hook is killed and the attempt
ends as `timeout`. A hook's own `timeout` kills it sooner, and then the call fails with `timed out
after <timeout>` as its error, so the attempt ends as `turn_error`. A hook runs as the notify command
does: `serve`'s environment without any variable whose name holds `TOKEN`, `SECRET`, `PASSWORD` or
`KEY`, `/` as its working folder, and its own process group, killed with anything left in it when
the call ends. Calls run at the same time: two runs, or two polls, may run one hook at once. A fact
starts one process per poll, every `every` of its gate.

`serve` reads the hooks once, at start. `SIGHUP` and `sekaisen reload` read the pipelines folder
again, not the configuration: adding or changing a hook takes a restart.

### Jobs

A job is work that takes longer than one call, such as a deploy or a CI run on another system: one
command starts it and prints a handle, another reports, given the handle, whether it is done.
`serve` keeps the handle in between. A job `deploy` registers:

| Name | Kind | What it does |
|---|---|---|
| `deploy.start` | action | Runs `start` and keeps the handle it prints |
| `deploy.done` | fact | Holds once `poll` reports the job done |
| `deploy.result` | check | The outcome `poll` reported |
| `deploy.cancel` | action | With a `cancel`: runs it on the job, unless it has ended |
| `jobs.cancel` | action | When any job has a `cancel`: cancels every job of the run that has not ended |

A pipeline uses them as three stages; the poll gate's `timeout` is the job's deadline and its
`every` how often it is polled:

```yaml
on_cancel: cleanup
stages:
  deploy: { type: action, action: deploy.start, next: deployed }
  deployed:
    type: gate
    poll: { fact: deploy.done, every: 30s }
    timeout: 2h
    on_timeout: { next: failed }
    outcomes: { over: { next: result } }
  result: { type: check, check: deploy.result, outcomes: { succeeded: done, failed: failed } }
  cleanup: { type: action, action: jobs.cancel, next: failed }
```

The commands read a hook's request with `kind` `job`, `name` the job, and two more keys: `step`,
which is `start`, `poll` or `cancel`, and, for `poll` and `cancel`, `handle`. Their
`idempotency_key` is always that of the `deploy.start` call that started the job. They answer:

| Step | Answer |
|---|---|
| start | `{"handle": "<1 to 4096 bytes>"}`, exit 0 |
| poll | `{"done": false}`, or `{"done": true, "outcome": "<one of the check's outcomes>"}`, exit 0 |
| cancel | exit 0; stdout is ignored |

Anything else fails the call as it fails a hook's, logged as `hook failed` with the step.

- **Starting.** A `deploy.start` called again with the key the run's handle was kept under, as
  after a restart, succeeds without running `start`. One with a new key, a retry or a loop back,
  runs `cancel` on the earlier job when it has not ended, at the same time as `start` so that each
  has the whole call timeout (a failure of the cancel is logged, not returned), and keeps the new
  handle. When the new handle cannot be kept, the call fails and the job it started is canceled.
- **Exactly once is `start`'s work.** `serve` keeps the handle once `start` exits. When `serve`
  stops between the two, the repeat runs `start` again with the same `idempotency_key`: `start`
  must use it to recognise a job it has already started.
- **Polling.** `deploy.done` before `deploy.start` fails with `job deploy has not started in run
  …`, which the gate writes as `poll_error` and polls again. The poll that reports the job done
  keeps its outcome: later calls of `deploy.done` and `deploy.result` read it without running
  `poll`, so the check does not need the other system to still know the job. A `deploy.result`
  called while the job still runs fails with `job deploy is still running`.
- **Canceling.** A job canceled by `deploy.cancel` or `jobs.cancel` is not canceled again, and
  `deploy.done` then fails with `job deploy was canceled`. A cancel also marks the run's job, even
  with no handle yet, so a `start` still running cancels the job it starts as soon as it ends. A pipeline has one `on_cancel`;
  `jobs.cancel` lets it cancel every job of the run, all at once. A `cancel` that fails fails the
  action, and the job stays live; with `jobs.cancel`, the other jobs are canceled all the same.
- **The state.** One file per run and job under `state_dir`, named from hashes, mode 0600, replaced
  whole on each write under a lock on `state_dir/.lock`. A handle may be a credential for the other
  system: it is passed on stdin only, never on a command line or in the log. An hour after start
  and then daily, `serve` removes the state of the runs that ended more than 24 hours ago; a run its
  store does not know is left alone.
- **The state is local.** It lives on the host `serve` runs on: `copy-store` does not carry it and
  `status` does not show it. Moving `serve` to another host means moving `state_dir` with it. Two
  `serve` processes on one store need the same folder, on the same host: the lock is an `flock`.

## Command harnesses

A command harness runs some agents' turns as a command on the host instead of through the gateway:
a script, a CLI agent, anything that can read a brief. `harnesses` names each one and the agents it
runs; every other agent still goes through the gateway, which stays required. One run can mix the
two: a stage of `builder` through the gateway, the next stage of `checker` through a command.

`serve` starts the command once per turn, with one JSON object and a newline on its stdin and
nothing added to its command line:

```json
{"agent":"checker","session_key":"run:r_4QJ7WZ2K9M1X:checker","idempotency_key":"r_4QJ7WZ2K9M1X:test:1","message":"Test alpha 1.0.\n…\nYour completion token is: …\n","cap_ms":1800000,"tools":["stage_complete","stage_progress"]}
```

| Key | Value |
|---|---|
| `agent` | The stage's agent |
| `session_key` | The session the turn belongs to, as the engine names it |
| `idempotency_key` | The turn's key: `<run>:<stage>:<attempt>` for an attempt's first turn, `<run>:<stage>:<attempt>:<n>` for its continuation turns. A turn sent again after a failed call has the same key |
| `message` | The brief or the continuation, with the footer and its completion token |
| `cap_ms` | How long the turn may run, in milliseconds |
| `tools` | The tools the turn may use, the completion tools among them |

Its environment also holds `SEKAISEN_AGENT` and `SEKAISEN_TURN`, the agent and the key. The
completion token is only in `message`. The command finishes its stage in one of two ways:

- it calls `stage_complete` with the token, through [`sekaisen-mcp`](#mcp-entries-for-an-openclaw-gateway)
  or the control socket, as a gateway agent does, and exits 0;
- with `stdout: result`, it prints one JSON object, `{"outcome": "…", "fields": {…}, "artifacts":
  […]}`, and exits 0. `serve` completes the stage with it, with the brief's token and the turn's
  agent as the caller, and only then reads the turn as ended. `fields` and `artifacts` may be left
  out. Empty stdout is no result: the turn ends, and the engine handles a turn that ended without
  completing as it does for a gateway agent.

How the process ends is how the turn ends:

| The process | The turn |
|---|---|
| exits 0 | ends `ok` |
| exits 0 with a result the engine refuses | ends `error`, `the result was refused: <reason>` |
| exits 0 with stdout that is not one result object, or over 64 KiB (with `stdout: result`) | ends `error`, saying what is wrong |
| exits non-zero or is killed by a signal | ends `error`, with the exit status and the first line of its stderr that is not blank (at most 200 bytes, control characters removed) |
| runs past its cap | its process group is killed, and the turn ends `timeout` |
| is aborted, as when its run is cancelled | its process group is killed, and the turn ends `killed` |

The command runs as a hook does: `serve`'s environment without any variable whose name holds
`TOKEN`, `SECRET`, `PASSWORD` or `KEY` unless `pass_env` names it, in its own process group, killed
with anything left in it when the process exits. Its working folder is `dir`. `serve` logs each
turn's end as `command turn ended`, with the harness, the turn's key, the ending and the error; it
never logs what the command printed. It keeps the first 2 KiB of its stderr.

Each harness keeps its own lanes: a command harness runs at most `max_concurrent` turns at once, and
the gateway at most its 8, whatever the other is doing. With `max_concurrent: 1`, nine runs that reach
a command agent's stage together start one process; the other eight wait as `lane_full` and start
one by one as turns end. A turn that ended while its process may still run keeps its lane meanwhile.
A stage that waits for a full harness's lane is recorded as waiting with `lane_full`, as one that
waits for every lane is. Each tick reads at most the first 1000 stage runs that wait, so a gateway
agent's stage queued behind more than 1000 stages of a full command harness waits until some of
those start, as it would behind a full gateway.
A command turn takes no answer (`sekaisen answer`) and reports no runtime. A supervisor's notes reach
it in the brief, as they reach a gateway agent.

The harness's `turn_cap` caps its own turns only; a gateway turn keeps `gateway.turn_cap`. A
pipeline is checked against the longest of them, so a gateway stage whose `turns.cap` is over
`gateway.turn_cap` but within a command harness's passes the check and runs with
`gateway.turn_cap`.

When `serve` stops it kills every command turn after the engine has stopped, and the turn ends
`killed`. A turn's run id holds a value `serve` draws at start, so after a restart the engine reads
a turn it started before as lost and handles it as a lost gateway turn. If `serve` itself is killed
(`SIGKILL`, a crash), its commands' processes are not: they run on, and a result or a completion
they give later is refused, since the stage has moved on. Run `serve` under systemd with
`KillMode=control-group` (the default) so a stop takes them too. A gateway turn outlives a restart
of `serve`; a command turn does not. Each restart while a command turn runs costs its attempt, as a
`lost` ending: the default `retry` (`max: 1`, on `lost`) absorbs one, and a stage whose command runs
for long should allow more.

What a command reads is run data, as a hook's is: treat the message and the inputs it carries as
untrusted. A command runs as the user `serve` runs as, and that is an operator's power: it can read
the token secret file and so make a completion token for any attempt of any agent, and it can
connect to the control socket, where whoever connects is an operator (it can start, cancel and
answer every run). The token in its brief is not a boundary. For an agent that reads untrusted
text, such as an LLM agent that a crafted input could steer, run the command as another user that
can reach neither: name a wrapper as the command, such as `sudo -u agent-runner …`,
`setpriv --reuid …` or `systemd-run --uid …`, with the agent's work in a folder that user owns.

What a hook reads is run data: the inputs whoever started the run gave, and the fields agents
reported, which an agent can shape. Treat it as untrusted. Never hand it to a shell (`eval`, `sh -c`)
or use it as a path, a command or an option without checking it. A hook runs as the user `serve`
runs as, with that user's files and the control socket within reach.

## Schedules

A schedule starts a pipeline at the times its cron expression names, as if an operator ran
`sekaisen start` then:

```yaml
schedules:
  nightly-release:
    pipeline: release
    cron: "0 3 * * 1-5"          # 03:00, Monday to Friday
    timezone: Europe/Athens      # optional, UTC when left out
    inputs: { topic: nightly }   # optional
    priority: 5                  # optional
```

The expression has five fields separated by spaces: the minute (0-59), the hour (0-23), the day of
the month (1-31), the month (1-12) and the day of the week (0-7, where 0 and 7 are Sunday). A field is
`*`, or a comma-separated list of numbers, ranges (`1-5`) and steps (`*/15`, `0-30/10`). When both
day fields are restricted, neither starting with `*`, a day matches when either does: `0 0 1 * 1`
is midnight on the first of the month and on every Monday. Month and day names, macros such as
`@daily`, and a sixth field are refused, and so is an expression no date can match (`0 0 30 2 *`).
One whose days are years apart still fires when they come.

The fields are wall time in `timezone`, UTC when it is left out; `serve` carries its own copy of the
time zone database, so a host without zone files reads the name too. `Local` is refused: the same
file would fire at other times on another host. A time a daylight-saving change skips does not fire
that day; a time the change repeats fires once, at one of its two occurrences.

The inputs are read as the YAML gives them: a key is its text, a date such as `2026-12-01` stays that
text, and other values are what YAML reads, so quote a number with a leading zero to keep it as text.
An input that JSON cannot hold, or a key that is not a plain value, is refused at start.

- **Starting.** At each matching minute `serve` starts the pipeline with the schedule's inputs and
  priority, through the same checks as `sekaisen start`: the pipeline must be in the folder and not
  refused, and the inputs must match its definition. The run's first transitions name
  `schedule:<name>` as their actor. `serve` logs `schedule started a run` with the run's id.
- **Failing.** A start that is refused or fails logs one `WARN` line, `schedule failed`, with the
  schedule, the pipeline and the reason. It is not tried again; the schedule fires at its next time.
- **Overlap.** A schedule starts a run at every time it matches, whether or not its last run has
  ended.
- **Missed times.** A time that passes while `serve` is stopped is not made up when it starts again,
  and a restart in the minute after a fire does not fire again. When `serve` wakes late (the machine
  slept, the clock was set forward), a schedule whose time has passed fires once and goes on from the
  current minute. `serve` reads the clock at least once a minute, so it follows a clock that is set
  forward or back.

At start, `serve` logs each schedule with its next time, and warns about a schedule whose pipeline
is missing from the folder or refused; the schedule still runs, so a pipeline added later by a
reload is started at the next time. `SIGHUP` and `sekaisen reload` read the pipelines folder again,
not the configuration: a reload changes the definition a schedule starts, and adding or changing a
schedule takes a restart.

## The rollout check

A turn the gateway accepted but never wrote to its task ledger reads `unknown`. With
`gateway.resettle_on_reconnect: true`, every reconnect would end such turns `lost` (see
[`Engine.Resettle`](openclaw.md#run-reconnected-and-engineresettle)). So `serve` starts with it
`false`, and shows the evidence for switching it on:

- The first turn `serve` reads from the gateway after it starts is logged: `ledger row seen for
  <idempotency key>` when its task-ledger row carried it, or `no ledger row for <idempotency key>: the
  read was unknown` with why. A harness may not list a turn it accepted a moment ago, so when a later
  read of that same turn carries its row, `serve` logs `ledger row seen for <idempotency key>` then,
  once.
- `GET /v1/health` reports the same read as `gateway.first_read`: `{idempotency_key, ledger_row}`, with
  `ledger_row` turned `true` by such a later read.
- While the setting is `false`, each reconnect is logged as `reconnected to the gateway; the turns in
  flight were not settled again`, with the reason.

Run one pipeline with an agent stage. Once the log shows `ledger row seen for` (or the health shows
`"ledger_row": true`), set `resettle_on_reconnect: true` and restart `serve`. Each reconnect then
logs `reconnected to the gateway; settling the turns in flight again`.

## Running it under systemd

A user unit, at `~/.config/systemd/user/sekaisen.service`, runs `serve` as the user who operates it:

```ini
[Unit]
Description=sekaisen serve

[Service]
ExecStart=/usr/local/bin/sekaisen serve --config %h/.config/sekaisen/serve.yaml
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
RestartSec=10s
UMask=0077
# 10 s for the control calls in flight, 2 x notify.timeout (30 s) for the event in flight, 1 s
TimeoutStopSec=80s

[Install]
WantedBy=default.target
```

```sh
systemctl --user daemon-reload
systemctl --user enable --now sekaisen
systemctl --user reload sekaisen      # read the pipelines folder again
journalctl --user -u sekaisen         # the log
loginctl enable-linger "$USER"        # keep it running without a login session
```

`control.socket` must be a literal path in the configuration (`%t` is not expanded there):
`/run/user/<uid>/sekaisen/control.sock` is the user's runtime folder. Set `TimeoutStopSec` to at
least 10 seconds + 2 × `notify.timeout` + 1 second, so systemd does not kill a stop that is still
within its bounds.

**A same-user set-up gives every process of that user operator power.** Any program running as the
user `serve` runs as can connect to the control socket, and to the database as the owner role. When
the gateway's agents run as that user too, an agent with a shell can start, cancel and answer runs,
and write the schema as its owner. Use it for a single person's machine; for anything shared, run
`serve` as a user of its own.

## A separate user for `serve`

In production, `serve` runs as a system user of its own, here `sekaisen`, that no agent runs as.
The gateway and its agents run as another user. The control socket admits only `sekaisen` and root,
and the owner role's credentials are reachable only by `sekaisen`.

A system unit, at `/etc/systemd/system/sekaisen.service`:

```ini
[Unit]
Description=sekaisen serve
After=network-online.target postgresql.service
Wants=network-online.target

[Service]
User=sekaisen
Group=sekaisen
ExecStart=/usr/local/bin/sekaisen serve --config /etc/sekaisen/serve.yaml
ExecReload=/bin/kill -HUP $MAINPID
RuntimeDirectory=sekaisen
RuntimeDirectoryMode=0700
StateDirectory=sekaisen
StateDirectoryMode=0700
UMask=0077
NoNewPrivileges=yes
Restart=on-failure
RestartSec=10s
TimeoutStopSec=80s

[Install]
WantedBy=multi-user.target
```

with, in `/etc/sekaisen/serve.yaml`:

```yaml
store:
  dsn: "host=/run/postgresql dbname=demo user=demo_owner"
  schema: demo
  harness: openclaw@demo
token_secret_file: /var/lib/sekaisen/token-secret
pipelines_dir: /srv/pipelines
gateway:
  url: ws://127.0.0.1:18789
  identity: /var/lib/sekaisen/device.key
  device_token: /var/lib/sekaisen/device.token
  bootstrap_token: /var/lib/sekaisen/gateway.token
  agents: [planner, builder, verifier, operator]
control:
  socket: /run/sekaisen/control.sock
```

- `RuntimeDirectoryMode=0700` matters: systemd makes `RuntimeDirectory` 0755 by default, and
  `serve` refuses a socket folder open to others.
- With [jobs](#jobs), put `hooks.state_dir` under the `StateDirectory`, as
  `/var/lib/sekaisen/jobs`: it is then owned by `sekaisen`, kept across restarts, and closed to
  other users.
- The token secret is any 32 bytes or more, made once before the first start, when
  `StateDirectory` has not yet made its folder; for instance:
  `sudo install -d -o sekaisen -g sekaisen -m 0700 /var/lib/sekaisen`, then
  `sudo -u sekaisen sh -c 'umask 077; head -c 32 /dev/urandom > /var/lib/sekaisen/token-secret'`.
  Without it the first start fails and `Restart=on-failure` keeps trying.
- PostgreSQL maps the OS user `sekaisen` to the owner role with peer authentication
  (`pg_ident.conf`); the agents' role gets only the grants of
  [roles and grants](store.md#roles-and-grants).
- `pipelines_dir` and its files need only be readable by `sekaisen`. Whoever may write them decides
  what the next reload runs.
- The notify command runs as `sekaisen` too.

**Operators** run the commands as `sekaisen`, and name themselves, since the OS user is now
`serve`'s:

```sh
sudo -u sekaisen sekaisen start release --control /run/sekaisen/control.sock \
  --input version=1.0 --actor "$USER"
sudo -u sekaisen sekaisen resolve r_4QJ7WZ2K9M1X approved --control /run/sekaisen/control.sock \
  --actor "$USER"
```

**With a shared socket**, the gateway's user reaches `serve` without a database credential or a
sudo rule. Make the group (here the gateway's user's group, `agents`), add `sekaisen` to it, make the
folder with `/etc/tmpfiles.d/sekaisen.conf`:

```text
d /run/sekaisen-shared 0750 sekaisen agents -
```

and add `control.shared` to `/etc/sekaisen/serve.yaml`, as in [the shared socket](#the-shared-socket).
Then:

- **The stage tools entry** is `sekaisen-mcp --socket /run/sekaisen-shared/shared.sock --agent <id>`,
  one per agent. The agent role and its credential are no longer needed on the gateway's side.
- **An operator tools entry** is `sekaisen-mcp --operator --control /run/sekaisen-shared/shared.sock
  --actor <name>`, with the calls the shared socket lists; `pipeline_start` and `pipeline_reload`
  answer `forbidden` while `start` and `reload` are left out.
- **Operators** still run `start` and `reload`, and anything the shared socket does not list,
  through the control socket with `sudo -u sekaisen`, as above. `sekaisen runs` and `sekaisen
  status` with `--control` read through either socket.

What the gateway's user can still do is what the shared socket lists: see [what it does not
protect](#the-shared-socket).

**Without a shared socket, the stage tools entry** runs as the gateway's user, as before: it reaches
the store as the agent role and never touches the socket.

**An operator tools entry** reaches the control socket only when it runs as `sekaisen`. Starting it that
way is the host's configuration, for instance a sudo rule that lets the gateway's user run exactly
`/usr/local/bin/sekaisen-mcp --operator --control /run/sekaisen/control.sock --actor operator
--read-only` as `sekaisen`, and the entry's `command` running that through `sudo -n -u sekaisen`.
Every process of the gateway's user can then use that rule, so it hands the power of that entry,
and no more, to all of them. `--read-only` limits the tools that one process serves; it is not a
limit on the socket, which answers every call to any process running as `sekaisen`.
