# Spec: copy-store — V1

Solution status: proposed 2026-12-21 with the defaults the owner asked for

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
  writes the destination in one transaction: every run, stage run, transition, gate, scheduler pause
  still in force, and the definition version each run is pinned to.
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
- `--to` is opened for writing: `pgstore.Open` on `--to-schema` (default `sekaisen`), which creates the
  schema when it is missing and needs a role that may, or `sqlitestore.Open`, which creates the file.
  Either is bound to the harness the source is bound to. `--to-schema` with a `sqlite:` destination is a
  usage error.
- A password in either connection string is refused, as `runs` and `status` refuse it; neither string
  is printed.
- `--from` and `--to` naming the same store (the same `sqlite:` path, or the same connection string and
  schema) is a usage error.

On success it prints one line and exits 0:

```text
copied <n> runs, <n> stage runs, <n> transitions, <n> gates, <n> limits, <n> definitions
```

| When | Exit |
|---|---|
| Copied and checked | 0 |
| The destination holds a run | 1, `<to>: error store the destination holds runs; copy-store writes only to an empty store` |
| A store cannot be opened, read or written, or the check finds a difference | 1, `<from or to>: error store <why>`; nothing is written |
| A usage error | 2 |

`<from or to>` is the schema name or the SQLite path, as in `runs` and `status`.

The library gains `Harness() string` on `*pgstore.Store` and `*sqlitestore.Store`: the harness name the
schema or file is bound to, which `Inspect` now keeps.

## Behaviour

- **Through the contract.** The copy reads and writes with `store.Tx` alone, so it works between any
  two stores, the in-memory one included, and is tested on it.
- **What is copied.** Runs; every stage run, with its gate; every transition; the limits whose pause has
  not ended (`Limits(now)`: an ended pause does nothing); and each definition version a run is pinned
  to. A definition version no run is pinned to is not copied: the contract has no way to list
  definitions, and an engine records its current versions when it starts.
- **What the destination assigns.** A row's `Version` starts again at 1, a stage run's `InsertSeq` and a
  transition's `ID` are the destination's own. The copy keeps their order: it inserts stage runs in the
  source's `InsertSeq` order and transitions in the source's `ID` order, across the whole store, so every
  listing that breaks ties by them lists the same rows in the same order. A stage run's idempotency key
  is derived by the destination; the copy inserts the cancel action's row as one, and checks the key.
- **Insert, then the whole row.** The contract's inserts may not keep every column of a row in every
  state, so after inserting a run or a stage run the copy compares it with the source's and writes the
  whole row with `UpdateRun` or `UpdateStageRun` when they differ.
- **The check.** In the write transaction, after the last row, the copy reads the destination as it read
  the source and compares the two field by field, ignoring `Version`, `InsertSeq` and transition ids
  but not their order. Times are compared to the millisecond: SQLite keeps milliseconds, PostgreSQL
  microseconds, so a copy into SQLite drops what is finer. A difference names the row and the field and
  rolls back.
- **An empty destination.** A destination that holds any run is refused before anything is written. A
  destination an engine has started on may hold definitions and limits: `PutDefinition` leaves a stored
  version as it is and `PutLimit` keeps the later pause.
- **Values a store refuses.** A value one store keeps and the other refuses (PostgreSQL refuses NUL in a
  text column) fails the write transaction with the store's error, and nothing is written.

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
  row, a limit in force and one that has ended, every stage-run field set, and transitions of several
  runs interleaved. The destination's dump equals the source's; stage runs and transitions are in the
  source's order across the store.
- The same between a SQLite file and a PostgreSQL schema, both ways, through the stores' own
  `Inspect` and `Open`.
- A destination holding a run is refused and unchanged; one holding only definitions and limits is
  copied into.
- A failing write (a store double that fails one insert) and a failing check (a store double that
  changes a value on its way in) leave the destination empty.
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
