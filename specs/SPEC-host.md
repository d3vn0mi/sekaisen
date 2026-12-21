# Spec: host — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 1.

## Objective

The registry a host program fills with its own checks, actions, polled facts and host checks.
It ports `src/host/registry.ts`.

## Interface

```go
type StageCtx struct {
	RunID  string
	Stage  string
	Inputs any
	Now    time.Time
	Field  func(stage, name string) (any, bool) // a field a finished stage reported
	Stages func() map[string]any                // every completed stage's latest fields, a fresh copy
}

type CheckFunc  func(ctx context.Context, sc StageCtx) (string, error) // the outcome to follow
type ActionFunc func(ctx context.Context, sc StageCtx, idempotencyKey string) error
type FactFunc   func(ctx context.Context, sc StageCtx) (bool, error)
type HostCheck  func(ctx context.Context, def *format.Definition, loaded *format.Loaded) ([]diag.Finding, error)

type Registry struct{ /* unexported maps */ }
func NewRegistry() *Registry
func (r *Registry) RegisterCheck(name string, fn CheckFunc) error   // also RegisterAction, RegisterFact
func (r *Registry) AddHostCheck(fn HostCheck)
func (r *Registry) Check(name string) (CheckFunc, bool)             // also Action, Fact
func (r *Registry) HostChecks() []HostCheck
var ErrDuplicate error // wrapped by the error a second registration of a name returns
```

Registering a name twice, or a nil function, is an error. `AddHostCheck(nil)` does nothing. The
zero `Registry` is ready to use. Names are the host's own, such as
`demo.notify`; they are not identifiers. The registry is safe for concurrent reads once filled.

The calling rules in the TypeScript comment hold, and the engine (step 2) enforces them: each call
runs outside any transaction, bounded by the engine's call timeout through `ctx`; an error ends the
attempt as `turn_error`, a timeout as `timeout`, and a fact backs off instead.

## Success Criteria

- Duplicate and nil registrations are refused, with a test for each.
- `host` imports only `format` and `diag` from the module.
