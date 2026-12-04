# Changelog

All notable changes to sekaisen are recorded in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). From its first
release, sekaisen follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html). It stays at 0.x
until the pipeline format and the adapter interface are settled, and a change to the format is always
a new `format` number.

## [Unreleased]

Pre-0.1. Nothing is installable yet.

### Added

- The Go port's first packages, beside the TypeScript reference: loading a pipeline file (`format`, with
  the format's schema validator and JavaScript pattern semantics), the guard language (`guard`), every check
  that runs before a run (`checks`), Mermaid diagrams (`render`), and the types a host and an adapter use
  (`diag`, `host`, `adapter`). Their output is checked against goldens recorded from the TypeScript build.
- The Go runtime, beside the TypeScript reference: the store interface with an in-memory store and a contract
  suite every store passes (`store`), the engine (`engine`), simulation on a virtual clock (`simulate`) and a
  conformance runner. The Go runtime passes all nine conformance cases unchanged.
- A PostgreSQL store (`store/pgstore`): one database serves several programs, each in its own schema bound to
  one harness, and several engines can share a schema. Every transition sends a `NOTIFY`, and an engine killed
  at any point of a dispatch and started again finishes its runs without starting a turn twice.
- The scheduler (`scheduler`), now the engine's default: at most one working stage run per agent per session
  (configurable per agent), never more turns than the harness allows, higher priority first and first in, first
  out within a priority. Its limits hold with several engines on one schema: admission is serialised by a dispatch
  lock, and a reserved turn is a lease only one engine sends.
- Completion and the OpenClaw adapter in Go. `stage_complete` and `stage_progress` as harness-neutral tools
  (`completion`), served by `sekaisen-mcp`, a stdio MCP server on a completion-only engine that attaches to the
  shared PostgreSQL schema with a role that can only read and write run rows, and never holds a password. The
  adapter (`adapter/openclaw`) drives an OpenClaw gateway from outside it, over the gateway's WebSocket API, so no
  gateway plugin is needed: a turn cut by a gateway restart ends `lost` and is retried, and `Engine.Resettle`
  settles turns the gateway forgot. Pipelines that pin providers (`subscription`, `allow`) are refused on it until
  the gateway is shown to report a provider fallback.
- The `sekaisen` command in Go (`cli`, `cmd/sekaisen`): `check`, `render`, `simulate --script` and
  `simulate --explore`, `runs` and `status`, with the TypeScript command's output. `runs` and `status` read a
  PostgreSQL schema read-only, in one snapshot (`pgstore.Inspect`), and refuse a password on the command line.
  `simulate.Explore` searches every path of a pipeline up to a bound, through a decision hook in the simulator.
- The first turn of a retried attempt opens with a note that an earlier attempt was interrupted, and
  why when the engine knows (the system restarted, a deadline, a turn that ended without a result), so
  an agent that sees its cut-off predecessor in a kept session does the task again instead of giving up.
- The OpenClaw adapter, `sekaisen/openclaw`: `OpenClawAdapter`, `createPipelinePlugin` to host the engine in a
  gateway plugin (completion tools, a service, host tools), and `gateButtons` to post operator gates with answer
  buttons. Documented in [`docs/openclaw.md`](docs/openclaw.md), with an example plugin in
  [`docs/examples/openclaw-plugin`](docs/examples/openclaw-plugin).
  - A turn cut by a gateway restart reads `unknown`, as a lost turn the engine retries, unless the
    adapter cancelled it, which still reads `killed`. So does a turn that ends with OpenClaw's drain
    error, which a model fallback during the restart's drain leaves in place of the abort.
  - The owner session for reads and cancels follows the config's `session.mainKey`, as OpenClaw builds
    it; `ownerKey(agent)` overrides it.
  - `createPipelinePlugin` opens its store and builds its engine only in a full registration. Other
    registration modes register the tools alone, and their calls reach the engine a full registration
    started. One engine runs per store file in a process, and `plugin.close()` stops it and closes the
    store. The adapter options may leave out `api`.
  - A later registration of the same store with a different `tokenSecret` throws. One that reuses the
    engine retires the gate buttons installed before; their handler then refuses every press.
  - A model-pin refusal at the end of a run is reported like one at its start, naming both settings.
    A run the adapter started that has no task row yet is checked with `waitForRun`.
  - A successful run's summary is no longer reported as its error.
  - In the default session key, a project name keeps only `[a-z0-9_-]`; other characters become `-`.
  - A gate answered by button records `resolved_by` as `<channel>:<senderId>`, the operator who pressed.
  - `loadDefinitionSync`, the synchronous form of `loadDefinition`. OpenClaw loads a plugin module
    synchronously and refuses a `register` that returns a promise, so a plugin loads its pipelines with it.
  - `defaultSessionKey` and the types `Logger`, `ServiceDefinition` and `InteractiveHandlerDefinition`
    are exported from `sekaisen/openclaw`.
- A `gate_reminder` engine event, with the gate's prompt and outcomes and a `reminder` count from 1. An
  operator gate's reminder emits it in place of a repeated `gate` event, which now fires once, on entry.
- Format 1: pipeline definitions in YAML with `agent`, `gate`, `check`, `action`, `wait` and `end`
  stages, a published JSON Schema (`sekaisen/schema.json`), field shorthand, identifiers, a small
  guard language and brief templates, documented in [`docs/format.md`](docs/format.md).
- The package root exports the types its own signatures use: the store rows (`RunRow`, `StageRunRow`,
  `GateRow`, `TransitionRow`, `LimitRow`), `RunStatus`, `StageRunState`, `Ending`, `RetryEnding`,
  `JsonSchema` and the stage types.
- The checks behind `sekaisen check`: schema, references, graph, termination, policy, timing and
  failure, plus a hook for checks the host adds.
- The engine: dispatch-and-await of agent turns through a harness adapter, typed completion with
  per-attempt tokens derived from a host secret, continuation turns, deadlines, retries and
  exhaustion, operator and poll gates, checks, actions, waits, cancellation with an `on_cancel`
  action, restart reconciliation, and an append-only transition log.
- The store: SQLite on `node:sqlite`, with compare-and-set state changes and schema migrations.
- The scheduler: per-agent work limits, a global lane cap, priority and fairness, and pauses for
  usage limits and provider policies.
- The simulator and `--explore`: scripted outcomes on a virtual clock, with transition coverage, and
  a walk of every path up to a bound.
- The conformance suite: definitions, scripts and expected transition logs in a language-neutral
  form, run by the engine's own tests.
- The MCP completion server, `sekaisen-mcp`, which serves `stage_complete` and `stage_progress` from
  the shared store and holds no token secret.
- The CLI: `check`, `render` (Mermaid), `simulate`, `runs` and `status`.
- The adapter reference, [`docs/adapter.md`](docs/adapter.md), with a minimal in-memory adapter that
  the tests run.
- 2026-11-22: the project started, with the README, a public design overview in
  [`docs/design.md`](docs/design.md), the MIT licence, a contributing guide, the Contributor Covenant
  2.1 as the code of conduct, a security policy, issue forms (including one for format change
  proposals), a pull request template, Dependabot updates, citation metadata, `.editorconfig`,
  `.gitattributes` and `.gitignore`.

[Unreleased]: https://github.com/d3vn0mi/sekaisen/commits/main
