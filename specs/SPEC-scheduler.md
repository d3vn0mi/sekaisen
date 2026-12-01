# Spec: scheduler — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 4. Ports `src/scheduler/scheduler.ts` (the
admission rules; pauses stay the engine's, see [`SPEC-engine.md`](SPEC-engine.md#usage-limits)) and
`test/unit/scheduler/scheduler.test.ts`, and makes admission hold with several engines on one
schema.

## Objective

Agents in a harness are shared and limited ([design](../docs/design.md#the-scheduler)). The
scheduler decides which submitted agent stage run starts a turn next: at most `wip(agent)` working
stage runs per agent per session key (1 by default), never more turns in flight than the harness's
`MaxConcurrent`, higher priority first and first in, first out within a priority. Step 2 shipped the
interface with a default that admits everything; this step ships the real rules, makes them the
default, and keeps them true when several engines dispatch from one schema
([`SPEC-store-pg.md`](SPEC-store-pg.md#programs-schemas-and-harnesses)).

## Interface

The admission types move from `engine` to `scheduler`, which imports only `store` and `adapter`
from the module; `engine` imports `scheduler` and keeps aliases, so no step-2 caller changes.

```go
package scheduler // github.com/d3vn0mi/sekaisen/scheduler

type Scheduler interface{ Admit(in AdmitInput) []Verdict } // pure
type AdmitInput struct { Now time.Time; Capabilities adapter.Capabilities; Working, Holding []Slot; Candidates []Candidate }
type Slot struct { StageRun store.StageRun; Agent, SessionKey string }
type Candidate struct { Slot; Priority int }
type Verdict struct { StageRunID string; Admit bool; Reason string }
func HoldsLane(sr store.StageRun, now time.Time, caps adapter.Capabilities) bool

type Options struct {
	// WIP is the most working stage runs an agent may have on one session key, by agent name;
	// 1 for an agent not named. Each value is at least 1.
	WIP map[string]int
}
func New(o Options) (Scheduler, error) // an error names a value below 1
func Default() Scheduler               // New(Options{})

const LaneFull = "lane_full"
func WIPReason(agent string) string     // "wip:" + agent
```

`engine` keeps `type Scheduler = scheduler.Scheduler` and the same for `AdmitInput`, `Slot`,
`Candidate`, `Verdict` and `HoldsLane`; `engine.Options.Scheduler` nil means `scheduler.Default()`.
`engine.DefaultScheduler` (admit everything) is removed: an engine without a scheduler now gets the
safe rules, and a test that wants everything admitted says so with its own `Scheduler`.

## Rules

Ported from the reference as written ([Scheduling](../docs/format.md#scheduling)):

- Candidates reach `Admit` in admission order (run priority higher first, then creation, then id)
  and none is held by a pause: the engine applied pauses already. `Admit` returns one verdict per
  candidate, in their order.
- A candidate is refused, with the first reason that applies, when its agent already has
  `wip(agent)` stage runs on the same session key (`wip:<agent>`), or when the lanes taken reach
  `Capabilities.MaxConcurrent` (`lane_full`). A refused candidate does not stop later ones: another
  agent's candidate behind it is still admitted.
- Lanes taken: the distinct stage runs of `Working` and `Holding` for which `HoldsLane` is true.
  Sessions taken: the `Working` stage runs by (agent, session key). A candidate admitted earlier in
  the same call takes a lane and a session slot at once.
- Only agent stage runs take a lane or count toward the work limit.

## Several engines on one schema

Admission reads capacity and then dispatches; two engines that read at the same moment would each
see a free session and both start a turn in it. Two rules close that:

- **A reserved stage run counts.** A submitted stage run whose dispatch is recorded but whose turn
  is not (`DispatchSeq > 0`, no `AdapterRunID`) is in flight: it takes a lane and its session slot,
  like a working one, until its turn is recorded or its attempt ends. It reaches `Admit` in
  `Working`, and, when it is itself a candidate again (a resend after a failed start or a restart),
  its own slot never refuses it.
- **Admission is serialised.** The dispatch pass reads capacity, asks `Admit`, and records the
  dispatch of every admitted stage run (the first step of dispatch: the claim and the dispatch
  sequence) in **one transaction** that first takes the schema's dispatch lock,
  `Tx.LockDispatch(ctx)`. A second engine's pass waits for that transaction and then sees the
  reservations. The harness calls still happen after the commit, outside any transaction.

`Tx.LockDispatch` is added to the store interface ([`SPEC-store.md`](SPEC-store.md)): held to the
end of the transaction; the in-memory store, which serialises every transaction, treats it as a
no-op; PostgreSQL takes `pg_advisory_xact_lock` on a key derived from the schema name and
`dispatch`.

## Tests

- The intent of `scheduler.test.ts`, case for case, as table tests on `New` and `Default`: WIP per
  agent and per session key, the `WIP` option, the lane cap with working and holding rows,
  `HoldsLane` (working, abort pending, completed inside and past the turn cap), admission order and
  fairness (a refused head does not block another agent), reasons and their order.
- A reserved stage run counts toward its lane and session, and its own resend is admitted.
- `engine`: with `Default()`, two runs whose stages share an agent and a run-scoped session each
  dispatch, a project-scoped session holds the second as `wip:<agent>` until the first completes;
  `MaxConcurrent: 1` holds the second as `lane_full`. The step-2 engine tests that relied on admit-all
  pass their own admit-all scheduler.
- `store/storetest`: `LockDispatch` can be called, twice in one transaction too. `store/pgstore`: a
  second transaction's `LockDispatch` waits until the first ends.
- `store/pgstore`, several engines: two engines on one schema with `WIP` 1, a project-scoped session
  shared by every run of one agent, and `MaxConcurrent` 2: across 20 runs, at no moment does the
  harness hold two turns of that session at once or more than 2 turns in all (the fake harness
  records the high-water marks), and every run completes.
- `simulate` uses `scheduler.Default()`; conformance stays 9/9 and every golden reproduces.

## Success Criteria

- The tests above pass with `-race`; conformance 9/9; goldens unchanged.
- `scheduler` imports only `store` and `adapter` from the module; no cycle.
- `CONSTRAINTS.md` numbers hold; `scheduler` package coverage recorded.

## Out of Scope (Deferred)

A lane cap below the harness's (an engine-wide limit), per-pipeline quotas, weighted fairness
across pipelines of one priority, aging of low-priority work: none is in the reference. The event
stream and lost-race counter stay deferred (step 3).

## Decisions

- The safe rules are the default. Step 2's admit-all default existed only because the scheduler did
  not; leaving it would let a host that forgets the option run two turns in one session.
- The types move to `scheduler` rather than `scheduler` importing `engine`: the cycle the umbrella
  spec warned about (`engine` ↔ `scheduler`) is broken either way, and only this direction lets
  `engine` default to the real rules. `SPEC-go-port.md`'s package table is updated to match.
- One lock per schema for dispatch, not per agent or session: a dispatch pass is short (reads, one
  verdict per candidate, one write per admitted row), and a single lock makes the lane cap, which
  spans agents, exact.
