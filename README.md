# sekaisen

*世界線, "world line": every run follows one line through its pipeline, and the log is that line.*

sekaisen runs multi-stage work across AI agents that live in an external harness: a coding agent
such as Claude Code or Codex, an agent gateway, anything that can take a turn and call a tool. Each
pipeline is one YAML file: its stages, the outcomes each stage may end with, and where each outcome
leads. The engine dispatches a turn and returns at once; the run resumes when the agent calls
`stage_complete` with one of the declared outcomes. A stage can outlive a turn, a process or a
restart, and every step is written to an append-only transition log.

- **Durable dispatch-and-await.** Runs survive restarts: on start the engine reconciles every
  in-flight turn and retries what was lost.
- **Typed completion.** Agents finish a stage by naming a declared outcome with validated fields.
  A wrong outcome is a tool error while the turn is still alive, not a silent wrong turn.
- **Checks before a run.** Schema, references, reachability, bounded loops, required human gates and
  timing limits are checked before anything is dispatched.
- **Simulation.** Exercise every path against scripted outcomes on a virtual clock, with transition
  coverage, spending no tokens.
- **A scheduler for scarce agents.** Per-agent work limits, a global lane cap, priorities and
  fairness, and a pause when a provider's usage limit is hit.
- **A2A-aligned states.** Stage runs use the A2A task states, so exposing a pipeline as an agent is a
  mapping, not a rewrite.

**Status:** 0.x. sekaisen is a Go module: the engine, a PostgreSQL store, simulation, the
`sekaisen` command, `sekaisen serve` to run pipelines on OpenClaw without writing Go, the
`sekaisen-mcp` completion and operator server and an adapter for OpenClaw. Building it
needs Go 1.26 or later. A store whose runs outlive the process needs PostgreSQL 15 or later;
simulation and tests run on an in-memory store. It is not a distributed workflow engine. There is no
visual editor, and stages cannot run in parallel yet.

[![Licence: MIT](https://img.shields.io/badge/licence-MIT-blue.svg)](LICENSE)
[![Go: 1.26 or later](https://img.shields.io/badge/go-%3E%3D1.26-00ADD8.svg)](go.mod)
[![CI](https://github.com/d3vn0mi/sekaisen/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/d3vn0mi/sekaisen/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/d3vn0mi/sekaisen.svg)](https://pkg.go.dev/github.com/d3vn0mi/sekaisen)

[Install](#install) ·
[How it works](#how-it-works) ·
[Running pipelines with serve](#running-pipelines-with-serve) ·
[Embedding](#embedding) ·
[The command line](#the-command-line) ·
[Roadmap](#roadmap) ·
[Non-goals](#non-goals) ·
[Design](docs/design.md) ·
[Format](docs/format.md) ·
[Embedding the engine](docs/embedding.md) ·
[CLI](docs/cli.md) ·
[Serve](docs/serve.md) ·
[Store](docs/store.md) ·
[Adapters](docs/adapter.md) ·
[OpenClaw](docs/openclaw.md) ·
[Contributing](#contributing) ·
[Security](#security)

## Install

With Go 1.26 or later:

```sh
go install github.com/d3vn0mi/sekaisen/cmd/sekaisen@latest
go install github.com/d3vn0mi/sekaisen/cmd/sekaisen-mcp@latest
```

`sekaisen --version` prints the version Go recorded. `@latest` installs the highest release.
`@main` builds the default branch, and its version is a pseudo-version (`v0.0.0-<date>-<commit>`).

Or take a release archive from the repository's releases. Each release has one archive per platform
(Linux and macOS, `amd64` and `arm64`) holding both binaries, `LICENSE`, `README.md` and
`CHANGELOG.md`; an SPDX SBOM for each archive; `checksums.txt`; and the schema `format-1.json`. A
release binary's `--version` prints its tag. The archives, `checksums.txt` and `format-1.json` carry
a build provenance attestation from the release workflow. Check one with the GitHub CLI before you
use it:

```sh
gh attestation verify sekaisen_0.1.0_linux_amd64.tar.gz --repo d3vn0mi/sekaisen \
  --signer-workflow d3vn0mi/sekaisen/.github/workflows/release.yml
sha256sum --ignore-missing -c checksums.txt        # Linux
grep ' sekaisen_0.1.0_darwin_arm64.tar.gz$' checksums.txt | shasum -a 256 -c    # macOS
```

To try the commands on the pipelines in the repository:

```sh
git clone https://github.com/d3vn0mi/sekaisen
cd sekaisen
sekaisen check conformance/cases/happy/pipeline.yaml
sekaisen render conformance/cases/happy/pipeline.yaml
sekaisen simulate conformance/cases/happy/pipeline.yaml --script conformance/cases/happy/script.yaml
sekaisen simulate conformance/cases/happy/pipeline.yaml --explore
```

## How it works

A pipeline is a YAML file. This one drafts a document, has it checked, asks a person before
publishing, and sends a notice:

```yaml
format: 1
id: release-notes
title: Draft, check and publish release notes
version: 1
inputs:
  type: object
  properties: { tag: { type: string } }
  required: [tag]
defaults:
  deadline: 30m
  retry: { max: 1, on: [no_result, lost] }
start: draft
stages:
  draft:
    type: agent
    agent: drafter
    session: run
    brief: briefs/draft.md
    outcomes:
      drafted: { fields: { doc: string }, next: check }
      blocked: { fields: { reason: string }, next: failed }
  check:
    type: agent
    agent: checker
    session: run
    brief: briefs/check.md
    outcomes:
      pass: { next: review }
      fail:
        fields: { findings: string }
        next:
          - { if: "count(check.fail) < 3", to: draft }
          - { to: failed }
  review:
    type: gate
    who: operator
    prompt: "Publish the release notes for {{inputs.tag}}?"
    timeout: 24h
    outcomes:
      approve: { next: publish }
      reject: { next: failed }
  publish:
    type: agent
    agent: publisher
    session: run
    brief: briefs/publish.md
    deploys: true
    outcomes:
      published: { fields: { url: string }, next: notify }
  notify:
    type: action
    action: demo.notify
    retry: { max: 2 }
    next: done
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
```

As a state diagram (`sekaisen render` draws one like it):

```mermaid
stateDiagram-v2
    [*] --> draft
    draft --> check: drafted
    draft --> failed: blocked
    check --> review: pass
    check --> draft: fail, fewer than 3 times
    check --> failed: fail, the 3rd time
    review --> publish: approve
    review --> failed: reject
    publish --> notify: published
    notify --> done
    done --> [*]
    failed --> [*]
```

Before anything runs, `sekaisen check` proves what it can from the file alone. Every stage is
reachable, and every outcome leads somewhere. The draft and check loop is bounded by its
`count()` guard. The `publish` stage, marked `deploys: true`, can only be reached through a gate
that a person resolves. `demo.notify` is an action the host has registered by name; its own
`retry` tries a failed call twice more, since `defaults.retry` names endings an action never has.

At run time the engine:

1. **Admits** the next stage run through the scheduler, which holds it while its agent is busy, the
   lane is full or the provider is paused.
2. **Dispatches** a turn through the harness adapter, with the rendered brief and a completion token
   scoped to this attempt, and returns at once.
3. **Awaits** the agent's `stage_complete` call, or learns from the adapter that the turn ended
   without one, and classifies that ending.
4. **Advances** the run along the outcome's `next`, writing every state change to the transition log
   in the same transaction.

The agent finishes its stage with a typed call:

```text
stage_complete({ token: "…", outcome: "fail", fields: { findings: "The 2.1 heading has no date." } })
```

An outcome the stage does not declare, a missing field or a wrong type is refused while the turn is
still alive, so the agent can correct itself:

```text
unknown outcome "approved". Declared outcomes:
- pass (no fields)
- fail (fields: findings: string)
```

A token from an earlier attempt is dead: a late turn that wakes up after a retry cannot complete the
newer attempt.

### The stage-run lifecycle

A run moves through the pipeline's graph. Each attempt at a stage is a stage run, and each stage run
moves through one fixed lifecycle, using the [A2A](https://a2a-protocol.org/) task states:

| State | A2A task state | Meaning |
|---|---|---|
| `submitted` | `submitted` | Created, waiting to be dispatched or run; also between continuation turns |
| `working` | `working` | A turn is in flight, a wait is running, or a poll gate is polling |
| `input_required` | `input-required` | An operator gate, or an agent's turn, is waiting on a person |
| `completed` | `completed` | Ended with one of its declared outcomes |
| `failed` | `failed` | Ended with an engine-classified ending, or a gate timed out. A retry is a new stage run |
| `canceled` | `canceled` | Canceled with its run |
| `rejected` | `rejected` | Refused before it could run, such as a brief that cannot be rendered |

A run's own status uses the same words: `working`, `input_required`, `completed`, `failed` and
`canceled`. [docs/design.md](docs/design.md) covers the rest: the stage types, the completion
contract, retries, gates, restart reconciliation, the scheduler, simulation and the adapter
interface.

## Running pipelines with serve

A team whose agents run on an [OpenClaw](docs/openclaw.md) gateway can run pipelines without writing
Go. `sekaisen serve` runs the engine beside the gateway on a PostgreSQL schema, takes every pipeline
from a folder (`<folder>/<id>/pipeline.yaml` with its briefs), and owns a local control socket that
the operators use. A configuration, here at `~/.config/sekaisen/serve.yaml`:

```yaml
store:
  dsn: "host=/run/postgresql dbname=demo user=demo_owner"   # no password: peer or a passfile
  schema: demo
  harness: openclaw@demo
token_secret_file: /srv/demo/sekaisen/token-secret   # 32 bytes or more, mode 0600
pipelines_dir: /srv/demo/pipelines
gateway:
  url: ws://127.0.0.1:18789
  identity: /srv/demo/sekaisen/device.key
  device_token: /srv/demo/sekaisen/device.token
  bootstrap_token: /srv/demo/sekaisen/gateway.token
  agents: [planner, builder, verifier]
control:
  socket: /run/user/1000/sekaisen/control.sock
```

Then run it, and operate runs through the socket. `serve` runs pipelines of agent stages, operator
gates, waits and ends, and runs a check, an action or a poll gate's fact through a command named
in its [hooks](docs/serve.md#hooks), so the release notes pipeline [above](#how-it-works) runs under
it once its hooks are configured. Here the folder holds `release/pipeline.yaml`, a pipeline of
agent stages and an operator gate with the outcome `approved`.

```sh
sekaisen serve --config ~/.config/sekaisen/serve.yaml &
S=/run/user/1000/sekaisen/control.sock
sekaisen pipelines --control $S                            # release v1 ready …
sekaisen start release --control $S --input version=1.0    # prints the run id
sekaisen resolve <run_id> approved --control $S --note "Looks good"
kill -HUP %1                                               # read the pipelines folder again
```

The agents finish their stages through `sekaisen-mcp` in the gateway's MCP servers, and an agent
acting for an operator can hold the same commands as MCP tools with `sekaisen-mcp --operator`. A
notify command hears when a gate waits, when an agent's turn asks a question (answered with
`sekaisen answer`), when a run is handed to its supervisor and when a run ends, and a schedule starts
a pipeline at the times a cron expression names. Agents that do not live on the gateway, a script or
a CLI agent on the host, run as [command harnesses](docs/serve.md#command-harnesses): `serve` runs
their turns as a command and every other agent's through the gateway, in the same run.
[Running pipelines with `serve`](docs/serve.md) has every key, the socket's security, the MCP
entries, the notify events, the hooks and jobs, the schedules, the command harnesses, the rollout check, a
systemd unit and the separate-user set-up for production.

## Embedding

The engine is a Go library: `go get github.com/d3vn0mi/sekaisen`. A host builds it from a store, a
harness adapter, a definition source and a registry of the checks, actions and facts its pipelines
name, runs it, and starts, answers and cancels runs through it. This host runs one agent stage on
the in-memory store and plays the agent itself. It is a copy of
[`engine/example_test.go`](engine/example_test.go), which `go test` runs:

<!-- example: engine/example_test.go -->
```go
// A host in brief: one pipeline, the in-memory store, and a harness that
// stands in for the agent. The engine starts the agent's turn on a tick;
// the agent completes its stage with the token its brief carries, and the
// run ends. docs/embedding.md walks through a whole host.
package engine_test

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

const greetPipeline = `format: 1
id: greet
version: 1
start: greet
stages:
  greet:
    type: agent
    agent: greeter
    brief: briefs/greet.md
    outcomes:
      greeted: { fields: { text: string }, next: done }
  done: { type: end, status: completed }
`

// oneAgent keeps the last turn the engine started and reports every turn
// as still running; the example plays the agent.
type oneAgent struct{ last adapter.StartTurn }

func (h *oneAgent) Capabilities(context.Context) (adapter.Capabilities, error) {
	return adapter.Capabilities{TurnCap: 10 * time.Minute, MaxConcurrent: 1}, nil
}

func (h *oneAgent) OpenSession(context.Context, string, string) error { return nil }

func (h *oneAgent) StartTurn(_ context.Context, p adapter.StartTurn) (string, error) {
	h.last = p
	return "turn-" + p.IdempotencyKey, nil
}

func (h *oneAgent) ReadRunOutcome(context.Context, string) (adapter.RunOutcome, error) {
	return adapter.RunOutcome{State: adapter.StateRunning}, nil
}

func (h *oneAgent) Deliver(context.Context, string, string) error { return nil }

// onePipeline is the definition source: the version new runs start on.
type onePipeline struct{ loaded *format.Loaded }

func (s onePipeline) Current(id string) (*format.Loaded, bool) {
	return s.loaded, id == s.loaded.Def.ID
}

func Example() {
	ctx := context.Background()
	loaded, err := format.LoadBytes("pipelines/greet/pipeline.yaml", []byte(greetPipeline),
		func(string) ([]byte, error) { return []byte("Greet the reader.\n"), nil })
	if err != nil {
		log.Fatal(err)
	}
	if len(loaded.Problems) > 0 {
		log.Fatal(loaded.Problems)
	}
	agent := &oneAgent{}
	eng, err := engine.New(engine.Options{
		Store:       memstore.New(), // pgstore.Open for runs that outlive the process
		Harness:     agent,
		Definitions: onePipeline{loaded},
	})
	if err != nil {
		log.Fatal(err)
	}
	runID, err := eng.StartRun(ctx, "greet", nil, engine.StartOptions{})
	if err != nil {
		log.Fatal(err)
	}
	if err := eng.Tick(ctx); err != nil { // a host calls Run, which ticks for it
		log.Fatal(err)
	}

	// The agent reads its token from the brief and calls stage_complete.
	_, rest, _ := strings.Cut(agent.last.Message, "Your completion token is: ")
	token, _, _ := strings.Cut(rest, "\n")
	res, err := eng.Complete(ctx, engine.CompleteParams{
		Token: token, Outcome: "greeted", Fields: []byte(`{"text":"hello"}`),
	})
	if err != nil {
		log.Fatal(err)
	}
	view, err := eng.Status(ctx, runID)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(agent.last.Agent, res.OK, res.Next, view.Run.Status)
	// Output: greeter true done completed
}
```

A real host opens the PostgreSQL store with `pgstore.Open`, checks each definition with `checks.Run`
before it accepts it, settles in-flight turns with `Reconcile` and calls `Run`.
[Embedding the engine](docs/embedding.md) walks through a whole host, [the store](docs/store.md)
covers PostgreSQL's roles and upgrades, [the adapter reference](docs/adapter.md) the harness
interface and the completion contract, and [OpenClaw](docs/openclaw.md) the adapter for an OpenClaw
gateway.

## The command line

| Command | What it does |
|---|---|
| `sekaisen check <file...>` | Runs every check on pipeline definitions; exit 1 on an error |
| `sekaisen render <file>` | Prints a Mermaid state diagram |
| `sekaisen simulate <file> --script <yaml>` | Runs a scripted simulation on a virtual clock and prints the transition log and coverage |
| `sekaisen simulate <file> --explore` | Walks every path up to a bound |
| `sekaisen runs --store <dsn\|sqlite:path>` | Lists the runs a PostgreSQL schema or SQLite file holds, read only |
| `sekaisen status <run_id> --store <dsn\|sqlite:path> [--follow]` | Shows one run, read only; `--follow` prints each new transition until the run ends |
| `sekaisen copy-store --from <dsn\|sqlite:path> --to <dsn\|sqlite:path>` | Copies every run of one store into an empty one: PostgreSQL to SQLite, SQLite to PostgreSQL |
| `sekaisen serve --config <file>` | Runs the engine as a service beside an OpenClaw gateway |
| `sekaisen pipelines \| start \| cancel \| resolve \| answer \| reload --control <socket>` | Lists the pipelines of a running `serve`, starts and cancels runs, answers their gates and the questions their turns ask, and reloads the pipelines folder |
| `sekaisen-mcp --store <dsn> --schema <name> --harness <name> --owner <role> [--agent <id>]` | Serves `stage_complete` and `stage_progress` to an agent over MCP on stdio (PostgreSQL) |
| `sekaisen-mcp --store sqlite:<path> --harness <name> [--agent <id>]` | Serves `stage_complete` and `stage_progress` to an agent over MCP on stdio (SQLite, single-host; [no access boundary against the agent](#the-sqlite-store)) |
| `sekaisen-mcp --operator --control <socket> --actor <name> [--read-only]` | Serves the operator tools over `serve`'s control socket |

Of `sekaisen`'s commands, only `serve` writes to a store and dispatches turns; the others read, and
the operator commands go through `serve`. `sekaisen-mcp`'s stage tools write the completions agents
report. Neither binary takes a password on its command line: `runs` and `status` read one from
`PGPASSWORD`, a passfile or peer authentication, while `serve` and `sekaisen-mcp` with the stage
tools refuse `PGPASSWORD` too, so neither `serve`'s nor an agent's environment holds a database
secret.
[The command line](docs/cli.md) has every flag, the output and the exit codes.

### The SQLite store

The `sqlite:` forms read and write a store that `sekaisen serve` (`store.dsn: "sqlite:<path>"`) or a
host embedding `sqlitestore.Open` created. The file has no grants: under SQLite, an agent with a shell
or file-write tool has full write access to all engine state, including gates and limits. The store
refuses a file, or its `-wal` or `-shm`, that is a symbolic link, another user's or open to group or
others. `runs` and `status` also need to write in the file's directory when no other process has the
store open.

## Roadmap

| Version | Scope | Status |
|---|---|---|
| **0.1** | The format, the checks, the engine on PostgreSQL, typed completion, the scheduler, simulation, the conformance suite, the CLI, the MCP completion server, the first adapter, the pipeline-wide supervisor, `sekaisen serve` and the release workflow | **Released: 0.1.0** |
| **0.2** | The shared socket: `serve` as an operating-system user of its own, with a second socket that gives a group only the calls it lists. `sekaisen-mcp --socket`, and `runs` and `status` through a running `serve` | **Released: 0.2.0** |
| **0.3** | Cost budgets per stage and per pipeline, with a transition when a budget runs out. An XState export | Planned |
| **0.4** | Crystallization reports: decision points whose outcome never varies in the transition log, with the evidence, as candidates to turn into code | Planned |
| **0.5** | Subpipelines: a pipeline as one stage of another. Each pipeline exposed as an A2A agent with its own agent card, and an A2A adapter for remote agents | Planned |
| Later | Parallel stages (format 2), more harness adapters | Ideas |

0.2 was planned as cost budgets and an XState export. It became the shared socket instead, which a
host running `serve` apart from its agents needed first; cost budgets and the XState export moved to
0.3, and each later version moved one place.

The road to 0.1:

- [x] **Format 1.** The `agent`, `gate`, `check`, `action`, `wait` and `end` stage types, a published
      JSON Schema, a small guard language and brief templates.
- [x] **Checks.** Schema, references, graph, termination, policy and timing, run by `sekaisen check`,
      plus a hook for checks a host adds through its own registry.
- [x] **Rendering.** Mermaid state diagrams. `sekaisen render`.
- [x] **Engine and store.** PostgreSQL (`store/pgstore`) and pure-Go SQLite (`store/sqlitestore`
      via `modernc.org/sqlite`): a schema or file per program, several engines on one store,
      compare-and-set state changes, the append-only transition log (with `NOTIFY` per transition
      on PostgreSQL), deadlines and retries, and restart reconciliation, with tests that kill an
      engine at each point of a dispatch. An in-memory store (`store/memstore`) for simulation and
      tests.
- [x] **Typed completion.** `stage_complete` and `stage_progress`, and continuation turns for stages
      longer than one turn.
- [x] **Scheduler.** Per-agent work limits, a global lane cap, priority and fairness, and a pause on a
      provider's usage limit.
- [x] **Simulation.** Scripted outcomes on a virtual clock, with transition coverage, and `--explore`
      to walk every path up to a bound. `sekaisen simulate`.
- [x] **Conformance suite.** Definitions, scripts and expected transition logs, in a language-neutral
      form, run by the Go tests.
- [x] **MCP completion server.** `sekaisen-mcp` serves `stage_complete` and `stage_progress` for
      harnesses that speak MCP, from the engine's PostgreSQL schema or SQLite file.
- [x] **CLI.** `check`, `render`, `simulate`, `runs`, `status` and `--version`.
- [x] **First adapter.** OpenClaw, driven from outside the gateway over its WebSocket API:
      [`docs/openclaw.md`](docs/openclaw.md).
- [x] **Release workflow.** A tag builds archives for Linux and macOS with SBOMs and checksums, and
      attests their build provenance on GitHub Actions.
- [x] **Release candidate 0.1.0-rc.1.**
- [x] **The supervisor.** One `agent` stage per pipeline that every failure and hand-off reaches,
      `$resume` into the stage that handed off, and a hand-off budget per run:
      [`docs/format.md`](docs/format.md#the-supervisor).
- [x] **`sekaisen serve`.** The engine as a service on OpenClaw, configured by one file, with a
      control socket, the operator commands, `sekaisen-mcp --operator` and a notify command:
      [`docs/serve.md`](docs/serve.md).
- [x] **Release candidate 0.1.0-rc.2.**
- [x] **Release candidate 0.1.0-rc.3.**
- [x] **Release candidate 0.1.0-rc.4.**
- [x] **Release 0.1.0.**

The road to 0.2:

- [x] **The shared socket.** `control.shared` in `serve`'s configuration, stage completion through
      a socket, `sekaisen-mcp --socket`, and `runs` and `status` with `--control`:
      [`docs/serve.md`](docs/serve.md#the-shared-socket).
- [x] **Release 0.2.0.**

sekaisen stays at 0.x until the format and the adapter interface are settled. A change to the format
is a new `format` number, never a silent change to an old one.

## Non-goals

- **A distributed system.** Engines coordinate only through one PostgreSQL schema, or one SQLite file
  on a single host, with no cluster membership or consensus.
- **A framework.** The engine imports no harness and no database driver. The module's direct
  dependencies are a YAML parser and `regexp2` (for `format`), `pgx` (for the PostgreSQL store and
  the commands that read it), `modernc.org/sqlite` (for the pure-Go SQLite store), the MCP SDK
  (for `sekaisen-mcp`) and `coder/websocket` (for the OpenClaw adapter), each imported only by the
  packages that need it; the tests add testcontainers.
- **An agent harness.** sekaisen never calls a model and never runs a prompt itself. The harness runs
  the turn; sekaisen decides what happens next.
- **Free-text verdicts.** A stage ends with a declared outcome, never with prose the engine has to
  parse.
- **Arbitrary code in a definition.** Guards are a small fixed expression language, and host behaviour
  enters only by name, as registered checks, actions and polled facts.
- **A visual editor.** Definitions are files, reviewed like code.
- **Parallel or nested stages in 0.1.** The format reserves room for both.

## Contributing

sekaisen is at 0.x, so design feedback and use cases are as useful as code. Before you open an issue
or a pull request, read [CONTRIBUTING.md](CONTRIBUTING.md). In short:

- The format and the [conformance suite](CONTRIBUTING.md#the-conformance-suite-is-the-contract) are
  the public contract. A change to either starts as a format change proposal.
- Reproduce bugs with a minimal definition and a simulation script, and **never paste private prompts,
  transcripts or database dumps**.
- Tests come with every change.
- Commits follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/).

Everyone who takes part follows the [Code of Conduct](CODE_OF_CONDUCT.md).

## Security

The engine treats everything an agent sends as untrusted input to typed completion. A completion
token is scoped to one attempt of one stage, and only its hash is stored. Where the harness reports
the caller, it must be the agent the stage was dispatched to. The outcome must be declared and the
fields must validate. No completion tool can skip a stage, resolve a gate or write state directly:
gates are resolved only through the host's own surfaces. The database role `sekaisen-mcp` connects
as can change runs with plain SQL, so its credential stays out of the agents' reach (see
[roles and grants](docs/store.md#roles-and-grants)).

Report a vulnerability privately, as [SECURITY.md](SECURITY.md) describes, never in a public issue.

## Author

**d3vn0mi**, [github.com/d3vn0mi](https://github.com/d3vn0mi)

## Licence

[MIT](LICENSE), Copyright (c) 2026 d3vn0mi.
