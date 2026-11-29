# Spec: diag — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 1.

## Objective

One diagnostic type that every check, host check and CLI report shares, in a package with no
imports from sekaisen, so `checks` and `host` can both use it without importing each other.

## Interface

```go
type Severity string // "error" | "warning" | "info"

type Finding struct {
	Check    string   // "schema", "references", "graph", "termination", "policy", "timing", "failure", or a host check's name
	Severity Severity
	Stage    string   // empty when the finding is about the whole definition
	Message  string
}
```

`Finding` marshals to JSON as `{"check","severity","stage"?,"message"}`, the TypeScript shape and
key order, with `stage` left out when empty. `HasErrors([]Finding) bool` reports whether any finding
is an error.

## Success Criteria

- The JSON form matches the TypeScript `Finding` for the goldens.
- `diag` imports nothing from the module.

## Out of Scope (Deferred)

Finding codes or positions (line and column): the format does not define them.
