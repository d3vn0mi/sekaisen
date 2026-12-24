package engine

import (
	"context"
	"slices"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/limits"
	"github.com/d3vn0mi/sekaisen/store"
)

// apiActor names the transitions of a run started without an actor.
const apiActor = "api"

// statusTransitions is how many transitions Status shows.
const statusTransitions = 20

// maxProblemsShown is how many validation problems an error lists.
const maxProblemsShown = 10

// StartOptions are the options of StartRun.
type StartOptions struct {
	// Priority orders the run's stages in the queue, higher first; the
	// definition's default priority, else 0, when nil.
	Priority *int
	// Actor names who started the run in its first transitions; "api" when
	// empty.
	Actor string
}

// StartRun starts a run of the pipeline's current definition and returns
// its id. The run is pinned to that definition version and finishes on it,
// whatever the definitions source loads later.
//
// inputs are checked against the definition's input schema, or must be an
// object when it has none; nil is an empty object. They are a decoded JSON
// value (see format.DecodeJSON) or an ordinary Go value, read once as
// format.ValidateJSON reads one and stored as JSON.stringify writes it.
//
// A refusal wraps ErrInvalid: an engine that only takes completions, a
// pipeline with no definition loaded or one with problems, a provider
// policy other than fleet on a harness that cannot report which provider
// ran a turn, and inputs that do not validate. Any other error is the
// store's, the harness's when its capabilities cannot be read for such a
// policy, or a definition whose pipeline file and briefs do not load again
// to its hash. A transaction
// that keeps losing to concurrent ones is tried four times in all, then
// the error wraps store.ErrConflict.
func (e *Engine) StartRun(ctx context.Context, pipelineID string, inputs any, o StartOptions) (string, error) {
	if e.completionOnly {
		return "", refuse(ErrInvalid, "a completion-only engine starts no runs")
	}
	loaded, ok := e.definitions.Current(pipelineID)
	if !ok || loaded == nil {
		return "", refuse(ErrInvalid, "no definition is loaded for %s", pipelineID)
	}
	if len(loaded.Problems) > 0 {
		return "", refuse(ErrInvalid, "definition %s has problems: %s", pipelineID, strings.Join(loaded.Problems, "; "))
	}
	def := loaded.Def
	if err := e.holdsPolicy(ctx, pipelineID, def.Providers); err != nil {
		return "", err
	}
	raw, err := normalInputs(def, inputs)
	if err != nil {
		return "", err
	}
	actor := o.Actor
	if actor == "" {
		actor = apiActor
	}
	priority := 0
	switch {
	case o.Priority != nil:
		priority = *o.Priority
	case def.Defaults != nil && def.Defaults.Priority != nil:
		priority = *def.Defaults.Priority
	}

	runID := e.newID("r")
	err = e.commitRetrying(ctx, func(c *txc) error {
		if err := c.tx.PutDefinition(c.ctx, store.Definition{
			PipelineID: pipelineID,
			Hash:       loaded.Hash,
			Version:    def.Version,
			Source:     loaded.Source,
			Briefs:     loaded.BriefBytes,
			LoadedAt:   c.now,
		}); err != nil {
			return err
		}
		run, err := c.tx.InsertRun(c.ctx, store.Run{
			ID:           runID,
			PipelineID:   pipelineID,
			DefHash:      loaded.Hash,
			Inputs:       raw,
			Status:       store.RunWorking,
			CurrentStage: def.Start,
			Priority:     priority,
			CreatedAt:    c.now,
			UpdatedAt:    c.now,
		})
		if err != nil {
			return err
		}
		if err := c.appendTransition(store.Transition{
			RunID: runID, To: string(store.RunWorking), Event: "run_created", Actor: actor,
		}, object("pipeline", pipelineID, "hash", loaded.Hash)); err != nil {
			return err
		}
		rc, err := c.runOf(run)
		if err != nil {
			return err
		}
		return rc.enter(def.Start, actor)
	})
	if err != nil {
		return "", err
	}
	return runID, nil
}

// holdsPolicy refuses a provider policy the harness cannot hold a run to:
// any but fleet needs the provider each turn ran on. Only such a policy
// reads the capabilities, so a fleet run starts while the harness is down.
func (e *Engine) holdsPolicy(ctx context.Context, pipelineID string, p format.Providers) error {
	if p.Policy != format.PolicySubscription && p.Policy != format.PolicyAllow {
		return nil
	}
	caps, err := e.capabilities(ctx)
	if err != nil {
		return err
	}
	if reason, refused := limits.RuntimeUnreported(p, caps); refused {
		return refuse(ErrInvalid, "pipeline %s cannot start: %s", pipelineID, reason)
	}
	return nil
}

// normalInputs reads inputs once into a JSON value, checks it against the
// definition, and returns it as the run stores it.
func normalInputs(def *format.Definition, inputs any) ([]byte, error) {
	if inputs == nil {
		inputs = format.NewObject()
	}
	raw, err := format.EncodeJSON(inputs)
	if err != nil {
		return nil, refuse(ErrInvalid, "invalid inputs: %s", err)
	}
	v, err := format.DecodeJSON(raw)
	if err != nil {
		return nil, refuse(ErrInvalid, "invalid inputs: %s", err)
	}
	var problems []string
	switch _, isObject := v.(*format.Object); {
	case def.Inputs != nil:
		if problems, err = format.ValidateJSON(def.Inputs, v, ""); err != nil {
			return nil, refuse(ErrInvalid, "%s", err)
		}
	case !isObject:
		problems = []string{"inputs must be an object"}
	}
	if len(problems) > 0 {
		return nil, refuse(ErrInvalid, "invalid inputs: %s", strings.Join(problems[:min(len(problems), maxProblemsShown)], "; "))
	}
	return raw, nil
}

// StatusView is a run as Status reads it.
type StatusView struct {
	Run store.Run
	// Live is the run's live stage run (submitted, working or
	// input_required); nil when it has none.
	Live *store.StageRun
	// Gate is the live stage run's gate; nil when it has none.
	Gate *store.Gate
	// Question is what the live stage run's turn asks while it waits on a
	// person, as the log keeps it; nil when it does not wait on one.
	Question *string
	// Transitions are the run's last 20, oldest first.
	Transitions []store.Transition
}

// Status reads a run: the run, its live stage run and that stage run's
// gate or the question its waiting turn asks, and its last 20
// transitions. A run the store does not hold wraps
// ErrUnknownRun.
func (e *Engine) Status(ctx context.Context, runID string) (StatusView, error) {
	var view StatusView
	err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		run, ok, err := tx.Run(ctx, runID)
		if err != nil {
			return err
		}
		if !ok {
			return refuse(ErrUnknownRun, "unknown run %s", runID)
		}
		view.Run = run
		if view.Transitions, err = tx.Transitions(ctx, runID, statusTransitions); err != nil {
			return err
		}
		live, ok, err := tx.LiveStageRun(ctx, runID)
		if err != nil || !ok {
			return err
		}
		view.Live = &live
		if waitingTurn(live, run) {
			q, err := recordedQuestion(ctx, tx, live.ID)
			if err != nil {
				return err
			}
			view.Question = &q
		}
		gate, ok, err := tx.Gate(ctx, live.ID)
		if err != nil || !ok {
			return err
		}
		view.Gate = &gate
		return nil
	})
	if err != nil {
		return StatusView{}, err
	}
	return view, nil
}

// runStatuses are the run statuses Runs filters by, in the order its error
// lists them.
var runStatuses = []store.RunStatus{
	store.RunWorking, store.RunInputRequired, store.RunCompleted, store.RunFailed, store.RunCanceled,
}

// Runs lists the runs f selects, in the order f asks for (see
// store.RunFilter). A limit below 1 or a status that is not a run status
// wraps ErrInvalid; any other error is the store's.
func (e *Engine) Runs(ctx context.Context, f store.RunFilter) ([]store.Run, error) {
	if f.Limit < 1 {
		return nil, refuse(ErrInvalid, "runs needs a limit of at least 1")
	}
	for _, s := range f.Status {
		if !slices.Contains(runStatuses, s) {
			names := make([]string, len(runStatuses))
			for i, n := range runStatuses {
				names[i] = string(n)
			}
			return nil, refuse(ErrInvalid, "unknown run status %q; one of %s", s, strings.Join(names, ", "))
		}
	}
	var runs []store.Run
	err := e.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		runs, err = tx.ListRuns(ctx, f)
		return err
	})
	if err != nil {
		return nil, err
	}
	return runs, nil
}
