# Spec: format — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 1. Ports `src/format/` (`load.ts`,
`jsonschema.ts`, `rules.ts`, `types.ts`, `schema.json`).

## Objective

Load a pipeline file into a normalised definition, reporting every problem at once instead of
stopping at the first. [`docs/format.md`](../docs/format.md) is the contract; this module adds no
rule of its own.

## Interface

```go
type Loaded struct {
	File     string            // absolute path
	Dir      string
	Def      *Definition       // empty, never nil, when the file does not parse or fails the schema
	Hash     string            // hex SHA-256, see "The definition hash"
	Briefs   map[string]string // brief path as written -> text
	Problems []string
}

func Load(path string) (*Loaded, error) // error only when the file cannot be read
func LoadBytes(path string, data []byte, readBrief func(rel string) ([]byte, error)) (*Loaded, error)
```

`LoadBytes` lets the fuzz target and hosts load without a file system.

## Types: generated, then normalised

- `go generate` runs `go-jsonschema` over `schema/format-1.json` and writes the **raw** document
  types (`raw_gen.go`), which decode the YAML. CI fails when the generated file is stale.
- The **normalised** `Definition` is written by hand, as in TypeScript: durations become
  `time.Duration`, defaults and default retries are applied, and the field shorthand becomes a
  schema. A stage is a sealed interface (`AgentStage`, `GateStage`, `CheckStage`, `ActionStage`,
  `WaitStage`, `EndStage`).
- A test walks the schema's `$defs/stage` `oneOf` and fails unless every branch maps to exactly
  one Go stage type and every Go stage type to one branch, so a new stage type in the schema cannot
  be left unhandled.
- **Order is kept.** Stages, outcomes, inputs and fields keep their order in the YAML file
  (decoded through `yaml.Node`), because findings, edges and diagrams follow definition order. Go
  maps are never iterated to produce output.

## The schema validator

sekaisen's own validator for the subset in
[What the validator supports](../docs/format.md#what-the-validator-supports), ported from
`jsonschema.ts` with the same messages, limits (64 levels, 100,000 steps) and the refusal of
unsupported keywords and nested quantifiers. Lengths count code points
(`utf8.RuneCountInString`). Patterns compile with `regexp2` in ECMAScript mode (see the port
spec's Decisions). Field names are kept in an ordered map, so a field named `__proto__`
validates like any other: the TypeScript bug where such a field drops out of `properties` is not
ported. That is a documented difference, with a test.

## The definition hash

SHA-256 over the file's bytes, then for each brief in order `\0<path as written>\0<text>`; a file
that fails to parse hashes its bytes alone. The algorithm is unchanged, because runs are pinned to
it. A golden test pins the hash for every conformance pipeline.

## Success Criteria

- For every pipeline in the goldens: identical problems (a YAML syntax message matches up to the
  parser's own text), an identical hash and an identical normalised definition, serialised as
  ordered JSON.
- `FuzzLoad` runs 30 s without a panic, a hang or an unbounded allocation; its seed corpus holds
  every conformance pipeline and TypeScript fixture.
- `schema/format-1.json` and `src/format/schema.json` are byte-identical.

## Out of Scope (Deferred)

Line and column numbers in problems (the format does not define them). Making the hash
independent of how a brief path is spelled (that would change pinned hashes, so it needs a format
decision).
