// Package route is a harness that sends each call to one of several
// harnesses: a turn to its agent's harness, and a read, an abort or an
// answer to the harness whose run id it is. It lets one engine, bound to one
// store, run some agents through one system and others through another.
package route

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/d3vn0mi/sekaisen/adapter"
)

// namePattern is what a harness name must match. It holds no "/", which
// ends the prefix of a run id, and no ":", which every OpenClaw run id has
// in its first word.
var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// Options are the harnesses a Router sends calls to.
type Options struct {
	// Default runs every agent Agents does not list, and answers for every
	// run id without the prefix of a named harness. Its run ids carry no
	// prefix, so ids it gave before the router existed still reach it.
	Default adapter.Harness
	// Backends are the named harnesses. Their run ids carry the prefix
	// "<name>/".
	Backends map[string]adapter.Harness
	// Agents maps an agent to the name of the harness that runs it.
	Agents map[string]string
}

// Router is an adapter.Harness over several harnesses. It also implements
// adapter.Aborter and adapter.Responder, passing each call on to a harness
// that implements it.
type Router struct {
	def      adapter.Harness
	backends map[string]adapter.Harness
	names    []string // sorted
	agents   map[string]string
}

var (
	_ adapter.Harness   = (*Router)(nil)
	_ adapter.Aborter   = (*Router)(nil)
	_ adapter.Responder = (*Router)(nil)
)

// New returns a Router over o, or why o cannot make one.
func New(o Options) (*Router, error) {
	if o.Default == nil {
		return nil, errors.New("route: Options.Default is required")
	}
	r := &Router{def: o.Default, backends: map[string]adapter.Harness{}, agents: map[string]string{}}
	for _, name := range slices.Sorted(maps.Keys(o.Backends)) {
		if !namePattern.MatchString(name) {
			return nil, fmt.Errorf("route: the harness name %q must match %s", name, namePattern)
		}
		if o.Backends[name] == nil {
			return nil, fmt.Errorf("route: harness %s is nil", name)
		}
		r.backends[name] = o.Backends[name]
		r.names = append(r.names, name)
	}
	for _, agent := range slices.Sorted(maps.Keys(o.Agents)) {
		name := o.Agents[agent]
		if agent == "" {
			return nil, errors.New("route: an agent name is empty")
		}
		if _, ok := r.backends[name]; !ok {
			return nil, fmt.Errorf("route: agent %q names harness %q, which Options.Backends does not hold", agent, name)
		}
		r.agents[agent] = name
	}
	return r, nil
}

// forAgent is the harness that runs agent and its name, "" for the
// default.
func (r *Router) forAgent(agent string) (adapter.Harness, string) {
	if name, ok := r.agents[agent]; ok {
		return r.backends[name], name
	}
	return r.def, ""
}

// forRun is the harness that gave runID, its name ("" for the default) and
// the id that harness knows it by.
func (r *Router) forRun(runID string) (adapter.Harness, string, string) {
	if name, rest, ok := strings.Cut(runID, "/"); ok {
		if h, known := r.backends[name]; known {
			return h, name, rest
		}
	}
	return r.def, "", runID
}

// Capabilities merges the harnesses': the longest turn cap, the sum of the
// lanes, shared out in a lane pool per harness (its agents, the default's
// for every other agent, each with the harness's MaxConcurrent), an abort
// when any can, a runtime report only when every one reports it, and the
// default's subscription provider. AgentTools asks the agent's harness; it
// is nil when no harness can tell. A harness's own lane pools are not
// kept, and a pool follows the agents' mapping now: a turn a harness runs
// for an agent mapped elsewhere since counts in the agent's new pool. A
// harness with no lanes (MaxConcurrent 0) never starts its agents' turns.
func (r *Router) Capabilities(ctx context.Context) (adapter.Capabilities, error) {
	caps, err := r.def.Capabilities(ctx)
	if err != nil {
		return adapter.Capabilities{}, err
	}
	tools := map[string]func(context.Context, string) ([]string, error){"": caps.AgentTools}
	anyTools := caps.AgentTools != nil
	rest := adapter.LanePool{MaxConcurrent: caps.MaxConcurrent}
	caps.LanePools = nil
	for _, name := range r.names {
		c, err := r.backends[name].Capabilities(ctx)
		if err != nil {
			return adapter.Capabilities{}, fmt.Errorf("route: harness %s: %w", name, err)
		}
		// A harness that runs no agent, kept so its run ids still reach it,
		// gets no pool: one naming no agent would be every other agent's.
		if agents := r.agentsOf(name); len(agents) > 0 {
			caps.LanePools = append(caps.LanePools, adapter.LanePool{Agents: agents, MaxConcurrent: c.MaxConcurrent})
		}
		caps.TurnCap = max(caps.TurnCap, c.TurnCap)
		caps.MaxConcurrent += c.MaxConcurrent
		caps.CanAbort = caps.CanAbort || c.CanAbort
		caps.ReportsRuntime = caps.ReportsRuntime && c.ReportsRuntime
		tools[name] = c.AgentTools
		anyTools = anyTools || c.AgentTools != nil
	}
	caps.LanePools = append(caps.LanePools, rest)
	caps.AgentTools = nil
	if anyTools {
		caps.AgentTools = func(ctx context.Context, agent string) ([]string, error) {
			_, name := r.forAgent(agent)
			if fn := tools[name]; fn != nil {
				return fn(ctx, agent)
			}
			return nil, nil
		}
	}
	return caps, nil
}

// agentsOf is the agents the harness name runs, sorted.
func (r *Router) agentsOf(name string) []string {
	var agents []string
	for agent, n := range r.agents {
		if n == name {
			agents = append(agents, agent)
		}
	}
	slices.Sort(agents)
	return agents
}

// OpenSession opens the session on the agent's harness.
func (r *Router) OpenSession(ctx context.Context, agent, key string) error {
	h, _ := r.forAgent(agent)
	return h.OpenSession(ctx, agent, key)
}

// StartTurn starts the turn on the agent's harness, with at most that
// harness's own turn cap (the merged one is the longest of all), and
// returns its run id with that harness's prefix.
func (r *Router) StartTurn(ctx context.Context, p adapter.StartTurn) (string, error) {
	h, name := r.forAgent(p.Agent)
	caps, err := h.Capabilities(ctx)
	if err != nil {
		return "", fmt.Errorf("route: the capabilities of agent %q's harness: %w", p.Agent, err)
	}
	if caps.TurnCap > 0 && p.Cap > caps.TurnCap {
		p.Cap = caps.TurnCap
	}
	id, err := h.StartTurn(ctx, p)
	if err != nil || name == "" {
		return id, err
	}
	return name + "/" + id, nil
}

// ReadRunOutcome reads the turn from the harness that gave its run id.
func (r *Router) ReadRunOutcome(ctx context.Context, runID string) (adapter.RunOutcome, error) {
	h, _, id := r.forRun(runID)
	return h.ReadRunOutcome(ctx, id)
}

// Deliver tells the session through the harness of the agent its key ends
// with.
func (r *Router) Deliver(ctx context.Context, sessionKey, message string) error {
	agent := sessionKey[strings.LastIndex(sessionKey, ":")+1:]
	h, _ := r.forAgent(agent)
	return h.Deliver(ctx, sessionKey, message)
}

// AbortTurn aborts the turn on the harness that gave its run id; a harness
// that cannot abort answers false.
func (r *Router) AbortTurn(ctx context.Context, runID string) (bool, error) {
	h, _, id := r.forRun(runID)
	a, ok := h.(adapter.Aborter)
	if !ok {
		return false, nil
	}
	return a.AbortTurn(ctx, id)
}

// Respond gives the answer to the harness that gave the run id; a harness
// that cannot take an answer refuses it.
func (r *Router) Respond(ctx context.Context, runID, answer string) error {
	h, name, id := r.forRun(runID)
	resp, ok := h.(adapter.Responder)
	if !ok {
		if name == "" {
			return errors.New("route: the default harness cannot take an answer")
		}
		return fmt.Errorf("route: harness %s cannot take an answer", name)
	}
	return resp.Respond(ctx, id, answer)
}
