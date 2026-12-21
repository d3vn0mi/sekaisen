# Spec: copy-store — V1

Solution status: implemented (proposed 2026-12-21 with the defaults the owner asked for)

Adds `sekaisen copy-store`, which copies everything one store holds into another: PostgreSQL to SQLite,
SQLite to PostgreSQL, or either to its own kind (a new schema, a new file). Follows
[the SQLite store](SPEC-store-sqlite.md), whose deferred list named a PostgreSQL ↔ SQLite data
migration tool.

## Objective

A team that starts on one SQLite file and outgrows it, or one that moves a small deployment off its
PostgreSQL server, has no way to carry its runs across: the two stores share a contract
([the store](SPEC-store.md)) but no file format, and nothing reads one to write the other.

After this step:

- `sekaisen copy-store --from <store> --to <store>` reads the source in one read-only transaction and
  writes the destination in one transaction: every run, stage run, transition, gate and scheduler pause,
  and the definition version each run is pinned to.
- Before it commits, it reads the destination back in the same transaction and compares it with what it
  read; any difference rolls the whole copy back.
- An engine started on the destination, with the source's token secret, carries on every run where it
  stood.

The format, the store contract, the schema, the conformance suite and the goldens do not change.

## Interface

```text
usage: sekaisen copy-store --from <dsn|sqlite:path> --to <dsn|sqlite:path> [--from-schema <name>] [--from-owner <role>] [--to-schema <name>]
```

- `--from` is read as `status` reads a store: `pgstore.Inspect` (with `--from-schema`, default
  `sekaisen`, and `--from-owner`) or `sqlitestore.Inspect`. `--from-schema` and `--from-owner` with a
  `sqlite:` source are a usage error.
- `--to`, when it exists, is first read with `Inspect`, which changes nothing: one that holds a run or a
  limit, or that `Inspect` refuses (another schema version, say), is refused before anything opens it for
  writing. Then it is opened for writing: `pgstore.Open` on `--to-schema` (default `sekaisen`), which
  creates the schema when it is missing and needs a role that may, or `sqlitestore.Open`, which creates
  the file. Either is bound to the harness the source is bound to. `--to-schema` with a `sqlite:`
  destination is a usage error.
- A password in either connection string is refused, as `runs` and `status` refuse it, naming the flag;
  neither string is printed.
- `--from` and `--to` naming the same store is a usage error: one SQLite file however its paths are
  spelled (`os.SameFile`, so through links too), or one schema of one database on one server however
  the connection strings are spelled (host, port and database as `pgconn.ParseConfig` reads them).

On success it prints one line and exits 0:

```text
copied <n> runs, <n> stage runs, <n> transitions, <n> gates, <n> limits, <n> definitions
```

| When | Exit |
|---|---|
| Copied and checked | 0 |
| The destination holds a run or a limit | 1, `<to>: error store the destination holds runs or scheduler pauses; copy-store writes only to an empty store`; it is not changed |
| A store cannot be opened, read or written, or the check finds a difference | 1, `<from or to>: error store <why>`; no row is written |
| A usage error | 2 |

`<from or to>` is the schema name or the SQLite path, as in `runs` and `status`.

The library gains `Harness() string` on `*pgstore.Store` and `*sqlitestore.Store`: the harness name the
schema or file is bound to, which `Inspect` now keeps; and `ErrNotCreated` in both packages, which the
errors of `Attach` and `Inspect` on a schema or file that does not exist or holds no sekaisen tables
match by `errors.Is`, their words unchanged.

## Behaviour

- **Through the contract.** The copy reads and writes with `store.Tx` alone, so it works between any
  two stores, the in-memory one included, and is tested on it.
- **What is copied.** Runs; every stage run, with its gate; every transition; every limit, the ended
  ones too (an ended pause does nothing, and reading them all keeps the copying machine's clock out of
  it); and each definition version a run is pinned to. The engine records a definition version when it
  starts a run on it, so every version in a store the engine wrote is pinned by a run; one a host wrote
  through the library and never ran is not copied, since the contract has no way to list definitions.
- **What the destination assigns.** A row's `Version` starts again at 1, a stage run's `InsertSeq` and a
  transition's `ID` are the destination's own. The copy keeps their order: it inserts stage runs in the
  source's `InsertSeq` order and transitions in the source's `ID` order, across the whole store, so every
  listing that breaks ties by them lists the same rows in the same order. A stage run's idempotency key
  is derived by the destination; the copy inserts the cancel action's row as one, and checks the key.
- **Whole rows at insert.** `InsertRun` and `InsertStageRun` keep every column of the row they are
  given in all three stores, so the copy inserts each row once; the check below reads them back.
- **The check.** In the write transaction, after the last row, the copy reads the destination as it read
  the source and compares the two field by field, ignoring `Version`, `InsertSeq` and transition ids
  but not their order: stage runs are compared in their listing order and in `InsertSeq` order, and
  transitions in `ID` order. Times are compared to the millisecond: the engine writes milliseconds,
  SQLite keeps milliseconds and PostgreSQL microseconds, so a copy into SQLite drops what is finer. A
  difference names the row and the field and rolls back.
- **An empty destination.** A destination that holds a run or a limit is refused, by `Inspect` before it
  is opened for writing and again in the write transaction. One that holds only definitions is copied
  into: `PutDefinition` leaves a stored version as it is.
- **What a failed copy leaves.** No row. A destination that did not exist is created by `Open` before the
  write transaction, so a copy that fails after that leaves the schema or file created, empty and bound to
  the source's harness: a copy from the same source can be run again into it; to copy from a store with
  another harness, remove it first.
- **Values a store refuses.** A value one store keeps and the other refuses (PostgreSQL refuses NUL in a
  text column) fails the write transaction with the store's error, and no row is written.

### Operating it

- **Stop the engines first.** The copy is a snapshot of the source at one moment; anything an engine
  writes to it afterwards is not in the destination. Stop every engine and `sekaisen-mcp` on the source,
  copy, then start them on the destination.
- **The token secret.** A stage run keeps the hash of its completion token, which the engine made with
  its `TokenSecret`. Start the destination's engine with the same secret, or an agent's call in flight
  is refused.
- **The harness.** The destination is bound to the source's harness. A turn in flight is the harness's;
  the engine on the destination reads it from the same harness.
- **The source is left as it was.** Nothing is deleted from it.

## Tests

- The copy, memstore to memstore, of a store holding the CLI's fixture runs and every kind of row: an
  ended run, one at an operator gate, one at a poll gate, a cancel action, a pending abort, a reserved
  row, a limit in force and one that has ended (both copied), every stage-run field set, and transitions of several
  runs interleaved. The destination's dump equals the source's; stage runs and transitions are in the
  source's order across the store.
- The same between a SQLite file and a PostgreSQL schema, both ways, through the stores' own
  `Inspect` and `Open`.
- A destination holding a run or a limit is refused and unchanged; one holding only a definition is
  copied into. An existing SQLite destination holding runs and bound to another harness is refused as
  not empty, its file unchanged byte for byte: it is read before `Open` could touch it.
- The check names a difference in a time, a pointer, bytes, a map and the insert order, and lets pass
  only the store's numbering, a time finer than a millisecond and an empty value against a nil one.
- The same store through a linked folder, or through a connection string spelled another way, is a usage
  error.
- `ErrNotCreated` from `Attach` and `Inspect` on a missing file or schema and on one without tables.
- A failing write (a store double that fails one insert), a failing check (a store double that changes
  a value on its way in) and a destination that keys a stage run differently leave it empty.
- An engine opened on the copy ticks a working run of it to its end.
- The CLI: usage errors, a password refused on either side, the same store on both sides, the success
  line, and a SQLite to SQLite copy end to end.
- `Harness()` on a store opened with `Open`, `Attach` and `Inspect`.

## Success Criteria

- The tests above pass with `-race`; every earlier test and golden unchanged; conformance unchanged.
- No new dependency. `CONSTRAINTS.md`'s numbers hold; changed-line coverage ≥ 80%.
- `docs/cli.md`, `docs/store.md`, the README's command table and `CHANGELOG.md` describe `copy-store`.

## Out of Scope (Deferred)

- Copying into a store that already holds runs (a merge).
- Copying a part of a store (some pipelines, some runs).
- Definition versions no run is pinned to.
- Importing a SQLite file written by the TypeScript engine (its schema differs; still deferred in
  [the SQLite store](SPEC-store-sqlite.md)).
- An exported library call for hosts; the copy lives in `internal/` until a host needs it.
- A copy that streams a store too large for memory: the copy holds the source's rows while it writes.

## Decisions

1. **Through `store.Tx`, not SQL.**
   - (a) **Chosen:** one copy over the contract: every direction, testable on the in-memory store, and
     it cannot drift from what the stores hold, since the check reads back through the same contract.
   - Not chosen: (b) a SQL dump of one schema replayed into the other: two dialects, four directions,
     and a second description of every column to keep in step.
2. **One read transaction and one write transaction.** A consistent snapshot on both stores (`REPEATABLE
   READ` on PostgreSQL, a WAL snapshot on SQLite), and a destination that is either the whole copy or
   untouched. The cost is memory for the source's rows.
3. **The check before commit.** The copy compares the destination with the source in the write
   transaction, so a store that drops or changes a value fails the copy instead of corrupting a run.
4. **The destination's harness is the source's.** Read with a new `Harness()` accessor rather than a
   flag, so a copy cannot bind runs to a harness that does not know their turns.
5. **A command name that is not "migrate".** The docs use "migrate" for `Open` bringing a schema up to
   date; `copy-store` says what it does.
