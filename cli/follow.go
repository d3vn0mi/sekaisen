package cli

import (
	"context"
	"math"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/simulate"
	"github.com/d3vn0mi/sekaisen/store"
)

// followInterval is how long status --follow waits between two reads.
var followInterval = time.Second

// exitInterrupted is status --follow's exit when its context ends, from
// SIGINT or SIGTERM, before the run does.
const exitInterrupted = 130

// statusView is what status --follow prints first: the text view, or the
// JSON object on one line.
func statusView(s snapshot, shown []loggedTransition, first int, edges *simulate.Coverage, asJSON bool) (string, error) {
	if !asJSON {
		return statusText(s, shown, first, edges), nil
	}
	return jsonLine(statusJSON(s, shown, first, edges))
}

// jsonLine is v as JSON on one line, and a line feed.
func jsonLine(v any) (string, error) {
	raw, err := format.EncodeJSON(v)
	if err != nil {
		return "", err
	}
	return string(raw) + "\n", nil
}

// ended reports whether a run with status s has reached an end.
func ended(s store.RunStatus) bool {
	return s == store.RunCompleted || s == store.RunFailed || s == store.RunCanceled
}

// followRun prints view, the status of snap's run (or viewErr, when it could
// not be made, exit 1), then, every
// followInterval, the transitions of the run it has not printed yet, read
// with the run and its stage runs in one transaction, oldest first and
// numbered on from the status's. It knows a transition by its id, not by
// the highest id so far: PostgreSQL's ids are not in commit order, so one
// that commits late can be lower than one already printed. It returns 0 once
// a read finds the run ended, after that read's transitions; 130 when ctx
// ends first, printing nothing more; 1 when a read or a write fails.
func followRun(ctx context.Context, st store.Store, snap snapshot, view string, viewErr error, asJSON bool, std IO, flags StoreFlags) int {
	if viewErr != nil {
		return emit(std.Err, "sekaisen: "+viewErr.Error()+"\n", 1)
	}
	if code := emit(std.Out, view, 0); code != 0 {
		return code
	}
	seen := make(map[int64]bool, len(snap.log))
	for _, lt := range snap.log {
		seen[lt.t.ID] = true
	}
	seq := len(snap.log)
	status := snap.run.Status
	timer := time.NewTimer(followInterval)
	defer timer.Stop()
	for !ended(status) {
		select {
		case <-ctx.Done():
			return exitInterrupted
		case <-timer.C:
		}
		run, log, err := readLog(ctx, st, snap.run.ID)
		if ctx.Err() != nil {
			return exitInterrupted
		}
		if err != nil {
			return emit(std.Err, storePrefix(flags)+openError(err, flags.DSN)+"\n", 1)
		}
		for _, lt := range log {
			if seen[lt.t.ID] {
				continue
			}
			seen[lt.t.ID] = true
			seq++
			line, err := followLine(seq, lt, asJSON)
			if err != nil {
				return emit(std.Err, "sekaisen: "+err.Error()+"\n", 1)
			}
			if code := emit(std.Out, line, 0); code != 0 {
				return code
			}
		}
		status = run.Status
		timer.Reset(followInterval)
	}
	return 0
}

// followLine is the line status --follow prints for the transition numbered
// seq.
func followLine(seq int, lt loggedTransition, asJSON bool) (string, error) {
	if !asJSON {
		return transitionLine(seq, lt) + "\n", nil
	}
	return jsonLine(transitionJSON(seq, lt))
}

// readLog reads runID's run and its whole log, each transition with the
// stage of its stage run, in one transaction. A store never deletes a run,
// so one status found is there on every later read.
func readLog(ctx context.Context, st store.Store, runID string) (run store.Run, log []loggedTransition, err error) {
	err = st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		r, _, err := tx.Run(ctx, runID)
		if err != nil {
			return err
		}
		run = r
		stageRuns, err := tx.ListStageRuns(ctx, store.StageRunFilter{RunID: runID, Limit: math.MaxInt})
		if err != nil {
			return err
		}
		stages := make(map[string]string, len(stageRuns))
		for _, sr := range stageRuns {
			stages[sr.ID] = sr.Stage
		}
		all, err := tx.Transitions(ctx, runID, 0)
		if err != nil {
			return err
		}
		log = make([]loggedTransition, len(all))
		for i, t := range all {
			log[i] = loggedTransition{t: t, stage: stages[t.StageRunID]}
		}
		return nil
	})
	return run, log, err
}
