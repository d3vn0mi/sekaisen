# Changelog

All notable changes to sekaisen are recorded in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). From its first
release, sekaisen follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html). It stays at 0.x
until the pipeline format and the adapter interface are settled, and a change to the format is always
a new `format` number.

## [Unreleased]

## [0.2.0] - 2027-01-02

`sekaisen serve` can run as an operating-system user of its own: a shared socket gives the agents'
user the calls it needs, stage completion included, with no store credential. The store's schema
is unchanged, and a definition and a run from 0.1.0 load and behave as before. The format and the
conformance cases are unchanged.

### Added

- The shared socket in `sekaisen serve`: `control.shared` names a second socket, its group and the
  calls it answers (`read`, `complete`, `progress`, `gate`, `answer`, `cancel`, `start`, `reload`),
  so the gateway's user can reach `serve` when `serve` runs as a user of its own. The socket is
  0660 with that group, in a folder of mode 0750 that `serve` checks and never changes, and is
  never left in it with the umask's mode. A call it does not list answers `forbidden`; a completion
  there must name its agent, and each call that changes something is logged.
- `POST /v1/stages/complete` and `POST /v1/stages/progress` on the control API: a stage's outcome
  or progress note through a socket, checked by its token as `sekaisen-mcp` checks it.
- `sekaisen-mcp --socket <path> --agent <id>` serves the stage tools through `serve`'s socket, with
  no database credential. `completion.ToolsOver` builds them over any value that makes the two
  calls.
- `Engine.StageOfToken` names the run and the stage a completion token belongs to, without
  checking or changing anything.
- `sekaisen runs` and `sekaisen status` take `--control <socket>` in place of the store flags and
  read through a running `serve`; `status` then shows the control API's view, with `--json` and
  `--follow`. `sekaisen start --inputs-file -` reads the inputs from standard input.

## [0.1.0] - 2026-12-29

The first release. Its code is that of 0.1.0-rc.4, released after a live run on a host. The store's
schema is unchanged, and a definition and a run from 0.1.0-rc.4 load and behave as before.

0.1 is the pipeline format (format 1) and its checks, the engine on PostgreSQL or SQLite, typed
completion, the scheduler, simulation, the conformance suite, the `sekaisen` command, the MCP
completion and operator server, the OpenClaw adapter, the pipeline-wide supervisor, `sekaisen serve`
and the release workflow. The release candidates below record each change.

## [0.1.0-rc.4] - 2026-12-29

The fourth release candidate: `sekaisen serve` runs hooks, jobs, schedules and command harnesses
beside the gateway, and an agent's turn can wait for a person's answer. The store's schema is
unchanged, and a definition and a run from 0.1.0-rc.3 load and behave as before.

### Added

- Jobs in `sekaisen serve`: `hooks.jobs` names a `start`, a `poll` and an optional `cancel` command
  for work that outlasts one call. A job registers the action `<job>.start`, the fact `<job>.done`
  for a poll gate and the check `<job>.result`, with `<job>.cancel` and `jobs.cancel` for
  `on_cancel`; `serve` keeps each run's handle in `hooks.state_dir` and sweeps the state of runs
  that ended a day ago.
- Command harnesses in `sekaisen serve`: `harnesses:` in its configuration names commands and the
  agents whose turns each runs, so one run can mix agents on the gateway with a script or a CLI
  agent on the host. `serve` starts the command once per turn with the turn as JSON on stdin, in
  its own process group, caps and kills it, and with `stdout: result` completes the stage with the
  result the command prints.
- `adapter/route`: a harness over several harnesses, sending each turn to its agent's harness and
  each read, abort and answer to the harness whose run id it is. Run ids a default harness gave
  before keep reaching it.
- `adapter/command`: a harness that runs each turn as one run of a command.
- `adapter.Capabilities.LanePools`: shares a harness's lanes out among groups of agents, which the
  default scheduler enforces. The router reports one per harness, so a command harness runs at most
  its `max_concurrent` turns at once and takes none of the gateway's lanes.
- `engine.Result.Retry`: true on a refusal of a completion or a progress note that lost a race to
  another transaction, so a caller in the same process can make the call again.

- Hooks in `sekaisen serve`: `hooks:` in its configuration maps check, action and fact names to
  commands, so a pipeline with `check` stages, `action` stages or poll gates runs under `serve`
  without a host program written in Go. A hook reads the run, the stage, the inputs, every
  completed stage's fields and, for an action, the idempotency key as JSON on stdin, and answers
  with JSON on stdout and its exit status. `serve` reads the hooks once, at start. A hook's own
  timeout is at most 28s, so its end is reported before the engine's call timeout; when `serve`
  stops, a hook in flight is killed with its process group and `serve` waits for it.
- `host.StageCtx.Stages`: every completed stage's latest fields, keyed by stage id, a fresh copy on
  each call.
- `sekaisen status --follow`: after the status, prints each transition the run gains as it commits,
  until the run ends (exit 0) or a signal stops it (exit 130); `--json` makes it JSON lines. It reads
  the store again every second, or every `--interval` (100ms to 1h), the same way on PostgreSQL and
  SQLite.
- `sekaisen copy-store --from <store> --to <store>`: copies every run, stage run, gate, transition,
  scheduler pause and pinned definition of one store into an empty one, PostgreSQL to SQLite or SQLite
  to PostgreSQL, in one transaction checked against the source before it commits. Each row is
  compared with the source row of its key, so rows created within one millisecond copy into SQLite
  too, and when both sides are PostgreSQL schemas of one name its errors name the side.
- `Harness()` on `*pgstore.Store` and `*sqlitestore.Store`: the harness a schema or file is bound to.
- `pgstore.ErrNotCreated` and `sqlitestore.ErrNotCreated`: `Attach` and `Inspect` on a schema or file
  that does not exist or holds no sekaisen tables return an error that matches it.
- Schedules in `sekaisen serve`: `schedules:` in its configuration starts a pipeline at the times a
  five-field cron expression names, in UTC or a named time zone, with the inputs and priority it
  gives. A scheduled run is started as `sekaisen start` starts one, recorded with the actor
  `schedule:<name>`; a start that fails is logged and the schedule goes on. Times missed while
  `serve` is stopped are not made up.
- Turns that wait for a person: a harness may report an agent's turn as `input_required` with a
  question. The stage run and the run wait (`turn_input_required`), the attempt's deadline still
  running, and an answer moves them back to `working` (`turn_input_given`). An answer goes only to
  the question it was given for. `adapter.Responder` is the optional harness method that takes the
  answer; `Engine.AnswerTurn` gives it; `sekaisen answer`, `POST /v1/runs/{id}/answer` and the
  operator tool `turn_answer` call it; notify gets `turn_input_required`, and `sekaisen status`
  shows the question. Simulator scripts gain `asks` and `answer`, and the conformance suite the case
  `input-required`. The OpenClaw adapter does not report the state yet.

### Fixed

- An answer given through sekaisen while a tick read the turn could be refused with "the turn moved
  on while the answer was sent" though the harness took it, and the turn's resume recorded as the
  engine's, without the answer. The engine no longer takes a turn the harness reports running as
  answered outside sekaisen while an answer to it is being sent through the engine.

### Security

- `sekaisen serve` no longer logs `store.dsn` when the engine reports a failed tick: the engine
  gives the error's text as the message too, and only the error was cleaned of the connection
  string. Every message the engine and the gateway adapter report is now cleaned as well.

## [0.1.0-rc.3] - 2026-12-21

The third release candidate: a SQLite store beside PostgreSQL, and release binaries built with a Go
that fixes standard-library vulnerabilities. A definition and a run from 0.1.0-rc.2 load and behave
as before.

### Added

- A SQLite store, `store/sqlitestore`, on the pure-Go `modernc.org/sqlite`, for hosts that embed it.
  `sekaisen runs`, `status` and `sekaisen-mcp` accept `--store sqlite:<path>`, and `sekaisen serve`
  accepts `store.dsn: "sqlite:<path>"` with an absolute path, so the released binaries can create the
  file. The file has no grants: an agent with a shell or file-write tool can write all engine state.

### Security

- Release builds use Go 1.27.5 (go.mod's toolchain line), which fixes standard-library
  vulnerabilities in `net/http` and `encoding/json` (GO-2026-7038, GO-2026-7049, GO-2026-7051,
  GO-2026-7052). The 0.1.0-rc.2 binaries were built with 1.27.4. CI now asks setup-go for the newest
  patch release of each Go it tests.

## [0.1.0-rc.2] - 2026-12-10

The second release candidate: the pipeline-wide supervisor and `sekaisen serve`. A definition and a
run from 0.1.0-rc.1 load and behave as before.

### Added

- The pipeline-wide supervisor, in format 1: a pipeline may name one `agent` stage as its
  `supervisor` (a stage id, or `{ stage, max }` with a budget of 5 hand-offs by default). A stage
  exhausted with no `on_exhausted` of its own, or any target that says `$supervisor`, hands the run
  to it; it can send the run back into the stage that handed off with `$resume`, as a new visit,
  rewind it to an earlier stage, or ask a person, with a note that opens the stage's next brief. The
  `handoff.*` placeholders give it the failing stage, its ending or outcome, the reason, the
  attempts and the fields. Every entry into the supervisor counts against the run's budget, and the
  hand-off past it goes to the stage's own `on_exhausted` or the first `failed` end. A definition
  without `supervisor` behaves as before. `schema/format-1.json`, `checks`, the engine, `render` and
  `simulate` follow it. Documented in [`docs/format.md`](docs/format.md#the-supervisor).
- `serve` and `sekaisen serve`: the engine as a service beside an OpenClaw gateway, configured by one
  YAML file, on the PostgreSQL store and the default scheduler, with every pipeline of a folder
  checked at start and reloaded on `SIGHUP` (a running run keeps its version; a new version that
  fails its checks keeps the last good one). It owns a control socket, HTTP with JSON on a Unix
  socket closed to every other user, runs a notify command with each `gate_opened`,
  `gate_reminder`, `handoff` and `run_ended` event as JSON on its stdin, and logs the first turn it
  reads with whether its task-ledger row was seen. Documented in [`docs/serve.md`](docs/serve.md).
- The operator commands `sekaisen pipelines`, `start`, `cancel`, `resolve` and `reload`, thin clients
  of `serve`'s control socket, each change recorded with its actor. Documented in
  [`docs/cli.md`](docs/cli.md#the-operator-commands).
- `sekaisen-mcp --operator --control <socket> --actor <name> [--read-only]`: the operator tools
  `pipeline_list`, `pipeline_status`, `pipeline_start`, `pipeline_cancel`, `gate_resolve` and
  `pipeline_reload` over the control socket, with no database credential; `--read-only` serves the
  first two. The tools are package `completion/operator`'s `Tools`, apart from `completion`, so a
  host that embeds only the stage tools does not link `serve`, its adapter or the PostgreSQL store.
- The completion tools' names are the host's: `engine.Options.CompletionTools` (and
  `gateway.completion_tool` in `serve`) sets the names the brief's footer and `StartTurn.Tools`
  give, `stage_complete` and `stage_progress` by default, checked by `engine.CheckCompletionTools`.
- `engine`: `Wake`, `LastTick`, `TickAge`, `Runs`, and `CancelWith` with `CancelOptions{Reason}`,
  the reason kept in the detail of `run_canceled`; `StageChanged.Handoff` marks the supervisor's stage
  run a hand-off entered.
- `adapter/openclaw`: `Adapter.State()` (connected, paired, the pairing request waiting for
  approval) and `Options.OnLedgerRead`, told of each turn read with whether a ledger row carried it;
  reports dropped behind a slow callback are told through `OnError`.

### Changed

- `handoff` is a reserved stage id in a definition that declares `supervisor`. A definition without
  one may still name a stage `handoff`: it loads to the same hash, and a run pinned to it still moves
  and can be canceled.
- `conformance`: thirteen cases, four of them for the supervisor (`supervisor-budget`,
  `supervisor-exhausted`, `supervisor-resume`, `supervisor-rewind`).
- `sekaisen` ends a command's context on `SIGINT` and `SIGTERM`, so `serve` stops cleanly; a second
  signal ends the process at once.

### Fixed

- The release workflow publishes the tag's CHANGELOG.md section as the release notes. 0.1.0-rc.1 was
  published with an empty body, because a disabled goreleaser changelog also drops the notes file;
  its notes were set afterwards. A draft whose body is not its notes is no longer published.

## [0.1.0-rc.1] - 2026-12-09

The first release candidate of the Go module `github.com/d3vn0mi/sekaisen`. It builds with Go 1.26 or later; a
persistent store needs PostgreSQL 15 or later.

### Added

- `format` and `schema/format-1.json`: format 1, pipeline definitions in YAML with `agent`, `gate`,
  `check`, `action`, `wait` and `end` stages, field shorthand, identifiers and brief templates, and
  its published JSON Schema, validated with JavaScript pattern semantics. Documented in
  [`docs/format.md`](docs/format.md).
- `guard`: the small expression language of `if:` guards, such as `count(check.fail) < 3`.
- `checks`: every check that runs before a run (schema, references, graph, termination, policy,
  timing and failure), plus the checks a host adds to its registry.
- `render`: Mermaid state diagrams of a pipeline, with the current stage and the edges taken marked.
- `host`, `adapter` and `diag`: the registry of a host's checks, actions and polled facts; the
  harness interface `adapter.Harness` with the optional `Aborter`, `Scheduler` and `ToolGuard`; and
  the findings every check reports. Documented in [`docs/adapter.md`](docs/adapter.md), with an
  in-memory harness the tests run.
- `engine`: dispatch-and-await of agent turns through a harness adapter, typed completion with
  per-attempt tokens derived from a host secret, continuation turns, deadlines, retries and
  exhaustion, operator and poll gates (with a `GateReminder` event for an operator gate still open
  past its timeout), checks, actions, waits, cancellation with an `on_cancel` action, pauses when a
  provider's usage limit is hit, restart reconciliation, `Resettle` for turns a harness forgot, events
  through `Subscribe`, a completion-only mode, and an append-only transition log. The first turn of a
  retried attempt opens with a note that an earlier attempt was interrupted, and why when the engine
  knows. Documented in [`docs/embedding.md`](docs/embedding.md).
- `scheduler`, the engine's default: at most one working stage run per agent per session
  (configurable per agent), never more turns than the harness allows, higher priority first and
  first in, first out within a priority. Its limits hold with several engines on one schema.
- `store`, `store/memstore` and `store/storetest`: the store interface, an in-memory store for
  simulation and tests, and the contract suite every store passes.
- `store/pgstore`: the PostgreSQL store. Each program has its own schema bound to one harness, and
  several engines can share a schema. `Open` creates or migrates it, `Attach` opens it for the
  agent-facing role and `Inspect` reads it in one read-only snapshot. Every transition sends a
  `NOTIFY` on `<schema>_transitions`, and an engine killed at any point of a dispatch and started
  again finishes its runs without starting a turn twice. Documented in
  [`docs/store.md`](docs/store.md).
- `simulate`: scripted outcomes on a virtual clock with transition coverage, and `simulate.Explore`,
  a walk of every path up to a bound.
- `completion` and `sekaisen-mcp`: `stage_complete` and `stage_progress` as harness-neutral tools,
  served over MCP on stdio by `sekaisen-mcp`, a completion-only engine that attaches to the shared
  PostgreSQL schema and refuses a password in its arguments or its environment.
- `adapter/openclaw`: drives an OpenClaw gateway from outside it, over the gateway's WebSocket API,
  so no gateway plugin is needed. A turn cut by a gateway restart ends `lost` and is retried, and
  `Engine.Resettle` settles turns the gateway forgot. Pipelines that pin providers are refused on it
  until the gateway is shown to report a provider fallback. Documented in
  [`docs/openclaw.md`](docs/openclaw.md).
- `cli` and `sekaisen`: `check`, `render`, `simulate --script`, `simulate --explore`, `runs` and
  `status`. `runs` and `status` read a PostgreSQL schema read-only and refuse a password on the
  command line. Documented in [`docs/cli.md`](docs/cli.md).
- `--version` on `sekaisen` and `sekaisen-mcp`: the release tag, or the version Go recorded for a
  `go install` build.
- `conformance`: nine cases (definitions, scripts and expected transition logs in a language-neutral
  form), all run by `go test ./conformance/...`.
- Release archives for Linux and macOS on `amd64` and `arm64`, each with both binaries, plus an SPDX
  SBOM per archive, `checksums.txt` and `format-1.json`. The archives, `checksums.txt` and
  `format-1.json` carry a build provenance attestation, checked with `gh attestation verify`. The
  release notes are the tag's section of this file.
- 2026-11-22: the project started, with the README, a public design overview in
  [`docs/design.md`](docs/design.md), the MIT licence, a contributing guide, the Contributor Covenant
  2.1 as the code of conduct, a security policy, issue forms (including one for format change
  proposals), a pull request template, Dependabot updates, citation metadata, `.editorconfig`,
  `.gitattributes` and `.gitignore`.

### Removed

- The TypeScript implementation, which was never released. It is kept at the tag `ts-reference`.
  What did not carry over: the npm package and its exports (`sekaisen`, `sekaisen/mcp`,
  `sekaisen/openclaw`, `sekaisen/schema.json`), the SQLite store, `createPipelinePlugin`, gate
  buttons, the in-gateway plugin with its trusted caller id and tool guard, model pins on OpenClaw,
  and `loadDefinitionSync`.

[Unreleased]: https://github.com/d3vn0mi/sekaisen/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/d3vn0mi/sekaisen/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/d3vn0mi/sekaisen/compare/v0.1.0-rc.4...v0.1.0
[0.1.0-rc.4]: https://github.com/d3vn0mi/sekaisen/compare/v0.1.0-rc.3...v0.1.0-rc.4
[0.1.0-rc.3]: https://github.com/d3vn0mi/sekaisen/compare/v0.1.0-rc.2...v0.1.0-rc.3
[0.1.0-rc.2]: https://github.com/d3vn0mi/sekaisen/compare/v0.1.0-rc.1...v0.1.0-rc.2
[0.1.0-rc.1]: https://github.com/d3vn0mi/sekaisen/releases/tag/v0.1.0-rc.1
