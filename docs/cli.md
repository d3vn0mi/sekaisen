# The command line

Two binaries come with sekaisen:

- `sekaisen` checks, draws and simulates pipeline definitions, and lists and shows the runs a
  PostgreSQL store holds; those commands never write to a store and never dispatch a turn.
  `sekaisen serve` runs the engine as a service beside an OpenClaw gateway, and the operator commands
  (`pipelines`, `start`, `cancel`, `resolve`, `answer`, `reload`) call a running `serve` through its control
  socket (see [running pipelines with `serve`](serve.md)).
- `sekaisen-mcp` serves the two completion tools to an agent over MCP on stdio, or, with
  `--operator`, the operator tools over `serve`'s control socket. It is described
  [at the end](#sekaisen-mcp).

```sh
go install github.com/d3vn0mi/sekaisen/cmd/sekaisen@latest
go install github.com/d3vn0mi/sekaisen/cmd/sekaisen-mcp@latest
```

Every command of `sekaisen` is also a Go function in package `cli` (`cli.Check`, `cli.Render`,
`cli.Simulate`, `cli.Runs`, `cli.Status`, `cli.Serve`, `cli.Pipelines`, `cli.Start`, `cli.Cancel`,
`cli.Resolve`, `cli.Reload`, and `cli.Main` for the whole command line), so a host can call one or
wrap it in its own binary.

## Usage

`sekaisen --help` (or `-h`) prints this to stdout and exits 0, whatever follows it:

```text
usage: sekaisen <command> [options]

commands:
  check <file...> [--json]   verify pipeline definitions
  render <file> [--current <stage>]   print a Mermaid diagram
  simulate <file> --script <yaml> [--json]   run a scripted simulation
  simulate <file> --explore [--max-depth N] [--max-paths N] [--max-steps N] [--json]
                             explore every path up to a bound
                             (each path at most --max-steps ticks, 200 by default)
  runs --store <dsn|sqlite:path> [--schema <name>] [--owner <role>] [--status <s>[,<s>…]]… [--limit N] [--json]
                             list runs, most recently updated first
  runs --control <socket> [--status <s>[,<s>…]]… [--limit N] [--json]
                             the same, through a running serve
  status <run_id> --store <dsn|sqlite:path> [--schema <name>] [--owner <role>] [--json] [--mermaid] [--follow [--interval <duration>]]
                             show one run (read in a read-only transaction)
  status <run_id> --control <socket> [--json] [--follow [--interval <duration>]]
                             show one run through a running serve
  copy-store --from <dsn|sqlite:path> --to <dsn|sqlite:path> [--from-schema <name>] [--from-owner <role>] [--to-schema <name>]
                             copy every run of one store into an empty one
  serve --config <file>      run the engine as a service
  pipelines --control <socket> [--json]
                             list the pipelines of a running serve
  start <pipeline> --control <socket> [--input key=value]... [--inputs-file <json>|-] [--actor <name>]
                             start a run
  cancel <run_id> --control <socket> [--reason <text>] [--actor <name>]
                             cancel a run
  resolve <run_id> <outcome> --control <socket> [--note <text>] [--actor <name>]
                             answer a run's operator gate
  answer <run_id> --text <text> --question <text> --control <socket> [--actor <name>]
                             answer the question a run's turn waits on
  reload --control <socket> [--actor <name>]
                             read the pipelines folder again

  --help                     show this text
  --version                  print the version
```

`sekaisen` with no command prints the same to stderr and exits 2. An unknown command prints
`unknown command: <name>`, then the same, to stderr, and exits 2.

## `--version`

`sekaisen --version` prints `sekaisen <version>` and exits 0, whatever follows it; it exits 1 when
it cannot write the line. A release binary reports its release tag. A binary built with `go install`
reports the module version Go recorded, which for a build from a checkout is a pseudo-version
(`v0.0.0-<date>-<commit>`). A build that records none reports `(devel)`. Only the first argument is
read as `--version`, and there is no short form.

## Arguments

Each command reads its arguments by the same rules:

- Options may come before, between or after the positional arguments. `--` ends the options: every
  argument after it is a positional one.
- An option that takes a value takes it as `--name value` or `--name=value`. A value that starts with
  a dash and is longer than one character must be written `--name=-x`. A bare `-` is an ordinary
  argument.
- A flag (`--json`, `--mermaid`, `--explore`, `--help`) takes no value. Repeating a flag is allowed.
- An option given twice keeps its last value, except `--status` and `--input`, which keep every
  value.
- There are no short options after the command: `-h` there is an unknown option, and `-ab` is
  reported as `-a`.

A usage error writes one line saying what is wrong, when there is one, then the command's own usage
line, to stderr, and exits 2. The lines are `unknown option --<name>`, `option --<name> takes no
value`, `option --<name> needs a value`, and `option --<name> needs a value; to give one that starts
with a dash, write --<name>=-x`. `<command> --help` prints the command's usage line to stdout and
exits 0, whatever else was given, unless an argument cannot be read: that is a usage error first.

## Output and exit codes

| Code | Meaning |
|---|---|
| 0 | Success |
| 1 | A finding, a run that did not reach an end, a problem, or a failure (a file or a store that cannot be read, a `serve` that cannot start, a call the control socket refused) |
| 2 | A usage error |

The result goes to stdout; usage errors and failures go to stderr. A command builds its whole output
before it writes it, so a failure never leaves half a report. A failure line names what it is about:
`<file>: error <what> <message>` for a pipeline or script file, `<schema>: error store <message>`
for the store.

## `check`

```text
usage: sekaisen check <file...> [--json]
```

Loads each file and runs every check on it: schema, references, graph, termination, policy, timing
and failure (see [the design](design.md#checks-before-a-run)). The command has no host, so a check,
action or fact the definition names is reported as a warning, not an error, and there is no harness,
so the checks that compare with a harness's capabilities are skipped. A file that cannot be read is
an error row of its own (check `load`), and the other files are still checked.

The text report is one line per finding, then a count:

```text
testdata/fixtures/defs/fix-loop/pipeline.yaml: warning references [publish] action demo.publish is not registered by the host
testdata/fixtures/defs/fix-loop/pipeline.yaml: info policy providers: fleet
check: 0 errors, 1 warnings
```

Each line is `<file>: <severity> <check>[ [<stage>]] <message>`, with `<file>` as it was given.
`--json` prints the rows as an indented JSON array instead, each
`{"file", "check", "severity", "stage", "message"}` in that order, with `stage` left out when the
finding has none. It exits 1 when any row is an error, and 0 otherwise.

## `render`

```text
usage: sekaisen render <file> [--current <stage>]
```

Prints a [Mermaid](https://mermaid.js.org/) state diagram of one definition. `--current` highlights a
stage. A file that cannot be read is `<file>: error load <message>`, each problem of a file that does
not load is `<file>: error load <problem>`, and a `--current` that names no stage of the definition is
`<file>: error no stage named <stage>`, each on stderr with exit 1: a diagram of a broken definition
would be wrong output.

## `simulate --script`

```text
usage: sekaisen simulate <file> (--script <yaml> | --explore [--max-depth N] [--max-paths N] [--max-steps N]) [--json]
```

Runs the definition against a script on a virtual clock and an in-memory store. Its turns go to a
scripted harness, so no turn reaches a real agent and no token is spent. The script says how each
turn, gate and host function answers; its format is in [the conformance
suite](../conformance/README.md#the-script). The text report is the transition log, the final status
and the edges taken:

```text
1 [run] run_created: - -> working by simulator
2 [draft] stage_submitted: - -> submitted by simulator
3 [draft] turn_started: submitted -> working by engine
4 [draft] stage_completed drafted: working -> completed by agent:drafter
...
17 [run] run_ended: working -> completed by engine
status: completed
edges: 5/9
untaken: draft.blocked, ready.not_ready, review.reject, publish.published[1]
```

- Each log line is `<seq> [<run_stage>] <event>[ <outcome>]: <from, or -> -> <to> by <actor>`.
- Then `note: <note>` for each note and `problem: <problem>` for each problem.
- Then `status: <status>`, followed by ` (did not reach an end)` when the run did not.
- Then `edges: <taken>/<declared>`, and `untaken: <edge ids>` when any edge was not taken.

`--json` prints one indented JSON object instead, with the keys `status`, `reachedEnd`, `log`,
`coverage` (`taken` and `untaken`), `problems`, `notes` and `elapsedMs`. It exits 0 when the run
reached an end stage, and 1 when it did not.

A definition that cannot be read or does not load is reported as `<file>: error load …`, a script
that cannot be read as `<script>: error load <message>`, each problem of a script as
`<script>: error script <problem>`, and a simulation that fails as `<file>: error simulate <message>`,
each with exit 1.

## `simulate --explore`

Simulates every path of the definition up to a bound instead of one scripted path. At each decision
(the outcome of a turn, of an operator gate or of a check, an action that fails, a poll, an engine
ending such as `lost` or `timeout`) the search tries each choice. It reports three kinds of problem:

| Problem | Meaning |
|---|---|
| `no_end` | The run stopped short of an end stage: it stalled, or failed outside one |
| `policy` | A stage marked `deploys: true` was entered before any operator answer |
| `step_limit` | The run would never end: it ran out of steps, or came back to a state it had left with only defaults ahead |

The bounds:

| Option | Default | Meaning |
|---|---|---|
| `--max-depth N` | 40 | The decisions a path may branch at; past them every decision takes its default. 0 is allowed |
| `--max-paths N` | 2000 | The most paths simulated before the search stops |
| `--max-steps N` | 200 | The most ticks one path runs before it counts as a `step_limit` |

Each value is ASCII digits; `--max-paths` and `--max-steps` must be positive. Anything else is
`--max-depth takes a whole number, --max-paths and --max-steps positive ones`, exit 2. A bound is
given only with `--explore`, and `--explore` never with `--script`; any other mix is a usage error.

The text report counts the paths and the problems, then prints one line per kind of problem and
stage, with how many paths showed it and the shortest of them, then the edges taken on any path:

```text
explore: 19 paths, 7 problems
problem: step_limit at a (7 paths): a:ok → b:bad → a:ok
edges: 3/3
```

A search cut short by `--max-paths` adds `explore: truncated at <paths> paths`; that alone is not a
problem. `--json` prints the result as one indented JSON object (`paths`, `truncated`, `problems`,
`coverage`). It exits 0 when there is no problem, and 1 otherwise. A search that fails is
`<file>: error explore <message>`, exit 1.

## The store flags

`runs` and `status` read a PostgreSQL schema that an engine writes (see [the store](store.md)), or,
with [`--control`](#through-a-running-serve), go through a running `serve` instead:

- `--store <dsn>` is a PostgreSQL connection string, such as `host=/run/postgresql dbname=demo`. It
  is required and must not be empty: an empty one would connect through the libpq environment without
  saying so.
- `--schema <name>` names the schema, `sekaisen` when absent. An empty one is a usage error.
- `--owner <role>` names the role that owns the schema. Give it when the reading role is not a member
  of the owner role; without it, the schema and its tables must be owned by a role the current user
  is a member of.

The schema is opened with `pgstore.Inspect`: it must exist, at exactly this build's schema version,
and every read is one `REPEATABLE READ READ ONLY` transaction, so one command's reads see one snapshot
and any write fails. The role needs only `USAGE` on the schema and `SELECT` on its tables. Connecting
and checking the schema are bounded at 30 seconds.

**No password on the command line.** A command line is readable by every user of the machine and
stays in shell history, so a `--store` that carries a password (or an `sslpassword`) is refused
before anything connects, with exit 2:

```text
sekaisen: --store carries a password; give it through PGPASSWORD, a passfile (PGPASSFILE) or peer authentication instead
```

followed by the usage line. Give the password through `PGPASSWORD`, a passfile, or use peer
authentication.

No output repeats the connection string. A store that cannot be opened or read is
`<schema>: error store <message>`, exit 1; a connection error may name the host, the user and the
database. A string that cannot be read as a connection string is
`<schema>: error store the connection string cannot be read`, exit 1, never the parser's own text,
which can quote the string.

## `runs`

```text
usage: sekaisen runs (--store <dsn|sqlite:path> [--schema <name>] [--owner <role>] | --control <socket>) [--status <s>[,<s>…]]… [--limit N] [--json]
```

Lists runs, most recently updated first, one line each:

```text
<run_id> <pipeline> <status> <current_stage> <updated_at>
```

It prints nothing when there is no run. `--status` keeps the runs with the statuses it names, given
as repeated options or joined by commas (`--status working,input_required`); a word that is not
`working`, `input_required`, `completed`, `failed` or `canceled` is
`unknown status "<word>"; one of working, input_required, completed, failed, canceled`, exit 2.
`--limit` bounds the list, 20 by default; a value that is not a whole number from 1 to 2^53−1 is
`--limit must be a positive integer`, exit 2. `--json` prints an indented JSON array of
`{"run_id", "pipeline", "status", "current_stage", "updated_at"}` instead. It exits 0.

## `status`

```text
usage: sekaisen status <run_id> (--store <dsn|sqlite:path> [--schema <name>] [--owner <role>] | --control <socket>) [--json] [--mermaid] [--follow [--interval <duration>]]
```

Shows one run: its header, the live stage run, the gate it waits at, the provider of each stage run
that reported one, the last 20 transitions numbered by their place in the whole log, and the edges of
the definition the run has taken:

```text
run: <run_id>
pipeline: <pipeline> (<first 12 characters of the definition hash>)
status: <status>
stage: <current_stage>
created: <time>
updated: <time>

live: <stage> <state> attempt <n> visit <n> retry <n>
  wait_reason: <reason, or ->
  deadline: <time, or ->
  question: <question, or ->

gate: <prompt, or ->
  outcomes: <outcomes joined by ", ", or ->
  remind_at: <time, or ->

providers (per stage run):
  <stage> attempt <n>: <provider, or ->[ <model>]

transitions (last <shown> of <total>):
  <seq> <stage, or run>: <from, or -> → <to> <event>[ [<outcome>]] <actor>

edges: <taken>/<declared>
```

The `live`, `gate` and `providers` sections are printed only when there is something to show, the
`question` line only while the live stage run's agent turn waits on a person (the last question it
asked; see [turns that wait for a person](format.md#turns-that-wait-for-a-person)), and
`edges` only when the definition the run is pinned to is in the store and loads. Times are UTC, as
`2026-01-01T09:00:00.000Z`. In this text view every value from the store is made printable: tab, line
feed and carriage return become a space and every other control character is dropped, so a value
cannot move the cursor or forge a line.

`--json` prints the same as one indented JSON object, values as stored: `run_id`, `pipeline`,
`def_hash`, `status`, `current_stage`, `created_at`, `updated_at`, `live`, `gate`, `providers`,
`transitions` and `edges`, with null for what is absent; `providers` and `transitions` are `[]` when
empty. While the live turn waits on a person, `live` has a `question` too, absent otherwise. `--mermaid` prints the diagram of the definition the run is pinned to, with the current stage
and the edges taken marked; with `--json` it adds the diagram to the object as `mermaid`.

A run the store does not hold is `run <run_id> not found`, exit 1. `--mermaid` for a run whose
definition is not in the store, or does not load, is
`<schema>: error store the definition <hash> of run <run_id> is not in the store`, or
`... cannot be loaded: <why>`, exit 1. It exits 0 otherwise.

### Following a run

`--follow` prints the status, then waits for the run to end. Every second, or every `--interval` (a
duration from `100ms` to `1h`, such as `5s`), it reads the run and its log again, in one read-only
transaction, and prints each transition it has not printed yet as one
line of the `transitions` section's format, numbered on from the status's:

```text
  <seq> <stage, or run>: <from, or -> → <to> <event>[ [<outcome>]] <actor>
```

With `--json` it prints JSON lines instead: the status object on one line, then one line per
transition holding the object `transitions` holds (`seq`, `stage`, `from`, `to`, `event`, `outcome`,
`actor`, `at`). `--follow` with `--mermaid` is a usage error,
`sekaisen: --follow cannot be used with --mermaid`, exit 2, and so are `--interval` without `--follow`
(`sekaisen: --interval needs --follow`) and an interval out of bounds or not a duration
(`sekaisen: --interval must be a duration from 100ms to 1h, such as 5s`).

It exits 0 once the run is `completed`, `failed` or `canceled` and nothing of it is pending, after the
transitions of the read that found it so. A run's log can grow after it ends: an `on_cancel` action
runs after `run_canceled`, and an aborted turn's answer (`abort_settled` or `abort_abandoned`) comes in
a transaction of its own. So `--follow` waits while a stage run of the run is still live or has an
abort the harness has not answered, and prints those transitions too. It does not wait for a refusal
of a late call (`completion_refused`, `progress_refused`), which can come at any time or never. A run
that has ended with nothing pending prints the status and exits 0 at once.

Once the status is printed, `SIGINT` or `SIGTERM` stops it with exit 130, so a script waiting for a run
can tell the two apart; a signal while the store opens or the status is read exits 1, as `status`
does. A read that fails while following ends it with the line a failed read prints, exit 1, and a run
the store no longer holds with `run <run_id> not found`, exit 1.

On PostgreSQL ids are not given in commit order, so a transition that commits late can have a lower
id than one already printed. `--follow` remembers which transitions it has printed, not the highest
id, and prints the late one when it appears: lines are in the order the command saw them, and `seq`
counts lines. On SQLite transactions commit in id order. It works the same on both stores and never
waits on PostgreSQL's `NOTIFY` channel.

### Through a running `serve`

With `--control <socket>` in place of the store flags, `runs` and `status` read through a running
`serve`'s [control socket or shared socket](serve.md#the-shared-socket), which must answer the
`read` call; they hold no database credential then. `--control` with `--store`, `--schema` or
`--owner` is `--control excludes --store, --schema and --owner`, exit 2.

- `runs` prints what it prints over a store. `--limit` is at most 200, the control API's bound:
  more is `--limit must be at most 200 with --control`, exit 2. The default, 20, is sent, so both
  forms list as many runs.
- `status` shows what the control API's view holds, which is less than a store: no `providers`
  section, no `retry` on the `live` line, no `edges` line, and the transitions without their number:

  ```text
  transitions (last <shown>):
    <stage, stage run id, or run>: <from, or -> → <to> <event>[ [<outcome>]] <actor>
  ```

  A transition's stage is named when its stage run was the live one at a read, and is otherwise the
  stage run's id. `--json` prints the API's own object, `{run, live, gate, question, transitions}`
  (see [the control socket](serve.md#the-control-socket)). `--mermaid` is
  `sekaisen: --mermaid needs --store`, exit 2: the API serves no definitions.
- `status --follow` reads the view again every `--interval` and prints each transition it has not
  printed, as a text line or, with `--json`, the API's transition object on one line. It stops when
  the run ends; work the engine logs after the end is not followed. When more transitions came
  between two reads than one view holds (20), it says so on stderr:
  `sekaisen: more transitions came between two reads than a view holds; some are not shown`.
- A run `serve` does not hold is `run <run_id> not found`, exit 1. Any other refusal prints
  `<kind>: <message>`, and a socket that cannot be reached `sekaisen: <error>`, exit 1, as the
  [operator commands](#the-operator-commands) do.

## `copy-store`

```text
usage: sekaisen copy-store --from <dsn|sqlite:path> --to <dsn|sqlite:path> [--from-schema <name>] [--from-owner <role>] [--to-schema <name>]
```

Copies everything one store holds into another: a PostgreSQL schema into a SQLite file, a SQLite file
into a PostgreSQL schema, or either into a new one of its own kind. It copies every run, every stage
run with its gate, every transition, every scheduler pause (the ended ones too, which do nothing) and
the definition version each run is pinned to. The engine records a definition version when it starts a
run on it, so in a store the engine wrote every version is pinned by a run.

- `--from` is read as `status` reads a store, in one read-only transaction: a PostgreSQL schema
  (`--from-schema`, `sekaisen` when absent, and `--from-owner`) or a `sqlite:` file.
- `--to` must hold no run and no scheduler pause. When it exists it is first read, read-only, and
  refused if it holds one, or if it cannot be read as it is (another schema version, say), before
  anything opens it for writing. It is then opened as an engine opens it: a PostgreSQL schema
  (`--to-schema`, `sekaisen` when absent), created when it is missing, so the role needs the rights to
  create it; or a `sqlite:` file, created when it is missing. It is bound to the harness the source is
  bound to.
- Everything is written in one transaction, then read back in that transaction and compared with the
  source, field by field; a difference, or any failed write, rolls the whole copy back.

On success it prints one line and exits 0:

```text
copied <n> runs, <n> stage runs, <n> transitions, <n> gates, <n> limits, <n> definitions
```

A row's version number, a stage run's insert order number and a transition's id are the destination's
own, in the source's order. Times are kept to the millisecond when the destination is SQLite, which
keeps no finer time, so runs or stage runs created within one millisecond (by a writer other than the
engine, which keeps milliseconds too) may list in another order in the copy; each row is compared
with the source row of its id.

A password in either connection string is refused, as above, naming `--from` or `--to`. `--from-schema`
or `--from-owner` with a `sqlite:` source, `--to-schema` with a `sqlite:` destination, and `--from` and
`--to` naming the same store (one file however its path is spelled, links included; one schema of one
database on one server however the connection string is spelled) are usage errors, exit 2. A
destination that holds runs or pauses is
`<to>: error store the destination holds runs or scheduler pauses; copy-store writes only to an empty store`,
exit 1, and is not changed; a store that cannot be opened, read or written is
`<from or to>: error store <why>`, exit 1, where `<from or to>` is the schema's name or the SQLite path;
when both sides are PostgreSQL schemas of one name, the name is followed by ` (--from)` or ` (--to)`.
No row is written when it exits 1. A destination that did not exist is created before the copy is
written, so a copy that fails then leaves it created, empty and bound to the source's harness: run the
copy again into it, or remove it before copying a store with another harness.

Stop every engine and `sekaisen-mcp` on the source before copying: the copy is the source as it was at
one moment. Start the engines on the destination with the same `TokenSecret`, or an agent's call for a
turn in flight is refused. The source is left as it was. [The store](store.md#moving-to-another-store)
has the steps.

## `serve`

```text
usage: sekaisen serve --config <file>
```

Runs the engine as a service beside an OpenClaw gateway, on the configuration file `--config` names,
until `SIGTERM` or `SIGINT`; `SIGHUP` reads its pipelines folder again. The configuration, the
start-up, the control socket, the notify command and the set-up under systemd are in
[running pipelines with `serve`](serve.md). It logs one line per event to stderr.

A configuration that is refused is `sekaisen: serve: the configuration is refused: <problem>;
<problem>`, and a file that cannot be decoded `sekaisen: serve: the configuration: <error>`, each exit
1; a start that fails, or a `serve` that stops on an error it cannot mend, is
`sekaisen: serve: <what>: <error>`, exit 1. It exits 0 when it was stopped by a signal, and 2 on a
usage error.

## The operator commands

```text
usage: sekaisen pipelines --control <socket> [--json]
usage: sekaisen start <pipeline> --control <socket> [--input key=value]... [--inputs-file <json>|-] [--actor <name>]
usage: sekaisen cancel <run_id> --control <socket> [--reason <text>] [--actor <name>]
usage: sekaisen resolve <run_id> <outcome> --control <socket> [--note <text>] [--actor <name>]
usage: sekaisen answer <run_id> --text <text> --question <text> --control <socket> [--actor <name>]
usage: sekaisen reload --control <socket> [--actor <name>]
```

These commands call a running `serve` through its [control socket](serve.md#the-control-socket),
named by `--control`, which every one of them requires; they hold no database credential. Whoever can
connect to the socket is an operator. `--actor` names who asks, recorded in the run's transition log
(and in `serve`'s log for a reload); it is the OS user's name when absent.

| Command | What it does | Prints |
|---|---|---|
| `pipelines` | Lists the pipelines of the pipelines folder | One line per pipeline, `<id> v<version> <state> <first 12 characters of the hash>`, then `  <severity> <check> <message>` for each finding; with `--json`, an indented JSON array of `{"id", "version", "hash", "state", "findings"}` |
| `start` | Starts a run of a ready pipeline | The run id |
| `cancel` | Cancels a run that has not ended, with `--reason` kept in the log (at most 4096 bytes) | Nothing |
| `resolve` | Answers the run's open operator gate with one of its outcomes, and `--note` (at most 64 KiB) | Nothing |
| `answer` | Answers the question the run's agent turn waits on with `--text` (not blank, at most 64 KiB). `--question` is that question as `status --json` shows it (the text view drops control characters); the answer is refused if the turn has asked something else since. Both are required | Nothing |
| `reload` | Reads the pipelines folder again; a pipeline whose new version fails its checks keeps its last good one | The pipelines, as `pipelines` prints them |

A pipeline's `version` here counts the versions `serve` has made current since it started (see
[the pipelines folder](serve.md#the-pipelines-folder)); it is not the file's `version:` field.

`start` takes its inputs from `--input key=value`, repeated, each value a string, split at the first
`=`; or from `--inputs-file`, a JSON file sent as it is, or standard input with `--inputs-file -`, so
an operator running the command as `serve`'s user need not make a file that user can read. Both
together are a usage error, and so is an `--input` without `=` or with an empty key. A file that
cannot be read or is not JSON is a `sekaisen: ` line naming the file (`standard input` for `-`),
exit 1. The inputs must validate against the pipeline's input schema.

A call the control API refuses prints `<kind>: <message>` to stderr, the kind being `invalid`,
`unknown_run`, `run_ended`, `gate`, `turn`, `refused` or `forbidden` (see [the control
socket](serve.md#the-control-socket)), and exits 1; a socket that cannot be reached is
`sekaisen: <error>`, exit 1. In the text output every value from the socket is made printable, as
`status` does. Each command exits 0 on success and 2 on a usage error, including a missing
`--control` or a wrong number of arguments.

## `sekaisen-mcp`

```text
usage: sekaisen-mcp --store <dsn> --schema <name> --harness <name> --owner <role> [--agent <id>]
       sekaisen-mcp --store sqlite:<path> --harness <name> [--agent <id>]
       sekaisen-mcp --operator --control <socket> --actor <name> [--read-only]
       sekaisen-mcp --socket <path> --agent <id>
```

The first two forms serve the stage tools from a store, the third [the operator
tools](#the-operator-mode), the fourth the stage tools [through a socket](#the-socket-mode).

Serves `stage_complete` and `stage_progress` to an agent over MCP on stdin and stdout, from a
completion-only engine on the schema a dispatching engine owns (see [the adapter
reference](adapter.md#completion-only-mode-and-the-mcp-server)). It holds no token secret and no
definitions: a completion is checked by its token's hash, against the definition pinned in the store.

| Flag | Meaning |
|---|---|
| `--store <dsn>` | The PostgreSQL connection string, without a password. Required |
| `--schema <name>` | The schema the dispatching engine opened. Required; there is no default |
| `--harness <name>` | The harness instance the schema is bound to. Required |
| `--owner <role>` | The role that owns the schema and its tables. Required |
| `--agent <id>` | The agent this connection belongs to: a completion for another agent's stage is refused. Without it, any agent that holds the token may complete |

Its flags are read by Go's `flag` package, so `-store` works as `--store` does, and a flag must come
before any other argument; an extra argument is a usage error. `--help` prints the usage line to
stderr and exits 0. `sekaisen-mcp --version` prints `sekaisen-mcp <version>` and exits 0, whatever
follows it and without the flags above; it exits 1 when it cannot write the line.

It attaches to the schema with `pgstore.Attach`: it never creates or migrates it, and refuses one at
another version than its own. Its role needs `USAGE` on the schema, `SELECT` on its tables, and
`INSERT` and `UPDATE` on `stage_runs`, `runs` and `transitions`. Its tools act only on the stage
whose live token the caller presents, and hold a caller to its own stage only with `--agent`: without
it, any agent that holds a stage's token can complete that stage or report progress on it. The role
itself can insert and update rows of `runs`, `stage_runs` and `transitions` with plain SQL, and so
move or end any run of the schema; keep its credential out of the agents' reach (see [roles and
grants](store.md#roles-and-grants)).

**No password at all.** An agent's process must not hold a database secret in its arguments or its
environment. A `--store` that carries a password, or a `PGPASSWORD` that is set and not empty, is
refused with exit 2:

```text
sekaisen-mcp: --store carries a password; give the credentials through peer authentication or a passfile (PGPASSFILE) instead
sekaisen-mcp: PGPASSWORD is set; an agent's environment must not hold the database password: give the credentials through peer authentication or a passfile (PGPASSFILE) instead
```

| Code | When |
|---|---|
| 0 | Its input ended or its output closed, or it was stopped with `SIGINT` or `SIGTERM`; also `--help` and `--version` |
| 1 | The store cannot be opened (`sekaisen-mcp: cannot open the store: <error>`), serving failed, or `--version` could not write its line. A `--store` the password check reads but the connection pool refuses, such as one with `pool_max_conns=abc`, is reported here too, as `the connection string cannot be read` |
| 2 | A bad or missing flag, an extra argument, a `--store` that cannot be read as a connection string at all, a password in `--store`, or a `PGPASSWORD` |

### The operator mode

With `--operator`, `sekaisen-mcp` serves the operator tools over a running `serve`'s control socket
instead of the stage tools: `pipeline_list`, `pipeline_status`, `pipeline_start`, `pipeline_cancel`,
`gate_resolve`, `turn_answer` and `pipeline_reload` (see [the MCP entries](serve.md#mcp-entries-for-an-openclaw-gateway)).
It holds no database credential: its power is the socket's, so it works only as a user that can
connect to the socket.

| Flag | Meaning |
|---|---|
| `--operator` | Serve the operator tools. It excludes `--store`, `--schema`, `--harness`, `--owner` and `--agent` |
| `--control <socket>` | The control socket of a running `serve`. Required |
| `--actor <name>` | The name every change is recorded under. Required and not blank; no tool takes an actor |
| `--read-only` | Serve only `pipeline_list` and `pipeline_status` |

`--control`, `--actor` and `--read-only` without `--operator`, `--operator` with a store flag, or
`--operator` without `--control` or `--actor`, is a usage error, exit 2. `PGPASSWORD` is not checked
in this mode, which opens no database. The socket is dialled for each call, so a restart of `serve`
needs no restart of `sekaisen-mcp`.

### The socket mode

With `--socket <path>`, `sekaisen-mcp` serves `stage_complete` and `stage_progress` through a
running `serve`'s socket, as a rule its [shared socket](serve.md#the-shared-socket), which must
answer the `complete` and `progress` calls. It holds no database credential and no token secret: a
completion is checked by `serve`'s engine, by its token, as with `--store`.

| Flag | Meaning |
|---|---|
| `--socket <path>` | The socket of a running `serve`. It excludes `--store`, `--schema`, `--harness`, `--owner`, `--operator`, `--control`, `--actor` and `--read-only` |
| `--agent <id>` | The agent this connection belongs to. Required and not blank: the shared socket refuses a completion that names no agent |

A missing or blank `--agent`, an empty `--socket`, an excluded flag or an extra argument is a usage
error, exit 2. A refusal reads as it does with `--store`: a wrong token, another agent's stage or an
undeclared outcome is the engine's own words. A socket that does not answer is the tool error
`the pipeline engine failed: serve gave no usable answer on <path> (<error>); calling again with the
same token is safe`: the engine takes a repeated completion or note with the same token as the first. The
socket is dialled for each call, so a restart of `serve` needs no restart of `sekaisen-mcp`.
`PGPASSWORD` is not checked in this mode, which opens no database.
