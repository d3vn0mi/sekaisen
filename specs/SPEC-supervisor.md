# Spec: supervisor — V1

Solution status: mandatory (approved by the owner on 2026-12-09)

Adds a pipeline-wide exception handler to format 1: one stage that a definition names as its
`supervisor`, which the engine enters when a stage fails and its own definition says nothing more
specific, or when an outcome hands off to it. The supervisor decides what happens next, among the
moves its own outcomes declare, and can send the run back to the stage that handed off.

Format 1 has so far shipped only in `v0.1.0-rc.1`, a pre-release. The supervisor is added to format 1
itself, before `v0.1.0`, not as a format 2 (decision 1). Every definition that is valid today stays
valid and behaves the same: the new behaviour applies only to a definition that declares a
`supervisor`.

## Objective

Today a stage that runs out of retries goes to its `on_exhausted` stage or, without one, to the
first `failed` end, and the run is over. A pipeline that wants a second opinion before giving up has
to write one handler stage per guarded stage, because an edge names a fixed stage and nothing can say
"go back to the stage that failed". A long pipeline with many agent stages ends up with as many
handler stages and edges as it has stages.

With this change a pipeline names one supervisor stage, usually an agent whose role is to look at a
failure and choose: retry the stage, send the run back to an earlier stage, cancel, or ask a human.
The supervisor needs no knowledge of the work inside each stage: the engine hands it the failing
stage, the reason, the outcome and its fields, and the attempt history.

Users: authors of pipeline definitions, and hosts that run an agent as the supervisor.

## Interface

### The definition

```yaml
format: 1
id: deliver
supervisor: operate          # new, optional: an agent stage of this definition
start: build
stages:
  build:
    type: agent
    agent: builder
    brief: briefs/build.md
    outcomes:
      built:   { next: test }
      blocked: { next: $supervisor }      # an outcome may hand off explicitly
    # no on_exhausted: when retries run out, the run goes to the supervisor
  test:
    type: agent
    agent: verifier
    brief: briefs/test.md
    outcomes:
      pass: { next: done }
      fail:
        branches:
          - { if: "count(test.fail) < 3", to: build }
          - { to: $supervisor }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      retry:
        fields: { note: string }
        branches:
          - { if: "count(operate.retry) < 3", to: $resume }
          - { to: ask }
      rewind:   { fields: { note: string }, next: build }
      cancel:   { next: canceled }
      escalate: { next: ask }
  ask:
    type: gate
    who: operator
    prompt: "{{handoff.stage}} needs a decision: {{operate.note}}"
    timeout: 24h
    outcomes:
      retry:   { next: $resume }
      abandon: { next: failed }
  done:     { type: end, status: completed }
  canceled: { type: end, status: canceled }
  failed:   { type: end, status: failed }
```

### New names

| Name | Kind | Meaning |
|---|---|---|
| `supervisor` | top-level key, optional | The id of an `agent` stage of the definition, or `{ stage: <id>, max: <n> }`. `max` (default 5, at least 1) bounds the hand-offs per run |
| `$supervisor` | target | The supervisor stage. Valid wherever a target is: an outcome's `next`, a branch's `to`, `on_exhausted`, a gate's `on_timeout.next`, an action's or wait's `next` |
| `$resume` | target | The stage that handed off most recently. Valid only on an outcome of the supervisor stage, or of a stage reachable from the supervisor without passing through another stage that hands off (so a gate the supervisor escalates to can resume too) |
| `handoff` | reserved stage id, in a definition that declares `supervisor`, and placeholder namespace | `{{handoff.stage}}`, `{{handoff.ending}}`, `{{handoff.outcome}}`, `{{handoff.reason}}`, `{{handoff.attempts}}`, `{{handoff.fields}}` in any brief or prompt |

A target that starts with `$` is one of these two; any other `$name` is a schema problem. The stage
id pattern `^[a-z][a-z0-9_-]{0,63}$` already keeps `$` out of stage ids. In a definition that declares
`supervisor`, `handoff` joins the reserved stage ids (`run`, `stage`, `inputs`) in
[the reserved names](../docs/format.md#reserved-names). A definition without one may still name a stage
`handoff`, as before, so it keeps its hash and a run pinned to it still loads; there the `handoff.*`
placeholders read that stage's fields.

### Schema

`schema/format-1.json` gains the optional top-level property `supervisor` (an identifier) and
documents the two targets in the target string's description. The target strings stay
`string, minLength 1` in the schema; the references check validates them. The schema's SHA-256 in
the schema test changes deliberately.

## Behaviour

### Where the supervisor is entered

With a `supervisor` declared:

1. **Default failure target.** Every stage that can fail (agent, check, action, wait with `until`)
   and names no `on_exhausted` goes to the supervisor where it would have gone to the first `failed`
   end. A stage's own `on_exhausted` still wins. The supervisor stage itself is the exception: it
   keeps the old rule, so its failure goes to its own `on_exhausted` or the first `failed` end, never
   to itself.
2. **Explicit hand-off.** Any target may be `$supervisor`.
3. **Gates are unchanged.** A gate without `on_timeout.next` keeps reminding, as now. A gate times
   out to the supervisor only when it says `on_timeout: { next: $supervisor }` (decision 3).

A definition without `supervisor` that uses `$supervisor` or `$resume` is a references problem.

### The hand-off

When the run enters the supervisor from stage S, the engine records the hand-off in the transition
that enters the supervisor, in its `detail`: `handoff: { stage: S, stage_run: <id>, ending: <ending
or null>, outcome: <outcome or null> }`. The supervisor's brief renders the `handoff.*` placeholders
from that record and from S's stage runs:

| Placeholder | Value |
|---|---|
| `handoff.stage` | S's id |
| `handoff.ending` | the ending of S's last attempt (`exhausted` cases: `timeout`, `lost`, `no_result`, `turn_error`, …), empty for an outcome |
| `handoff.outcome` | the outcome S reported, empty for an exhaustion |
| `handoff.reason` | the outcome's `reason` field if it has one, else the attempt's error text, else empty |
| `handoff.attempts` | one line per attempt of S's current visit: attempt number, ending or outcome, time |
| `handoff.fields` | S's reported fields as JSON, `{}` when none |

Rendering follows the brief rules: an unset value renders as `(unset: handoff.<name>)`, and text
from an agent is data, not template.

### `$resume`

`$resume` enters the stage of the most recent hand-off as a **new visit** (a fresh attempt with
`RetryIndex` 0, its retry budget renewed), exactly as an edge to that stage would. The engine finds
the stage from the latest transition into the supervisor that carries `handoff`.

### The supervisor's note

A stage entered from the supervisor, or from a gate the run reached from the supervisor without
passing another agent or action stage, carries a note: the `note` field of the supervisor's outcome,
or the gate answer's `note` (the engine already stores `GateAnswer.Note`). It applies to `$resume`
and to an ordinary edge alike, so a rewind carries its reason too. The engine places the note where
it places a retry note today, above the brief, on every attempt of that visit:

```text
The pipeline's supervisor sent this stage back with a note:
<note>
```

When both apply, the supervisor's note comes first, then the retry note.

A run with no hand-off recorded cannot reach `$resume`; the references check makes that
unreachable, and the engine fails the run with `unknown_stage` if it happens anyway.

### Bounding the loop

A supervisor that resumes or rewinds forever would never end the run. Every entry into the supervisor
counts as one hand-off; a run gets `max` of them (default 5). The hand-off after the last one does
not enter the supervisor: the run goes where the stage would have gone without a supervisor, its own
`on_exhausted` or the first `failed` end, and the transition's `detail` says
`handoff_limit: true`. So every cycle through the supervisor, whether it comes back by `$resume` or
by an ordinary edge such as a rewind, is bounded by the run's hand-off budget, and the termination
check accepts such cycles without a guard. Cycles that do not pass through the supervisor keep the
existing rule. Guards such as `count(operate.retry) < 3` still work and may be tighter.

### The supervisor's own failure

The supervisor is an agent stage like any other: deadline, retries, turns. When it is exhausted the
run goes to the supervisor's `on_exhausted` or the first `failed` end. An outcome of the supervisor
that targets `$supervisor` is a references problem.

### Checks, render and simulation

- `checks.Edges` expands `$supervisor` to the supervisor stage and `$resume` to every stage that can
  hand off, so references, graph, termination and timing see the real graph.
- `$resume` returns only to a stage the run has already reached, so reachability-based checks do not
  follow it: the policy check (an operator gate before a `deploys: true` stage) and the
  field-availability check of briefs ignore `$resume` edges. Ordinary edges out of the supervisor,
  such as a rewind, are followed as usual.
- The failure check no longer requires a `failed` end for a stage that defaults to the supervisor;
  the supervisor itself still needs one or an `on_exhausted`.
- A definition with a supervisor has at least one end with status `failed`: the hand-off after the
  budget, and any `$supervisor` target past it, goes there when the stage names no `on_exhausted`.
  The check is an error otherwise.
- `render` labels the default failure edges to the supervisor `(default)` and the `$resume` edges `($resume)` (Mermaid `stateDiagram-v2` has no dashed or dotted transitions).
- `simulate` and `simulate --explore` follow the same edges; scripts can answer the supervisor like
  any agent stage.

### Transition log

Entering the supervisor writes the transition the engine already writes for that move
(`exhausted`, an outcome, or `gate_timeout`), with `handoff` added to its `detail`. Choosing
`$resume` writes the outcome transition with `detail.next` set to the resolved stage id and
`detail.resume: true`. No new event names.

## Tests

- Format and checks: the schema accepts `supervisor`; references refuse a `supervisor` that is not an
  agent stage of the definition, `$supervisor` or `$resume` without a supervisor, `$resume` outside
  the supervisor's reach, `$supervisor` from the supervisor, and any other `$name`; `handoff` is a
  reserved stage id; termination refuses an unbounded resume loop and accepts the bounded one.
- Engine (memstore): exhaustion goes to the supervisor; a stage's own `on_exhausted` wins; the
  supervisor's exhaustion goes to the failed end; `$supervisor` from an outcome, a branch and a gate
  timeout; `$resume` re-enters as a new visit with a renewed retry budget and the note appended once;
  `handoff.*` placeholders render; the hand-off budget (the hand-off after `max` goes to the failed
  end with `handoff_limit`); the note reaches a rewound stage and a stage resumed from a gate, on every
  attempt of the visit; a definition without `supervisor` behaves exactly as before (the existing
  engine tests and the nine conformance cases pass unchanged).
- Checks: a rewind cycle through the supervisor passes termination without a guard; a `deploys: true`
  stage after an operator gate passes the policy check in a pipeline with a supervisor.
- Conformance: three new cases, each `expected.jsonl` written by hand from `docs/format.md` first —
  `supervisor-resume` (exhausted, supervisor retries, the stage passes), `supervisor-rewind` (an
  outcome hands off, the supervisor sends the run to an earlier stage), `supervisor-exhausted` (the
  supervisor fails, the run fails).
- Render and simulate goldens for the example definition.
- PostgreSQL: the hand-off survives a restart between the supervisor's dispatch and its completion.

## Success Criteria

- A definition with a supervisor and no per-stage handlers routes every failure to the supervisor,
  and the supervisor can retry, rewind, cancel or escalate.
- Every format-1 definition valid before this change is still valid and produces the same transition
  log; the nine existing conformance cases pass unchanged.
- `docs/format.md` documents the key, the two targets, the placeholders and the termination rule
  before the code changes (the format is settled in the document first).

## Out of Scope (Deferred)

- A supervisor for `check` stages' invalid outcomes beyond the default failure target.
- More than one supervisor per pipeline, or a supervisor per stage group.
- A supervisor that is not an agent (a gate or an action as the supervisor).
- Subpipelines and parallel stages, still reserved.

## Decisions

1. **Format 1 or format 2.**
   - (a) **Chosen:** add the supervisor to format 1, in `v0.1.0-rc.2`, before `v0.1.0`. Only a
     pre-release has shipped format 1; the change is additive (a new optional key, two targets that
     were invalid before, one more reserved stage id) and a definition without `supervisor` behaves
     exactly as before. Approved by the owner on 2026-12-09.
   - Not chosen: (b) format 2 for this alone, moving parallel stages to format 3: every pipeline that
     wants a supervisor would declare `format: 2`, for a change no existing file notices.
2. **What the supervisor may be.**
   - (a) **Chosen:** an agent stage only. The point is a judgement among declared moves; a gate can
     still be the supervisor's `escalate` target.
   - Not chosen: (b) any stage type: an action or check as supervisor would decide without the
     hand-off context, and a gate is already reachable through `$supervisor`.
3. **Gate timeouts.**
   - (a) **Chosen:** unchanged default (remind); a gate goes to the supervisor only with an explicit
     `on_timeout: { next: $supervisor }`. A gate usually waits on a human; sending its silence to an
     agent by default would surprise.
   - Not chosen: (b) every gate times out to the supervisor by default.
4. **How `$resume` re-enters.**
   - (a) **Chosen:** a new visit, with a renewed retry budget and the supervisor's note in the first
     brief. A retry inside the old visit would have no budget left, which is why the stage was handed
     off.
   - Not chosen: (b) continue the old visit with one more retry; (c) re-enter without a note.
5. **Bounding cycles through the supervisor.**
   - (a) **Chosen:** a per-run hand-off budget (`max`, default 5); the termination check accepts any
     cycle through the supervisor. The supervisor's moves are judgements, and a guard per move would
     be noise in every pipeline.
   - Not chosen: (b) require a `count(...)` guard on every supervisor outcome and every edge back:
     each rewind needs its own guard, and forgetting one makes the definition invalid; (c) exempt
     supervisor edges with no bound: a supervisor that keeps rewinding loops forever.
6. **Where the hand-off is recorded.**
   - (a) **Chosen:** in the `detail` of the transition that enters the supervisor. No schema
     migration; the store already keeps `detail` and the stage runs.
   - Not chosen: (b) a new `runs.handoff_stage` column: a migration for a value the log already
     holds.
