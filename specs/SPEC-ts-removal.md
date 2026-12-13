# Spec: ts-removal — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 7, the last. Deletes `src/`, the TypeScript tests,
the Node build and its configuration; rewrites the README, `docs/` and the contributor files for the
Go project; moves CI to Go only; and adds a release built with goreleaser, with provenance. Carries
out the items earlier specs left to this step: decision 6 of [`SPEC-cli.md`](SPEC-cli.md), the
`docs/openclaw.md` rewrite of [`SPEC-openclaw.md`](SPEC-openclaw.md), the README's "Running a case"
of [`SPEC-conformance.md`](SPEC-conformance.md), and the `--store <dsn>` and `sekaisen-mcp` lines that
`SPEC-cli.md` asked of `docs/adapter.md` and the README.

## Objective

After this step `main` is a Go project and says so. No TypeScript, no Node build and no Node CI leg
remain. The tag `ts-reference` (`54d1a33`) keeps the TypeScript tree; nothing on `main` needs it to
build or test. A reader of the README and `docs/` learns the Go library, the `sekaisen` command,
`sekaisen-mcp`, the OpenClaw adapter, the PostgreSQL store and the conformance suite, and nothing in
them describes code that no longer exists. A maintainer cuts a release by pushing a version tag:
CI builds `sekaisen` and `sekaisen-mcp` for the supported platforms with goreleaser, publishes them
with checksums, and attests their provenance.

The goldens in `testdata/ts-golden/` were recorded from the TypeScript build. Once that build is gone
they cannot be regenerated on `main`, so they become frozen fixtures: a record of what the reference
said, guarded against silent change.

Users: developers who embed the engine or run the CLI, who now install from Go or a release; and
contributors, who now need only Go and Docker.

## Interface

### The tree after this step

```text
README.md  CHANGELOG.md  CONTRIBUTING.md  CONSTRAINTS.md  SECURITY.md  AGENTS.md
CODE_OF_CONDUCT.md  CITATION.cff  LICENSE
.editorconfig  .gitattributes  .gitignore  .golangci.yml  .goreleaser.yaml   (new)
go.mod  go.sum
.github/workflows/ci.yml        Go only; also callable by release.yml
.github/workflows/release.yml   (new) a v* tag builds, publishes and attests a release
.github/dependabot.yml          github-actions and gomod
adapter/ checks/ cli/ cmd/ completion/ diag/ engine/ format/ guard/ host/
internal/ render/ scheduler/ schema/ simulate/ store/   unchanged but for the items below
internal/docs/                  (new) the docs tests (package with only a doc.go and tests)
internal/frozen/                (new) the frozen-goldens test
conformance/                    cases unchanged; README "Running a case" in Go
docs/format.md                  unchanged
docs/design.md  docs/adapter.md  docs/openclaw.md   rewritten where they describe TypeScript
docs/embedding.md  docs/cli.md  docs/store.md        (new)
specs/                          the port's specs, kept as the record; this one added
testdata/ts-golden/             frozen: the reference's output, byte for byte as recorded
testdata/ts-golden-src/         frozen: the hand-written inputs those goldens were recorded from
testdata/ts-golden.sha256       (new) the manifest of both trees
testdata/README.md              (new) what is frozen, and how it was and can be regenerated
testdata/fixtures/defs/         the pipeline fixtures, moved from test/fixtures/defs/ (decision 1)
```

Deleted: `src/`, `test/` (but for the fixtures, decision 1), `scripts/ts-golden.mjs`,
`scripts/copy-schema.mjs`, `package.json`, `package-lock.json`, `tsconfig.json`,
`tsconfig.build.json`, `biome.json`, `vitest.config.ts`, `docs/examples/` (decision 10), the Node job
of `ci.yml`, the npm entry of `dependabot.yml`, and the `node_modules/` and `*.tsbuildinfo` lines of
`.gitignore`. `dist/` stays ignored: goreleaser writes there.

### `.goreleaser.yaml`

The shape, with the platforms of decision 7:

```yaml
version: 2
project_name: sekaisen
builds:
  - id: sekaisen
    main: ./cmd/sekaisen
    binary: sekaisen
    env: [CGO_ENABLED=0]
    flags: [-trimpath]
    ldflags: ["-X main.version={{ .Tag }}"]       # decision 8; the tag keeps its v
    mod_timestamp: "{{ .CommitTimestamp }}"
    goos: [linux, darwin]
    goarch: [amd64, arm64]
  - id: sekaisen-mcp
    main: ./cmd/sekaisen-mcp
    binary: sekaisen-mcp
    # the same env, flags, ldflags, mod_timestamp, goos and goarch
archives:
  - formats: [tar.gz]
    name_template: "{{ .ProjectName }}_{{ .Version }}_{{ .Os }}_{{ .Arch }}"
    files: [LICENSE, README.md, CHANGELOG.md]
checksum:
  name_template: checksums.txt
  algorithm: sha256
sboms:
  - artifacts: archive          # decision 6
release:
  prerelease: auto              # v0.1.0-rc.1 is published as a pre-release
  extra_files:
    - glob: schema/format-1.json
changelog:
  disable: true                 # the notes come from CHANGELOG.md
```

One archive per platform holds both binaries. The format-1 schema is attached to every release, so a
user without Go (an editor's YAML language server) can fetch the schema of a version; it replaces the
npm package's `sekaisen/schema.json`. No `brews`, `scoops`, `nfpms`, `dockers` or anything else that
pushes to another repository or registry.

### `.github/workflows/release.yml`

```yaml
on:
  push:
    tags: ["v*"]
permissions:
  contents: read
jobs:
  ci:
    uses: ./.github/workflows/ci.yml          # the whole CI on the tagged commit
  release:
    needs: ci
    runs-on: ubuntu-latest
    permissions:
      contents: write        # create the GitHub release and upload its assets
      id-token: write        # the OIDC token the attestation is signed with
      attestations: write    # store the attestation
    steps:
      # checkout (fetch-depth 0, persist-credentials false); setup-go from go.mod's toolchain line;
      # govulncheck; syft (decision 6); the tag's CHANGELOG section into a notes file;
      # goreleaser release --clean --release-notes <notes>; attest-build-provenance over the
      # archives, checksums.txt and format-1.json (decision 5)
```

Every action is pinned by commit SHA with its version in a comment, as in `ci.yml`. The workflow never
creates a tag, a branch or a commit. The only token it uses is the job's own `GITHUB_TOKEN`; no
repository secret is needed (decision 5).

### Cutting a release

1. A pull request moves `CHANGELOG.md`'s `[Unreleased]` entries under `[X.Y.Z] - <date>`, with its
   compare link, and sets `version` and `date-released` in `CITATION.cff`. It merges on green.
2. The maintainer tags that merge commit locally, as an annotated tag, with the repository's public
   identity: `git tag -a vX.Y.Z -m "sekaisen X.Y.Z" <sha>`, and pushes the tag.
3. `release.yml` runs CI on the tag, then builds, publishes and attests. A failed run publishes
   nothing; the tag is deleted and pushed again only if no release was created and the Go module proxy
   has not fetched it (see Behaviour, The release).
4. Anyone verifies an archive with `gh attestation verify <archive> --repo d3vn0mi/sekaisen`, and the
   checksums with `sha256sum -c checksums.txt`.

### `--version` (decision 8)

`sekaisen --version` and `sekaisen-mcp --version` print `<binary> <version>`
and a newline to stdout, exit 0, whatever follows. The version is the linker's `main.version` when
goreleaser set it (the tag, `v0.1.0`, with its `v`, so a release binary and a `go install` binary
print the same text), else the main module's version from `debug.ReadBuildInfo` (`v0.1.0` after
`go install …@v0.1.0`; `(devel)` in a source build). The main usage gains one line,
`  --version                  print the version`, after `--help`.

### `internal/frozen`

```go
// Package frozen holds the test that keeps testdata/ts-golden and testdata/ts-golden-src
// byte for byte as recorded from the TypeScript reference.
package frozen
```

`testdata/ts-golden.sha256` lists every file under both trees, one line each,
`<sha256>  <path from the repository root>`, sorted by path as bytes. A symbolic link is listed by
its target text (`os.Readlink`), never by the file it points to.

## Behaviour

### What is deleted, and why each removal is safe

| Removed | What carries its job on `main` |
|---|---|
| `src/` | The Go packages, each ported and checked against the goldens in steps 1 to 6 |
| `test/unit/**`, `test/conformance.test.ts`, `test/crash/` | The Go tests of steps 1 to 6 and the docs tests of this step; the PR carries the table below |
| `src/format/schema.json` | `schema/format-1.json`, already the source of truth; its digest is pinned (below) |
| `scripts/ts-golden.mjs` | Nothing runs it again on `main`; it stays at the freeze tag (decision 2) |
| `scripts/copy-schema.mjs`, `package.json`, `package-lock.json`, `tsconfig*.json`, `vitest.config.ts` | The Go build |
| `biome.json` | `gofmt` and golangci-lint for Go; `.editorconfig` for the rest. Biome also formatted JSON and Markdown-adjacent files; nothing formats JSON after this step, and the frozen goldens must not be reformatted anyway |
| `docs/examples/memory-adapter.ts` | A whole-file Go example in `adapter` (below) |
| `docs/examples/openclaw-plugin/` | Decision 10 |
| The Node CI job, the npm Dependabot entry | The Go job; a `gomod` Dependabot entry |

**The test table.** The PR lists every one of the 56 TypeScript files under `test/` (tests and their
helpers: `setup.ts`, `*-helpers.ts`, `stub.ts`, `store-fixture.ts`, `crash/child.mjs`), each test file
with the Go test that holds its intent or "not ported" and the reason, and each helper with the Go
helper that replaced it, as `SPEC-go-port.md` asks of each port PR. The "not ported" rows are expected to be only what an owner decision already dropped:

- the SQLite store tests (`store/sqlite.test.ts`, `store/concurrent-open.test.ts`): PostgreSQL is
  the only persistent store (owner, 2026-11-28); the store contract suite and `store/pgstore` carry
  the intent, and `test/crash/` became pgstore's kill-and-restart test;
- the in-gateway OpenClaw plugin tests (`openclaw/plugin`, `buttons`, and the parts of `dispatch`,
  `abort`, `ending` and `outcome` that test the plugin runtime): the adapter runs out of process and
  no plugin ships (`SPEC-openclaw.md`, owner, 2026-12-02); `adapter/openclaw`'s tests carry the
  calls;
- `exports.test.ts`: the npm export map. A Go module has no export map; the exported API is what
  `go doc` shows.

**What a user loses**, each by an earlier decision, and said once in the CHANGELOG (decision 11):
the npm package and its exports (`sekaisen`, `sekaisen/mcp`, `sekaisen/openclaw`,
`sekaisen/schema.json`); the SQLite store; `createPipelinePlugin`, gate buttons and the in-gateway
plugin with its trusted caller id and tool guard; model pins on OpenClaw. A consumer that pins a
commit of the TypeScript tree keeps working: the commit stays reachable through the tag
`ts-reference`, which is never moved or deleted.

**What stays**, and why:

- `schema/format-1.json`, `docs/format.md` and `conformance/`: the contract. `docs/format.md` holds no
  TypeScript and is not edited (a change to it is "ask first", and `internal/brief`'s tests read it).
- `testdata/ts-golden/` and `testdata/ts-golden-src/`: the parity record the Go tests compare against
  (below).
- The pipeline fixtures: Go tests and 27 CLI goldens use them (decision 1).
- `specs/`: the record of what was approved. Specs are not rewritten; a link in one that this step's
  docs rewrite breaks is pointed at its new target, nothing else.
- `LICENSE`, `CODE_OF_CONDUCT.md`, `.editorconfig`, `.gitattributes` (its `*.jsonl` rule keeps the
  conformance logs byte-stable; the `*.sqlite` line is kept, harmless), `CITATION.cff`.

A local checkout still has the untracked `node_modules/` and `dist/` of the Node build. Neither is in
git; `dist/` must be removed before the first local goreleaser run, which refuses a non-empty `dist/`
without `--clean`.

### The schema

`schema/schema_test.go`'s byte comparison with `src/format/schema.json` becomes a comparison with a
pinned SHA-256, the digest of `ts-reference:src/format/schema.json`:
`9c0c4ad1dd0c4c47b9deae3ad7d28bd29f248ed51933a9a3bc8e026f6d47c39d`. A change to the schema is a format
change ("ask first"): it changes the constant in the same commit, with the reason in the commit
message. The other two schema tests stay.

### The frozen goldens

The goldens were last written by `scripts/ts-golden.mjs` on `main` before this step. That generator
was added after `ts-reference` (it is not in the tag), so the point it can still run from is the last
`main` commit before the deletion, the step-7 base. Decision 2 tags that commit.

- **Freezing.** Before deleting anything, the PR regenerates the goldens once at the base commit
  (`npm ci && npm run build && node scripts/ts-golden.mjs`) in a scratch worktree and compares the
  result with the committed trees. The Node version that wrote the committed goldens was not recorded,
  and three kinds of row depend on it (its V8 writes the text after `invalid pattern: ` and parses the
  ISO rows of `resets.json`; its ICU holds the time-zone data the zone rows read). So:
  - a clean comparison is recorded, with the Node version, and the bytes are frozen as they are;
  - a comparison that differs is recorded too (the diff and the Node version) and **nothing
    regenerated is committed in this step**: the committed goldens stand, since every Go package was
    proven against them, and the owner decides whether the difference matters.
- **The guard.** `internal/frozen`'s test walks `testdata/ts-golden/` and `testdata/ts-golden-src/`
  and compares them with `testdata/ts-golden.sha256`: a changed file, a file not in the manifest and a
  manifest line with no file each fail, naming the path. A constant in the test pins the SHA-256 of
  the manifest itself, so changing a golden means changing three things in one diff: the golden, its
  manifest line and the constant.
- **The rule**, added to `CONSTRAINTS.md` beside the conformance rule: a frozen golden is never edited
  to match the code. A Go behaviour that differs from a golden is a named exception in the test that
  compares it, with its reason and the decision or PR that allowed it, as the `yaml: ` tail and
  SPEC-cli's decisions 4, 5 and 7 already are. A golden changes only with the owner's approval, given
  in the PR, and the commit message says why; the expected case is none.
- **Coverage of the guard.** A test of the guard itself: a scratch copy of the trees with one byte
  changed, one file added and one removed each fails.
- **The READMEs.** `testdata/ts-golden/README.md` is itself generator output (the generator deletes
  the folder and writes it again, tables included), so it is frozen like the rest and stays byte for
  byte as recorded, "regenerate" instructions and `src/` paths included: they describe the tree at the
  freeze tag. A new, unfrozen `testdata/README.md` says what the two trees are and that they are
  frozen; the freeze tag and the Node version of the freezing run (or "not recorded" and the
  comparison's result); how to regenerate at the tag by hand (`git worktree add <dir> <freeze tag>`,
  the commands above, then `diff -r` against `main`'s trees); the manifest; and the rule above.

### Deferred items that land here

- **The doubled explore prefix** (`SPEC-cli.md` decision 6, option (a), owner 2026-12-04). The CLI
  writes `<file>: error explore a generated answer was refused: …`: `cli` strips one leading
  `explore: ` from `simulate.Explore`'s error before it prints it. The library's errors keep their
  `explore: ` prefix, like its other errors. No golden records the doubled text;
  `cli/simulate_test.go`'s direct test changes to the new line and gains a case asserting that
  `error explore explore:` no longer appears.
- **`docs/openclaw.md`** describes the Go adapter (`SPEC-openclaw.md`).
- **"Running a case"** in `conformance/README.md` uses Go (`SPEC-conformance.md`).
- **`--store <dsn>`** for `runs` and `status`, and the full `sekaisen-mcp` line, in `docs/adapter.md`
  and the README (`SPEC-cli.md` success criteria, deferred by ruling until the docs rewrite).
- **CONTRIBUTING**: it still says there is no code, that the toolchain "lands with the first code", and
  describes one merge practice that is not the repository's (decision 12).
- **The schema byte-identity test** (above).

### The docs rewrite

Rules for every page: the repository's voice (plain sentences, no marketing); examples with neutral
roles and `demo.` names; no private names, hosts or paths; every claim true of the Go code at the
commit. Language-specific text changes; the semantics of `docs/design.md` and the format do not.

| File | What changes |
|---|---|
| `README.md` | Status: 0.x, Go 1.26 or later, PostgreSQL 15 or later for a persistent store, in-memory for simulation. Install: `go install github.com/d3vn0mi/sekaisen/cmd/sekaisen@latest` (and `sekaisen-mcp`), or a release archive verified with `gh attestation verify`. Embedding: a short Go example (below). The CLI in brief, linking `docs/cli.md`. The YAML example and the lifecycle table stay. Badges: Go version, CI, Go reference; the Node badge and the "nothing to install" notice go. Roadmap: 0.1 is the Go engine; PostgreSQL leaves "Later"; SQLite and libSQL go (SQLite has since returned as a Go store, [`SPEC-store-sqlite.md`](SPEC-store-sqlite.md)). Non-goals corrected (below). Links: Design, Format, Embedding, CLI, Store, Adapters, OpenClaw. `## Author` stays: **d3vn0mi**, with the profile link |
| `docs/design.md` | Storage: PostgreSQL through the `store.Store` interface, one schema per program bound to one harness, several engines per schema; the in-memory store for simulation and tests; the table list from `store/pgstore/migrations` (`meta`, `definitions`, `briefs`, `runs`, `stage_runs`, `transitions`, `gates`, `limits`); a `NOTIFY` on `<schema>_transitions` per transition. The harness adapter section shows `adapter.Harness` and the optional `Aborter`, `Scheduler` and `ToolGuard` in Go, and `ReportsRuntime`, the `lost` ending and `ErrMaybeStarted`. Completion over MCP names `sekaisen-mcp` and its flags. Conformance: the Go test suite runs every case. "Room for later": Postgres leaves it |
| `docs/adapter.md` | The `adapter.Harness` contract call by call in Go, the optional interfaces, `Capabilities` field by field, `Engine.Options.CallTimeout` for the call timeouts, the completion contract (`Engine.Complete`, `Engine.Progress`), `Options.TokenSecret`, completion-only mode (`Options.CompletionOnly`) and `sekaisen-mcp --store <dsn> --schema <name> --harness <name> --owner <role> [--agent <id>]`, with the no-password rule. "A minimal adapter" is the whole-file example `adapter/example_memory_test.go`, run against the engine |
| `docs/openclaw.md` | The out-of-process adapter of `SPEC-openclaw.md`: what it needs from a gateway (protocol v4, `operator.read` and `operator.write`), pairing once with the gateway token then the device token, the credential files (paths, mode 0600), `Options`, session keys, `sekaisen-mcp` in the gateway's MCP server list for completion, `Run`, `Reconnected` and `Engine.Resettle`, the provider-policy refusal while `ReportsRuntime` is false, turn cap and cancel. A host checks, on its gateway version, that one live turn shows its ledger row before it wires `Resettle` to `Reconnected`. The host wiring is a compiled example (decision 10) |
| `docs/embedding.md` (new) | Embedding the engine: a registry of checks, actions and facts; a definition source; opening a store (`pgstore.Open`, `memstore`); a harness; `engine.New`, `Run`, `Reconcile` on start; `StartRun`, `ResolveGate`, `Cancel`, `Status`; events through `Subscribe`; running `checks.Run` before accepting a definition. Each Go block is a compiled example |
| `docs/cli.md` (new) | `check`, `render`, `simulate --script`, `simulate --explore`, `runs`, `status` and `--version` (decision 8): flags, output, exit codes, the store flags and the password rule, as `SPEC-cli.md` specifies; and `sekaisen-mcp`'s flags and exit codes |
| `docs/store.md` (new) | The PostgreSQL store: version and encoding needed; a schema per program; `Open` (creates, migrates, binds the harness), `Attach` (the agent-facing role: DML only), `Inspect` (read only); the roles and grants for each; the upgrade rule (stop every engine on a schema before an engine of a newer schema version opens it); passwords only by passfile, `PGPASSWORD` (CLI only) or peer authentication; the `NOTIFY` channel; several engines on one schema and the clock rule of `CallTimeout` |
| `conformance/README.md` | "Running a case": `go test ./conformance/...` runs every case; `sekaisen simulate <pipeline> --script <script>` runs one by hand. The rest is language-neutral and unchanged |
| `CONTRIBUTING.md` | Set-up: Linux or macOS, Go 1.26 or later (the `toolchain` line fetches 1.27.4 when needed), Docker for the PostgreSQL tests (they skip without it, unless `SEKAISEN_PG_REQUIRED=1`), golangci-lint at the CI version. The commands of `SPEC-go-port.md`. "The TypeScript engine's own test suite runs every case" becomes the Go suite. The frozen-goldens rule. Scopes: `format`, `guard`, `checks`, `render`, `store`, `pgstore`, `engine`, `scheduler`, `simulate`, `conformance`, `completion`, `adapter`, `openclaw`, `cli`, `release`. The merge practice of decision 12. "No network access by the core" becomes: the engine makes no network call of its own; only the PostgreSQL store and an adapter connect, and only to what the host configures; still no telemetry or update checks. "One runtime dependency" becomes the list of direct dependencies, each with its package |
| `SECURITY.md` | Supported versions: the latest 0.x minor once released, none before. Ask for the Go version, or the release and its attestation, instead of the Node version. Verifying a release |
| `.github/ISSUE_TEMPLATE/*`, PR template | Environment: OS, Go version or release, PostgreSQL version; "state databases (`*.sqlite`)" becomes "database dumps"; the version placeholder `v0.1.0, or a commit SHA`; the PR checklist names the Go checks and the frozen-goldens rule |
| `AGENTS.md` | The port is done; read `CONSTRAINTS.md`; the contract; the frozen goldens |
| `CONSTRAINTS.md` | The TypeScript row goes; the Parity row reads "every frozen golden in `testdata/ts-golden/` reproduces, and the trees match their manifest"; the frozen-goldens rule joins the floor; "Last reviewed" is updated; coverage of the new packages is recorded |
| `CHANGELOG.md` | Decision 11 |

**Claims that become false and must not survive** (each checked by the reviewer against the code):
Node 22.13 or later; SQLite and `node:sqlite`; "one engine instance per state database, on one host"
(several engines share a schema; the non-goal becomes "not a distributed system: engines coordinate
only through one PostgreSQL schema, with no cluster membership or consensus"); "one runtime dependency
(a YAML parser)" (the direct dependencies are the YAML parser, `regexp2`, `pgx`, the MCP SDK and
`coder/websocket`, each in its own package); "nothing is published, there is no npm package"; "the
interface is provisional until the first adapter is built against a live harness" (it has been; it
stays 0.x until the format and the adapter interface are settled); "Postgres" as a later store.

**Docs that stay correct by test** (`internal/docs`, and whole-file examples beside the code):

- The README's YAML example loads with no problem and passes `checks.Run` with `demo.notify`
  registered and only `info` findings (the intent of `readme.test.ts`).
- `adapter/example_memory_test.go`: a whole-file example (a memory harness and an `Example` with an
  `// Output:` line) that runs the fix-loop fixture on a memstore to `completed` (the intent of
  `adapter.test.ts`). `docs/adapter.md` holds a copy of the file.
- Every Go block in the README and `docs/` is either a copy of a whole example file (the test finds
  the file named in the comment line above the block and compares bytes) or a declaration listing (an
  interface or an options struct), which the test parses and compares with that declaration in the
  source, found by name with `go/parser`, as syntax trees with comments and layout ignored. A block
  that is neither fails the test. So a renamed field, a missing or extra method or a changed signature
  fails until its docs change, while the docs keep their own explanatory comments.
- Links: every relative link in a tracked Markdown file outside `.github/` resolves to a tracked file,
  and every `#anchor` into a Markdown file matches one of its headings under GitHub's slug rules. No
  network: external links are not checked.

### CI after this step

`ci.yml`:

- **Removed:** the `test` job (Node 22.13, LTS, latest).
- **Unchanged:** the `go` job on Go 1.26.x and 1.27.x, `GOTOOLCHAIN: local`, `SEKAISEN_PG_REQUIRED`:
  gofmt; `go vet`; golangci-lint (pinned `v2.15.0`, the repository's `.golangci.yml`);
  `go test -race -count=1 -coverprofile=cover.out ./...`, which now includes the docs and frozen tests;
  the PostgreSQL 15 run on the 1.27 leg; the changed-lines coverage gate at 80%; generated code up to
  date; govulncheck; 30 s fuzzing of the loader and the guard parser.
- **Added to the `go` job:** `go mod tidy -diff` and `go mod verify`; a step that fails when
  `git ls-files '*.ts' '*.mts' '*.cts' '*.js' '*.mjs' '*.cjs' '*package.json' '*package-lock.json'
  '*tsconfig*.json' '*biome.json' '*vitest.config.ts'` prints anything (so the tree stays Go). On
  today's tree that list is exactly the files this step deletes: run with those paths filtered out,
  it prints nothing.
- **Added, a `release-config` job** (one leg, ubuntu): `goreleaser check`, then
  `goreleaser release --snapshot --clean` with syft installed, so a broken release configuration fails
  the pull request that breaks it rather than the tag.
- **Triggers:** `on: workflow_call` is added, so `release.yml` runs the same CI on the tagged commit;
  the bare `push` trigger gains `tags-ignore: ["v*"]`, so a release tag runs CI once, through
  `release.yml`, not twice. On a tag the coverage gate's base (`github.event.before`) is all zeros, so
  it falls back to `origin/main`; a tag on `main` gives an empty diff, which `internal/covergate`
  passes ("no changed statement lines").
- Permissions stay `contents: read`; `persist-credentials: false` stays on every checkout.

`dependabot.yml`: `github-actions` stays; `npm` becomes `gomod` at `/`, with the same 14-day cooldown
and `chore(deps)` prefix. The header comment saying nothing exists to update goes.

### The release

- **Toolchain.** The release builds with the Go of `go.mod`'s `toolchain` line, so a release is
  rebuilt from its tag with the same compiler. A standard-library vulnerability that govulncheck
  reports on the tag stops the release; the fix is a `toolchain` bump by pull request.
- **`go install` works from a tag** because `go.mod` has no `replace` line (checked: none today);
  one added later would break `go install …@<version>` for everyone, so a `replace` is refused in
  review.
- **Reproducible binaries.** `CGO_ENABLED=0`, `-trimpath`, and file times from the commit
  (`mod_timestamp`), so two builds of one tag give the same binaries. Archives are not promised to be
  byte-identical across builds; the checksums and the attestation pin the ones published.
- **Notes.** The release notes are the tag's section of `CHANGELOG.md`, cut out by a small script
  step; a tag with no section fails the release before anything is published.
- **Permanence.** A pushed `vX.Y.Z` tag is fetched by the Go module proxy and recorded in the checksum
  database, which never forget it. A wrong version can only be retracted (a `retract` line in a later
  `go.mod`), never replaced. Hence step 1 of "Cutting a release" and a pre-release first
  (decision 4).
- **Provenance** (decision 5): an attestation over each archive, `checksums.txt` and `format-1.json`,
  signed with the workflow's OIDC identity; verifiable with `gh attestation verify`.

## Tests

- `internal/frozen`: the trees match the manifest; the manifest matches its pinned digest; a scratch
  copy with a changed byte, an added file, a removed file, or a symbolic link pointed elsewhere each
  fails, naming the path.
- `schema`: the embedded schema's SHA-256 equals the pinned digest; the other two tests unchanged.
- `internal/docs`: the README YAML check; every Go block is an example copy or a declaration that
  matches the source; the link and anchor check; each checker's own failure cases (a stale copy, a
  renamed field, an unclassified block, a missing file, a missing anchor).
- `adapter/example_memory_test.go` and the examples of `docs/embedding.md` and `docs/openclaw.md`
  compile under `go vet`; the examples with an `// Output:` line run. The OpenClaw host example has
  no `// Output:` (it needs a gateway), so it compiles only.
- `cli`: the explore error line without the doubled prefix. `--version` (decision 8) and its
  forms for both binaries, the build-info fallback, and the main usage's new line as a listed
  exception in the golden test (as the `runs` and `status` lines are).
- The CLI golden test (decision 1) maps the recorded prefix `test/fixtures/defs/` to
  `testdata/fixtures/defs/` in each argv and in the expected output, as it maps `<root>`, and a test
  shows the mapping touches nothing else in those goldens.
- CI: the `release-config` job builds a snapshot of every platform on the pull request.
- The release itself is checked after merge, outside the PR: the first tag (decision 4) produces a
  release whose archives pass `gh attestation verify` and `sha256sum -c checksums.txt`, and whose
  binaries report the tag with `--version`.

## Success Criteria

- No TypeScript on `main`: the CI step's `git ls-files` pathspec prints nothing; CI enforces it
  (`SPEC-go-port.md`, step 7).
- README, `docs/adapter.md`, `docs/openclaw.md`, `docs/design.md`, CONTRIBUTING and CI describe the
  Go project; none of the false claims above survives; the docs tests pass.
- The release builds with goreleaser and provenance: `goreleaser check` and the snapshot pass in CI;
  `release.yml` is in place; the first tag's release verifies.
- Every frozen golden reproduces with only the listed exceptions; the trees match the manifest;
  conformance 9/9 with `-race`; every earlier test passes.
- `CONSTRAINTS.md`'s numbers hold; coverage of `internal/frozen`, `internal/docs` (tests only) and any
  changed package is recorded.
- No new runtime dependency. goreleaser, syft and the attestation action are CI tools only, pinned.
- The PR carries the test table, the regeneration record and the list of what a user loses.

## Out of Scope (Deferred)

Container images, Homebrew or Scoop formulas, Linux packages; signing binaries for macOS
notarisation; a Windows build (decision 7); a CI leg on macOS; publishing the conformance suite as its
own artefact; external link checking; the deferred features of `SPEC-go-port.md` (resource ledger,
typed primitives, event stream, cost budgets, public store reads, lifting a usage pause); host
integrations, which belong to each host.

## Decisions

Decisions 1 to 13 were the owner's; each was approved 2026-12-06 in its recommended form.

1. **Where the pipeline fixtures live.** Go tests read `test/fixtures/defs/`, and 27 CLI goldens
   record that path in their arguments and output.
   - (b) **Chosen:** move it to `testdata/fixtures/defs/` with a pure `git mv` (no file changes),
     where Go tooling ignores it, update the Go tests' paths, and have the CLI golden test map the
     recorded prefix to the new one, as it maps `<root>`. The golden bytes stay untouched; the mapping
     is one listed substitution with its own test. `test/` disappears entirely.
   - Not chosen: (a) keep `test/fixtures/defs/` in place; (c) move it and rewrite the 27 goldens.
2. **The frozen goldens and the freeze tag.**
   - (a) **Chosen:** keep `testdata/ts-golden/` and `testdata/ts-golden-src/` where they are, delete
     the generator from `main`, and tag the step-7 base commit (the last with the TypeScript tree and
     the generator) as `ts-golden-final`, annotated, pushed by the owner. The paths in the Go tests, the
     goldens' README and every earlier PR stay valid, and anyone can regenerate at the tag.
   - Not chosen: (b) no tag, the README naming the commit SHA; (c) renaming to `testdata/reference/`.
3. **Re-running the generator after the freeze.**
   - (a) **Chosen:** once, in this PR, at the base commit, with the result and Node version recorded;
     after that, the manifest and review guard the bytes. Node never runs in CI again.
   - Not chosen: (b) a manual `workflow_dispatch` job that regenerates at the freeze tag with a pinned
     Node.
4. **Whether this step cuts a release, and the first version.**
   - (a) **Chosen:** the PR adds the release machinery and proves it with CI's snapshot build;
     nothing is tagged in the PR. After merge the owner tags `v0.1.0-rc.1`, a pre-release, to run the
     real path once (publish, attest, verify, `go install …@v0.1.0-rc.1`); `v0.1.0` follows after the
     first host runs the engine live. A mistake in the first real run costs only a release-candidate
     number.
   - `v1.0.0` is not an option: the README keeps 0.x until the format and the adapter interface are
     settled.
   - Not chosen: (b) tagging `v0.1.0` right after merge; (c) no tag until a later piece of work.
5. **The provenance mechanism, and whether signing needs a secret.**
   - (a) **Chosen:** GitHub artifact attestations (`actions/attest-build-provenance`): SLSA
     provenance signed through Sigstore with the workflow's OIDC token, stored by GitHub, verified with
     `gh attestation verify`. Needs `id-token: write` and `attestations: write`, and **no secret**.
     SLSA build level 2; level 3 needs the build in a reusable workflow.
   - Not chosen: (b) the SLSA GitHub generator; (c) cosign keyless signatures of `checksums.txt` only;
     a GPG or cosign key pair, which would need a repository secret.
6. **An SBOM.**
   - (a) **Chosen:** syft writes an SPDX JSON SBOM per archive, attached to the release and listed in
     the checksums.
   - Not chosen: (b) an SBOM attestation as well; (c) no SBOM.
7. **Platforms.**
   - (a) **Chosen:** linux and darwin, amd64 and arm64. CI tests linux only; darwin is
     cross-compiled. The code paths that differ by OS (`format/openflags_unix.go`, the credential-file
     mode checks) are Unix paths both share.
   - A macOS CI leg (without PostgreSQL, so `SEKAISEN_PG_REQUIRED` unset there) would make darwin
     tested rather than built: later work, not this step.
   - Not chosen: (b) adding windows/amd64, untested; (c) linux only.
8. **`--version`.** `SPEC-cli.md` deferred it; a release and the bug-report form ask for it.
   - (a) **Chosen:** add `--version` to both binaries as above. The main usage gains one line,
     which the frozen `cli/main.json` golden does not have: a listed exception beside the `runs` and
     `status` lines.
   - Not chosen: (b) keeping it deferred.
9. **The npm package.** `package.json` is not `private`, and a placeholder `sekaisen@0.0.0` holds
   the name on npm (to be confirmed with `npm view sekaisen versions` before acting). It needs the
   owner's npm login.
   - (a) **Chosen:** `npm deprecate sekaisen "sekaisen is a Go module now: github.com/d3vn0mi/sekaisen"`.
     The name stays held, so nobody else can publish under it, and anyone who installs it is told
     where to go.
   - Not chosen: (b) leaving it; (c) unpublishing, which frees the name; (d) a pointer release.
10. **`docs/examples/openclaw-plugin/`.** A TypeScript in-gateway plugin, a mode the Go adapter
    does not have.
    - (a) **Chosen:** delete it. `docs/openclaw.md` shows the host wiring (open the store, build
      the adapter and the engine, `Reconcile`, `Run`, `Resettle` on each `Reconnected`) as a compiled
      Go example in `adapter/openclaw`. The TypeScript example stays at `ts-reference`.
    - Not chosen: (b) keeping it, pointing at `ts-reference`; (c) a runnable Go program under
      `examples/`.
11. **The CHANGELOG.** `[Unreleased]` lists features of the TypeScript build that were never
    released and are gone (`createPipelinePlugin`, gate buttons, the SQLite store, the npm exports,
    `loadDefinitionSync`).
    - (a) **Chosen:** rewrite `[Unreleased]` as what the Go 0.1.0 ships, grouped by package, and
      one line under "Removed" saying the TypeScript implementation was never released, is kept at the
      tag `ts-reference`, and naming what did not carry over. A reader of 0.1.0 sees what 0.1.0 is.
    - Not chosen: (b) keeping the TypeScript entries with a "Removed" list beside them.
12. **The merge practice CONTRIBUTING states.** It says pull requests are squash-merged; the
    history is the maintainer's branches fast-forwarded.
    - (a) **Chosen:** say both: the maintainer's branches are fast-forwarded after green CI;
      outside contributions are squash-merged, and the contributor stays the author.
    - Not chosen: (b) squash everything; (c) fast-forward or rebase everything.
13. **Protecting release tags and releases** (repository settings, the owner's alone).
    - (a) **Chosen:** a tag ruleset that lets only the owner create, move or delete `v*` and
      `ts-*` tags, and GitHub's immutable releases, so a published release's assets cannot be swapped.
      It protects the two tags the frozen record depends on.
    - Not chosen: (b) nothing.

Decided by this spec as well (the owner may still overrule): the release runs the whole CI on the
tagged commit through `workflow_call` before it builds; one archive per platform with both binaries;
the schema attached to each release; release notes from `CHANGELOG.md`; the docs and frozen-goldens
tests in `internal/`; the docs check is local links and anchors only; `docs/format.md` is not edited;
`specs/` are kept as the record.
