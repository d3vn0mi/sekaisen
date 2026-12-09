# Changelog

All notable changes to sekaisen are recorded in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). From its first
release, sekaisen follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html). It stays at 0.x
until the pipeline format and the adapter interface are settled, and a change to the format is always
a new `format` number.

## [Unreleased]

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

[Unreleased]: https://github.com/d3vn0mi/sekaisen/compare/v0.1.0-rc.1...HEAD
[0.1.0-rc.1]: https://github.com/d3vn0mi/sekaisen/releases/tag/v0.1.0-rc.1
