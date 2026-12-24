# Spec: turns that wait for a person — V1

Solution status: implemented 2026-12-24; the owner approved the change to the format reference and
the defaults below

Lets an agent's turn stop and wait for a person. A harness reports that a turn is asking a question;
the stage run and its run move to `input_required`, as they do for an operator gate; an operator
answers with text, which the engine passes to the harness; and the turn goes on. It is the A2A
`input-required` task state, which sekaisen's stage-run states already follow.

## Objective

Today a turn is `running`, `ended` or `unknown` (`adapter.RunState`). A harness whose agent stops to
ask a person something, as an A2A agent or a computer-use harness does, can only report it as
`running`: the stage stays `working`, nobody is told, and the attempt runs down its deadline in
silence. The only way to put a person in the loop is an operator gate, which carries an outcome and
no text, and sits between stages rather than inside a turn.

After this step:

- A harness reports a turn waiting for a person, with its question.
- The stage run moves `working` → `input_required` and its run `working` → `input_required`, with a
  `turn_input_required` transition that keeps the question; `serve` tells its notify command.
- An operator answers with text (`sekaisen answer`, the control socket, the operator MCP tool, or
  `Engine.AnswerTurn` in a Go host). The engine gives the answer to the harness, then moves the stage
  run and the run back to `working` with a `turn_input_given` transition that keeps the answer.
- The attempt's deadline keeps running while the turn waits, so a question nobody answers ends the
  attempt `timeout` and the retry policy applies, as for any turn.

OpenClaw never reports the state, so nothing changes for a pipeline on an OpenClaw gateway. The
harnesses that report it today are the scripted harness of `sekaisen simulate` and a Go host's own;
a harness for A2A agents or NOCA is later work.

The pipeline format's schema and the goldens do not change: a pipeline file is the same, and the
existing conformance cases give the same logs. The format reference gains the moves and events
below, and the conformance suite one case.

## Interface

### The format reference (docs/format.md)

The changes, as they will read:

- **Stage-run states.** `input_required`: "An operator gate, or an agent's turn, is waiting on a
  person".
- **Moves.** Two rows are added:

  | From | To | When |
  |---|---|---|
  | `working` | `input_required` | The harness reports the agent's turn is waiting on a person |
  | `input_required` | `working` | The person's answer reached the turn, or the harness reports it running again |

  The row `input_required` → `completed`, `failed`, `canceled` reads: "The gate is resolved, or the
  agent completes; the gate times out, or the waiting turn ends without completing or passes its
  deadline; the run is canceled".
- **Run status.** "A run is `input_required` while an operator gate of it is open or its agent's
  turn waits on a person, and `working` otherwise until it ends." The rest of the paragraph stays.
- **A new section, "Turns that wait for a person"**, after "Turns and continuations":
  - A harness may report that a turn is waiting on a person, with a question. The stage run moves to
    `input_required`, and its run with it, and the engine tells the host, which asks a person.
  - The host answers with text of at most 64 KiB and who answered. The engine gives the answer to
    the harness's turn first and records it only once the harness took it; the stage run and the run
    move back to `working`. A turn that is not waiting, or a harness that cannot take an answer,
    refuses it.
  - A turn the harness reports running again without an answer (answered outside sekaisen) moves
    back to `working` too, with the actor `engine`.
  - An answer goes only to the question the log holds. A turn that asks another question while it
    waits is recorded as gone on without an answer and waiting again, announced again; before the
    harness is given an answer the engine reads the turn, and refuses the answer when the turn no
    longer waits, asks something else, or the host answered another question.
  - The deadline keeps running while the turn waits. The agent may still call `stage_complete` or
    `stage_progress` while its turn waits.
  - A turn that ends while it waits ends its attempt with the ending it is classified as, except
    that it is never continued and never paused: an ending that would be `continue` is `no_result`,
    and one that would be `usage_limited` is `turn_error`. The question went unanswered, so neither
    a continuation nor a later dispatch would find it.
- **Events.** Two rows in the stage events:

  | Event | From → to | Actor | When |
  |---|---|---|---|
  | `turn_input_required` | `working` → `input_required` | `engine` (`engine:reconcile` at start-up) | The harness reported the turn waiting on a person |
  | `turn_input_given` | `input_required` → `working` | who answered, or `engine` | The answer reached the turn, or the harness reported it running again |

  These rows change to name `input_required` beside `working`: `stage_completed` (`working` or
  `input_required` → `completed` (agent)); `progress` (state → state, `working` or
  `input_required`); `no_result`, `turn_error`, `timeout`, `lost` (`working`, `input_required` or
  `submitted` → `failed`).
- **Transition detail.** `turn_input_required` keeps `question` (the harness's text, at most
  64 KiB, cut at a character boundary past that) and `adapterRunId`; `turn_input_given` keeps
  `answer` (absent when the harness resumed on its own) and `adapterRunId`.
- **Order.** A waiting turn's move is a transaction of its own; an answer's move is written after
  the harness took the answer.

### The conformance suite

A new case, `conformance/cases/input-required/`, and two new keys in the script for an agent stage's
entry:

| Entry | The simulated turn |
|---|---|
| `asks: <question>` | Reports the turn waiting on a person with that question. It does not end the turn: once the turn is answered, the turn takes the stage's next entry, due `after` it from the answer |
| `answer: { text, after }` | With `asks`: the simulator answers the question with `text`, with the actor `simulator`, `after` (0 when absent) the question was asked. Without `answer` the question is never answered, and the deadline decides |

The case's pipeline has one agent stage whose first turn asks, is answered, asks again and is not
answered (the attempt times out), and whose retry completes. Its `expected.jsonl` is written by hand
from the reference, as the suite's README says.

### Adapter (`adapter`)

```go
// StateInputRequired is a turn waiting on a person; RunOutcome.Question
// says what it asks.
StateInputRequired RunState = "input_required"

type RunOutcome struct {
	State    RunState
	Ending   Ending
	Error    string
	Runtime  *Runtime
	// Question is what a turn waiting on a person asks; meaningful only
	// when State is StateInputRequired.
	Question string
}

// Responder is implemented by a harness that can give a waiting turn a
// person's answer.
type Responder interface {
	// Respond gives the turn runID the answer. It returns an error when
	// the turn is not waiting or the answer did not reach it.
	Respond(ctx context.Context, runID, answer string) error
}
```

`docs/adapter.md` gains the state, the field and `Responder`. The OpenClaw adapter does not change.

### Engine (`engine`)

```go
// TurnAnswer is a person's answer to a turn waiting on one.
type TurnAnswer struct {
	StageRunID string
	// Text is given to the harness and kept in the transition's detail.
	Text string
	// By is who answered: the transition's actor.
	By string
	// Question, when not nil, is the question the person answers; the
	// answer is refused when the turn now asks another. Every operator
	// surface sets it.
	Question *string
}

// AnswerTurn gives a waiting turn its answer and moves its stage run and
// run back to working.
func (e *Engine) AnswerTurn(ctx context.Context, a TurnAnswer) error

// TurnInputRequired is a turn that began waiting on a person.
type TurnInputRequired struct {
	RunID, StageRunID, Stage, Question string
}
```

`AnswerTurn` refuses, without calling the harness: a missing `By` or empty `Text`, or `Text` over
64 KiB (`ErrInvalid`); an unknown stage run (`ErrUnknownRun`); a stage run that is not an agent's
turn in `input_required` (`ErrTurn`, new: "stage run <id> is not waiting on an answer (<state>)");
a harness without `Responder` (`ErrTurn`: "the harness cannot take an answer"); a `Question` other
than the one the log holds, or a turn the harness reports no longer waiting or asking another
(`ErrTurn`); an attempt past its deadline (`ErrTurn`). Once `Respond` is called, it and the commit
run past the caller's context, each within its own bound; the commit applies only while the
`turn_input_required` transition read first is still the last one, else "moved on". A `Respond` that
times out "may have the answer". `StatusView.Question` is the question the log holds while the turn waits, nil
otherwise. A `Respond` error is
returned, with the attempt's token kept out of its text, and nothing is written.

### Store

No schema change. The listings that see a turn in flight see a waiting one too:

- `ListWorking`: working stage runs without a wake time, and `input_required` ones with a dispatched
  turn, so a waiting turn keeps its harness lane and its session slot, and stays in the one listing
  as it moves between the two states;
- `InFlightTurnIDs`: `input_required` rows with a turn in flight, beside working ones, so start-up
  reconciliation settles them.

`ListStageRuns` with `InFlight` already ignores the state. The three stores and `storetest` change
together.

### CLI, control socket and MCP

- `sekaisen answer <run_id> --text <text> --question <text> --control <socket> [--actor <who>]`:
  answers the run's waiting turn through `serve`'s control socket, as `resolve` answers a gate. Exit
  0 on success, 1 when the call fails (a run that is not waiting, a refusal), 2 on a usage error (no
  `--text` or `--question`).
- The control socket gains `POST /v1/runs/{id}/answer`, `{text, question, actor}`, which finds the
  run's live stage run and calls `AnswerTurn`; a refusal of `ErrTurn` is the new kind `turn` (409).
  The run view carries `question` while the turn waits.
- `sekaisen-mcp --operator` gains `turn_answer` (`run_id`, `text`, `question`), not offered with
  `--read-only`.
- `sekaisen status` shows a waiting turn's question under the live stage run (`live.question` in
  `--json`, absent otherwise); `runs --status input_required` already lists the run.

### serve

- A notify event `turn_input_required`: `{"event","run","stage","stage_run","question"}`.
- `docs/serve.md` names it, the `answer` request and the operator tool.

### simulate

The scripted harness implements `Responder` and reports `StateInputRequired` for an `asks` entry;
`sekaisen simulate --explore` and the coverage report count the two new events where they count
gate events (a `turn_input_given` is not an outcome, so coverage of edges does not change).

## Behaviour

- **Reading a turn.** When the engine reads a turn in flight:
  - `input_required` on a working attempt: in one transaction, the stage run moves to
    `input_required`, the run to `input_required`, and `turn_input_required` is written; after it
    commits the engine emits `TurnInputRequired`. A deadline already past times out first, as now.
  - `input_required` on a stage run already waiting, with the question the log holds: nothing is
    written. With another question: `turn_input_given` (actor `engine`, no answer) then
    `turn_input_required` with the new question, and `TurnInputRequired` again.
  - `running` on a waiting stage run: it moves back to `working` with `turn_input_given`, actor
    `engine`, and no answer.
  - `ended` on a waiting stage run: the attempt ends as for a working one, with the exceptions the
    reference states (no continuation, no pause).
  - `input_required` on an attempt that already ended (completed, timed out): read again later, as a
    `running` turn is.
- **Answering.** `AnswerTurn` reads the stage run and the question the log holds, checks them
  (and `Question` when given), reads the turn from the harness and refuses unless it still waits on
  that question, calls `Respond` within the call timeout, then commits the move if the stage run is still waiting on the same turn. A turn that
  moved on while the answer was sent (it ended, timed out, or another answer won) is refused with
  `ErrTurn` ("the turn moved on while the answer was sent"); the harness may have the answer, which
  is said in the error.
- **Completion while waiting.** `stage_complete` from the waiting turn completes the attempt
  (`input_required` → `completed`) and the run goes back to `working` before it moves on.
  `stage_progress` is kept as on a working attempt.
- **Deadline and cap.** The deadline is checked for a waiting attempt as for a working one; a
  timeout aborts the turn where the harness can. The turn cap is the harness's, as now.
- **Cancellation.** A waiting turn is aborted as a working one is; the stage run moves to
  `canceled` and the run from `input_required` to `canceled`.
- **Start-up.** Reconciliation settles a waiting turn as a working one: unknown to the harness, it
  is `lost`.
- **Lanes and pauses.** A waiting turn holds its harness lane and its session slot until it ends.
  A pause does not hold a turn already in flight, waiting or not.

### Security

- The answer goes to the harness and into the store's transition log. It is an operator's text, as a
  gate's note is; the same 64 KiB bound applies.
- `turn_answer` is an operator tool: an agent stage must never hold it, or its agent could answer
  its own question. `--read-only` does not offer it.
- The question is a harness's text: the attempt's token is kept out of it, as out of an error.
- An answer is bound to the question it was given for, so an approval meant for one question cannot
  reach another the turn asked meanwhile. Every operator surface requires the question, so an agent
  that asks again between an operator's read and the answer cannot redirect it.

## Tests

- engine: each reading above (working → waiting, waiting → working by the harness, ended while
  waiting with each ending, overdue while waiting, read on an ended attempt); `AnswerTurn` with each
  refusal, with a `Respond` error, and with a turn that moves on during `Respond`; completion and
  progress while waiting; cancel while waiting; reconcile of a waiting turn; the lane held while
  waiting (a second turn of the same agent is not admitted past `MaxConcurrent`).
- store: `ListWorking` and `InFlightTurnIDs` with waiting rows, in `storetest`, on all three stores.
- simulate and conformance: the script keys, refusals of a bad entry (`answer` without `asks`); the
  `input-required` case passes.
- CLI, control and MCP: `answer` succeeds, and refuses a run that is not waiting; `turn_answer` is
  offered only without `--read-only`.
- serve: an end-to-end run with a test gateway that reports a waiting turn and implements
  `Responder`: the notify event, `sekaisen answer`, and the run going on.

## Success Criteria

- A turn that waits on a person is visible (`input_required`, the question, a notify event), is
  answered by an operator, and goes on; one nobody answers ends at its deadline.
- Every existing conformance case and golden comparison passes unchanged.

## Out of Scope (Deferred)

- Reminders for a waiting turn, as a gate has.
- A2A's `auth-required`, and an answer with structured data rather than text.
- A harness in `serve` that reports the state (an A2A or NOCA adapter, and the composite harness
  that routes by agent).
- A timeout for the wait separate from the attempt's deadline.

## Decisions

1. **State or gate.** A state of the turn (chosen by the owner) rather than an outcome followed by
   an operator gate: a gate has no text, and sits between stages, so the agent's turn would end and
   lose its context.
2. **Where the answer goes first.** To the harness, then the store: an answer the harness refused is
   never recorded as given. The cost is an answer the harness took whose commit loses a race; the
   error says so, and the next read of the turn corrects the state.
3. **Ending while waiting.** No continuation and no pause, to stay within the moves the owner
   approved (`input_required` goes only to `working`, `completed`, `failed`, `canceled`); a
   continuation would need `input_required` → `submitted`.
4. **Answering command.** A command of its own rather than an option of `resolve`: a gate takes an
   outcome, a turn takes text.
