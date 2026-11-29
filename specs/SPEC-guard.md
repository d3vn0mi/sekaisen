# Spec: guard — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 1. Ports `src/guard/` (`parse.ts`, `bounds.ts`,
`eval.ts`).

## Objective

The guard language of [Guards](../docs/format.md#guards): parse a guard into a tree, list what it
references, find the bounds the termination check counts, and evaluate it against a run.

## Interface

```go
const MaxLength = 1000 // in UTF-16 code units, as TypeScript measures `src.length`
const MaxDepth  = 64

func Parse(src string) (Node, error)  // error text identical to TypeScript's
func References(n Node) Refs          // Stages and Inputs once each in first-seen order; Terms: every count, attempts and field term in source order
func Bounds(n Node) []Bound           // count/attempts terms bounded in the top-level `and`
func Eval(n Node, c Context) (bool, error)
```

`Context` supplies `Count(stage, outcome) int`, `Attempts(stage) int`, `Field(stage, path) (any,
bool)` and `Input(path) (any, bool)`. `Eval` returns an error exactly where
[Meaning](../docs/format.md#meaning) says a guard cannot be evaluated; the engine turns that into
`guard_error`. Integers are non-negative and below 2^53. Numbers from fields compare as `float64`,
as in JavaScript.

## Success Criteria

- The goldens' parse results, error messages, references and bounds reproduce for every guard in
  the conformance pipelines and the TypeScript guard tests.
- An evaluation table ports every case in the TypeScript `eval` tests.
- `FuzzParse` runs 30 s without a panic; a guard past `MaxLength` or `MaxDepth` is refused before
  it can exhaust the stack.
