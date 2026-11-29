# Spec: render — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 1. Ports `src/render/mermaid.ts`.

## Objective

A Mermaid `stateDiagram-v2` of a definition: one state per stage, one transition per declared edge
in definition order, end stages linked to `[*]`, and optionally the stage a run is in and the edges
it has followed.

## Interface

```go
type Options struct {
	Current string          // stage to highlight; empty for none
	Taken   map[string]bool // edge ids a run has followed
}

func Mermaid(d *format.Definition, o Options) string
```

The output is byte-identical to TypeScript's: the same state ids (`s_<id>`, deduplicated with
`_2`, `_3`, …), the same escaping (`#59;`, `#quot;`), and guard text flattened and cut at 60
characters with `…`. The 60 counts UTF-16 code units, as JavaScript's `length` and `slice` do.

One difference is ruled stricter: a start or target that names no stage is drawn as `s_` and its id
sanitised like a stage id, where TypeScript writes the id raw, so no text in a definition can add
Mermaid lines of its own. Only diagrams of definitions with a references error change.

## Success Criteria

- Every golden diagram reproduces byte for byte, with and without `Current` and `Taken`.
- A guard containing characters outside the Basic Multilingual Plane is cut where TypeScript cuts it.
