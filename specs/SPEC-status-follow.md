# Spec: status --follow — V1

Solution status: implemented (proposed 2026-12-21 with the defaults the owner asked for)

Adds `--follow` to `sekaisen status`: after the run's status, the command prints each new transition
of the run as it commits, until the run ends. It works the same on a PostgreSQL schema and on a SQLite
file. Follows [the SQLite store](SPEC-store-sqlite.md), whose deferred list named live event streaming
on SQLite, and [the CLI](SPEC-cli.md), whose deferred list named `status --follow`.

## Objective

A process outside the engine can only see a run's progress by asking again. `Engine.Subscribe` gives
the events to the program that runs the engine, on any store, but nothing else. PostgreSQL sends a
`NOTIFY` per transition that nothing in the module reads, and SQLite has no notification at all. An
operator watching a run under `sekaisen serve` runs `sekaisen status` over and over.

After this step:

- `sekaisen status <run_id> --store <dsn|sqlite:path> --follow` prints the status as today, then one
  line per transition the run gains, in the format of the status's transition lines, numbered on from
  the last. It exits 0 once the run is `completed`, `failed` or `canceled` and the engine has nothing
  more to log for it.
- `--follow --json` prints JSON lines: the status object on one line, then one transition object per
  line.
- Both stores are followed by reading the run again at a fixed interval, in a read-only transaction,
  as `status` reads it today. The command never writes.

The format, the schema, the conformance suite and the goldens do not change. Output without
`--follow` is unchanged byte for byte.

## Interface

```text
usage: sekaisen status <run_id> --store <dsn|sqlite:path> [--schema <name>] [--owner <role>] [--json] [--mermaid] [--follow]
```

- `--follow` prints what `status` prints, then waits. Every second it reads the run and its
  transitions in one read-only transaction and prints each transition not printed before, oldest first.
- A text line is the status's transition line: `  <seq> <stage, or run>: <from, or -> → <to>
  <event>[ [<outcome>]] <actor>`, every value made printable. `<seq>` goes on from the number of
  transitions the status counted, one per line printed.
- With `--json`, the status object is printed on one line instead of indented, then each transition
  as one line holding the object `status --json` puts in `transitions`: `seq`, `stage`, `from`, `to`,
  `event`, `outcome`, `actor`, `at`.
- `--follow` with `--mermaid` is a usage error.

Exit status:

| When | Exit |
|---|---|
| The run is `completed`, `failed` or `canceled` with no work pending, at start or after a read | 0, after printing the transitions that read found |
| `SIGINT` or `SIGTERM` while following, before that | 130 |
| The store cannot be opened or a read fails, at start or while following | 1, with the line `status` prints for a failed read |
| The run is not in the store, at start or on a later read | 1, `run <run_id> not found` |
| A usage error | 2 |

## Behaviour

- **Which transitions are new.** The command keeps the ids it has printed and prints a transition
  whose id it has not seen. It does not follow "ids above the last one": PostgreSQL gives ids in the
  order rows are inserted, not the order transactions commit ([the PostgreSQL store](SPEC-store-pg.md)),
  so a transaction that commits late can add a transition with a lower id than one already printed.
  That transition is printed when it appears, after the higher one: lines are in the order the command
  saw them, and `seq` counts lines. On SQLite every write transaction is `BEGIN IMMEDIATE` on one
  connection, so ids are in commit order and the two rules agree.
- **The stage of a transition.** Each read lists the run's stage runs with its transitions, so a stage
  run that started after the status was printed has its stage name.
- **The end.** A run's log can grow after the run has ended: an `on_cancel` action runs after
  `run_canceled` and logs `cancel_action_completed` or `cancel_action_failed`, and a turn whose abort
  was requested gets `abort_settled` or `abort_abandoned` in a transaction of its own
  ([the format](../docs/format.md#cancellation)). So the command goes on while any stage run of the run
  is live (submitted, working or input_required) or has an abort pending (`AbortRunID` set, which the
  engine clears in the transaction that logs the abort's end). The read that finds the run ended and
  none of that pending prints its new transitions, then the command exits. Every read is one snapshot
  (`REPEATABLE READ` on PostgreSQL), so it sees the stage runs and the transitions of the same commits.
  A refusal logged for a late call on an ended run (`completion_refused`, `progress_refused`) is not
  waited for: it can come at any time, or never.
- **Interval.** One second, fixed. Each read re-reads the run's whole log: one query for the run, one
  for its stage runs, one for its transitions, the size `status` already reads.
- **Interrupted.** Once the status is printed, a signal stops the wait or the read in progress; the
  command prints nothing more and exits 130. A signal while the store opens or the status is read ends
  the command as `status` ends then, with the failed read's line, exit 1.
- **Opening.** As `status`: `pgstore.Inspect` on PostgreSQL, `sqlitestore.Inspect` on SQLite.

## Tests

- A run the store already holds ended: `--follow` prints the status and exits 0 without waiting.
- A run canceled with its cancel action submitted and an abort pending: the follower prints both
  results, in either order, then exits 0; the same when the status itself finds the run so.
- A status showing the last 20 of a longer log: nothing printed again, numbering on from the whole log.
- A run gone from the store while following: `run <run_id> not found`, exit 1.
- A writer appends transitions to a working run while the command follows (memstore through
  `Options.OpenStore`, a short interval): each prints once, in order, numbered on, and the command
  exits 0 on the transition that ends the run. Text and JSON lines.
- A transition with a lower id appearing after a higher one is printed once, after it (a store double
  whose second read returns an extra, earlier transition).
- A transition of a stage run created after the status is printed shows its stage.
- The context ending while following exits 130; a read failing while following exits 1 with the
  read-failure line.
- `--follow --mermaid` is a usage error, exit 2; output without `--follow` is unchanged (the existing
  status and golden tests).
- On SQLite: a second process's store (`sqlitestore.Open` on the same file) appends transitions and
  ends the run; the command, on `sqlitestore.Inspect`, prints them and exits 0.
- On PostgreSQL (with the other PostgreSQL tests): the same against a schema.
- The never-writes test covers `--follow`.

## Success Criteria

- The tests above pass with `-race`; every earlier test and golden unchanged; conformance unchanged.
- No new dependency. `CONSTRAINTS.md`'s numbers hold; changed-line coverage ≥ 80%.
- `docs/cli.md`, the README's command table and `CHANGELOG.md` describe `--follow`.

## Out of Scope (Deferred)

- Waking on PostgreSQL's `NOTIFY` instead of waiting out the interval. The channel is a hint and can be
  missed across a reconnect, so a follower would poll anyway; the interval is the simpler half.
- Waking on SQLite's `PRAGMA data_version` before a full read: it needs a connection the store does not
  expose. The read is small.
- `runs --follow`, following every run of a store.
- An event stream for host programs (a library call that yields transitions across processes).
- A configurable interval.

## Decisions

1. **What "live event streaming on SQLite" delivers.**
   - (a) **Chosen:** `status --follow` on both stores, by polling. In-process, `Engine.Subscribe`
     already serves every store, so the missing half is a second process watching; PostgreSQL has no
     follower either, and one that worked on SQLite alone would leave it behind.
   - Not chosen: (b) an in-process bus in `sqlitestore`: serves only the program that writes, which
     `Subscribe` already does; (c) a library event-stream API: no caller yet.
2. **Polling on PostgreSQL too.**
   - (a) **Chosen:** one rule for both stores; a missed `NOTIFY` cannot stall the follower.
   - Not chosen: (b) `LISTEN` with a poll as a fallback: a second connection and its reconnects, for
     a wake-up at most a second sooner (deferred).
3. **Which transitions are new.** The set of printed ids, not the highest id, for the PostgreSQL
   commit order above. It holds one id per transition of one run.
4. **Exit status when interrupted.** 130, so a script waiting for a run's end can tell an ended run
   (0) from a stopped wait.
