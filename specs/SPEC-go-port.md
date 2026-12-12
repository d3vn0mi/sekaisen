# Spec: sekaisen in Go — V1

Solution status: mandatory

## Objective

sekaisen moves from TypeScript to Go. The engine becomes a Go library that a host program
imports and registers its checks, actions and polled facts with; the CLI is a thin program on top.
PostgreSQL is the only persistent store, so several engine processes can share one database and a
host can stream the transition log live.

The TypeScript tree is frozen at the tag `ts-reference` (`54d1a33`). It is the reference the port is
checked against, and it is deleted from `main` in the last step.

What does **not** change is the contract:

- [`docs/format.md`](../docs/format.md) and the format-1 JSON Schema: the pipeline format, stage
  types, outcomes, guards, deadlines, retries, gates and `on_cancel`.
- [`docs/design.md`](../docs/design.md): the two state machines, A2A-aligned states, typed
  completion (`stage_complete` / `stage_progress`), restart reconciliation, compare-and-set state
  changes, the append-only transition log, checks before a run, simulation on a virtual clock, the
  scheduler.
- [`conformance/`](../conformance): the Go runtime passes every case **unchanged**. Where Go and a
  case disagree, the disagreement is settled in `docs/format.md` first, never by editing an
  expected log to match the code.
- The non-goals: not distributed, not a framework, never calls a model, no free-text verdicts, no
  code in definitions, no visual editor.

Users: developers who embed the engine in a Go program, developers who run the CLI against
pipeline files, and hosts that drive agent harnesses through an adapter.

## Capability map

| Module id | Responsibility | Depends on |
|---|---|---|
| `diag` | `Finding`: the one diagnostic type every check and host check returns | — |
| `schema` | The format-1 JSON Schema, embedded | — |
| `format` | Load a pipeline file: YAML, the format-1 schema, normalisation, briefs, the definition hash; Go types generated from the schema | `schema` |
| `guard` | The guard language: parse, references, bounds, evaluation | — |
| `adapter` | The adapter contract as types only: `Capabilities`, the harness interface | — |
| `host` | The registry a host fills: checks, actions, facts, host checks, `StageCtx` | `format`, `diag` |
| `checks` | Every check that runs before a run: schema, references, graph, termination, policy, timing, failure, host checks | `format`, `guard`, `host`, `adapter`, `diag` |
| `render` | Mermaid diagrams of a definition | `format`, `checks` |
| `store` | The store interface, row types, and the in-memory store | `format` |
| `engine` | The interpreter: advance, turns, continuations, gates, endings, retries, cancel, restart reconciliation, the usage-limit pause | `format`, `guard`, `host`, `adapter`, `store` |
| `simulate` | Simulation on a virtual clock, scripted outcomes; `--explore` with the CLI (step 6) | `engine`, `checks`, `store` |
| `conformance` | The runner for `conformance/cases` | `simulate` |
| `store-pg` | The PostgreSQL store | `store` |
| `store-sqlite` | The SQLite store, added alongside PostgreSQL; see [`SPEC-store-sqlite.md`](SPEC-store-sqlite.md) | `store` |
| `scheduler` | Per-agent limits, the lane cap, priority and fairness: the admission interface and its default, which the engine calls | `store`, `adapter` |
| `completion` | The MCP server for `stage_complete` and `stage_progress` | `engine` |
| `openclaw` | The OpenClaw adapter | `adapter`, `completion` |
| `cli` | `check`, `render`, `simulate`, `status`, `runs` | all of the above |
| `ts-removal` | Delete the TypeScript tree; docs, CI and release move to Go | parity |

No package imports one that depends on it. Four TypeScript cycles are broken on the way:

- `checks` ↔ `host`: `Finding` moves to `diag`.
- `engine` ↔ `scheduler`: the admission interface lives in `scheduler`, which imports neither
  `engine` nor anything that does; `engine` imports it and defaults to its rules.
- the root package ↔ `store`: a Go subpackage never imports the module root.
- `cli` ↔ its commands: commands are plain functions the `cli` package calls.

**Build order** (each line is one PR into `main`, merged before the next starts):

1. `diag`, `format`, `guard`, `adapter`, `host`, `checks`, `render`
2. `store` (in memory), `engine`, `simulate`, `conformance`. Gate: every conformance case passes.
3. `store-pg`, with a test that kills the process mid-dispatch and restarts it.
4. `scheduler`
5. `completion`, `openclaw`. Whether OpenClaw can reach an out-of-process engine, or a thin
   JavaScript plugin must call the Go engine, is reported and decided before this step is built.
6. `cli`, and `simulate --explore`
7. `ts-removal`

The usage-limit pause is part of `engine` (step 2), not `scheduler` (step 4): the conformance case
`usage-pause` cannot pass without it, and step 2's gate is every case.

Each module gets its own spec, `specs/SPEC-<module id>.md`, written and approved before that
module's plan. This file is the index.

## Tech Stack

- Go: the module's floor is Go 1.26 (`go 1.26.0` in `go.mod`), and it builds with `toolchain
  go1.27.4`. CI tests both supported Go releases, 1.26 and 1.27. The floor is set by the
  dependencies below.
- YAML: `go.yaml.in/yaml/v3`, the YAML organisation's maintained continuation of
  `gopkg.in/yaml.v3`.
- Schema validation: sekaisen's own validator for the documented subset, as in TypeScript. The
  format-1 schema uses only the keywords [`docs/format.md`](../docs/format.md#what-the-validator-supports)
  lists, and the validator's messages are part of the checks' output.
- Regular expressions: `github.com/dlclark/regexp2`, ECMAScript mode (see Decisions).
- PostgreSQL (step 3): `github.com/jackc/pgx/v5`. Tests use a throwaway Postgres through
  `github.com/testcontainers/testcontainers-go`.
- MCP (step 5): the official `github.com/modelcontextprotocol/go-sdk`.
- Type generation: `github.com/atombender/go-jsonschema`, run by `go generate`, as a tool only,
  never a runtime dependency.

Every new dependency is named, with why it was picked, in the PR that adds it.

## Commands

```
Build:        go build ./...
Test:         go test -race ./...
Conformance:  go test -race ./conformance/...
Fuzz (local): go test ./format -fuzz=FuzzLoad -fuzztime=60s
              go test ./guard -fuzz=FuzzParse -fuzztime=60s
Lint:         gofmt -l . (must print nothing); go vet ./...; golangci-lint run
Generate:     go generate ./... && git diff --exit-code
Vuln:         govulncheck ./...
TypeScript reference (until step 7): npm ci && npm run ci:local
```

## Project Structure

The Go packages sit at the repository root, next to the frozen `src/`, until step 7 removes it.

```
go.mod, go.sum            module github.com/d3vn0mi/sekaisen
schema/                   format-1.json (the schema) and its embed package
diag/  format/  guard/  adapter/  host/  checks/  render/
format/internal/raw/     the generated raw document types; only the loader imports them
store/                    the interface and row types; store/memstore (in memory); store/storetest (the contract suite)
store/pgstore/            PostgreSQL (step 3)
store/sqlitestore/        SQLite (SPEC-store-sqlite.md)
engine/  scheduler/  simulate/  completion/
adapter/openclaw/         (step 5)
conformance/              cases/ (unchanged data) and the Go runner
cli/                      the commands
cmd/sekaisen/             the CLI binary; cmd/sekaisen-mcp/ the completion server
internal/                 helpers no host should import; internal/fakeharness (the scripted harness)
testdata/ts-golden/       expected output produced by the TypeScript reference
specs/                    these specs
```

`schema/format-1.json` is the source of truth. Until step 7, `src/format/schema.json` stays
where the TypeScript build expects it, and a Go test fails if the two files differ by a byte.

## Code Style

`gofmt`, `go vet` and `golangci-lint` with the repository's config. Exported names get doc
comments. Errors are values: wrap with `%w`, and match with `errors.Is` / `errors.As`. A problem
with a definition is a `Finding` or a load problem, not an error; an error means sekaisen could
not do its job (a file it cannot read, a store that fails). No panics cross a package boundary.
Host functions take a `context.Context` first, which carries the engine's call timeout.

```go
// CheckFunc decides a check stage's outcome. It returns the outcome's name.
type CheckFunc func(ctx context.Context, sc StageCtx) (string, error)

// Register adds a check under name. Registering a name twice is an error.
func (r *Registry) RegisterCheck(name string, fn CheckFunc) error {
	if _, dup := r.checks[name]; dup {
		return fmt.Errorf("host: check %q already registered", name)
	}
	r.checks[name] = fn
	return nil
}
```

Comments and docs follow the repository's existing voice: plain sentences, no marketing.

## Testing Strategy

- `go test` with table tests. Each module ports the *intent* of its TypeScript unit tests, not
  their lines. A port PR lists the TypeScript test files it covers.
- **Parity with the reference.** A script run against `ts-reference` writes
  `testdata/ts-golden/`: for every pipeline under `conformance/cases/` and the TypeScript test
  fixtures, the load problems, the definition hash, the findings and the Mermaid text. The Go
  packages must reproduce them exactly. Two messages quote a third-party engine, and only their
  prefix must match: the text after `yaml: ` (the YAML parser) and the text after
  `invalid pattern: ` (the regular-expression engine). Every other difference from the reference
  is listed, with its reason, in the PR that introduces it.
- **Fuzzing.** The YAML loader and the guard parser have fuzz targets with seed corpora from the
  conformance pipelines and the TypeScript fixtures. CI runs each for 30 s, and a crash is a test
  failure.
- **Conformance** (from step 2): `go test ./conformance/...` runs every case and compares lines as
  ordered JSON (key order included), never through Go maps.
- **Race detector** on every test run in CI.
- Coverage: see [`CONSTRAINTS.md`](../CONSTRAINTS.md).

## Boundaries

- Always: run the Commands' test, lint and generate checks before every commit. Keep conformance
  data unchanged. Write commits as conventional commits.
- Ask first: a change to `docs/format.md`, the schema or a conformance case; a new runtime
  dependency beyond those named above; dropping a TypeScript behaviour the reference shows.
- Never: edit an expected log to match the code; weaken `CONSTRAINTS.md` to get a change through;
  commit secrets.

## Success Criteria

- Step 1: every golden in `testdata/ts-golden/` reproduces; the fuzz targets run clean for 30 s
  each; the schema files are identical; lint is clean.
- Step 2: conformance **9/9** with `-race`; the store contract suite passes against the in-memory
  store; each engine rule below has the named test of [`SPEC-engine.md`](SPEC-engine.md).
- Step 3: the kill-and-restart test passes against a real Postgres; claims use
  `FOR UPDATE SKIP LOCKED`; every transition sends a `NOTIFY`.
- Step 5: the out-of-process question is answered in writing before code.
- Step 6: each CLI command matches the TypeScript CLI's output on the golden pipelines.
- Step 7: no TypeScript left on `main`; README, `docs/adapter.md`, CONTRIBUTING and CI describe
  the Go project; the release builds with goreleaser and provenance.
- Every step: the engine rules below still hold, each pinned by a test.

**Engine rules the port keeps** (from the design; conformance does not exercise them all):

- One store row per stage-run attempt, numbered by visit and retry index, with the idempotency key
  `run:stage:attempt`.
- Each attempt's completion token is an HMAC of its idempotency key; only its hash is stored, and
  the secret never enters the store.
- Usage limits are scoped by provider or by policy, so a pipeline on one provider never pauses
  for another's limit; a pause is never shortened and spends no retry.
- Runs are pinned to their definition's hash; events are emitted only after their transaction
  commits.

## Out of Scope (Deferred)

Each needs its own design note and delta spec after parity:

- A resource ledger and guaranteed teardown: actions declare a resource they acquire and the action
  that releases it, and a check proves every path to an end, `on_cancel` included, releases it.
- Typed primitives: host actions, checks and facts carry input and output JSON Schemas and a
  description that a host can list, so users compose pipelines without code.
- Bounding the checks' cost on very large definitions (dominators and cycle bounds grow
  quadratically and cubically, as in the reference); needed once definitions come from users, as
  they do with typed primitives.
- An event-stream API on top of `NOTIFY`, and nullable `owner` / `workspace` columns on runs.
- Cost budgets per stage and per pipeline (already on the roadmap).
- Public store reads on the engine (today a host reaches into a private field).
- An API to lift a usage-limit pause.

## Decisions

1. **Regular expressions.** Format 1 defines `pattern` as ECMA-262 without the `u` flag, and Go's
   `regexp` is RE2 (no backreferences, no lookaround, different `\s` and `\b`). Patterns compile
   with `github.com/dlclark/regexp2` in ECMAScript mode, with a match timeout, so the format does
   not change. Patterns are rewritten to JavaScript semantics before regexp2 compiles them (group
   numbering, ASCII `\b`, captures cleared on each iteration). A pattern that regexp2 cannot match
   as JavaScript does, or one past the size bounds, is refused as an invalid pattern. The
   nested-quantifier refusal stays, since it is part of the format.
2. **Messages.** Findings and load problems match the reference word for word, because hosts
   already show them to people. The exceptions are the two third-party message tails above, and
   new messages for limits the reference does not have (a pattern match past 100 ms, a validation
   past 1 s of matching, a pattern past its size bounds, an integer out of range), each listed in
   the PR that adds it. The same holds for what the engine and the simulator say to callers, agents
   and hosts: completion refusals, the errors of starting, cancelling, resolving and reading a run,
   the texts sent to a harness, the reasons in the log, script problems and simulation notes.
