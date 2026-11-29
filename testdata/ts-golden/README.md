# TypeScript goldens

What the TypeScript reference build says about every conformance pipeline and test fixture. The Go
packages are checked against these files word for word. **Do not edit them by hand**: change the
TypeScript reference or the generator and regenerate.

## Regenerate

```sh
npm ci && npm run build
node scripts/ts-golden.mjs
```

The script deletes this folder and writes it again. It is deterministic: a sorted file walk, no
timestamps, no machine paths. Running it twice gives no diff.

## Contents

16 pipelines: 9 conformance cases and 7 test fixtures. Each has a folder
`<source>/<name>/` with:

| File | What it holds |
|------|---------------|
| `problems.json` | `loadDefinitionSync(file).problems`, in order. A problem starting `yaml: ` quotes the YAML parser after that prefix; compare its prefix only. |
| `hash.txt` | `loaded.hash` and a newline. |
| `definition.json` | `JSON.stringify(loaded.def, null, 2)`, key order as TypeScript inserts it. |
| `findings.json` | `runChecks` with capabilities `{"turnCapMs":1800000,"maxConcurrent":4,"canAbort":true}`. |
| `findings-nocaps.json` | `runChecks` with no capabilities. |
| `mermaid.mmd` | `renderMermaid(def)`. |
| `mermaid-run.mmd` | `renderMermaid(def, {current, taken})`: `current` is the definition's `start`; `taken` holds the id (`edgeId` of `src/checks/edges.ts`) of the first edge of `edgesOf(def)` that leaves `start`, or nothing when no edge leaves it. |

Both `runChecks` calls use a registry holding every check, action and poll fact the definition
names (as functions that are never called), no host checks, and the default `unregisteredAs`.
JSON files are `JSON.stringify(value, null, 2)` plus a newline.

`guards.json` has one entry per distinct guard source, sorted by UTF-16 code unit: `source`;
`from`, where it was found; then either `ast` (`parseGuard`'s tree; the TypeScript tree keeps
no positions besides each node's `text`), `references` (`guardReferences`) and `bounds`
(`guardBounds`), or `error` (the `GuardSyntaxError` message) and `column`. Fields that do not
apply are `null`. 49 guards: the branch guards of the pipelines below, the 46 string
literals that `test/unit/guard/guard.test.ts` passes to `parseGuard`, `run` or `b` (both parse their
argument), and the 5 cases that file builds with expressions, rebuilt the same way.

## Pipelines

| Golden | Source | Problems | Findings | Taken edge |
|--------|--------|----------|----------|------------|
| `conformance/cancel` | `conformance/cases/cancel/pipeline.yaml` | 0 | 1 | `draft.drafted` |
| `conformance/cancel-at-gate` | `conformance/cases/cancel-at-gate/pipeline.yaml` | 0 | 1 | `draft.drafted` |
| `conformance/continuation` | `conformance/cases/continuation/pipeline.yaml` | 0 | 1 | `draft.drafted` |
| `conformance/fix-loop-cap` | `conformance/cases/fix-loop-cap/pipeline.yaml` | 0 | 1 | `draft.drafted` |
| `conformance/gate-timeout` | `conformance/cases/gate-timeout/pipeline.yaml` | 0 | 1 | `review.approve` |
| `conformance/happy` | `conformance/cases/happy/pipeline.yaml` | 0 | 1 | `draft.drafted` |
| `conformance/lost-retry` | `conformance/cases/lost-retry/pipeline.yaml` | 0 | 1 | `draft.drafted` |
| `conformance/poll-gate` | `conformance/cases/poll-gate/pipeline.yaml` | 0 | 1 | `open_request.next` |
| `conformance/usage-pause` | `conformance/cases/usage-pause/pipeline.yaml` | 0 | 1 | `draft.drafted` |
| `fixtures/check-cycle` | `test/fixtures/defs/check-cycle/pipeline.yaml` | 0 | 2 | `c1.x` |
| `fixtures/deploy-merge` | `test/fixtures/defs/deploy-merge/pipeline.yaml` | 0 | 3 | `c.go` |
| `fixtures/deploy-ungated` | `test/fixtures/defs/deploy-ungated/pipeline.yaml` | 0 | 2 | `check.ready` |
| `fixtures/fix-loop` | `test/fixtures/defs/fix-loop/pipeline.yaml` | 0 | 1 | `draft.drafted` |
| `fixtures/hosted` | `test/fixtures/defs/hosted/pipeline.yaml` | 0 | 1 | `c.yes` |
| `fixtures/review-loop` | `test/fixtures/defs/review-loop/pipeline.yaml` | 0 | 1 | `draft.drafted` |
| `fixtures/unbounded` | `test/fixtures/defs/unbounded/pipeline.yaml` | 0 | 2 | `a.ok` |

## Files read but not recorded

Every other file under `conformance/cases/` and `test/fixtures/defs/`:

| File | Why |
|------|-----|
| `conformance/cases/cancel/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/cancel/briefs/publish.md` | a brief, read through its pipeline |
| `conformance/cases/cancel/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/cancel/script.yaml` | the case's run script, not a definition |
| `conformance/cases/cancel-at-gate/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/cancel-at-gate/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/cancel-at-gate/script.yaml` | the case's run script, not a definition |
| `conformance/cases/continuation/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/continuation/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/continuation/script.yaml` | the case's run script, not a definition |
| `conformance/cases/fix-loop-cap/briefs/check.md` | a brief, read through its pipeline |
| `conformance/cases/fix-loop-cap/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/fix-loop-cap/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/fix-loop-cap/script.yaml` | the case's run script, not a definition |
| `conformance/cases/gate-timeout/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/gate-timeout/script.yaml` | the case's run script, not a definition |
| `conformance/cases/happy/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/happy/briefs/publish.md` | a brief, read through its pipeline |
| `conformance/cases/happy/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/happy/script.yaml` | the case's run script, not a definition |
| `conformance/cases/lost-retry/briefs/check.md` | a brief, read through its pipeline |
| `conformance/cases/lost-retry/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/lost-retry/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/lost-retry/script.yaml` | the case's run script, not a definition |
| `conformance/cases/poll-gate/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/poll-gate/script.yaml` | the case's run script, not a definition |
| `conformance/cases/usage-pause/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/usage-pause/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/usage-pause/script.yaml` | the case's run script, not a definition |
| `test/fixtures/defs/deploy-merge/briefs/step.md` | a brief, read through its pipeline |
| `test/fixtures/defs/deploy-ungated/briefs/release.md` | a brief, read through its pipeline |
| `test/fixtures/defs/fix-loop/briefs/check.md` | a brief, read through its pipeline |
| `test/fixtures/defs/fix-loop/briefs/draft.md` | a brief, read through its pipeline |
| `test/fixtures/defs/fix-loop/scripts/happy.yaml` | a simulate script, not a definition |
| `test/fixtures/defs/fix-loop/scripts/stuck.yaml` | a simulate script, not a definition |
| `test/fixtures/defs/review-loop/briefs/check.md` | a brief, read through its pipeline |
| `test/fixtures/defs/review-loop/briefs/draft.md` | a brief, read through its pipeline |
| `test/fixtures/defs/review-loop/expected.mmd` | a hand-checked render golden; mermaid.mmd of this fixture must equal it |
| `test/fixtures/defs/unbounded/briefs/a.md` | a brief, read through its pipeline |

No pipeline is left out. A shorthand field named `__proto__`, which the TypeScript loader drops
from `properties`, would have to be: no source uses one.

## Author

d3vn0mi
