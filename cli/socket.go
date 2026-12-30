package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/serve"
	"github.com/d3vn0mi/sekaisen/store"
)

// maxSocketRunsLimit is the largest --limit runs takes with --control: the
// control API's bound.
const maxSocketRunsLimit = 200

// controlExcludes is the usage error of runs and status given --control
// with a store flag.
const controlExcludes = "--control excludes --store, --schema and --owner"

// storeFlagGiven reports whether any of --store, --schema and --owner is
// present, even with an empty value.
func storeFlagGiven(p parsedArgs) bool {
	for _, name := range []string{"store", "schema", "owner"} {
		if _, ok := p.lookup(name); ok {
			return true
		}
	}
	return false
}

// runsOverSocket lists the runs a running serve reads, through its socket,
// as runs over a store prints them.
func runsOverSocket(ctx context.Context, std IO, socket string, statuses []store.RunStatus, limit int, asJSON bool) int {
	q := serve.RunsQuery{Limit: limit}
	for _, s := range statuses {
		q.Status = append(q.Status, string(s))
	}
	infos, err := serve.NewClient(socket).Runs(ctx, q)
	if err != nil {
		return controlFailure(std, err)
	}
	runs := make([]store.Run, len(infos))
	for i, r := range infos {
		runs[i] = store.Run{ID: r.ID, PipelineID: r.Pipeline, Status: store.RunStatus(r.Status), CurrentStage: r.Stage, UpdatedAt: r.Updated}
	}
	return printRuns(std, runs, asJSON)
}

// statusOverSocket shows one run through serve's socket. The control API's
// view holds less than a store: the last 20 transitions without their
// place in the whole log, a stage named only while its stage run was live
// at a read, no providers, no retry index and no definition. So the text
// view leaves those out and names any other stage run by its id, and
// --json prints the API's own object. With --follow it then prints each
// transition the run gains until the run ends, saying on stderr when more
// came between two reads than one view holds.
func statusOverSocket(ctx context.Context, std IO, socket, runID string, asJSON, following bool, interval time.Duration) int {
	c := serve.NewClient(socket)
	v, err := c.Run(ctx, runID)
	if err != nil {
		return runFailure(std, runID, err)
	}
	stages := map[string]string{}
	learnStage(stages, v)
	var text string
	switch {
	case asJSON && following:
		text, err = jsonOneLine(v)
	case asJSON:
		var raw []byte
		raw, err = json.MarshalIndent(v, "", "  ")
		text = string(raw) + "\n"
	default:
		text = socketStatusText(v, stages)
	}
	if err != nil {
		return emit(std.Err, "sekaisen: "+err.Error()+"\n", 1)
	}
	if code := emit(std.Out, text, 0); code != 0 || !following {
		return code
	}
	seen := make(map[int64]bool, len(v.Transitions))
	for _, t := range v.Transitions {
		seen[t.ID] = true
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for !socketRunEnded(v.Run) {
		select {
		case <-ctx.Done():
			return exitInterrupted
		case <-timer.C:
		}
		next, err := c.Run(ctx, runID)
		if ctx.Err() != nil {
			return exitInterrupted
		}
		if err != nil {
			return runFailure(std, runID, err)
		}
		learnStage(stages, next)
		if missedBetween(v.Transitions, next.Transitions) {
			if code := emit(std.Err, "sekaisen: more transitions came between two reads than a view holds; some are not shown\n", 0); code != 0 {
				return code
			}
		}
		for _, t := range next.Transitions {
			if seen[t.ID] {
				continue
			}
			seen[t.ID] = true
			line := socketTransitionLine(t, stages) + "\n"
			if asJSON {
				if line, err = jsonOneLine(t); err != nil {
					return emit(std.Err, "sekaisen: "+err.Error()+"\n", 1)
				}
			}
			if code := emit(std.Out, line, 0); code != 0 {
				return code
			}
		}
		v = next
		timer.Reset(interval)
	}
	return 0
}

// missedBetween reports whether transitions may have come between two
// views that neither shows: the newer view is full and no longer holds the
// newest transition of the older one.
func missedBetween(older, newer []serve.Transition) bool {
	if len(older) == 0 || len(newer) < shownTransitions {
		return false
	}
	last := older[len(older)-1].ID
	for _, t := range newer {
		if t.ID == last {
			return false
		}
	}
	return true
}

// runFailure reports a failed read of runID: a run serve does not hold as
// over a store, anything else as the control socket's failure.
func runFailure(std IO, runID string, err error) int {
	var ce *serve.ControlError
	if errors.As(err, &ce) && ce.Kind == serve.KindUnknownRun {
		return emit(std.Err, "run "+Printable(runID)+" not found\n", 1)
	}
	return controlFailure(std, err)
}

// socketRunEnded reports whether the run has ended. Work the engine logs
// after the end, such as an abort the harness answers late, is not seen
// over the socket: the follow stops at the end.
func socketRunEnded(r serve.RunInfo) bool {
	return r.Ended != nil || ended(store.RunStatus(r.Status))
}

// learnStage records the stage of the view's live stage run.
func learnStage(stages map[string]string, v serve.RunView) {
	if v.Live != nil {
		stages[v.Live.ID] = v.Live.Stage
	}
}

// jsonOneLine is v as JSON on one line, and a line feed.
func jsonOneLine(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw) + "\n", nil
}

// socketStatusText is the text view of a run read through the socket,
// every value made printable.
func socketStatusText(v serve.RunView, stages map[string]string) string {
	p := Printable
	run := v.Run
	short := run.DefHash
	if len(short) > hashShort {
		short = short[:hashShort]
	}
	out := []string{
		"run: " + p(run.ID),
		"pipeline: " + p(run.Pipeline) + " (" + p(short) + ")",
		"status: " + p(run.Status),
		"stage: " + p(run.Stage),
		"created: " + isoOrDash(run.Created),
		"updated: " + isoOrDash(run.Updated),
	}
	if l := v.Live; l != nil {
		out = append(out, "",
			"live: "+p(l.Stage)+" "+p(l.State)+" attempt "+strconv.Itoa(l.Attempt)+" visit "+strconv.Itoa(l.Visit),
			"  wait_reason: "+p(orDash(l.WaitReason)),
			"  deadline: "+isoOrDashPtr(l.Deadline))
		if v.Question != nil {
			out = append(out, "  question: "+p(orDash(*v.Question)))
		}
	}
	if g := v.Gate; g != nil {
		prompt := "-"
		if g.Prompt != nil {
			prompt = *g.Prompt
		}
		outcomes := p(strings.Join(g.Outcomes, ", "))
		if outcomes == "" {
			outcomes = "-"
		}
		out = append(out, "",
			"gate: "+p(prompt),
			"  outcomes: "+outcomes,
			"  remind_at: "+isoOrDashPtr(g.RemindAt))
	}
	out = append(out, "", "transitions (last "+strconv.Itoa(len(v.Transitions))+"):")
	for _, t := range v.Transitions {
		out = append(out, socketTransitionLine(t, stages))
	}
	return strings.Join(out, "\n") + "\n"
}

// socketTransitionLine is the text line, without its line feed, of a
// transition read through the socket: "run" for the run's own, the stage
// when known, else the stage run's id.
func socketTransitionLine(t serve.Transition, stages map[string]string) string {
	p := Printable
	label := "run"
	if t.StageRun != "" {
		label = t.StageRun
		if s, ok := stages[t.StageRun]; ok {
			label = s
		}
	}
	outcome := ""
	if t.Outcome != "" {
		outcome = " [" + p(t.Outcome) + "]"
	}
	return "  " + p(label) + ": " + p(orDash(t.From)) + " → " + p(t.To) + " " + p(t.Event) + outcome + " " + p(t.Actor)
}

// isoOrDashPtr is isoOrDash for a time that may be absent.
func isoOrDashPtr(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return isoOrDash(*t)
}
