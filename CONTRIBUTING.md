# Contributing to sekaisen

Thank you for your interest in sekaisen. This guide covers how to report a problem, how to propose a
change to the format, and how a change gets merged.

> [!NOTE]
> sekaisen is 0.x, and stays 0.x until the format and the adapter interface are settled: expect
> changes between minor versions. Design feedback and use cases are as useful as code. Issues and
> pull requests are welcome.

Everyone who takes part follows the [Code of Conduct](CODE_OF_CONDUCT.md).

## Ground rules

- **Never paste private data.** No private prompts, briefs, transcripts, secrets, host names or
  database dumps. Reproduce every bug with a minimal definition and a simulation script. More on this
  [below](#reproduce-with-a-minimal-definition).
- **Tests come with every change.** A change without a test that would have caught its absence is not
  done.
- **The format is a contract.** A change to the pipeline format, the stage-run states or the
  transition-log shape starts as a [format change proposal](#proposing-a-format-change), not as a pull
  request.
- **The frozen goldens stay frozen.** `testdata/ts-golden/` and `testdata/ts-golden-src/` are what
  the earlier TypeScript build said, recorded once ([`testdata/README.md`](testdata/README.md)). No
  golden is edited to match the code: a Go behaviour that differs is a named exception in the test
  that compares it, with its reason. A golden changes only with the maintainer's approval, given in
  the pull request.
- **Security problems go to [SECURITY.md](SECURITY.md)**, never to an issue, a discussion or a pull
  request.

## Development set-up

**You will need:**

- Linux or macOS.
- Go 1.26 or later. `go.mod` holds `go 1.26.0` and `toolchain go1.27.4`, so with the default
  `GOTOOLCHAIN=auto` an older Go fetches 1.27.4 when needed. CI tests both Go 1.26 and 1.27.
- Docker, for the PostgreSQL tests in `store/pgstore` and the packages that use it. They start a
  PostgreSQL container through testcontainers, and skip when Docker is not running, unless
  `SEKAISEN_PG_REQUIRED=1` is set: then a missing Docker fails them, as it does in CI.
- [golangci-lint](https://golangci-lint.run/) v2, at the version CI pins (v2.15.0).
- git, and a git clone of the repository. The tests run from a clone, not from a release's source
  archive or the module cache: `internal/docs` lists the tracked files with `git ls-files`, so it
  fails outside a clone, and the module zip drops the symbolic link in the frozen test data, so
  `internal/frozen` fails from the module cache too. See [`testdata/README.md`](testdata/README.md).

The commands:

```sh
git clone https://github.com/d3vn0mi/sekaisen.git
cd sekaisen
go build ./...
go test -race ./...                      # every test, the conformance cases included
go test -race ./conformance/...          # the conformance cases alone
gofmt -l .                               # must print nothing
go vet ./...
golangci-lint run
go generate ./... && git diff --exit-code   # generated code is up to date
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...   # as CI runs it
go test ./format -run '^$' -fuzz '^FuzzLoad$' -fuzztime 30s    # as CI runs it
go test ./guard -run '^$' -fuzz '^FuzzParse$' -fuzztime 30s
```

Run the tests with `SEKAISEN_PG_REQUIRED=1` before you open a pull request, so that a missing Docker
does not pass as a skip. The tests use a recent PostgreSQL image; CI also runs the PostgreSQL store's
tests on PostgreSQL 15, the oldest supported (set `SEKAISEN_PG_IMAGE` to do the same). CI also
checks that changed lines are at least 80% covered, that `go.mod` and `go.sum` are tidy, and that
the release configuration builds; [`CONSTRAINTS.md`](CONSTRAINTS.md) is the quality bar.

The versions of golangci-lint, govulncheck, goreleaser and syft are pinned in
[`.github/workflows/`](.github/workflows/) and bumped by hand: Dependabot updates the actions and the
Go modules, not these tools.

## The conformance suite is the contract

The pipeline format is the public contract, and the conformance suite is how it is pinned.
`conformance/` holds cases, each one a pipeline definition, its briefs, a script of agent outcomes and
the expected transition log:

```text
conformance/cases/<case>/
  pipeline.yaml     the definition
  briefs/           its brief templates
  script.yaml       what each "agent" returns, visit by visit, on a virtual clock
  expected.jsonl    one transition per line, then the final status
```

The cases are written by hand from the format's rules, never recorded from the engine. A runtime in
any language is conformant if it reproduces every `expected.jsonl` from its `pipeline.yaml` and
`script.yaml`. The Go test suite runs every case (`go test ./conformance/...`).

So:

- **A change in engine behaviour** that moves an expected log is a format change. It needs a proposal,
  and the pull request shows the changed log and says why.
- **A bug fix** that makes the engine match the documented format adds a case that fails before the fix.
- **A new feature** adds the cases that show it.

## Proposing a format change

Open a [format change proposal](https://github.com/d3vn0mi/sekaisen/issues/new?template=format_change.yml)
before you write code. It covers:

1. **What changes:** a stage type, a field, the guard language, a state, the brief footer or the
   transition-log shape.
2. **Why:** the pipeline you cannot write today, with a minimal example.
3. **The YAML you would write** with the change.
4. **What it does to existing definitions.** An optional field with a default that keeps today's
   behaviour can join the current format. Anything that changes what an existing definition means is a
   new `format` number, and the old format keeps working.
5. **The conformance cases** that would pin it.

A proposal is accepted when the maintainer labels it `accepted`. Then a pull request can implement it,
with the cases, the schema, the checks and `docs/` updated together.

## Reproduce with a minimal definition

When you report a bug:

1. Write the smallest pipeline definition that shows it, using neutral roles such as `drafter`,
   `checker` and `publisher`, and host names with a `demo.` prefix.
2. Add a simulation script that drives it to the problem, and give the exact `sekaisen check` or
   `sekaisen simulate` command and its output.
3. If only a live harness shows it, describe the adapter calls and their results, with every private
   value removed.

**Never paste private data**: no real prompts or briefs, transcripts, secrets, host names, home paths
or database dumps. A store's schema holds everything its runs did.

## Commit messages

Commits follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/):

```text
<type>(<scope>): <summary>
```

- **Types:** `feat`, `fix`, `docs`, `test`, `refactor`, `perf`, `build`, `ci` and `chore`.
- **Scopes** name the package or area: `format`, `guard`, `checks`, `render`, `store`, `pgstore`,
  `engine`, `scheduler`, `simulate`, `conformance`, `completion`, `adapter`, `openclaw`, `cli`,
  `sekaisen-mcp`, `schema`, `testdata`, `docs`, `deps` or `release`, or another package or area the
  change is about.
- **Breaking changes** add `!` after the scope, and a `BREAKING CHANGE:` footer. A change is breaking
  when it alters the format, the transition-log shape, the adapter interface, the store schema without
  a migration, or the CLI.

Examples:

```text
feat(checks): report a gate whose reminder outlasts its timeout
fix(engine): refuse stage_complete from a retired token after a deadline
docs(format): explain the brief footer
```

## Pull requests

1. **Open an issue first** for anything larger than a small fix, so that no work is wasted. A format
   change needs an accepted proposal.
2. **Keep it focused:** one concern per pull request.
3. **Give it a Conventional Commit title.** It becomes the commit message when the pull request is
   squash-merged (see [below](#how-changes-are-merged)).
4. **Fill in the template:** what changed, why, and how it was tested.
5. **Keep CI green.**

**Dependencies.** The engine imports no harness and no database driver. The module's direct
dependencies, each imported only by the packages that need it:

- `go.yaml.in/yaml/v3`, the YAML parser: `format`;
- `github.com/dlclark/regexp2`, for ECMA-262 regular expressions: `format` and `internal/limits`;
- `github.com/jackc/pgx/v5`, the PostgreSQL driver: `store/pgstore`, `cli`, `cmd/sekaisen-mcp` and
  `internal/pgdsn`;
- `modernc.org/sqlite`, the pure-Go SQLite driver (no CGo): `store/sqlitestore`;
- `github.com/modelcontextprotocol/go-sdk`, the MCP SDK: `completion/mcpserver`;
- `github.com/coder/websocket`: `adapter/openclaw`;
- `github.com/testcontainers/testcontainers-go`, for the PostgreSQL tests only.

A new dependency needs a strong reason in the pull request. Harness-specific code lives in an
adapter, never in the engine.

**Out of scope.** These will not be merged, however they are framed:

- model calls or prompt handling inside the engine;
- arbitrary code in a definition: guards stay a small fixed expression language, and host behaviour
  enters only by registered name;
- free-text parsing of an agent's reply to decide an outcome;
- a completion tool that can skip a stage, resolve or cancel a gate, or write state directly;
- telemetry, update checks, or a network call by the engine. The engine makes no network call of its
  own: only the PostgreSQL store and an adapter connect, and only to what the host configures.

## How changes are merged

The maintainer reviews and merges every change. A merge to the public repository is a publication, so
nothing is merged automatically.

- **The maintainer's own branches** are fast-forwarded onto the default branch once CI is green, so
  their commits land as they were written and reviewed.
- **Pull requests from outside contributors** are **squash-merged**, and **you stay the author** of
  the resulting commit. `Co-authored-by` trailers that name the people who worked on the change are
  kept.

## Licence

sekaisen is released under the [MIT licence](LICENSE). By contributing, you agree that your
contribution is released under the same licence, and you confirm that you have the right to submit
it.
