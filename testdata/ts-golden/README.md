# TypeScript goldens

What the TypeScript reference build says about every conformance pipeline, every test fixture and
the hand-written broken definitions in `testdata/ts-golden-src/`; how it simulates every
conformance case and fixture script; and what it answers for a set of broken scripts, reset
phrases and JSON texts. The Go packages are checked against these files word for word. **Do not edit them by hand**: change the
TypeScript reference or the generator and regenerate.

## Regenerate

```sh
npm ci && npm run build
node scripts/ts-golden.mjs
```

The script deletes this folder and writes it again. It is deterministic: a sorted file walk, no
timestamps, no machine paths. Running it twice gives no diff.

Its input `testdata/ts-golden-src/` is written by hand: one folder per broken definition, with
neutral roles and `demo.` host names; `scripts/`, the broken simulation scripts; and the input
tables `resets.json` and `json-values.json`. `briefs-escape/briefs/link.md` is a symbolic link out of
its pipeline's folder; a checkout without symbolic links turns it into a plain file and changes
that golden.

## Contents

33 pipelines: 9 conformance cases (`conformance/`), 7 test fixtures (`fixtures/`) and
17 broken definitions (`negative/`). Each has a folder
`<source>/<name>/` with:

| File | What it holds |
|------|---------------|
| `problems.json` | `loadDefinitionSync(file).problems`, in order. A problem starting `yaml: ` quotes the YAML parser after that prefix; compare its prefix only. |
| `hash.txt` | `loaded.hash` and a newline. |
| `definition.json` | `JSON.stringify(loaded.def, null, 2)`, key order as TypeScript inserts it. |
| `findings.json` | `runChecks` with the full registry and capabilities `{"turnCapMs":1800000,"maxConcurrent":4,"canAbort":true}`. |
| `findings-nocaps.json` | The same with no capabilities. |
| `findings-smallcap.json` | The same with capabilities `{"turnCapMs":60000,"maxConcurrent":4,"canAbort":true}`, so a turn cap above a minute is reported. |
| `findings-unregistered.json` | An empty registry and the first capabilities: every check, action and fact is reported as not registered, as an error. |
| `findings-unregistered-warn.json` | The same with `unregisteredAs: "warning"`. |
| `mermaid.mmd` | `renderMermaid(def)`. Written as UTF-8 by Node: where the 60-unit guard cut splits a surrogate pair, the lone surrogate is written as U+FFFD (`negative/render-guards`). |
| `mermaid-run.mmd` | `renderMermaid(def, {current, taken})`: `current` is the definition's `start`; `taken` holds the id (`edgeId` of `src/checks/edges.ts`) of the first edge of `edgesOf(def)` that leaves `start`, or nothing when no edge leaves it. |

The full registry holds every check, action and poll fact the definition names (as functions that
are never called). No run has host checks; `unregisteredAs` is the default except where stated.
JSON files are `JSON.stringify(value, null, 2)` plus a newline.

`guards.json` has one entry per distinct guard source, sorted by UTF-16 code unit: `source`;
`from`, where it was found; then either `ast` (`parseGuard`'s tree; the TypeScript tree keeps
no positions besides each node's `text`), `references` (`guardReferences`) and `bounds`
(`guardBounds`), or `error` (the `GuardSyntaxError` message) and `column`. Fields that do not
apply are `null`. 67 guards: the branch guards of the pipelines below, the 46 string
literals that `test/unit/guard/guard.test.ts` passes to `parseGuard`, `run` or `b` (both parse their
argument), and the 5 cases that file builds with expressions, rebuilt the same way.

## Message coverage

Every message the TypeScript code can emit from `src/format/`, `src/checks/` and
`src/guard/parse.ts`, and the goldens that record it. The table has 112 rows for 108 distinct message templates: a
template a check reports as an error or a warning has a row for each, and a template two sites emit
(`brief <path>: cannot be read`) has a row for each site. 101 rows are recorded; 11 cannot be
produced from a definition file, for the reason given. The `schema/error` row is every load
problem again, as a finding. The generator fails when a listed golden does not record its row's
message, or when a golden records a message no row describes. Kind `problem` is a load problem,
`guard` a `parseGuard` error in `guards.json`, and `<check>/<severity>` a finding in one of
the `findings*.json` runs. A message quoting a third-party engine matches up to that quote only:
the YAML parser's text after `yaml: `, and the JavaScript regular expression engine's text after
`invalid pattern: `. The second comes from the V8 bundled with Node, so regenerating on another
Node major can change it.

A duration too long for a double (`negative/duration-overflow`) loads as `Infinity`, which
`definition.json` writes as `null` and the timing check prints as `Infinitys`.

| # | Site | Message | Kind | Recorded in |
|---|------|---------|------|-------------|
| 1 | `src/format/load.ts` | `yaml: <parser message>` | problem | `negative/yaml-syntax` |
| 2 | `src/format/load.ts` | `: must be object` | problem | `negative/not-object` |
| 3 | `src/format/load.ts` | `schema: <validator error>` | problem | `negative/schema-steps` |
| 4 | `src/format/load.ts` | `stage id <id> is reserved` | problem | `negative/schema-stages` |
| 5 | `src/format/load.ts` | `/stages/<id>: must be object` | problem | `negative/schema-stages` |
| 6 | `src/format/load.ts` | `stage <id>: type <type> is reserved for a later format` | problem | `negative/schema-stages` |
| 7 | `src/format/load.ts` | `stage <id>: unknown type <JSON.stringify(type)>` | problem | `negative/schema-stages` |
| 8 | `src/format/load.ts` | `stage <id>: outcome name <name> is reserved` | problem | `negative/schema-stages` |
| 9 | `src/format/load.ts` | `stage <id>: a gate has either who: operator or poll, not both` | problem | `negative/schema-stages` |
| 10 | `src/format/load.ts` | `stage <id>: a gate needs who: operator or poll` | problem | `negative/schema-stages` |
| 11 | `src/format/load.ts` | `stage <id>: a poll gate declares exactly one outcome` | problem | `negative/schema-stages` |
| 12 | `src/format/load.ts` | `stage <id>: a wait has either for or until` | problem | `negative/schema-stages` |
| 13 | `src/format/load.ts` | `/inputs: <schema problem>` | problem | `negative/bad-schemas` |
| 14 | `src/format/load.ts` | `<where>: fields must be an object` | — | unreachable: the format schema types fields as an object, and the loader reads fields only after that schema passes |
| 15 | `src/format/load.ts, src/format/jsonschema.ts` | `<where>: unsupported field type "<spec>" for field <name>` | problem | `negative/bad-schemas` |
| 16 | `src/format/load.ts` | `outcome <name>: fields schema must be an object schema` | problem | `negative/bad-schemas` |
| 17 | `src/format/load.ts` | `<where>: <schema problem> (a full fields schema)` | problem | `negative/bad-schemas` |
| 18 | `src/format/load.ts` | `brief <path>: must be inside the pipeline's folder` | problem | `negative/briefs-escape` |
| 19 | `src/format/load.ts (the path does not resolve)` | `brief <path>: cannot be read` | problem | `negative/briefs-escape` |
| 20 | `src/format/load.ts` | `brief <path>: resolves outside the pipeline's folder` | problem | `negative/briefs-escape` |
| 21 | `src/format/load.ts (it resolves, reading fails: a folder)` | `brief <path>: cannot be read` | problem | `negative/briefs-escape` |
| 22 | `src/format/types.ts` | `invalid duration: <JSON.stringify(text)>` | — | unreachable: the format schema's duration pattern accepts exactly the strings parseDuration does |
| 23 | `src/format/jsonschema.ts` | `unsupported JSON Schema type: <type> (while matching a value)` | — | unreachable: checkSchema refuses an unknown type before any value is matched |
| 24 | `src/format/jsonschema.ts` | `<path>: unsupported $ref: <ref> (only #/$defs/<name>)` | problem | `negative/bad-schemas` |
| 25 | `src/format/jsonschema.ts` | `<path>: unresolved $ref: <ref>` | problem | `negative/bad-schemas` |
| 26 | `src/format/jsonschema.ts` | `<path>: schema nesting deeper than 64 (checking a schema)` | problem | `negative/bad-schemas` |
| 27 | `src/format/jsonschema.ts` | `<path>: must be a schema object` | problem | `negative/bad-schemas` |
| 28 | `src/format/jsonschema.ts` | `<path>: unsupported JSON Schema keyword: <key>` | problem | `negative/bad-schemas` |
| 29 | `src/format/jsonschema.ts` | `<path>/properties\|$defs: must be an object of schemas` | problem | `negative/bad-schemas` |
| 30 | `src/format/jsonschema.ts` | `<path>/oneOf\|anyOf: must be an array of schemas` | problem | `negative/bad-schemas` |
| 31 | `src/format/jsonschema.ts` | `<path>/type: must be a type name or a non-empty array` | problem | `negative/bad-schemas` |
| 32 | `src/format/jsonschema.ts` | `<path>/type: must be a type name or an array of them` | problem | `negative/bad-schemas` |
| 33 | `src/format/jsonschema.ts` | `<path>/type: unsupported JSON Schema type: <type>` | problem | `negative/bad-schemas` |
| 34 | `src/format/jsonschema.ts` | `<path>/required: must be an array of strings` | problem | `negative/bad-schemas` |
| 35 | `src/format/jsonschema.ts` | `<path>/enum: must be an array` | problem | `negative/bad-schemas` |
| 36 | `src/format/jsonschema.ts` | `<path>/minimum\|maximum: must be a number` | problem | `negative/bad-schemas` |
| 37 | `src/format/jsonschema.ts` | `<path>/minLength\|maxLength\|minItems\|maxItems: must be a non-negative integer` | problem | `negative/bad-schemas` |
| 38 | `src/format/jsonschema.ts` | `<path>/pattern: must be a string` | problem | `negative/bad-schemas` |
| 39 | `src/format/jsonschema.ts` | `<path>/pattern: pattern has nested quantifiers` | problem | `negative/bad-schemas` |
| 40 | `src/format/jsonschema.ts` | `<path>/pattern: invalid pattern: <regular expression engine message>` | problem | `negative/bad-schemas` |
| 41 | `src/format/jsonschema.ts` | `<path>/$ref: must be a string` | problem | `negative/bad-schemas` |
| 42 | `src/format/jsonschema.ts` | `<path>/items: must be a schema` | problem | `negative/bad-schemas` |
| 43 | `src/format/jsonschema.ts` | `<path>/propertyNames: must be a schema` | problem | `negative/bad-schemas` |
| 44 | `src/format/jsonschema.ts` | `<path>: schema nesting deeper than 64 (evaluating a value)` | — | unreachable: only the format schema is evaluated while loading; it has no recursive or cyclic $ref and nests far less than 64 deep, and an inputs or fields schema is only checked at load, never evaluated |
| 45 | `src/format/jsonschema.ts` | `<path>: schema evaluation too large (over 100000 steps)` | problem | `negative/schema-steps` |
| 46 | `src/format/jsonschema.ts` | `<path>: $ref cycle at <ref>` | — | unreachable: only the format schema is evaluated while loading; it has no recursive or cyclic $ref and nests far less than 64 deep, and an inputs or fields schema is only checked at load, never evaluated |
| 47 | `src/format/jsonschema.ts` | `<path>: must be <type>[ or <type>…]` | problem | `negative/schema-top` |
| 48 | `src/format/jsonschema.ts` | `<path>: must be one of <JSON enum>` | problem | `negative/schema-stages` |
| 49 | `src/format/jsonschema.ts` | `<path>: must equal <JSON const>` | problem | `negative/schema-top` |
| 50 | `src/format/jsonschema.ts` | `<path>: must match at least one of anyOf` | — | unreachable: the format schema uses no anyOf |
| 51 | `src/format/jsonschema.ts` | `<path>: must match exactly one of oneOf (matched <n>)` | problem | `negative/schema-top` |
| 52 | `src/format/jsonschema.ts` | `<path>: must be >= <minimum>` | problem | `negative/schema-top`, `negative/schema-stages` |
| 53 | `src/format/jsonschema.ts` | `<path>: must be <= <maximum>` | — | unreachable: the format schema uses no maximum |
| 54 | `src/format/jsonschema.ts` | `<path>: must have at least <n> characters` | problem | `negative/schema-top`, `negative/schema-stages` |
| 55 | `src/format/jsonschema.ts` | `<path>: must have at most <n> characters` | — | unreachable: the format schema uses no maxLength |
| 56 | `src/format/jsonschema.ts` | `<path>: must match pattern <pattern>` | problem | `negative/schema-top`, `negative/schema-stages` |
| 57 | `src/format/jsonschema.ts` | `<path>: must have at least <n> items` | — | unreachable: both minItems of the format schema (providers.allow, a branch list) sit inside a oneOf, which reports only its own message |
| 58 | `src/format/jsonschema.ts` | `<path>: must have at most <n> items` | — | unreachable: the format schema uses no maxItems |
| 59 | `src/format/jsonschema.ts` | `<path>/<name>: is required` | problem | `negative/schema-top`, `negative/schema-stages` |
| 60 | `src/format/jsonschema.ts` | `<path>/<name>: property name <message>` | problem | `negative/schema-stages` |
| 61 | `src/format/jsonschema.ts` | `<path>/<name>: unexpected property` | problem | `negative/schema-top`, `negative/schema-stages` |
| 62 | `src/checks/schema.ts` | `<each load problem, as a finding>` | schema/error | `negative/schema-top`, `negative/bad-schemas` |
| 63 | `src/checks/references.ts` | `start: stage <id> does not exist` | references/error | `negative/refs-targets` |
| 64 | `src/checks/references.ts` | `onCancel: target <id> does not exist` | references/error | `negative/refs-targets` |
| 65 | `src/checks/references.ts` | `stage <id> outcome <name>: next target <id> does not exist` | references/error | `negative/refs-targets` |
| 66 | `src/checks/references.ts` | `stage <id> outcome <name> branch <n>: next target <id> does not exist` | references/error | `negative/refs-targets` |
| 67 | `src/checks/references.ts` | `stage <id> onTimeout: next target <id> does not exist` | references/error | `negative/refs-targets` |
| 68 | `src/checks/references.ts` | `stage <id> onExhausted: next target <id> does not exist` | references/error | `negative/refs-targets` |
| 69 | `src/checks/references.ts` | `<where>: guard counts undeclared outcome <stage>.<outcome>` | references/error | `negative/refs-guards` |
| 70 | `src/checks/references.ts` | `<where>: guard attempts names stage <id>, which is not an agent or action stage` | references/error | `negative/refs-guards` |
| 71 | `src/checks/references.ts` | `<where>: guard names unknown stage <id>` | references/error | `negative/refs-guards` |
| 72 | `src/checks/references.ts` | `<where>: <guard syntax error>` | references/error | `negative/refs-guards` |
| 73 | `src/checks/references.ts` | `check <name> is not registered by the host` | references/error | `negative/failure` |
| 74 | `src/checks/references.ts` | `check <name> is not registered by the host` | references/warning | `negative/failure` |
| 75 | `src/checks/references.ts` | `action <name> is not registered by the host` | references/error | `negative/failure` |
| 76 | `src/checks/references.ts` | `action <name> is not registered by the host` | references/warning | `negative/failure` |
| 77 | `src/checks/references.ts` | `fact <name> is not registered by the host` | references/error | `conformance/poll-gate` |
| 78 | `src/checks/references.ts` | `fact <name> is not registered by the host` | references/warning | `conformance/poll-gate` |
| 79 | `src/checks/references.ts` | `brief <path>: placeholder {{<name>}} names neither inputs nor a stage` | references/error | `negative/refs-placeholders` |
| 80 | `src/checks/references.ts` | `gate prompt: placeholder {{<name>}} names neither inputs nor a stage` | references/error | `negative/refs-placeholders` |
| 81 | `src/checks/references.ts` | `<label>: placeholder {{<name>}} names stage <id>, which is not on every path to <id>` | references/warning | `negative/refs-placeholders` |
| 82 | `src/checks/references.ts` | `brief <path> does not exist` | references/error | `negative/briefs-escape` |
| 83 | `src/checks/graph.ts` | `stage <id> has no exit` | graph/error | `negative/graph` |
| 84 | `src/checks/graph.ts` | `stage <id> outcome <name> has no next` | — | unreachable: the format schema requires a next of at least one character or at least one branch |
| 85 | `src/checks/graph.ts` | `stage <id> outcome <name>: the last branch must be unconditional` | graph/error | `negative/graph` |
| 86 | `src/checks/graph.ts` | `stage <id> is not reachable from start` | graph/error | `negative/graph` |
| 87 | `src/checks/graph.ts` | `no end is reachable from stage <id>` | graph/error | `negative/graph` |
| 88 | `src/checks/termination.ts` | `cycle <id> → … → <id> is unbounded` | termination/error | `fixtures/unbounded`, `negative/refs-guards` |
| 89 | `src/checks/policy.ts` | `providers: fleet\|subscription` | policy/info | `conformance/happy`, `negative/policy-subscription` |
| 90 | `src/checks/policy.ts` | `providers: allow [<provider>, …]` | policy/info | `negative/policy-allow` |
| 91 | `src/checks/policy.ts` | `stage <id> deploys but can be reached without an operator gate: <id> → …` | policy/error | `negative/policy-subscription`, `negative/policy-allow` |
| 92 | `src/checks/failure.ts` | `stage <id>: retry.max > 0 but retry.on is empty` | failure/warning | `negative/failure` |
| 93 | `src/checks/failure.ts` | `stage <id>: retry.on lists only <endings>, which an <type> stage never ends with; an <type> ends <endings>` | failure/warning | `negative/failure` |
| 94 | `src/checks/failure.ts` | `stage <id> can fail but the pipeline has no failed end` | failure/error | `negative/failure` |
| 95 | `src/checks/timing.ts` | `stage <id> turn cap <n>s is above the harness cap <n>s` | timing/error | `negative/timing`, `negative/duration-overflow` |
| 96 | `src/checks/timing.ts` | `stage <id> deadline <n>s is below <n> turn(s) of 60s` | timing/error | `negative/timing` |
| 97 | `src/checks/timing.ts` | `stage <id> reminder <n>s is below 60s` | timing/error | `negative/timing` |
| 98 | `src/checks/timing.ts` | `stage <id> reminder <n>s is later than its timeout <n>s` | timing/error | `negative/timing` |
| 99 | `src/guard/parse.ts` | `integer too large (column <n>)` | guard | `guards.json` |
| 100 | `src/guard/parse.ts` | `unterminated string (column <n>)` | guard | `guards.json` |
| 101 | `src/guard/parse.ts` | `unknown escape (column <n>)` | guard | `guards.json` |
| 102 | `src/guard/parse.ts` | `unexpected character "<c>" (column <n>)` | guard | `guards.json` |
| 103 | `src/guard/parse.ts` | `expected "(" (column <n>)` | guard | `guards.json` |
| 104 | `src/guard/parse.ts` | `expected ")" (column <n>)` | guard | `guards.json` |
| 105 | `src/guard/parse.ts` | `expected "." (column <n>)` | guard | `guards.json` |
| 106 | `src/guard/parse.ts` | `expected a stage name (column <n>)` | guard | `guards.json` |
| 107 | `src/guard/parse.ts` | `expected an outcome name (column <n>)` | guard | `guards.json` |
| 108 | `src/guard/parse.ts` | `expected a field name (column <n>)` | guard | `guards.json` |
| 109 | `src/guard/parse.ts` | `expected a value (column <n>), from two sites: a reserved word where a value starts, and no value at all` | guard | `guards.json` |
| 110 | `src/guard/parse.ts` | `nested deeper than 64 (column <n>) (parentheses or not)` | guard | `guards.json` |
| 111 | `src/guard/parse.ts` | `unexpected input (column <n>)` | guard | `guards.json` |
| 112 | `src/guard/parse.ts` | `guard longer than 1000 characters (column 1001)` | guard | `guards.json` |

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
| `negative/bad-schemas` | `testdata/ts-golden-src/bad-schemas/pipeline.yaml` | 22 | 24 | `a.next` |
| `negative/briefs-escape` | `testdata/ts-golden-src/briefs-escape/pipeline.yaml` | 5 | 11 | `ok.done` |
| `negative/duration-overflow` | `testdata/ts-golden-src/duration-overflow/pipeline.yaml` | 0 | 2 | `long.ok` |
| `negative/failure` | `testdata/ts-golden-src/failure/pipeline.yaml` | 0 | 7 | `notify.next` |
| `negative/graph` | `testdata/ts-golden-src/graph/pipeline.yaml` | 0 | 7 | `draft.drafted[0]` |
| `negative/not-object` | `testdata/ts-golden-src/not-object/pipeline.yaml` | 1 | 1 | none |
| `negative/policy-allow` | `testdata/ts-golden-src/policy-allow/pipeline.yaml` | 0 | 4 | `review.approve` |
| `negative/policy-subscription` | `testdata/ts-golden-src/policy-subscription/pipeline.yaml` | 0 | 2 | `ship.shipped` |
| `negative/refs-guards` | `testdata/ts-golden-src/refs-guards/pipeline.yaml` | 0 | 14 | `draft.drafted[0]` |
| `negative/refs-placeholders` | `testdata/ts-golden-src/refs-placeholders/pipeline.yaml` | 0 | 6 | `first.direct` |
| `negative/refs-targets` | `testdata/ts-golden-src/refs-targets/pipeline.yaml` | 0 | 15 | none |
| `negative/render-guards` | `testdata/ts-golden-src/render-guards/pipeline.yaml` | 0 | 1 | `a-b.drafted[0]` |
| `negative/schema-stages` | `testdata/ts-golden-src/schema-stages/pipeline.yaml` | 21 | 21 | none |
| `negative/schema-steps` | `testdata/ts-golden-src/schema-steps/pipeline.yaml` | 1 | 1 | none |
| `negative/schema-top` | `testdata/ts-golden-src/schema-top/pipeline.yaml` | 8 | 8 | none |
| `negative/timing` | `testdata/ts-golden-src/timing/pipeline.yaml` | 0 | 5 | `long.ok` |
| `negative/yaml-syntax` | `testdata/ts-golden-src/yaml-syntax/pipeline.yaml` | 1 | 1 | none |

## Simulations

11 simulations: every conformance case's `script.yaml` (9) and every script under a
fixture's `scripts/` (2), each run with `simulate(loaded, parseScript(script, loaded.def))` and no
options. Each has a folder `simulate/<source>/<name>/` with:

| File | What it holds |
|------|---------------|
| `result.json` | The whole `SimulationResult`, keys in TypeScript order: `status`, `reachedEnd`, `log`, `coverage`, `problems`, `notes`, `elapsedMs`. |
| `transitions.json` | Every transition row of the run, oldest first, as the store returns it without `detail`: `id` (the store's sequence, from 1), `runId`, `stageRunId`, `fromState`, `toState`, `event`, `outcome`, `actor`, and `at` as milliseconds after the run was created. |
| `messages.json` | Every `startTurn` call the harness received, in order, resends under a known key included: `agent`, `sessionKey`, `message`, `capMs`, `idempotencyKey` (`tools` is left out). The completion token is replaced by `<token>`, before ids are replaced. |

The TypeScript engine draws ids at random (`r_` or `s_` and 12 Crockford base-32 characters).
In `transitions.json` and `messages.json` each id is replaced by `r_<n>` or `s_<n>`, numbered per
prefix in the order of first appearance: `transitions.json` read first, row by row and key by key,
then `messages.json`, call by call and key by key, inside every string. `result.json` holds no id.
Details are not recorded: the reasons they carry are messages, pinned by the engine's own tests.

| Golden | Pipeline | Script | Status | Log lines | Turns sent | Problems | Notes |
|--------|----------|--------|--------|-----------|------------|----------|-------|
| `simulate/conformance/cancel` | `conformance/cases/cancel/pipeline.yaml` | `conformance/cases/cancel/script.yaml` | canceled | 13 | 2 | 0 | 1 |
| `simulate/conformance/cancel-at-gate` | `conformance/cases/cancel-at-gate/pipeline.yaml` | `conformance/cases/cancel-at-gate/script.yaml` | canceled | 9 | 1 | 0 | 1 |
| `simulate/conformance/continuation` | `conformance/cases/continuation/pipeline.yaml` | `conformance/cases/continuation/script.yaml` | completed | 16 | 4 | 0 | 1 |
| `simulate/conformance/fix-loop-cap` | `conformance/cases/fix-loop-cap/pipeline.yaml` | `conformance/cases/fix-loop-cap/script.yaml` | failed | 17 | 4 | 0 | 0 |
| `simulate/conformance/gate-timeout` | `conformance/cases/gate-timeout/pipeline.yaml` | `conformance/cases/gate-timeout/script.yaml` | completed | 10 | 0 | 0 | 0 |
| `simulate/conformance/happy` | `conformance/cases/happy/pipeline.yaml` | `conformance/cases/happy/script.yaml` | completed | 17 | 2 | 0 | 0 |
| `simulate/conformance/lost-retry` | `conformance/cases/lost-retry/pipeline.yaml` | `conformance/cases/lost-retry/script.yaml` | failed | 15 | 4 | 0 | 0 |
| `simulate/conformance/poll-gate` | `conformance/cases/poll-gate/pipeline.yaml` | `conformance/cases/poll-gate/script.yaml` | completed | 9 | 0 | 0 | 0 |
| `simulate/conformance/usage-pause` | `conformance/cases/usage-pause/pipeline.yaml` | `conformance/cases/usage-pause/script.yaml` | completed | 11 | 4 | 0 | 0 |
| `simulate/fixtures/fix-loop/happy` | `test/fixtures/defs/fix-loop/pipeline.yaml` | `test/fixtures/defs/fix-loop/scripts/happy.yaml` | completed | 12 | 2 | 0 | 0 |
| `simulate/fixtures/fix-loop/stuck` | `test/fixtures/defs/fix-loop/pipeline.yaml` | `test/fixtures/defs/fix-loop/scripts/stuck.yaml` | failed | 29 | 6 | 0 | 0 |

## Script problems

`script-problems/<name>.json` holds the `problems` of the `ScriptError` that
`parseScript(text, def)` throws for `testdata/ts-golden-src/scripts/<name>.yaml`, in order, with
`def` the definition of `test/fixtures/defs/fix-loop/pipeline.yaml` (the one the TypeScript script tests use).
A problem starting `yaml: ` quotes the YAML parser after that prefix; compare its prefix only.
The generator fails when a broken script parses.

| Golden | Script | Problems |
|--------|--------|----------|
| `script-problems/bad-duration.json` | `testdata/ts-golden-src/scripts/bad-duration.yaml` | 7 |
| `script-problems/cancel-no-after.json` | `testdata/ts-golden-src/scripts/cancel-no-after.yaml` | 1 |
| `script-problems/cancel-scalar.json` | `testdata/ts-golden-src/scripts/cancel-scalar.yaml` | 1 |
| `script-problems/invalid-fields.json` | `testdata/ts-golden-src/scripts/invalid-fields.yaml` | 6 |
| `script-problems/invalid-inputs.json` | `testdata/ts-golden-src/scripts/invalid-inputs.yaml` | 1 |
| `script-problems/missing-inputs.json` | `testdata/ts-golden-src/scripts/missing-inputs.yaml` | 1 |
| `script-problems/not-mapping.json` | `testdata/ts-golden-src/scripts/not-mapping.yaml` | 1 |
| `script-problems/resets-without-usage-limited.json` | `testdata/ts-golden-src/scripts/resets-without-usage-limited.yaml` | 4 |
| `script-problems/scalar.json` | `testdata/ts-golden-src/scripts/scalar.yaml` | 1 |
| `script-problems/shapes.json` | `testdata/ts-golden-src/scripts/shapes.yaml` | 4 |
| `script-problems/two-kinds.json` | `testdata/ts-golden-src/scripts/two-kinds.yaml` | 5 |
| `script-problems/unknown-host.json` | `testdata/ts-golden-src/scripts/unknown-host.yaml` | 8 |
| `script-problems/unknown-keys.json` | `testdata/ts-golden-src/scripts/unknown-keys.yaml` | 6 |
| `script-problems/unknown-outcome.json` | `testdata/ts-golden-src/scripts/unknown-outcome.yaml` | 14 |
| `script-problems/yaml-syntax.json` | `testdata/ts-golden-src/scripts/yaml-syntax.yaml` | 1 |

## Reset phrases

`resets.json` has 83 rows, one per row of `testdata/ts-golden-src/resets.json`, in order:
`case`; `error`, the harness error; `now`, the input instant as `toISOString()`; `reset`,
`parseReset(error, now)` (`src/engine/classify.ts`) as `toISOString()`; and `afterMs`, `reset`
minus `now`. Zone rows read the time-zone data of the ICU bundled with Node, and ISO rows go
through V8's `Date.parse` (it reads February 30 as March 2 and drops fraction digits past the
third), so regenerating on another Node major can change them. `Intl` folds the case of a zone
name, so the lower-case zone rows read the zone they name.

## JSON values

`json-values.json` has 54 rows, one per row of `testdata/ts-golden-src/json-values.json`, in order:
`case`; `text`, a JSON text; `stringify`, `JSON.stringify(JSON.parse(text))`; and `bytes`, the
length of `stringify` in UTF-8. A lone surrogate is written as its `\uXXXX` escape by
`JSON.stringify`, so every `stringify` is well-formed UTF-16.

## Command line

`cli/` holds what `main(argv, io)` of `dist/cli/main.js` does, called in process from the repository
root with paths relative to it: for each case `{argv, code, stdout, stderr}`, in a JSON array. The
repository root in an output (a Node file error) is written `<root>`; a path a case's own argv names
(`/nonexistent/p.yaml`) is kept. The generator fails when the root, the home directory or the
temporary directory of the store still appears in a file, and when an id is raw. 98 files, 315 cases:

| File | Cases |
|------|-------|
| `cli/main.json` | No argument, `--help`, `-h`, `--help x`, an unknown command; for check, render and simulate, `--help` and each usage error: an unknown option, `--json=1`, `-x`, `-h`, a missing value, an ambiguous value, missing and extra positionals, the simulate mode and count errors. |
| `cli/check/<source>/<name>.json` | `check <file>` and `check --json <file>` for each of the 33 pipelines. `cli/check/mixed.json`: a clean file, a broken one and `/nonexistent/p.yaml` in one call. |
| `cli/render/<source>/<name>.json` | `render <file>` and `render <file> --current <start stage>`, for each pipeline with no load problem. `cli/render/errors.json`: an unknown stage, `constructor` (the reference reads it as a stage of every object), a missing file. |
| `cli/simulate/<source>/<name>.json` | `simulate <file> --script <script>`, text and `--json`, for each simulation. `cli/simulate/errors.json`: each broken script of `testdata/ts-golden-src/scripts/`, a missing pipeline and a missing script. |
| `cli/explore/<source>/<name>.json` | `simulate <file> --explore`, text and `--json`, for each conformance case and fixture and the 5 hand-written definitions (source `handwritten`); the fixtures also at `--max-depth 0`, `--max-paths 3` and `--max-steps 1`, text and JSON; `slow-merge` also at `--max-depth 8 --max-steps 15`, text and JSON. |
| `cli/store/*.json` | The store scenario below: `runs.json` (plain, one status, two statuses by two flags and by a comma, a status no run has, `--limit 1`, `--json`), `status.json` (each run as text, `--json`, `--mermaid` and both, and an unknown run) and `control-chars.json` (the text and JSON of both runs of a store whose agent-derived text holds control characters). |

Three of the hand-written explore definitions in `testdata/ts-golden-src/explore/` are the edits
`explore.test.ts` makes to a definition in memory, written as files with a copy of their fixture's
`briefs/`: `review-loop-no-end` (a failing guard: a `no_end` path), `deploy-ungated-timeout` (a gate's
timeout leading to a deploy: a `policy` path through `review:~timeout`) and `review-loop-unsatisfiable`
(fields no minimal value satisfies: `<file>: error explore check:fail: field url: no minimal string matches pattern ^https://`).
The generator checks that each file loads to its in-memory edit, and that its result is what its test expects.
Two more pin the pruning where no fixture does, each written for it: `gated-merge` (an operator gate,
then two ways into `m`, one through a deploy: 36 clean paths, because a deploy entered after the
operator's answer does not split the state at `m`) and `slow-merge` (a slow poll-gate way and a fast
way into `m`: 20 paths at `--max-depth 8 --max-steps 15`, because a state branched once is not
branched again by a later path with ticks to spare). The generator checks those counts.
They are no pipelines of the 33 above and have no folder of findings.

**The store scenario.** The generator writes the store of `test/unit/cli/store-fixture.ts` with the
TypeScript engine on a temporary SQLite file: a virtual clock at 1700000000000 ms, the fake adapter, the
`fix-loop` fixture, one run that completes after a drafter turn reporting `demo-provider` and
`demo-model`, and a minute later a run held at the review gate after three failed checks. Run ids are
replaced by the generator's `r_<n>` numbering, one numbering per store, in the order of first appearance
(argv, then stdout, then stderr, case by case). `argv` holds `<store>` for the file's path: the Go test
rebuilds each call with its own store and ids, and compares stdout, stderr and the exit code only.

`simulate/explore/<name>-noprune.json` holds the library's `explore(loaded, {maxDepth: 3, maxPaths:
100000, prune: false})` for the six fixtures of the pruning test (`review-loop`, `fix-loop`, `deploy-ungated`, `deploy-merge`, `check-cycle`, `unbounded`): an
`ExploreResult`, `JSON.stringify(result, null, 2)` and a newline.

## Files read but not recorded

Every other file under `conformance/cases/`, `test/fixtures/defs/` and `testdata/ts-golden-src/`:

| File | Why |
|------|-----|
| `conformance/cases/cancel/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/cancel/briefs/publish.md` | a brief, read through its pipeline |
| `conformance/cases/cancel/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/cancel-at-gate/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/cancel-at-gate/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/continuation/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/continuation/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/fix-loop-cap/briefs/check.md` | a brief, read through its pipeline |
| `conformance/cases/fix-loop-cap/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/fix-loop-cap/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/gate-timeout/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/happy/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/happy/briefs/publish.md` | a brief, read through its pipeline |
| `conformance/cases/happy/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/lost-retry/briefs/check.md` | a brief, read through its pipeline |
| `conformance/cases/lost-retry/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/lost-retry/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/poll-gate/expected.jsonl` | the case's expected transition log, not a definition |
| `conformance/cases/usage-pause/briefs/draft.md` | a brief, read through its pipeline |
| `conformance/cases/usage-pause/expected.jsonl` | the case's expected transition log, not a definition |
| `test/fixtures/defs/deploy-merge/briefs/step.md` | a brief, read through its pipeline |
| `test/fixtures/defs/deploy-ungated/briefs/release.md` | a brief, read through its pipeline |
| `test/fixtures/defs/fix-loop/briefs/check.md` | a brief, read through its pipeline |
| `test/fixtures/defs/fix-loop/briefs/draft.md` | a brief, read through its pipeline |
| `test/fixtures/defs/review-loop/briefs/check.md` | a brief, read through its pipeline |
| `test/fixtures/defs/review-loop/briefs/draft.md` | a brief, read through its pipeline |
| `test/fixtures/defs/review-loop/expected.mmd` | a hand-checked render golden; mermaid.mmd of this fixture must equal it |
| `test/fixtures/defs/unbounded/briefs/a.md` | a brief, read through its pipeline |
| `testdata/ts-golden-src/briefs-escape/briefs/folder/note.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/briefs-escape/briefs/link.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/briefs-escape/briefs/ok.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/duration-overflow/briefs/a.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/explore/deploy-ungated-timeout/briefs/release.md` | a brief, read through its pipeline |
| `testdata/ts-golden-src/explore/gated-merge/briefs/step.md` | a brief, read through its pipeline |
| `testdata/ts-golden-src/explore/review-loop-no-end/briefs/check.md` | a brief, read through its pipeline |
| `testdata/ts-golden-src/explore/review-loop-no-end/briefs/draft.md` | a brief, read through its pipeline |
| `testdata/ts-golden-src/explore/review-loop-unsatisfiable/briefs/check.md` | a brief, read through its pipeline |
| `testdata/ts-golden-src/explore/review-loop-unsatisfiable/briefs/draft.md` | a brief, read through its pipeline |
| `testdata/ts-golden-src/explore/slow-merge/briefs/step.md` | a brief, read through its pipeline |
| `testdata/ts-golden-src/graph/briefs/a.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/policy-allow/briefs/a.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/policy-subscription/briefs/a.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/refs-guards/briefs/a.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/refs-placeholders/briefs/first.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/refs-placeholders/briefs/second.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/refs-targets/briefs/a.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/render-guards/briefs/a.md` | a brief or brief path, read through its pipeline |
| `testdata/ts-golden-src/shared/outside.md` | a file outside every pipeline's folder, for a brief link |
| `testdata/ts-golden-src/timing/briefs/a.md` | a brief or brief path, read through its pipeline |

Every `pipeline.yaml` in those folders and in `testdata/ts-golden-src/` is recorded (the hand-written ones under `explore/` by the command line section), and so is every run
script, broken script and input table named above. A shorthand field named `__proto__`, which the TypeScript loader drops
from `properties`, would have to be: no source uses one.

## Author

d3vn0mi
