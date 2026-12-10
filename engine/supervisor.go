package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/jstext"
	"github.com/d3vn0mi/sekaisen/store"
)

// The supervisor: where the two $ targets lead, and the per-run budget of
// hand-offs. Every entry into the supervisor, by $supervisor, by an edge
// that names its stage or by the default failure edge, is a hand-off. It
// is recorded in the detail of the transition that makes the move, which
// is written before the supervisor's stage run, so a target is resolved
// first and entered after. Everything is read back from the run's log in
// the same transaction, so a restart sees exactly what was committed.

// hop is a resolved target: the stage a move enters, whether there is one,
// and the keys the transition that makes the move adds to its detail after
// next (nil when none).
type hop struct {
	to    string
	ok    bool
	extra *format.Object
}

// setNext writes the hop into d: next, the stage entered or null, then its
// own keys.
func (h hop) setNext(d *format.Object) {
	if h.ok {
		d.Set("next", h.to)
	} else {
		d.Set("next", nil)
	}
	h.addExtra(d)
}

// addExtra adds the hop's own keys to d.
func (h hop) addExtra(d *format.Object) {
	if h.extra != nil {
		for k, v := range h.extra.All() {
			d.Set(k, v)
		}
	}
}

// resolve is where target leads when the run moves on from the stage run
// from: $supervisor or the supervisor's own stage is a hand-off, $resume
// the stage of the latest hand-off, and anything else itself. ending and
// outcome are what the hand-off records, nil for none. A definition
// without a supervisor resolves nothing, so its log is as it always was;
// a $ target there, or a $resume before any hand-off, names no stage and
// fails the run as unknown_stage when entered.
func (rc *runc) resolve(from store.StageRun, target string, ending, outcome *string) (hop, error) {
	sup := rc.pin.def.Supervisor
	if sup == nil {
		return hop{to: target, ok: true}, nil
	}
	if format.IsSupervisorTarget(target) || target == sup.Stage {
		return rc.handOff(from, ending, outcome, rc.fallback(from.Stage))
	}
	if format.IsResumeTarget(target) {
		stage, err := rc.resumeTarget()
		if err != nil || stage == "" {
			return hop{to: target, ok: true}, err
		}
		return hop{to: stage, ok: true, extra: object("resume", true)}, nil
	}
	return hop{to: target, ok: true}, nil
}

// handOff is a move from the stage run from into the supervisor, recorded
// as handoff, while the run has hand-offs left. Past its budget the move
// goes to fallback instead, recorded as handoff_limit; with no fallback
// there is nowhere to go.
func (rc *runc) handOff(from store.StageRun, ending, outcome *string, fallback string) (hop, error) {
	n, err := rc.handoffs()
	if err != nil {
		return hop{}, err
	}
	sup := rc.pin.def.Supervisor
	if n < sup.Max {
		return hop{to: sup.Stage, ok: true, extra: object("handoff", object(
			"stage", from.Stage, "stage_run", from.ID, "ending", orNull(ending), "outcome", orNull(outcome),
		))}, nil
	}
	return hop{to: fallback, ok: fallback != "", extra: object("handoff_limit", true)}, nil
}

// fallback is where a hand-off from stageID goes past the budget: the
// stage's own on_exhausted when it names a stage other than the
// supervisor, else the first failed end; "" when there is neither.
func (rc *runc) fallback(stageID string) string {
	def := rc.pin.def
	stage, _ := def.Stages.Get(stageID)
	if to := format.OnExhausted(stage); to != nil && *to != "" && !isDollar(*to) && *to != def.Supervisor.Stage {
		return *to
	}
	end, _ := format.FailedEnd(def)
	return end
}

// isDollar reports whether target is one of the $ targets.
func isDollar(target string) bool {
	return format.IsSupervisorTarget(target) || format.IsResumeTarget(target)
}

// handoffRecord is a hand-off as its transition's detail records it.
type handoffRecord struct {
	Stage    string  `json:"stage"`
	StageRun string  `json:"stage_run"`
	Ending   *string `json:"ending"`
	Outcome  *string `json:"outcome"`
}

// handoffDetail is the part of a transition's detail the supervisor reads.
type handoffDetail struct {
	Handoff *handoffRecord `json:"handoff"`
}

// recordedHandoff is a hand-off and the transition that recorded it.
type recordedHandoff struct {
	handoffRecord
	moved store.Transition
}

// recordedHandoffs are the run's hand-offs, oldest first. A detail that
// does not parse is an error, not a hand-off less: the budget would come
// out short.
func (rc *runc) recordedHandoffs() ([]recordedHandoff, error) {
	return rc.scanHandoffs(true)
}

// scanHandoffs are the run's hand-offs, oldest first. A detail that does
// not parse is an error when strict, else skipped.
func (rc *runc) scanHandoffs(strict bool) ([]recordedHandoff, error) {
	return scanHandoffs(rc.ctx, rc.tx, rc.run.ID, strict)
}

// scanHandoffs are the hand-offs of run runID, oldest first, read through
// tx. A detail that does not parse is an error when strict, else skipped.
func scanHandoffs(ctx context.Context, tx store.Tx, runID string, strict bool) ([]recordedHandoff, error) {
	ts, err := tx.Transitions(ctx, runID, 0)
	if err != nil {
		return nil, err
	}
	var out []recordedHandoff
	for _, t := range ts {
		if len(t.Detail) == 0 {
			continue
		}
		var d handoffDetail
		if err := json.Unmarshal(t.Detail, &d); err != nil {
			if !strict {
				continue
			}
			return nil, fmt.Errorf("transition %d of run %s: its hand-off cannot be read: %w", t.ID, runID, err)
		}
		if d.Handoff != nil {
			out = append(out, recordedHandoff{handoffRecord: *d.Handoff, moved: t})
		}
	}
	return out, nil
}

// latestHandoff is the run's latest hand-off, the transition into the
// supervisor that carries handoff; nil when the run has none (see
// latestOf). A detail that does not parse is an error when strict, else
// skipped.
func (rc *runc) latestHandoff(strict bool) (*recordedHandoff, error) {
	hs, err := rc.scanHandoffs(strict)
	if err != nil {
		return nil, err
	}
	return latestOf(hs, rc.pin.def.Supervisor.Stage), nil
}

// latestOf is the latest of hs, oldest first, that the stage supervisor
// did not make; nil when there is none. A hand-off from the supervisor to
// itself is skipped: resuming it would re-enter the supervisor without
// spending the budget, and it says nothing about the stage that failed.
func latestOf(hs []recordedHandoff, supervisor string) *recordedHandoff {
	for i := len(hs) - 1; i >= 0; i-- {
		if hs[i].Stage != supervisor {
			return &hs[i]
		}
	}
	return nil
}

// Handoffs is what the engine routes a move into the supervisor by, for
// the run runID read through tx: how many hand-offs the run has made, which
// a move past the budget compares with the supervisor's max, and the stage
// $resume leads to now, "" when none. supervisor is the supervisor stage's
// id. A transition whose detail does not parse is an error, as it is to
// the move. A simulator that tells two moments of a run apart by their
// future reads it, since the guards' terms do not show it.
func Handoffs(ctx context.Context, tx store.Tx, runID, supervisor string) (n int, resume string, err error) {
	hs, err := scanHandoffs(ctx, tx, runID, true)
	if err != nil {
		return 0, "", err
	}
	if h := latestOf(hs, supervisor); h != nil {
		resume = h.Stage
	}
	return len(hs), resume, nil
}

// resumeTarget is the stage of the run's latest hand-off (see
// latestHandoff); "" when the run has none.
func (rc *runc) resumeTarget() (string, error) {
	h, err := rc.latestHandoff(true)
	if err != nil || h == nil {
		return "", err
	}
	return h.Stage, nil
}

// handoffs is how many hand-offs the run has made.
func (rc *runc) handoffs() (int, error) {
	hs, err := rc.recordedHandoffs()
	return len(hs), err
}

// orNull is s for a detail: its value, or null.
func orNull(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// handoffData is the run's latest hand-off as the handoff.* placeholders
// read it; nil without a supervisor or a hand-off. Everything comes from
// the hand-off's transition and the handing-off stage's rows, which no
// later move changes, so a text rendered again reads the same. A detail
// that does not parse is skipped here: a text is never held up by it, and
// the move that reads the budget refuses it.
func (rc *runc) handoffData() (*brief.Handoff, error) {
	if rc.pin.def.Supervisor == nil {
		return nil, nil
	}
	rec, err := rc.latestHandoff(false)
	if err != nil || rec == nil {
		return nil, err
	}
	h := &brief.Handoff{Stage: rec.Stage, Ending: deref(rec.Ending), Outcome: deref(rec.Outcome)}
	from, ok, err := rc.tx.StageRun(rc.ctx, rec.StageRun)
	if err != nil {
		return nil, err
	}
	var fields any = format.NewObject()
	if ok {
		if len(from.Fields) > 0 {
			v, err := decodeValue(from.Fields, "the fields of stage run "+from.ID)
			if err != nil {
				return nil, err
			}
			if v != nil {
				fields = v
			}
		}
		if h.Attempts, err = rc.attemptLines(from, h.Ending); err != nil {
			return nil, err
		}
	}
	h.Fields = fields
	if h.Reason, err = handoffReason(fields, rec.moved.Detail); err != nil {
		return nil, err
	}
	return h, nil
}

// attemptLines is one line per attempt of the visit that ended with the
// stage run last, up to it: the attempt number, its outcome or ending,
// and when it ended. last's line falls back on ending, the one its
// hand-off recorded, then on its state.
func (rc *runc) attemptLines(last store.StageRun, ending string) (string, error) {
	lines := make([]string, 0, last.RetryIndex+1)
	for i := 0; i <= last.RetryIndex; i++ {
		a, ok, err := rc.tx.FindStageRun(rc.ctx, store.AttemptKey{
			RunID: last.RunID, Stage: last.Stage, Visit: last.Visit, RetryIndex: i,
		})
		if err != nil {
			return "", err
		}
		if !ok {
			continue
		}
		what := cmp.Or(a.Outcome, string(a.Ending))
		if a.ID == last.ID {
			what = cmp.Or(what, ending)
		}
		what = cmp.Or(what, string(a.State))
		lines = append(lines, fmt.Sprintf("attempt %d: %s at %s", a.Attempt, what, a.EndedAt.UTC().Format(time.RFC3339)))
	}
	return strings.Join(lines, "\n"), nil
}

// handoffReason is the reason field of fields when it has one (a string as
// it is, anything else as JSON), else the error text of the transition
// that handed off, else empty.
func handoffReason(fields any, detail json.RawMessage) (string, error) {
	if o, ok := fields.(*format.Object); ok && o != nil {
		if v, ok := o.Get("reason"); ok {
			if s, ok := v.(string); ok {
				return s, nil
			}
			b, err := format.EncodeJSON(v)
			return string(b), err
		}
	}
	return stringKey(detail, "error"), nil
}

// stringKey is the string value of key in the JSON object detail; "" when
// it has none, or it is not a string.
func stringKey(detail json.RawMessage, key string) string {
	var d map[string]json.RawMessage
	if json.Unmarshal(detail, &d) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(d[key], &s) != nil {
		return ""
	}
	return s
}

// deref is *s, or "" for nil.
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// supervisorNote is the note the visit of sr carries: the note field of the
// supervisor's outcome that entered the visit, or the note of the answer of
// a gate that entered it, when the run reached that gate from the
// supervisor through gates, checks and waits only; "" for none, or a blank
// note. It is read from the move that entered the visit's first attempt,
// so every attempt of the visit, and every send of its first turn, carries
// the same note.
func (rc *runc) supervisorNote(sr store.StageRun) (string, error) {
	sup := rc.pin.def.Supervisor
	if sup == nil {
		return "", nil
	}
	ts, err := rc.tx.Transitions(rc.ctx, rc.run.ID, 0)
	if err != nil {
		return "", err
	}
	note := ""
	at := len(ts)
	for cur, first := sr, true; ; first = false {
		move, from, i, err := rc.enteredBy(ts[:at], cur)
		if err != nil || i < 0 {
			return "", err
		}
		if from.Stage == sup.Stage {
			if first {
				note = fieldNote(from.Fields)
			}
			return note, nil
		}
		stage, _ := rc.pin.def.Stages.Get(from.Stage)
		switch stage.(type) {
		case *format.GateStage:
			if first {
				if note = stringKey(move.Detail, "note"); jstext.Trim(note) == "" {
					return "", nil
				}
			}
		case *format.CheckStage, *format.WaitStage:
			if first {
				return "", nil
			}
		default:
			return "", nil
		}
		cur, at = from, i
	}
}

// enteredBy is the move that entered the visit of sr, the stage run it
// moved on from and the move's index in ts, the run's log up to sr's
// visit; the index is -1 when another stage run did not enter the visit,
// as at the start of the run. The move is the transition just before the
// visit's first stage_submitted: every move appends its transition and
// enters the next stage in one transaction.
func (rc *runc) enteredBy(ts []store.Transition, sr store.StageRun) (store.Transition, store.StageRun, int, error) {
	first, ok, err := rc.tx.FindStageRun(rc.ctx, store.AttemptKey{RunID: sr.RunID, Stage: sr.Stage, Visit: sr.Visit})
	if err != nil || !ok {
		return store.Transition{}, store.StageRun{}, -1, err
	}
	for i := len(ts) - 1; i > 0; i-- {
		if ts[i].Event != "stage_submitted" || ts[i].StageRunID != first.ID {
			continue
		}
		move := ts[i-1]
		if move.StageRunID == "" || stringKey(move.Detail, "next") != sr.Stage {
			return store.Transition{}, store.StageRun{}, -1, nil
		}
		from, ok, err := rc.tx.StageRun(rc.ctx, move.StageRunID)
		if err != nil || !ok {
			return store.Transition{}, store.StageRun{}, -1, err
		}
		return move, from, i - 1, nil
	}
	return store.Transition{}, store.StageRun{}, -1, nil
}

// fieldNote is the note field of a stage run's fields, when it is a string
// that is not blank; "" otherwise.
func fieldNote(fields json.RawMessage) string {
	note := stringKey(fields, "note")
	if jstext.Trim(note) == "" {
		return ""
	}
	return note
}
