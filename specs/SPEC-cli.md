# Spec: cli — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 6. Ports `src/cli/main.ts`,
`src/cli/commands/check.ts`, `render.ts`, `simulate.ts`, `runs.ts`, `status.ts` and `readonly.ts`,
and `test/unit/cli/check.test.ts`, `simulate.test.ts`, `runs.test.ts`, `status.test.ts` and
`store-fixture.ts`. `simulate --explore` and the search behind it are specified in
[`SPEC-simulate.md`](SPEC-simulate.md#explore-build-step-6).

## Objective

`sekaisen` is the program a developer runs against pipeline files and an operator runs against a
store: `check`, `render`, `simulate` (scripted or `--explore`), `runs` and `status`. This step ships
the commands as plain functions of a `cli` package and a thin binary, `cmd/sekaisen`, on top. Each
command prints what the TypeScript CLI prints, byte for byte, on every golden pipeline, with the same
exit codes. `runs` and `status` read a PostgreSQL schema or, with `--store sqlite:<path>`, a SQLite
file ([`SPEC-store-sqlite.md`](SPEC-store-sqlite.md)), never write to either, and keep the TypeScript
output.

## Interface

```go
package cli // github.com/d3vn0mi/sekaisen/cli

// IO is where a command writes: Out for its result and --help, Err for usage errors and
// failures.
type IO struct{ Out, Err io.Writer }

// Options carry what the binary and the tests choose; the zero value is the binary's.
type Options struct {
	// OpenStore opens the store runs and status read. Nil opens PostgreSQL through
	// pgstore.Inspect (see The store). Tests pass one that returns a memstore.
	OpenStore func(ctx context.Context, s StoreFlags) (store.Store, func(), error)
}

// StoreFlags are the store flags of runs and status, as given.
type StoreFlags struct {
	DSN    string // --store
	Schema string // --schema; "sekaisen" when absent
	Owner  string // --owner; "" when absent
}

// Main runs the command argv names (argv without the program name) and returns the exit code.
func Main(ctx context.Context, argv []string, std IO, o Options) int

// The commands, each called by Main with the arguments after its name.
func Check(ctx context.Context, args []string, std IO) int
func Render(ctx context.Context, args []string, std IO) int
func Simulate(ctx context.Context, args []string, std IO) int
func Runs(ctx context.Context, args []string, std IO, o Options) int
func Status(ctx context.Context, args []string, std IO, o Options) int

// Printable is text fit for a terminal: tab, LF and CR become a space; every other C0 and C1
// control character is dropped.
func Printable(s string) string
```

`cmd/sekaisen/main.go` calls `cli.Main(ctx, os.Args[1:], cli.IO{Out: os.Stdout, Err: os.Stderr},
cli.Options{})` with `context.Background()` and exits with its code. It installs no signal handler:
Ctrl-C ends the process, as it ends the reference's.

New exported helpers outside `cli`, each used by the CLI and kept small:

- `simulate.CoverageOf(def *format.Definition, ts []store.Transition, stageOf func(store.Transition) string) Coverage`:
  the coverage `Simulate` already computes, exported for `status`.
- `engine.LoadPinned(d store.Definition) (*format.Loaded, error)`: loads a stored definition the way
  the engine loads a pinned one (same path, same brief reader, the hash and problem checks), so
  `status` draws the version the run was pinned to.
- `pgstore.Inspect(ctx, pool, Options) (*Store, error)`: a read-only open (see The store).
- `internal/pgdsn`: `HasPassword(dsn string) (bool, error)`, moved from `cmd/sekaisen-mcp`, which
  then imports it; no change in its behaviour.

## Behaviour

### Arguments

Node's `util.parseArgs` (strict, positionals allowed) is the reference; Go's `flag` package stops at
the first positional and accepts `-json`, so `cli` has its own small parser with Node's rules:

- Options may come before, between or after positionals. `--` ends the options; every argument after
  it is a positional.
- A string option takes `--name=value` or `--name value`. A next argument that starts with `-` and is
  longer than one character is not taken as the value: that is an error (write `--name=-x`). A bare
  `-` is a positional or a value.
- A boolean option refuses `--name=value`. Repeating a boolean is allowed.
- A repeated string option keeps its last value; `--status` collects every value in order.
- There are no short options: `-h` after a command is an unknown option, and `-ab` reports `-a`.
- An unknown option, a missing value, a value given to a boolean and an ambiguous value are usage
  errors.

Each command handles its arguments in this order: a parse error (exit 2); `--help` (usage on Out,
exit 0, whatever else was given); the command's value checks (below, exit 2); the positional and mode
checks (`usage: …` on Err, exit 2); then the work.

A usage error writes one line saying what is wrong, when there is one, then `usage: <command usage>`,
to Err. The first line of a parse error is Node's own wording in the reference
(`Unknown option '--nope'. To specify …`); the Go text is decided in Decisions (decision 4).

### Main

`--help` or `-h` as the first argument prints the usage below to Out, exit 0, whatever follows. No
command prints it to Err, exit 2. An unknown command prints `unknown command: <name>` and the usage to
Err, exit 2. The usage, with the store lines in the form decision 1 chose:

```text
usage: sekaisen <command> [options]

commands:
  check <file...> [--json]   verify pipeline definitions
  render <file> [--current <stage>]   print a Mermaid diagram
  simulate <file> --script <yaml> [--json]   run a scripted simulation
  simulate <file> --explore [--max-depth N] [--max-paths N] [--max-steps N] [--json]
                             explore every path up to a bound
                             (each path at most --max-steps ticks, 200 by default)
  runs --store <dsn> [--schema <name>] [--owner <role>] [--status <s>[,<s>…]]… [--limit N] [--json]
                             list runs, most recently updated first
  status <run_id> --store <dsn> [--schema <name>] [--owner <role>] [--json] [--mermaid]
                             show one run (read in a read-only transaction)

  --help                     show this text
```

Every line but the `runs` and `status` entries is the reference's.

### check

`sekaisen check <file...> [--json]`. No file is a usage error.

- Each file is loaded with `format.Load` and checked with `checks.Run`, an empty registry,
  `UnregisteredAs: diag.Warning` and no capabilities: without a host, a host name only warns.
- A file that cannot be read is one row, check `load`, severity `error`, its message the error's
  text; the other files are still checked.
- Text: one line per row, `<file>: <severity> <check>[ [<stage>]] <message>`, then
  `check: <errors> errors, <warnings> warnings`. `<file>` is the argument as given.
- `--json`: the rows as an array, each `{file, check, severity, stage?, message}` in that key order,
  `stage` left out when empty, indented as `JSON.stringify(rows, null, 2)` writes it, and a newline.
  JSON is written with `format.EncodeJSON` and indented with `json.Indent`, as the step-2 goldens are.
  The reference's order is not always this one: a `references` error with a stage (a missing brief,
  for one) has `message` before `stage`. Go keeps the one order of `diag.Finding` (decision 7).
- Exit 1 when any row is an error, else 0.

### render

`sekaisen render <file> [--current <stage>]`. Exactly one positional.

- A file that cannot be read: `<file>: error load <message>` on Err, exit 1.
- `--current` naming no stage of the definition: `<file>: error no stage named <stage>` on Err, exit
  1. The test is the definition's own stage ids; the reference's JavaScript `in` also lets
  `constructor`, `__proto__` and the other `Object.prototype` names through, which Go does not copy
  (a difference, listed in the PR).
- A file that loads with problems: decision 5.
- Otherwise `render.Mermaid(def, render.Options{Current: current})` on Out, exit 0.

### simulate

`sekaisen simulate <file> (--script <yaml> | --explore [--max-depth N] [--max-paths N] [--max-steps N]) [--json]`.

- `--max-depth` takes a whole number (`0` allowed), `--max-paths` and `--max-steps` positive ones,
  all ASCII digits. Anything else is `--max-depth takes a whole number, --max-paths and --max-steps
  positive ones`, exit 2, before the mode is looked at. A value past the range of `int` is read as
  `math.MaxInt`: the reference accepts `99999999999999999999`, and a search that large is unbounded in
  practice either way.
- The mode: `--explore` without `--script`, or `--script` without `--explore` and without any
  `--max-*` flag. Anything else, no file or an extra positional is a usage error.
- The definition: a file that cannot be read is `<file>: error load <message>`; each load problem is
  `<file>: error load <problem>`; exit 1.
- `--script`: a script that cannot be read is `<script>: error load <message>`; each script problem is
  `<script>: error script <problem>` (`ScriptError.Problems`, or the error's text); exit 1. A
  simulation error is `<file>: error simulate <message>`, exit 1. `--json` prints `Result.JSON()`
  indented, and a newline. The text report is, in order: each log line as
  `<seq> [<run_stage>] <event>[ <outcome>]: <from or -> -> <to> by <actor>`, each note as
  `note: <note>`, each problem as `problem: <problem>`, `status: <status>` with
  ` (did not reach an end)` when the run did not, `edges: <taken>/<total>`, and
  `untaken: <ids joined by ", ">` when any edge is untaken. Exit 0 when the run reached an end, else 1.
- `--explore`: output and exit codes in [`SPEC-simulate.md`](SPEC-simulate.md#explore-build-step-6),
  with defaults `--max-depth 40`, `--max-paths 2000`, `--max-steps 200`.

### The store

The reference's `runs` and `status` take `--store <path>` and open a SQLite file read-only. In Go
both read a PostgreSQL schema, or a file of the Go SQLite store given as `sqlite:<path>`
([`SPEC-store-sqlite.md`](SPEC-store-sqlite.md), which reverses the earlier "no SQLite in Go"
decision). The PostgreSQL form below is the one decisions 1 and 2 chose.

- `--store <dsn>` is a PostgreSQL connection string; it is required and must not be empty (an empty
  one would connect through the libpq environment without saying so). `--schema <name>` names the
  schema, `sekaisen` when absent, as in `pgstore.Options`. `--owner <role>` is optional.
- **Read only.** The store is opened with a new `pgstore.Inspect`. It checks what `Attach` checks
  (PostgreSQL 15 or later, UTF8, the schema exists, its version is exactly this build's, waiting for
  an `Open` that is migrating), but not the harness: a reader never dispatches. The owner: with
  `--owner`, the schema and its tables must be owned by that role, as `Attach` checks; without it, by
  a role the current user is a member of, as `Open` checks. Every transaction of the returned store
  is `REPEATABLE READ READ ONLY`: the server refuses any write, and one command's reads see one
  snapshot, as the reference's single SQLite transaction did (`READ COMMITTED` would let a run's log
  and its live stage come from different moments). The role needs `USAGE` on the schema and `SELECT`
  on its tables, nothing else.
- **Passwords.** A password inside `--store` is refused, exit 2:
  `sekaisen: --store carries a password; give it through PGPASSWORD, a passfile (PGPASSFILE) or peer
  authentication instead`, then the usage. Command lines are readable by every user of the machine
  and stay in shell history; the environment is not. `PGPASSWORD` is allowed: unlike `sekaisen-mcp`,
  this is an operator's tool, not an agent's.
- **Nothing echoes the connection string.** Where the reference prints `<path>: error store …`, Go
  prints `<schema>: error store <message>`. A string pgx cannot parse is `the connection string
  cannot be read`, never pgx's text, which can quote it.
- Connecting and `Inspect` are bounded at 30 s; the pool has one connection and is closed on return.
- A store that cannot be opened: `<schema>: error store <message>` on Err, exit 1.

### runs

`sekaisen runs --store <dsn> [--schema <name>] [--owner <role>] [--status <s>[,<s>…]]… [--limit N] [--json]`.

- No `--store` or any positional: usage error. Each `--status` value is split on `,`; a word that is
  not `working`, `input_required`, `completed`, `failed` or `canceled` (an empty one too) is
  `unknown status <word as JSON>; one of working, input_required, completed, failed, canceled`,
  exit 2. `--limit` must be ASCII digits with a value from 1 to 2^53−1 (JavaScript's safe integers):
  `--limit must be a positive integer`, exit 2. The default is 20.
- One read transaction: `ListRuns` with `Recent`, the limit, and the statuses when any.
- Text: one line per run, `<run_id> <pipeline> <status> <current_stage> <updated_at>`; nothing when
  there is none. Every value goes through `Printable` (the reference prints them raw; see
  Decisions). `--json`: an array of `{run_id, pipeline, status, current_stage, updated_at}`,
  indented, and a newline. Exit 0.

### status

`sekaisen status <run_id> --store <dsn> [--schema <name>] [--owner <role>] [--json] [--mermaid]`.

- No `--store`, no run id or a second positional: usage error.
- One read transaction reads the run, every stage run of it (`ListStageRuns` by run id, unbounded;
  the reference stops at 100,000), every transition (`Transitions` with limit 0), the live stage
  run, its gate, and the stored definition of the run's pipeline and hash. `engine.Status` is not
  used: it returns 20 transitions, and the coverage needs all of them.
- A run the store does not hold: `run <run_id> not found` on Err, exit 1.
- The definition is loaded with `engine.LoadPinned`. The coverage is `simulate.CoverageOf` over every
  transition, each named by its stage run's stage; the diagram is `render.Mermaid` with the run's
  current stage and the taken edges. A definition the store lacks, or that does not load, gives no
  coverage and no diagram.
- `--mermaid` with no diagram: `<schema>: error store the definition <hash> of run <run_id> is not in
  the store`, or `… cannot be loaded: <error>` (new: the reference stored the parsed definition, so it
  could not fail), exit 1.
- Shown transitions: the last 20, numbered by their place in the whole log (`seq` from 1).
- `--json`: keys in this order, indented, and a newline: `run_id`, `pipeline`, `def_hash`, `status`,
  `current_stage`, `created_at`, `updated_at`, `live` (`{stage, state, attempt, visit, retry_index,
  wait_reason, deadline_at}` or null), `gate` (`{prompt, outcomes, remind_at}` or null), `providers`
  (`[{stage, attempt, provider, model}]`, one per stage run that reported a runtime), `transitions`
  (`[{seq, stage, from, to, event, outcome, actor, at}]`), `edges` (`{taken, untaken}` or null), and
  `mermaid` last with `--mermaid`. Values are raw (not `Printable`). `--mermaid` alone prints the
  diagram.
- Text, every value from the store through `Printable`:

  ```text
  run: <run_id>
  pipeline: <pipeline> (<first 12 characters of the hash>)
  status: <status>
  stage: <current_stage>
  created: <iso>
  updated: <iso>

  live: <stage> <state> attempt <a> visit <v> retry <r>     (when a stage run is live)
    wait_reason: <reason or ->
    deadline: <iso or ->

  gate: <prompt or ->                                        (when the live stage run has a gate)
    outcomes: <joined by ", ", or ->
    remind_at: <iso or ->

  providers (per stage run):                                 (when any stage run reported one)
    <stage> attempt <a>: <provider or ->[ <model>]

  transitions (last <shown> of <total>):
    <seq> <stage or run>: <from or -> → <to> <event>[ [<outcome>]] <actor>

  edges: <taken>/<total>                                     (when there is a coverage)
  ```

  Sections are separated by one empty line; the annotations in brackets are not printed.
- **Go values for the reference's nulls.** A zero time is null in JSON and `-` in text. An empty
  `WaitReason`, `Outcome`, `From`, stage, provider or model is null in JSON. A nil gate `Prompt` is
  null and `-`; nil gate `Outcomes` are null in JSON and `-` in text; an empty list is `[]` and `-`.
  The reference could hold an empty-string provider, model or wait reason distinct from null; the Go
  store cannot, and no engine writes one.
- **Times** are ISO 8601 in UTC with milliseconds and `Z`, as `Date.prototype.toISOString` writes
  them: `2006-01-02T15:04:05.000Z`.
- **`Printable`** walks the string by code point as JavaScript does, with `internal/jstext`, not Go's
  `range`: store strings may hold WTF-8 lone surrogates. Tab, LF and CR become a space; U+0000–U+001F,
  U+007F–U+009F are dropped; everything else is kept. In text output a lone surrogate is written as
  U+FFFD, as Node's UTF-8 stdout writes it; bytes that are not UTF-8 or WTF-8 are written as U+FFFD
  too. JSON keeps a lone surrogate as its `\uXXXX` escape (`format.EncodeJSON`).
- Exit 0 on success.

### Output and exit

A command builds its output and writes it once, so a failure prints no half report. Exit codes are
the reference's: 0 success, 1 a finding, a failed run, a problem or a failure, 2 a usage error.
Go's default `SIGPIPE` handling applies (`sekaisen runs | head` ends quietly). Help goes to Out,
everything else that is not the result to Err.

## Tests

### Goldens

`scripts/ts-golden.mjs` gains a `cli/` section, run as today (`npm ci && npm run build && node
scripts/ts-golden.mjs`, from the repository root, against the frozen TypeScript tree). It calls
`main(argv, io)` from `dist/cli/main.js` in process, with `process.chdir` to the root and paths
relative to it, and records `{argv, code, stdout, stderr}` for each case. An absolute path of the
machine in an output (a Node file error) is replaced by `<root>`; the generator fails on any other.

| File | Cases |
|---|---|
| `cli/main.json` | No argument, `--help`, `-h`, `--help x`, an unknown command; for check, render and simulate: `--help` and each usage error of the TypeScript tests (unknown option, `--json=1`, `-x`, `-h`, a missing value, an ambiguous value, missing and extra positionals, the simulate mode and count errors) |
| `cli/check/<source>/<name>.json` | `check <file>` and `check --json <file>` for each of the 33 golden pipelines; and one case with a clean file, a broken one and `/nonexistent/p.yaml` together |
| `cli/render/<source>/<name>.json` | `render <file>`, and `--current <start stage>` for each pipeline with no load problem; `--current` with an unknown stage and with `constructor`; `/nonexistent/p.yaml` |
| `cli/simulate/<source>/<name>.json` | `simulate <file> --script <script>`, text and `--json`, for each simulation golden (9 conformance cases, 2 fixture scripts); each broken script of `ts-golden-src/scripts/`; a missing pipeline and a missing script |
| `cli/explore/<source>/<name>.json` | See [`SPEC-simulate.md`](SPEC-simulate.md#explore-build-step-6) |
| `cli/store/*.json` | The `store-fixture.ts` scenario (below): `runs` plain, `--status completed`, `--status completed --status input_required`, `--status completed,input_required`, `--status failed`, `--limit 1`, `--json`; `status` of each run, text, `--json`, `--mermaid`, `--json --mermaid`; an unknown run; and the control-character variant's `status` text and JSON |

**The store scenario.** The generator builds the `store-fixture.ts` store with the TypeScript engine:
a virtual clock at `1_700_000_000_000` ms, the fake adapter, fix-loop, a run that completes after a
drafter turn reporting `demo-provider`/`demo-model`, and, a minute later, a run held at the review
gate after three failed checks. Run and stage-run ids are replaced by the generator's
`idNormaliser`. `--store` is the SQLite path and `cli/store/` records only stdout, stderr and the exit
code; the argv is not compared. The Go test replays the same calls with the Go engine (a
`ManualClock` at the same instant, `internal/fakeharness`, its runtime report) on a memstore through
`Options.OpenStore`, normalises ids the same way and compares.

The Go golden test (`cli/golden_test.go`) runs `cli.Main` with `t.Chdir` to the repository root.
Every byte is compared except:

- the text after `<file>: error load ` and `<script>: error load ` when the file cannot be read: the
  reference prints Node's (`ENOENT: no such file or directory, open '…'`), Go prints the OS error's;
- the text after `yaml: ` (as in the format goldens);
- the first line of a parse error (decision 4);
- the key order of a `check --json` row (decision 7): those files are compared row by row as ordered JSON
  after the reference's row is rewritten to `diag.Finding`'s order, and their bytes otherwise;
- the `runs` and `status` lines of the main usage;
- the text after `invalid pattern: `, which comes from the regex engine (V8 in the reference,
  regexp2 in Go), as in the step-1 goldens;
- the `duration-overflow` pipeline: the reference loads a 400-digit duration as `Infinity` (a bug the
  port does not copy, ruled in step 1); Go reports it as a load problem, so its `check`, `check --json`
  and `render` calls exit 1, and the test pins Go's output for them instead;
- `render --current constructor`, which the reference accepts through `Object.prototype` (decision 8),
  and `render` of a file that loads with problems (decision 5): the test pins Go's output.

### Other tests

- The intent of `check.test.ts`, `simulate.test.ts`, `runs.test.ts` and `status.test.ts`, case for
  case. `runs` and `status` run on a memstore through `Options.OpenStore`. The "never writes" tests
  become: every transaction the commands open on `pgstore.Inspect`'s store is read-only.
- The parser: options among positionals (`simulate --json FILE --script X`, `status x --store s`),
  `--`, `--name=value`, a bare `-`, `-ab`, last value wins, `--status` collects, each error kind.
- `render --current constructor` and `--current __proto__` exit 1 with `no stage named`.
- `Printable`: each C0 and C1 character, tab, LF, CR, a lone surrogate in WTF-8, invalid bytes; the
  control-character case of `status.test.ts` on its text and JSON.
- `--max-paths 99999999999999999999` is accepted; `--limit 9007199254740992` is refused and
  `9007199254740991` accepted.
- **PostgreSQL** (`cli`'s own Docker test, skipped without Docker as `CONSTRAINTS.md` allows): the
  binary, built and run as a child, reads `runs` and `status` from a schema a dispatching engine
  opened, with a role that has only `USAGE` and `SELECT`, and prints what the memstore test prints.
  `Inspect`'s store: a write through it fails with SQLSTATE 25006; `Inspect` refuses a missing
  schema, an older and a newer version, a schema owned by another role than `--owner`, and without
  `--owner` one owned by a role the user is not a member of; it does not look at the harness.
  `--store` with a password exits 2 and prints no part of the string; an unreadable one prints `the
  connection string cannot be read`; no output of any case contains the connection string.
- `internal/pgdsn`: the `hasPassword` tests of `cmd/sekaisen-mcp` move with it; `sekaisen-mcp`'s own
  tests pass unchanged.

## Success Criteria

- Every golden under `testdata/ts-golden/cli/` reproduces, with only the exceptions listed above
  (`SPEC-go-port.md`, step 6).
- The tests above pass with `-race`; conformance 9/9; every earlier golden unchanged.
- `cli` imports `format`, `checks`, `diag`, `host`, `render`, `simulate`, `engine`, `store`,
  `store/pgstore` and `internal/` packages; nothing in the module imports `cli` but `cmd/sekaisen`.
- No new dependency. `CONSTRAINTS.md`'s numbers hold; coverage of `cli` and `cmd/sekaisen` recorded.
- `docs/adapter.md` and the README describe `--store <dsn>` for `runs` and `status`, and the
  `sekaisen-mcp` line there is brought up to date.

## Out of Scope (Deferred)

A `check` that loads a host's registry and capabilities (a host builds its own command from `cli`'s
functions); commands that write (start, cancel, resolve a gate); `status --follow` on `NOTIFY` (since taken up, by polling, in [status --follow](SPEC-status-follow.md));
`--version`; importing a SQLite store from the TypeScript engine; shell completion.

## Decisions

Decisions 1, 2 and 4 to 7 were the owner's; each was approved in its recommended form (owner, 2026-12-04).

1. **how `runs` and `status` reach the store.**
   - (a) **Chosen:** `--store <dsn> [--schema <name>] [--owner <role>]` through a new
     `pgstore.Inspect`: no harness, owner optional, `REPEATABLE READ READ ONLY` transactions. It
     brings forward the "read-only open" `SPEC-store-pg.md` deferred. Costs a small pgstore entry
     point and its tests.
   - (b) `--store <dsn> --schema <name> --harness <name> --owner <role>` through `Attach` unchanged,
     with `default_transaction_read_only=on` in the pool's runtime parameters. No pgstore change,
     but the operator must name a harness that reading does not need; a transaction-mode pooler can
     drop the startup parameter, so read-only is not guaranteed; and reads are `READ COMMITTED`, so
     `status` can mix two moments of a live run.
   - (c) `Open`: refused, since it creates and migrates; a status command must never upgrade a
     schema ahead of its engines.
   - Sub-choice: `--schema` defaults to `sekaisen` (recommended, as `pgstore.Options` does), or is
     required as in `sekaisen-mcp`.
2. **passwords.**
   - (a) **Chosen:** refuse a password in `--store`; allow `PGPASSWORD`, a passfile and peer
     authentication. Arguments leak to other users through the process list and to shell history;
     an operator's environment does not.
   - (b) `sekaisen-mcp`'s rule: refuse both. Safer for a machine whose agents run commands as the
     operator, but an operator without a passfile cannot use the CLI.
   - (c) Allow both, and only never echo the string. Simplest, and leaks the password through `ps`.
3. **The error prefix is the schema name** where the reference prints the store's path, because a
   connection string can carry credentials and a host name. Decided, a listed difference.
4. **the first line of a parse error.** The reference prints Node's `util.parseArgs` text,
   which depends on the Node version and has an unbalanced quote (`as in '-- "--nope"`).
   - (a) **Chosen:** Go writes its own line (`unknown option --nope`, `option --store needs a
     value`, `option --json takes no value`, `option --store needs a value; to give one that starts
     with a dash, write --store=-x`), and the goldens compare the exit code, the empty stdout and the
     `usage:` line after it, as with the `yaml: ` tail.
   - (b) Copy Node's four templates verbatim, quote included, and compare them exactly. Full parity
     until step 7 deletes the reference; after that the text is Node's mistake kept for nobody.
5. **`render` of a file that loads with problems.** The reference ignores the problems and
   prints the empty definition's diagram (`[*] --> s_`), exit 0.
   - (a) **Chosen:** print each problem as `<file>: error load <problem>` on Err, exit 1, as
     `simulate` does. A diagram of a broken file is wrong output with a success code.
   - (b) Copy the reference. Parity, at the cost of the bug.
   `SPEC-go-port.md` asks the owner before dropping a behaviour the reference shows; this is one.
6. **`error explore explore: …`.** The reference's explore error for a refused generated
   answer is prefixed twice (`<file>: error explore explore: a generated answer was refused: …`).
   - (a) **Chosen:** keep it for parity in this step; drop the inner prefix in a follow-up once
     the reference is gone.
   - (b) Drop it now and list the difference.
7. **the key order of `check --json`.** The reference builds a `references` error as
   `{check, severity, message}` and adds `stage` after, so those rows read `message, stage`; every
   other finding reads `stage, message`. `diag.Finding` writes one order (decided in step 1, whose
   goldens are compared as decoded values).
   - (a) **Chosen:** keep the one order and compare those rows as described under Goldens. No
     consumer of a JSON object should depend on its key order, and the step-1 decision stands.
   - (b) Make `diag.Finding` remember the reference's order (an unexported flag the references check
     sets) so `check --json` matches byte for byte. Exact parity for a quirk of how one object was
     built.
8. **Not copied, without asking** (JavaScript artefacts, not behaviour): `render --current` accepting
   `Object.prototype` names; and `runs` printing store values raw while `status` passes them through
   `Printable` (Go passes both; no golden changes, since no golden value holds a control character).
9. **Commands are functions of `cli`**, as `SPEC-go-port.md` decided to break the reference's
   `cli` ↔ commands cycle; `Options.OpenStore` is the one seam, so every output test runs without
   Docker.
