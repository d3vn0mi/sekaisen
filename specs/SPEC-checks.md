# Spec: checks — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 1. Ports `src/checks/` (`index.ts`, `schema.ts`,
`references.ts`, `graph.ts`, `edges.ts`, `termination.ts`, `policy.ts`, `timing.ts`, `failure.ts`).

## Objective

Every check of [Checks before a run](../docs/format.md#checks-before-a-run), run over a loaded
definition, returning every finding.

## Interface

```go
type Options struct {
	Registry       *host.Registry
	Capabilities   *adapter.Capabilities // nil when the harness is unknown
	UnregisteredAs diag.Severity         // how to report a check, action or fact the registry lacks; default error
}

func Run(ctx context.Context, l *format.Loaded, o Options) ([]diag.Finding, error)
func Edges(d *format.Definition) []Edge // shared with render: every declared edge, in definition order
```

`Edge.From` is `*` for the definition's `on_cancel`; `Edge.Branch` is `NoBranch` (-1) for a plain
target; `Edge.ID()` gives the id.

`Run` keeps the TypeScript order: schema findings first, and nothing else when the definition has
no stages; then references, graph, termination, policy, timing, failure, then each host check in
registration order. An error comes only from a host check or `ctx`: as in TypeScript, where a
throwing host check rejects `runChecks`, `Run` stops and returns it. The checks read only
`Capabilities.TurnCap` (timing); no check calls `AgentTools` today, and the port adds none.

Edge ids keep the TypeScript form `<stage>.<outcome>[<branch>]`, which hosts already store.

## Success Criteria

- For every pipeline in the goldens, run with the goldens' registry and capabilities: the same
  findings in the same order, word for word.
- Each TypeScript checks test's intent is ported, the test files covered are listed in the PR, and
  each check has at least one pipeline that triggers its finding and one that does not.
