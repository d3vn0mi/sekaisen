package cli

import (
	"context"
	"math"
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/render"
	"github.com/d3vn0mi/sekaisen/simulate"
	"github.com/d3vn0mi/sekaisen/store"
)

const statusUsage = "sekaisen status <run_id> --store <dsn|sqlite:path> [--schema <name>] [--owner <role>] [--json] [--mermaid]"

// shownTransitions is how many of the newest transitions status shows.
const shownTransitions = 20

// hashShort is how much of the definition's hash the text view shows.
const hashShort = 12

// statusOptions are the options of status.
var statusOptions = withStoreOptions(optionSet{
	"json": boolOption, "mermaid": boolOption, "help": boolOption,
})

// snapshot is what status reads of one run, in one transaction.
type snapshot struct {
	run  store.Run
	live *store.StageRun
	gate *store.Gate
	// turns are the stage runs that reported a runtime, oldest first.
	turns []store.StageRun
	// log is every transition of the run, oldest first, with the stage of
	// each ("" for the run's own).
	log []loggedTransition
	def *store.Definition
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
func Status(ctx context.Context, args []string, std IO, o Options) int {
	c := command{usage: statusUsage, std: std}
	p, code, done := c.parse(args, statusOptions)
	if done {
		return code
	}
	flags, schemaGiven, given := storeFlags(p)
	if !given || len(p.positionals) != 1 {
		return c.usageError("")
	}
	runID := p.positionals[0]

	st, closeStore, code, done := c.openStore(ctx, flags, schemaGiven, o)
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
	mermaid := p.flag("mermaid")
	if mermaid && edges == nil {
		return emit(std.Err, storePrefix(flags)+"the definition "+Printable(snap.run.DefHash)+" of run "+
			Printable(runID)+" "+Printable(why)+"\n", 1)
	}

	first := max(len(snap.log)-shownTransitions, 0)
	shown := snap.log[first:]
	switch {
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
		t := format.NewObject()
		t.Set("seq", first+i+1)
		t.Set("stage", stringOrNull(lt.stage))
		t.Set("from", stringOrNull(lt.t.From))
		t.Set("to", lt.t.To)
		t.Set("event", lt.t.Event)
		t.Set("outcome", stringOrNull(lt.t.Outcome))
		t.Set("actor", lt.t.Actor)
		t.Set("at", isoOrNull(lt.t.At))
		transitions = append(transitions, t)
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
		stage := lt.stage
		if stage == "" {
			stage = "run"
		}
		outcome := ""
		if lt.t.Outcome != "" {
			outcome = " [" + p(lt.t.Outcome) + "]"
		}
		out = append(out, "  "+strconv.Itoa(first+i+1)+" "+p(stage)+": "+p(orDash(lt.t.From))+" → "+p(lt.t.To)+" "+
			p(lt.t.Event)+outcome+" "+p(lt.t.Actor))
	}
	if edges != nil {
		out = append(out, "", "edges: "+strconv.Itoa(len(edges.Taken))+"/"+strconv.Itoa(len(edges.Taken)+len(edges.Untaken)))
	}
	return strings.Join(out, "\n") + "\n"
}

// orDash is s, or "-" when it is empty.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
