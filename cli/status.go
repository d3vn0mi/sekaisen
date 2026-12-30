package cli

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/render"
	"github.com/d3vn0mi/sekaisen/simulate"
	"github.com/d3vn0mi/sekaisen/store"
)

const statusUsage = "sekaisen status <run_id> (--store <dsn|sqlite:path> [--schema <name>] [--owner <role>] | --control <socket>) [--json] [--mermaid] [--follow [--interval <duration>]]"

// shownTransitions is how many of the newest transitions status shows.
const shownTransitions = 20

// hashShort is how much of the definition's hash the text view shows.
const hashShort = 12

// statusOptions are the options of status.
var statusOptions = withStoreOptions(optionSet{
	"json": boolOption, "mermaid": boolOption, "follow": boolOption, "interval": stringOption, "help": boolOption,
	"control": stringOption,
})

// snapshot is what status reads of one run, in one transaction.
type snapshot struct {
	run  store.Run
	live *store.StageRun
	gate *store.Gate
	// question is what the live stage run's turn asks while it waits on a
	// person; asking is false when it does not wait on one.
	question string
	asking   bool
	// turns are the stage runs that reported a runtime, oldest first.
	turns []store.StageRun
	// log is every transition of the run, oldest first, with the stage of
	// each ("" for the run's own).
	log []loggedTransition
	def *store.Definition
	// pending is true while a stage run of the run is live or has an abort
	// the harness has not answered: the log can still grow after the run
	// has ended.
	pending bool
}

type loggedTransition struct {
	t     store.Transition
	stage string
}

// Status shows one run of a store: its header, the live stage run, the gate
// it waits at, the provider of each stage run that reported one, the last
// 20 transitions numbered by their place in the whole log, and the edges the
// run has taken; every value from the store made printable. --json prints
// the same as one object, values raw; --mermaid prints the diagram of the
// definition version the run is pinned to, with the current stage and the
// edges taken marked, or adds it to the object with --json. It reads in one
// transaction and never writes. Exit 1 when the store cannot be opened or
// read, the run is not there, or --mermaid finds no definition to draw; 2 on
// a usage error.
//
// --follow then prints each transition the run gains until it ends (see
// follow), with --json as JSON lines: the object on one line, then one
// transition object per line. --interval sets how long it waits between
// two reads, from 100ms to 1h; a second when absent.
//
// With --control instead of the store flags it reads the run through a
// running serve's socket (see statusOverSocket); --mermaid then is a usage
// error, since the control API serves no definitions.
func Status(ctx context.Context, args []string, std IO, o Options) int {
	c := command{usage: statusUsage, std: std}
	p, code, done := c.parse(args, statusOptions)
	if done {
		return code
	}
	socket, viaSocket := p.lookup("control")
	flags, pgOnly, given := storeFlags(p)
	switch {
	case viaSocket && storeFlagGiven(p):
		return c.usageError(controlExcludes)
	case viaSocket && (socket == "" || len(p.positionals) != 1):
		return c.usageError("")
	case !viaSocket && (!given || len(p.positionals) != 1):
		return c.usageError("")
	}
	runID := p.positionals[0]
	mermaid, following := p.flag("mermaid"), p.flag("follow")
	if mermaid && viaSocket {
		return c.usageError("sekaisen: --mermaid needs --store")
	}
	if mermaid && following {
		return c.usageError("sekaisen: --follow cannot be used with --mermaid")
	}
	interval := followInterval
	if v, ok := p.lookup("interval"); ok {
		if !following {
			return c.usageError("sekaisen: --interval needs --follow")
		}
		d, err := time.ParseDuration(v)
		if err != nil || d < minFollowInterval || d > maxFollowInterval {
			return c.usageError("sekaisen: --interval must be a duration from 100ms to 1h, such as 5s")
		}
		interval = d
	}
	if viaSocket {
		return statusOverSocket(ctx, std, socket, runID, p.flag("json"), following, interval)
	}

	st, closeStore, code, done := c.openStore(ctx, flags, pgOnly, o)
	if done {
		return code
	}
	defer closeStore()
	snap, found, err := readSnapshot(ctx, st, runID)
	if err != nil {
		return emit(std.Err, storePrefix(flags)+openError(err, flags.DSN)+"\n", 1)
	}
	if !found {
		return emit(std.Err, "run "+Printable(runID)+" not found\n", 1)
	}

	// The definition the run is pinned to, as the engine loads it. Without
	// one there is no coverage and no diagram.
	var (
		edges   *simulate.Coverage
		diagram string
		why     string
	)
	if snap.def == nil {
		why = "is not in the store"
	} else if l, err := engine.LoadPinned(*snap.def); err != nil {
		// The engine's clause for the version, after one "cannot be loaded".
		why = "cannot be loaded: " + strings.TrimPrefix(err.Error(), "cannot be loaded: ")
	} else {
		ts := make([]store.Transition, len(snap.log))
		stages := make(map[int64]string, len(snap.log))
		for i, lt := range snap.log {
			ts[i] = lt.t
			stages[lt.t.ID] = lt.stage
		}
		cov := simulate.CoverageOf(l.Def, ts, func(t store.Transition) string { return stages[t.ID] })
		edges = &cov
		taken := make(map[string]bool, len(cov.Taken))
		for _, id := range cov.Taken {
			taken[id] = true
		}
		diagram = render.Mermaid(l.Def, render.Options{Current: snap.run.CurrentStage, Taken: taken})
	}
	if mermaid && edges == nil {
		return emit(std.Err, storePrefix(flags)+"the definition "+Printable(snap.run.DefHash)+" of run "+
			Printable(runID)+" "+Printable(why)+"\n", 1)
	}

	first := max(len(snap.log)-shownTransitions, 0)
	shown := snap.log[first:]
	switch {
	case following:
		view, err := statusView(snap, shown, first, edges, p.flag("json"))
		return followRun(ctx, st, snap, view, err, p.flag("json"), std, flags, interval)
	case p.flag("json"):
		view := statusJSON(snap, shown, first, edges)
		if mermaid {
			view.Set("mermaid", diagram)
		}
		return emitJSONView(std, view)
	case mermaid:
		return emit(std.Out, diagram, 0)
	default:
		return emit(std.Out, statusText(snap, shown, first, edges), 0)
	}
}

// readSnapshot reads runID's run, stage runs, transitions, live stage run,
// gate and stored definition in one transaction; found is false when the
// store does not hold the run.
func readSnapshot(ctx context.Context, st store.Store, runID string) (snap snapshot, found bool, err error) {
	err = st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		run, ok, err := tx.Run(ctx, runID)
		if err != nil || !ok {
			return err
		}
		found = true
		snap.run = run
		// Every stage run: a limit below 1 is an error, so the largest.
		stageRuns, err := tx.ListStageRuns(ctx, store.StageRunFilter{RunID: runID, Limit: math.MaxInt})
		if err != nil {
			return err
		}
		snap.pending = pendingWork(stageRuns)
		stages := make(map[string]string, len(stageRuns))
		for _, sr := range stageRuns {
			stages[sr.ID] = sr.Stage
			if sr.Runtime != nil {
				snap.turns = append(snap.turns, sr)
			}
		}
		all, err := tx.Transitions(ctx, runID, 0)
		if err != nil {
			return err
		}
		snap.log = make([]loggedTransition, len(all))
		for i, t := range all {
			snap.log[i] = loggedTransition{t: t, stage: stages[t.StageRunID]}
		}
		live, ok, err := tx.LiveStageRun(ctx, runID)
		if err != nil {
			return err
		}
		if ok {
			snap.live = &live
			g, ok, err := tx.Gate(ctx, live.ID)
			if err != nil {
				return err
			}
			if ok {
				snap.gate = &g
			}
		}
		if snap.live != nil {
			snap.question, snap.asking = askedQuestion(run, *snap.live, snap.log)
		}
		d, ok, err := tx.Definition(ctx, run.PipelineID, run.DefHash)
		if err != nil {
			return err
		}
		if ok {
			snap.def = &d
		}
		return nil
	})
	return snap, found, err
}

// askedQuestion is the question the live stage run's turn waits on a
// person with, the last one log records for it; ok is false when the turn
// does not wait on a person.
func askedQuestion(run store.Run, live store.StageRun, log []loggedTransition) (question string, ok bool) {
	if live.State != store.StateInputRequired || run.Status != store.RunInputRequired ||
		live.DispatchedAt.IsZero() || live.AdapterRunID == "" {
		return "", false
	}
	for i := len(log) - 1; i >= 0; i-- {
		t := log[i].t
		if t.StageRunID != live.ID || t.Event != "turn_input_required" {
			continue
		}
		// Read with the codec that wrote it, so the question is the one the
		// control socket shows and an answer must name. A detail that does
		// not decode leaves it empty: the turn still waits, and status
		// shows it does.
		v, _ := format.DecodeJSON(t.Detail)
		if o, ok := v.(*format.Object); ok {
			q, _ := o.Get("question")
			question, _ = q.(string)
		}
		return question, true
	}
	return "", true
}

// statusJSON is the --json view: values raw, absent ones null.
func statusJSON(s snapshot, shown []loggedTransition, first int, edges *simulate.Coverage) *format.Object {
	v := format.NewObject()
	v.Set("run_id", s.run.ID)
	v.Set("pipeline", s.run.PipelineID)
	v.Set("def_hash", s.run.DefHash)
	v.Set("status", string(s.run.Status))
	v.Set("current_stage", s.run.CurrentStage)
	v.Set("created_at", isoOrNull(s.run.CreatedAt))
	v.Set("updated_at", isoOrNull(s.run.UpdatedAt))
	if l := s.live; l != nil {
		live := format.NewObject()
		live.Set("stage", l.Stage)
		live.Set("state", string(l.State))
		live.Set("attempt", l.Attempt)
		live.Set("visit", l.Visit)
		live.Set("retry_index", l.RetryIndex)
		live.Set("wait_reason", stringOrNull(l.WaitReason))
		live.Set("deadline_at", isoOrNull(l.DeadlineAt))
		if s.asking {
			live.Set("question", s.question)
		}
		v.Set("live", live)
	} else {
		v.Set("live", nil)
	}
	if g := s.gate; g != nil {
		gate := format.NewObject()
		if g.Prompt != nil {
			gate.Set("prompt", *g.Prompt)
		} else {
			gate.Set("prompt", nil)
		}
		if g.Outcomes != nil {
			gate.Set("outcomes", g.Outcomes)
		} else {
			gate.Set("outcomes", nil)
		}
		gate.Set("remind_at", isoOrNull(g.RemindAt))
		v.Set("gate", gate)
	} else {
		v.Set("gate", nil)
	}
	providers := make([]any, 0, len(s.turns))
	for _, u := range s.turns {
		p := format.NewObject()
		p.Set("stage", u.Stage)
		p.Set("attempt", u.Attempt)
		p.Set("provider", stringOrNull(u.Runtime.Provider))
		p.Set("model", stringOrNull(u.Runtime.Model))
		providers = append(providers, p)
	}
	v.Set("providers", providers)
	transitions := make([]any, 0, len(shown))
	for i, lt := range shown {
		transitions = append(transitions, transitionJSON(first+i+1, lt))
	}
	v.Set("transitions", transitions)
	if edges != nil {
		e := format.NewObject()
		e.Set("taken", edges.Taken)
		e.Set("untaken", edges.Untaken)
		v.Set("edges", e)
	} else {
		v.Set("edges", nil)
	}
	return v
}

// statusText is the human view. Every value from the store is made
// printable, so none can move the cursor or forge a line of output.
func statusText(s snapshot, shown []loggedTransition, first int, edges *simulate.Coverage) string {
	p := Printable
	run := s.run
	short := run.DefHash
	if len(short) > hashShort {
		short = short[:hashShort]
	}
	out := []string{
		"run: " + p(run.ID),
		"pipeline: " + p(run.PipelineID) + " (" + p(short) + ")",
		"status: " + p(string(run.Status)),
		"stage: " + p(run.CurrentStage),
		"created: " + isoOrDash(run.CreatedAt),
		"updated: " + isoOrDash(run.UpdatedAt),
	}
	if l := s.live; l != nil {
		out = append(out, "",
			"live: "+p(l.Stage)+" "+p(string(l.State))+" attempt "+strconv.Itoa(l.Attempt)+" visit "+
				strconv.Itoa(l.Visit)+" retry "+strconv.Itoa(l.RetryIndex),
			"  wait_reason: "+p(orDash(l.WaitReason)),
			"  deadline: "+isoOrDash(l.DeadlineAt))
		if s.asking {
			out = append(out, "  question: "+p(orDash(s.question)))
		}
	}
	if g := s.gate; g != nil {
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
			"  remind_at: "+isoOrDash(g.RemindAt))
	}
	if len(s.turns) > 0 {
		out = append(out, "", "providers (per stage run):")
		for _, u := range s.turns {
			line := "  " + p(u.Stage) + " attempt " + strconv.Itoa(u.Attempt) + ": " + p(orDash(u.Runtime.Provider))
			if u.Runtime.Model != "" {
				line += " " + p(u.Runtime.Model)
			}
			out = append(out, line)
		}
	}
	out = append(out, "", "transitions (last "+strconv.Itoa(len(shown))+" of "+strconv.Itoa(len(s.log))+"):")
	for i, lt := range shown {
		out = append(out, transitionLine(first+i+1, lt))
	}
	if edges != nil {
		out = append(out, "", "edges: "+strconv.Itoa(len(edges.Taken))+"/"+strconv.Itoa(len(edges.Taken)+len(edges.Untaken)))
	}
	return strings.Join(out, "\n") + "\n"
}

// transitionJSON is the --json object of the transition numbered seq.
func transitionJSON(seq int, lt loggedTransition) *format.Object {
	t := format.NewObject()
	t.Set("seq", seq)
	t.Set("stage", stringOrNull(lt.stage))
	t.Set("from", stringOrNull(lt.t.From))
	t.Set("to", lt.t.To)
	t.Set("event", lt.t.Event)
	t.Set("outcome", stringOrNull(lt.t.Outcome))
	t.Set("actor", lt.t.Actor)
	t.Set("at", isoOrNull(lt.t.At))
	return t
}

// transitionLine is the text line, without its line feed, of the transition
// numbered seq, every value made printable.
func transitionLine(seq int, lt loggedTransition) string {
	p := Printable
	stage := lt.stage
	if stage == "" {
		stage = "run"
	}
	outcome := ""
	if lt.t.Outcome != "" {
		outcome = " [" + p(lt.t.Outcome) + "]"
	}
	return "  " + strconv.Itoa(seq) + " " + p(stage) + ": " + p(orDash(lt.t.From)) + " → " + p(lt.t.To) + " " +
		p(lt.t.Event) + outcome + " " + p(lt.t.Actor)
}

// orDash is s, or "-" when it is empty.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
