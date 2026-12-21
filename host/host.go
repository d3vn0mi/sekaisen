// Package host is the registry a host program fills with its own checks,
// actions, polled facts and host checks.
//
// The engine calls these functions outside any transaction, each bounded by
// its call timeout through the context. An error ends the attempt as a turn
// error and a timeout ends it as a timeout; a fact backs off instead.
package host

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
)

// StageCtx is what a host function sees about the stage it runs for.
type StageCtx struct {
	RunID  string
	Stage  string
	Inputs any
	Now    time.Time
	// Field returns a field a finished stage reported.
	Field func(stage, name string) (any, bool)
	// Stages returns the fields of every stage that has completed in the
	// run, from its latest completion, keyed by stage id. Each call returns
	// a fresh copy.
	Stages func() map[string]any
}

// CheckFunc returns the name of the outcome to follow.
type CheckFunc func(ctx context.Context, sc StageCtx) (string, error)

// ActionFunc performs an action. idempotencyKey is the same when one
// attempt's call is made again, as after a restart, and new for each
// attempt: a retry has its own.
type ActionFunc func(ctx context.Context, sc StageCtx, idempotencyKey string) error

// FactFunc reports a polled fact.
type FactFunc func(ctx context.Context, sc StageCtx) (bool, error)

// HostCheck is a host's own verification of a definition, reported as
// findings.
type HostCheck func(ctx context.Context, def *format.Definition, loaded *format.Loaded) ([]diag.Finding, error) //nolint:revive // the name is part of the host API

// Registry holds the registered functions. The zero Registry is empty and
// ready to use. It is safe for concurrent reads once filled; registration
// is not synchronised.
//
// Every function is called with a ctx that ends when the engine's call
// timeout passes, and must return once it ends. Go cannot stop a function
// that does not: the engine stops waiting for it, reports it once through
// its OnError, and the function's goroutine runs on until it returns.
type Registry struct {
	checks     map[string]CheckFunc
	actions    map[string]ActionFunc
	facts      map[string]FactFunc
	hostChecks []HostCheck
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{}
}

// register adds fn to *m, creating the map on first use so that the zero
// Registry works.
func register[F any](m *map[string]F, kind, name string, fn F, isNil bool) error {
	if isNil {
		return fmt.Errorf("register %s %q: function is nil", kind, name)
	}
	if _, dup := (*m)[name]; dup {
		return fmt.Errorf("register %s %q: %w", kind, name, ErrDuplicate)
	}
	if *m == nil {
		*m = map[string]F{}
	}
	(*m)[name] = fn
	return nil
}

// ErrDuplicate is wrapped by the error a second registration of a name returns.
var ErrDuplicate = errors.New("already registered")

// RegisterCheck registers a check under name. A duplicate name or a nil
// function is an error.
func (r *Registry) RegisterCheck(name string, fn CheckFunc) error {
	return register(&r.checks, "check", name, fn, fn == nil)
}

// RegisterAction registers an action under name. A duplicate name or a nil
// function is an error.
func (r *Registry) RegisterAction(name string, fn ActionFunc) error {
	return register(&r.actions, "action", name, fn, fn == nil)
}

// RegisterFact registers a fact under name. A duplicate name or a nil
// function is an error.
func (r *Registry) RegisterFact(name string, fn FactFunc) error {
	return register(&r.facts, "fact", name, fn, fn == nil)
}

// AddHostCheck appends a host check; host checks run in registration order.
// A nil function is ignored.
func (r *Registry) AddHostCheck(fn HostCheck) {
	if fn != nil {
		r.hostChecks = append(r.hostChecks, fn)
	}
}

// Check looks up a registered check.
func (r *Registry) Check(name string) (CheckFunc, bool) {
	fn, ok := r.checks[name]
	return fn, ok
}

// Action looks up a registered action.
func (r *Registry) Action(name string) (ActionFunc, bool) {
	fn, ok := r.actions[name]
	return fn, ok
}

// Fact looks up a registered fact.
func (r *Registry) Fact(name string) (FactFunc, bool) {
	fn, ok := r.facts[name]
	return fn, ok
}

// HostChecks returns the host checks in registration order.
func (r *Registry) HostChecks() []HostCheck {
	return append([]HostCheck(nil), r.hostChecks...)
}
