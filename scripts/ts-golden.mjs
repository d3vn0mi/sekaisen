// Records what the TypeScript build says about every conformance pipeline and
// test fixture, so another implementation can be checked against it word for
// word. Writes testdata/ts-golden/ from scratch; never edit its files by hand.
// Usage: npm run build && node scripts/ts-golden.mjs
import {
  existsSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const dist = path.join(root, "dist");
const out = path.join(root, "testdata/ts-golden");

if (!existsSync(path.join(dist, "index.js"))) {
  console.error("ts-golden: dist/ is missing; run `npm run build` first");
  process.exit(1);
}
const load = (rel) => import(pathToFileURL(path.join(dist, rel)).href);
const { createRegistry, loadDefinitionSync, renderMermaid, runChecks } =
  await load("index.js");
const { edgeId, edgesOf } = await load("checks/edges.js");
const {
  GuardSyntaxError,
  guardReferences,
  MAX_GUARD_DEPTH,
  MAX_GUARD_LENGTH,
  parseGuard,
} = await load("guard/parse.js");
const { guardBounds } = await load("guard/bounds.js");

const CAPABILITIES = { turnCapMs: 1_800_000, maxConcurrent: 4, canAbort: true };
const SMALL_CAPABILITIES = { ...CAPABILITIES, turnCapMs: 60_000 };
const GUARD_TESTS = "test/unit/guard/guard.test.ts";

// --- message registry ------------------------------------------------------------
// Every message src/format/, src/checks/ and src/guard/parse.ts can emit, with the
// goldens that must record it, or why no definition file can produce it.

const N = "negative/";
const row = (site, template, kind, re, goldens) => ({
  site,
  template,
  kind,
  re,
  goldens,
});
const never = (site, template, reason) => ({
  site,
  template,
  unreachable: reason,
});
const LOAD = "src/format/load.ts";
const JS = "src/format/jsonschema.ts";
const REFS = "src/checks/references.ts";
const GRAPH = "src/checks/graph.ts";
const POLICY = "src/checks/policy.ts";
const FAILURE = "src/checks/failure.ts";
const TIMING = "src/checks/timing.ts";
const GUARD = "src/guard/parse.ts";
const FROM_SCHEMA =
  "only the format schema is evaluated while loading; it has no recursive or cyclic $ref and nests far less than 64 deep, and an inputs or fields schema is only checked at load, never evaluated";
const MESSAGES = [
  row(LOAD, "yaml: <parser message>", "problem", /^yaml: /, [
    `${N}yaml-syntax`,
  ]),
  row(LOAD, ": must be object", "problem", /^: must be object$/, [
    `${N}not-object`,
  ]),
  row(LOAD, "schema: <validator error>", "problem", /^schema: /, [
    `${N}schema-steps`,
  ]),
  row(
    LOAD,
    "stage id <id> is reserved",
    "problem",
    /^stage id \S+ is reserved$/,
    [`${N}schema-stages`],
  ),
  row(
    LOAD,
    "/stages/<id>: must be object",
    "problem",
    /^\/stages\/[^/]+: must be object$/,
    [`${N}schema-stages`],
  ),
  row(
    LOAD,
    "stage <id>: type <type> is reserved for a later format",
    "problem",
    /^stage \S+: type \S+ is reserved for a later format$/,
    [`${N}schema-stages`],
  ),
  row(
    LOAD,
    "stage <id>: unknown type <JSON.stringify(type)>",
    "problem",
    /^stage \S+: unknown type /,
    [`${N}schema-stages`],
  ),
  row(
    LOAD,
    "stage <id>: outcome name <name> is reserved",
    "problem",
    /^stage \S+: outcome name \S+ is reserved$/,
    [`${N}schema-stages`],
  ),
  row(
    LOAD,
    "stage <id>: a gate has either who: operator or poll, not both",
    "problem",
    /^stage \S+: a gate has either who: operator or poll, not both$/,
    [`${N}schema-stages`],
  ),
  row(
    LOAD,
    "stage <id>: a gate needs who: operator or poll",
    "problem",
    /^stage \S+: a gate needs who: operator or poll$/,
    [`${N}schema-stages`],
  ),
  row(
    LOAD,
    "stage <id>: a poll gate declares exactly one outcome",
    "problem",
    /^stage \S+: a poll gate declares exactly one outcome$/,
    [`${N}schema-stages`],
  ),
  row(
    LOAD,
    "stage <id>: a wait has either for or until",
    "problem",
    /^stage \S+: a wait has either for or until$/,
    [`${N}schema-stages`],
  ),
  row(LOAD, "/inputs: <schema problem>", "problem", /^\/inputs: /, [
    `${N}bad-schemas`,
  ]),
  never(
    LOAD,
    "<where>: fields must be an object",
    "the format schema types fields as an object, and the loader reads fields only after that schema passes",
  ),
  row(
    `${LOAD}, ${JS}`,
    '<where>: unsupported field type "<spec>" for field <name>',
    "problem",
    /\/fields: unsupported field type "[^"]*" for field \S+$/,
    [`${N}bad-schemas`],
  ),
  row(
    LOAD,
    "outcome <name>: fields schema must be an object schema",
    "problem",
    /^outcome \S+: fields schema must be an object schema$/,
    [`${N}bad-schemas`],
  ),
  row(
    LOAD,
    "<where>: <schema problem> (a full fields schema)",
    "problem",
    /^\/stages\/\S+\/fields: (\/|: )/,
    [`${N}bad-schemas`],
  ),
  row(
    LOAD,
    "brief <path>: must be inside the pipeline's folder",
    "problem",
    /^brief .+: must be inside the pipeline's folder$/,
    [`${N}briefs-escape`],
  ),
  row(
    `${LOAD} (the path does not resolve)`,
    "brief <path>: cannot be read",
    "problem",
    /\/missing\.md: cannot be read$/,
    [`${N}briefs-escape`],
  ),
  row(
    LOAD,
    "brief <path>: resolves outside the pipeline's folder",
    "problem",
    /^brief .+: resolves outside the pipeline's folder$/,
    [`${N}briefs-escape`],
  ),
  row(
    `${LOAD} (it resolves, reading fails: a folder)`,
    "brief <path>: cannot be read",
    "problem",
    /\/folder: cannot be read$/,
    [`${N}briefs-escape`],
  ),
  never(
    "src/format/types.ts",
    "invalid duration: <JSON.stringify(text)>",
    "the format schema's duration pattern accepts exactly the strings parseDuration does",
  ),
  never(
    JS,
    "unsupported JSON Schema type: <type> (while matching a value)",
    "checkSchema refuses an unknown type before any value is matched",
  ),
  row(
    JS,
    "<path>: unsupported $ref: <ref> (only #/$defs/<name>)",
    "problem",
    /: unsupported \$ref: .+ \(only #\/\$defs\/<name>\)$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>: unresolved $ref: <ref>",
    "problem",
    /: unresolved \$ref: \S+$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>: schema nesting deeper than 64 (checking a schema)",
    "problem",
    /: schema nesting deeper than 64$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>: must be a schema object",
    "problem",
    /: must be a schema object$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>: unsupported JSON Schema keyword: <key>",
    "problem",
    /: unsupported JSON Schema keyword: \S+$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/properties|$defs: must be an object of schemas",
    "problem",
    /\/(properties|\$defs): must be an object of schemas$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/oneOf|anyOf: must be an array of schemas",
    "problem",
    /\/(oneOf|anyOf): must be an array of schemas$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/type: must be a type name or a non-empty array",
    "problem",
    /\/type: must be a type name or a non-empty array$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/type: must be a type name or an array of them",
    "problem",
    /\/type: must be a type name or an array of them$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/type: unsupported JSON Schema type: <type>",
    "problem",
    /\/type: unsupported JSON Schema type: \S+$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/required: must be an array of strings",
    "problem",
    /\/required: must be an array of strings$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/enum: must be an array",
    "problem",
    /\/enum: must be an array$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/minimum|maximum: must be a number",
    "problem",
    /\/(minimum|maximum): must be a number$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/minLength|maxLength|minItems|maxItems: must be a non-negative integer",
    "problem",
    /\/(minLength|maxLength|minItems|maxItems): must be a non-negative integer$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/pattern: must be a string",
    "problem",
    /\/pattern: must be a string$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/pattern: pattern has nested quantifiers",
    "problem",
    /\/pattern: pattern has nested quantifiers$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/pattern: invalid pattern: <regular expression engine message>",
    "problem",
    /\/pattern: invalid pattern: /,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/$ref: must be a string",
    "problem",
    /\/\$ref: must be a string$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/items: must be a schema",
    "problem",
    /\/items: must be a schema$/,
    [`${N}bad-schemas`],
  ),
  row(
    JS,
    "<path>/propertyNames: must be a schema",
    "problem",
    /\/propertyNames: must be a schema$/,
    [`${N}bad-schemas`],
  ),
  never(
    JS,
    "<path>: schema nesting deeper than 64 (evaluating a value)",
    FROM_SCHEMA,
  ),
  row(
    JS,
    "<path>: schema evaluation too large (over 100000 steps)",
    "problem",
    /: schema evaluation too large \(over 100000 steps\)$/,
    [`${N}schema-steps`],
  ),
  never(JS, "<path>: $ref cycle at <ref>", FROM_SCHEMA),
  row(
    JS,
    "<path>: must be <type>[ or <type>…]",
    "problem",
    /: must be (string|integer|number|boolean|null|object|array)( or \w+)*$/,
    [`${N}schema-top`],
  ),
  row(
    JS,
    "<path>: must be one of <JSON enum>",
    "problem",
    /: must be one of \[.*\]$/,
    [`${N}schema-stages`],
  ),
  row(JS, "<path>: must equal <JSON const>", "problem", /: must equal .+$/, [
    `${N}schema-top`,
  ]),
  never(
    JS,
    "<path>: must match at least one of anyOf",
    "the format schema uses no anyOf",
  ),
  row(
    JS,
    "<path>: must match exactly one of oneOf (matched <n>)",
    "problem",
    /: must match exactly one of oneOf \(matched \d+\)$/,
    [`${N}schema-top`],
  ),
  row(JS, "<path>: must be >= <minimum>", "problem", /: must be >= -?[\d.]+$/, [
    `${N}schema-top`,
    `${N}schema-stages`,
  ]),
  never(
    JS,
    "<path>: must be <= <maximum>",
    "the format schema uses no maximum",
  ),
  row(
    JS,
    "<path>: must have at least <n> characters",
    "problem",
    /: must have at least \d+ characters$/,
    [`${N}schema-top`, `${N}schema-stages`],
  ),
  never(
    JS,
    "<path>: must have at most <n> characters",
    "the format schema uses no maxLength",
  ),
  row(
    JS,
    "<path>: must match pattern <pattern>",
    "problem",
    /: must match pattern .+$/,
    [`${N}schema-top`, `${N}schema-stages`],
  ),
  never(
    JS,
    "<path>: must have at least <n> items",
    "both minItems of the format schema (providers.allow, a branch list) sit inside a oneOf, which reports only its own message",
  ),
  never(
    JS,
    "<path>: must have at most <n> items",
    "the format schema uses no maxItems",
  ),
  row(JS, "<path>/<name>: is required", "problem", /: is required$/, [
    `${N}schema-top`,
    `${N}schema-stages`,
  ]),
  row(
    JS,
    "<path>/<name>: property name <message>",
    "problem",
    /: property name .+$/,
    [`${N}schema-stages`],
  ),
  row(
    JS,
    "<path>/<name>: unexpected property",
    "problem",
    /: unexpected property$/,
    [`${N}schema-top`, `${N}schema-stages`],
  ),
  row(
    "src/checks/schema.ts",
    "<each load problem, as a finding>",
    "schema/error",
    /^/,
    [`${N}schema-top`, `${N}bad-schemas`],
  ),
  row(
    REFS,
    "start: stage <id> does not exist",
    "references/error",
    /^start: stage \S+ does not exist$/,
    [`${N}refs-targets`],
  ),
  row(
    REFS,
    "onCancel: target <id> does not exist",
    "references/error",
    /^onCancel: target \S+ does not exist$/,
    [`${N}refs-targets`],
  ),
  row(
    REFS,
    "stage <id> outcome <name>: next target <id> does not exist",
    "references/error",
    /^stage \S+ outcome \S+: next target \S+ does not exist$/,
    [`${N}refs-targets`],
  ),
  row(
    REFS,
    "stage <id> outcome <name> branch <n>: next target <id> does not exist",
    "references/error",
    /^stage \S+ outcome \S+ branch \d+: next target \S+ does not exist$/,
    [`${N}refs-targets`],
  ),
  row(
    REFS,
    "stage <id> onTimeout: next target <id> does not exist",
    "references/error",
    /^stage \S+ onTimeout: next target \S+ does not exist$/,
    [`${N}refs-targets`],
  ),
  row(
    REFS,
    "stage <id> onExhausted: next target <id> does not exist",
    "references/error",
    /^stage \S+ onExhausted: next target \S+ does not exist$/,
    [`${N}refs-targets`],
  ),
  row(
    REFS,
    "<where>: guard counts undeclared outcome <stage>.<outcome>",
    "references/error",
    /: guard counts undeclared outcome \S+$/,
    [`${N}refs-guards`],
  ),
  row(
    REFS,
    "<where>: guard attempts names stage <id>, which is not an agent or action stage",
    "references/error",
    /: guard attempts names stage \S+, which is not an agent or action stage$/,
    [`${N}refs-guards`],
  ),
  row(
    REFS,
    "<where>: guard names unknown stage <id>",
    "references/error",
    /: guard names unknown stage \S+$/,
    [`${N}refs-guards`],
  ),
  row(
    REFS,
    "<where>: <guard syntax error>",
    "references/error",
    /^stage \S+ outcome \S+ branch \d+: .+ \(column \d+\)$/,
    [`${N}refs-guards`],
  ),
  row(
    REFS,
    "check <name> is not registered by the host",
    "references/error",
    /^check \S+ is not registered by the host$/,
    [`${N}failure`],
  ),
  row(
    REFS,
    "check <name> is not registered by the host",
    "references/warning",
    /^check \S+ is not registered by the host$/,
    [`${N}failure`],
  ),
  row(
    REFS,
    "action <name> is not registered by the host",
    "references/error",
    /^action \S+ is not registered by the host$/,
    [`${N}failure`],
  ),
  row(
    REFS,
    "action <name> is not registered by the host",
    "references/warning",
    /^action \S+ is not registered by the host$/,
    [`${N}failure`],
  ),
  row(
    REFS,
    "fact <name> is not registered by the host",
    "references/error",
    /^fact \S+ is not registered by the host$/,
    ["conformance/poll-gate"],
  ),
  row(
    REFS,
    "fact <name> is not registered by the host",
    "references/warning",
    /^fact \S+ is not registered by the host$/,
    ["conformance/poll-gate"],
  ),
  row(
    REFS,
    "brief <path>: placeholder {{<name>}} names neither inputs nor a stage",
    "references/error",
    /^brief \S+: placeholder \{\{.*\}\} names neither inputs nor a stage$/,
    [`${N}refs-placeholders`],
  ),
  row(
    REFS,
    "gate prompt: placeholder {{<name>}} names neither inputs nor a stage",
    "references/error",
    /^gate prompt: placeholder \{\{.*\}\} names neither inputs nor a stage$/,
    [`${N}refs-placeholders`],
  ),
  row(
    REFS,
    "<label>: placeholder {{<name>}} names stage <id>, which is not on every path to <id>",
    "references/warning",
    /: placeholder \{\{.*\}\} names stage \S+, which is not on every path to \S+$/,
    [`${N}refs-placeholders`],
  ),
  row(
    REFS,
    "brief <path> does not exist",
    "references/error",
    /^brief .+ does not exist$/,
    [`${N}briefs-escape`],
  ),
  row(
    GRAPH,
    "stage <id> has no exit",
    "graph/error",
    /^stage \S+ has no exit$/,
    [`${N}graph`],
  ),
  never(
    GRAPH,
    "stage <id> outcome <name> has no next",
    "the format schema requires a next of at least one character or at least one branch",
  ),
  row(
    GRAPH,
    "stage <id> outcome <name>: the last branch must be unconditional",
    "graph/error",
    /^stage \S+ outcome \S+: the last branch must be unconditional$/,
    [`${N}graph`],
  ),
  row(
    GRAPH,
    "stage <id> is not reachable from start",
    "graph/error",
    /^stage \S+ is not reachable from start$/,
    [`${N}graph`],
  ),
  row(
    GRAPH,
    "no end is reachable from stage <id>",
    "graph/error",
    /^no end is reachable from stage \S+$/,
    [`${N}graph`],
  ),
  row(
    "src/checks/termination.ts",
    "cycle <id> → … → <id> is unbounded",
    "termination/error",
    /^cycle .+ is unbounded$/,
    ["fixtures/unbounded", `${N}refs-guards`],
  ),
  row(
    POLICY,
    "providers: fleet|subscription",
    "policy/info",
    /^providers: (fleet|subscription)$/,
    ["conformance/happy", `${N}policy-subscription`],
  ),
  row(
    POLICY,
    "providers: allow [<provider>, …]",
    "policy/info",
    /^providers: allow \[.*\]$/,
    [`${N}policy-allow`],
  ),
  row(
    POLICY,
    "stage <id> deploys but can be reached without an operator gate: <id> → …",
    "policy/error",
    /^stage \S+ deploys but can be reached without an operator gate: .+$/,
    [`${N}policy-subscription`, `${N}policy-allow`],
  ),
  row(
    FAILURE,
    "stage <id>: retry.max > 0 but retry.on is empty",
    "failure/warning",
    /^stage \S+: retry\.max > 0 but retry\.on is empty$/,
    [`${N}failure`],
  ),
  row(
    FAILURE,
    "stage <id>: retry.on lists only <endings>, which an <type> stage never ends with; an <type> ends <endings>",
    "failure/warning",
    /^stage \S+: retry\.on lists only .+, which an \w+ stage never ends with; an \w+ ends .+$/,
    [`${N}failure`],
  ),
  row(
    FAILURE,
    "stage <id> can fail but the pipeline has no failed end",
    "failure/error",
    /^stage \S+ can fail but the pipeline has no failed end$/,
    [`${N}failure`],
  ),
  row(
    TIMING,
    "stage <id> turn cap <n>s is above the harness cap <n>s",
    "timing/error",
    /^stage \S+ turn cap (\d+(\.\d+)?|Infinity)s is above the harness cap (\d+(\.\d+)?|Infinity)s$/,
    [`${N}timing`, `${N}duration-overflow`],
  ),
  row(
    TIMING,
    "stage <id> deadline <n>s is below <n> turn(s) of 60s",
    "timing/error",
    /^stage \S+ deadline (\d+(\.\d+)?|Infinity)s is below \d+ turn\(s\) of 60s$/,
    [`${N}timing`],
  ),
  row(
    TIMING,
    "stage <id> reminder <n>s is below 60s",
    "timing/error",
    /^stage \S+ reminder (\d+(\.\d+)?|Infinity)s is below 60s$/,
    [`${N}timing`],
  ),
  row(
    TIMING,
    "stage <id> reminder <n>s is later than its timeout <n>s",
    "timing/error",
    /^stage \S+ reminder (\d+(\.\d+)?|Infinity)s is later than its timeout (\d+(\.\d+)?|Infinity)s$/,
    [`${N}timing`],
  ),
  row(
    GUARD,
    "integer too large (column <n>)",
    "guard",
    /^integer too large \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    "unterminated string (column <n>)",
    "guard",
    /^unterminated string \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    "unknown escape (column <n>)",
    "guard",
    /^unknown escape \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    'unexpected character "<c>" (column <n>)',
    "guard",
    /^unexpected character ".+" \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    'expected "(" (column <n>)',
    "guard",
    /^expected "\(" \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    'expected ")" (column <n>)',
    "guard",
    /^expected "\)" \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    'expected "." (column <n>)',
    "guard",
    /^expected "\." \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    "expected a stage name (column <n>)",
    "guard",
    /^expected a stage name \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    "expected an outcome name (column <n>)",
    "guard",
    /^expected an outcome name \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    "expected a field name (column <n>)",
    "guard",
    /^expected a field name \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    "expected a value (column <n>), from two sites: a reserved word where a value starts, and no value at all",
    "guard",
    /^expected a value \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    "nested deeper than 64 (column <n>) (parentheses or not)",
    "guard",
    /^nested deeper than 64 \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    "unexpected input (column <n>)",
    "guard",
    /^unexpected input \(column \d+\)$/,
    ["guards.json"],
  ),
  row(
    GUARD,
    "guard longer than 1000 characters (column 1001)",
    "guard",
    /^guard longer than 1000 characters \(column 1001\)$/,
    ["guards.json"],
  ),
];

/** Repo-relative POSIX path. */
const rel = (abs) => path.relative(root, abs).split(path.sep).join("/");
/** Code-unit order, the same on every machine (no locale). */
const byCodeUnit = (a, b) => (a < b ? -1 : a > b ? 1 : 0);
const json = (v) => `${JSON.stringify(v, null, 2)}\n`;

/** Every file below `dir`, sorted, as absolute paths. */
function walk(dir) {
  const files = [];
  const entries = readdirSync(dir, { withFileTypes: true }).sort((a, b) =>
    byCodeUnit(a.name, b.name),
  );
  for (const entry of entries) {
    const abs = path.join(dir, entry.name);
    if (entry.isDirectory()) files.push(...walk(abs));
    else files.push(abs);
  }
  return files;
}

// --- sources -----------------------------------------------------------------

/** { source, name, file } for every pipeline; `skipped` lists every other file and why. */
const pipelines = [];
const skipped = [];

const casesDir = path.join(root, "conformance/cases");
for (const file of walk(casesDir)) {
  const r = rel(file);
  const base = path.basename(file);
  if (
    base === "pipeline.yaml" &&
    path.dirname(path.dirname(file)) === casesDir
  ) {
    pipelines.push({
      source: "conformance",
      name: path.basename(path.dirname(file)),
      file,
    });
  } else if (base === "script.yaml") {
    skipped.push([r, "the case's run script, not a definition"]);
  } else if (base === "expected.jsonl") {
    skipped.push([r, "the case's expected transition log, not a definition"]);
  } else if (r.includes("/briefs/")) {
    skipped.push([r, "a brief, read through its pipeline"]);
  } else {
    skipped.push([r, "not a pipeline definition"]);
  }
}

const defsDir = path.join(root, "test/fixtures/defs");
for (const file of walk(defsDir)) {
  const r = rel(file);
  const base = path.basename(file);
  if (base === "pipeline.yaml") {
    pipelines.push({
      source: "fixtures",
      name: rel(path.dirname(file)).slice(rel(defsDir).length + 1),
      file,
    });
  } else if (r.includes("/briefs/")) {
    skipped.push([r, "a brief, read through its pipeline"]);
  } else if (r.includes("/scripts/") && base.endsWith(".yaml")) {
    skipped.push([r, "a simulate script, not a definition"]);
  } else if (base.endsWith(".mmd")) {
    skipped.push([
      r,
      "a hand-checked render golden; mermaid.mmd of this fixture must equal it",
    ]);
  } else {
    skipped.push([r, "not a pipeline definition"]);
  }
}

const negativeDir = path.join(root, "testdata/ts-golden-src");
for (const file of walk(negativeDir)) {
  const r = rel(file);
  const base = path.basename(file);
  if (base === "pipeline.yaml") {
    pipelines.push({
      source: "negative",
      name: rel(path.dirname(file)).slice(rel(negativeDir).length + 1),
      file,
    });
  } else if (r.startsWith(`${rel(negativeDir)}/shared/`)) {
    skipped.push([
      r,
      "a file outside every pipeline's folder, for a brief link",
    ]);
  } else if (r.includes("/briefs/")) {
    skipped.push([r, "a brief or brief path, read through its pipeline"]);
  } else {
    skipped.push([r, "not a pipeline definition"]);
  }
}

// --- per pipeline --------------------------------------------------------------

/** guard source -> set of places it comes from */
const guards = new Map();
const addGuard = (src, from) => {
  if (!guards.has(src)) guards.set(src, new Set());
  guards.get(src).add(from);
};

/** A registry that knows every check, action and fact the definition names. */
function registryFor(def) {
  const registry = createRegistry();
  for (const stage of Object.values(def.stages)) {
    if (stage.type === "check") {
      registry.checks.set(stage.check, async () => "");
    } else if (stage.type === "action") {
      registry.actions.set(stage.action, async () => {});
    } else if (stage.type === "gate" && stage.poll) {
      registry.facts.set(stage.poll.fact, async () => false);
    }
  }
  return registry;
}

rmSync(out, { recursive: true, force: true });
const written = [];
/** golden id -> every message it records (problems and findings of every run) */
const emitted = new Map();
for (const p of pipelines) {
  const id = `${p.source}/${p.name}`;
  const dir = path.join(out, p.source, p.name);
  mkdirSync(dir, { recursive: true });
  const loaded = loadDefinitionSync(p.file);
  const { def } = loaded;
  const registry = registryFor(def);
  const findings = await runChecks(loaded, {
    registry,
    capabilities: CAPABILITIES,
  });
  const findingsNoCaps = await runChecks(loaded, { registry });
  const findingsSmallCap = await runChecks(loaded, {
    registry,
    capabilities: SMALL_CAPABILITIES,
  });
  const findingsUnregistered = await runChecks(loaded, {
    registry: createRegistry(),
    capabilities: CAPABILITIES,
  });
  const findingsUnregisteredWarn = await runChecks(loaded, {
    registry: createRegistry(),
    capabilities: CAPABILITIES,
    unregisteredAs: "warning",
  });
  const variants = {
    "findings.json": findings,
    "findings-nocaps.json": findingsNoCaps,
    "findings-smallcap.json": findingsSmallCap,
    "findings-unregistered.json": findingsUnregistered,
    "findings-unregistered-warn.json": findingsUnregisteredWarn,
  };
  emitted.set(id, [
    ...loaded.problems.map((message) => ({ kind: "problem", message })),
    ...Object.values(variants).flatMap((list) =>
      list.map((f) => ({
        kind: `${f.check}/${f.severity}`,
        message: f.message,
      })),
    ),
  ]);

  const edges = edgesOf(def);
  const first = edges.find((e) => e.from === def.start);
  const taken = new Set(first ? [edgeId(first)] : []);
  for (const e of edges) {
    if (e.guard !== undefined) addGuard(e.guard, `${id}: ${edgeId(e)}`);
  }

  writeFileSync(path.join(dir, "problems.json"), json(loaded.problems));
  writeFileSync(path.join(dir, "hash.txt"), `${loaded.hash}\n`);
  writeFileSync(path.join(dir, "definition.json"), json(def));
  for (const [name, list] of Object.entries(variants)) {
    writeFileSync(path.join(dir, name), json(list));
  }
  writeFileSync(path.join(dir, "mermaid.mmd"), renderMermaid(def));
  writeFileSync(
    path.join(dir, "mermaid-run.mmd"),
    renderMermaid(def, { current: def.start, taken }),
  );
  written.push({
    id,
    file: rel(p.file),
    problems: loaded.problems.length,
    findings: findings.length,
    taken: [...taken],
  });
}

// The fixture's own diagram was checked by hand; the golden must agree.
const reviewLoop = path.join(defsDir, "review-loop/expected.mmd");
if (existsSync(reviewLoop)) {
  const ours = readFileSync(
    path.join(out, "fixtures/review-loop/mermaid.mmd"),
    "utf8",
  );
  if (ours !== readFileSync(reviewLoop, "utf8")) {
    console.error("ts-golden: review-loop diagram differs from expected.mmd");
    process.exit(1);
  }
}

// --- guards from the guard tests ----------------------------------------------

/** The value of a JavaScript string literal (quotes included in `lit`). */
function decodeLiteral(lit) {
  let v = "";
  for (let i = 1; i < lit.length - 1; i++) {
    const c = lit[i];
    if (c !== "\\") {
      v += c;
      continue;
    }
    const e = lit[++i];
    const known = { "\\": "\\", '"': '"', "'": "'", n: "\n", t: "\t" };
    if (!(e in known)) throw new Error(`unsupported escape \\${e} in ${lit}`);
    v += known[e];
  }
  return v;
}

const testSrc = readFileSync(path.join(root, GUARD_TESTS), "utf8");
const lineAt = (index) => testSrc.slice(0, index).split("\n").length;
// String literals passed to parseGuard and to the test's run() and b(), which
// both parse their argument, plus the literal bound to `src` for run(src).
const LITERAL = String.raw`("(?:[^"\\\n]|\\.)*"|'(?:[^'\\\n]|\\.)*')`;
const patterns = [
  new RegExp(String.raw`\b(?:parseGuard|run|b)\(\s*${LITERAL}`, "g"),
  new RegExp(String.raw`\bconst src = ${LITERAL}`, "g"),
];
let literalCount = 0;
for (const re of patterns) {
  for (const m of testSrc.matchAll(re)) {
    addGuard(decodeLiteral(m[1]), `${GUARD_TESTS}:${lineAt(m.index)}`);
    literalCount++;
  }
}
// The cases the tests build with expressions, rebuilt the same way.
const ok = `${"a.x == 1 and ".repeat(70)}true`.slice(0, MAX_GUARD_LENGTH);
const nest = (n) => `${"(".repeat(n)}true${")".repeat(n)}`;
const computed = [
  ["length cap", `${ok} `.padEnd(MAX_GUARD_LENGTH + 1, " ")],
  ["depth cap, at the limit", nest(MAX_GUARD_DEPTH)],
  ["depth cap, one past", nest(MAX_GUARD_DEPTH + 1)],
  ["depth cap, not", `${"not ".repeat(MAX_GUARD_DEPTH + 1)}true`],
  ["long flat chain", Array(100).fill("true").join(" and ")],
];
for (const [label, src] of computed) {
  addGuard(src, `${GUARD_TESTS}: ${label} (computed)`);
}

const guardEntries = [...guards.keys()].sort(byCodeUnit).map((source) => {
  const entry = {
    source,
    from: [...guards.get(source)].sort(byCodeUnit),
    ast: null,
    error: null,
    column: null,
    references: null,
    bounds: null,
  };
  try {
    const ast = parseGuard(source);
    entry.ast = ast;
    entry.references = guardReferences(ast);
    entry.bounds = guardBounds(ast);
  } catch (e) {
    if (!(e instanceof GuardSyntaxError)) throw e;
    entry.error = e.message;
    entry.column = e.column;
  }
  return entry;
});
writeFileSync(path.join(out, "guards.json"), json(guardEntries));
emitted.set(
  "guards.json",
  guardEntries
    .filter((g) => g.error !== null)
    .map((g) => ({ kind: "guard", message: g.error })),
);

// --- message coverage ------------------------------------------------------------

const coverage = MESSAGES.map((m) => {
  if (m.unreachable) return { ...m, goldens: [] };
  const hits = (id) =>
    (emitted.get(id) ?? []).some(
      (e) => e.kind === m.kind && m.re.test(e.message),
    );
  const missing = m.goldens.filter((id) => !hits(id));
  if (missing.length > 0) {
    console.error(
      `ts-golden: "${m.template}" not found in ${missing.join(", ")}`,
    );
    process.exit(1);
  }
  return m;
});
for (const [id, list] of emitted) {
  for (const e of list) {
    if (
      !MESSAGES.some(
        (m) => !m.unreachable && m.kind === e.kind && m.re.test(e.message),
      )
    ) {
      console.error(
        `ts-golden: ${id} records a message no row describes: [${e.kind}] ${e.message}`,
      );
      process.exit(1);
    }
  }
}
const reachable = coverage.filter((m) => !m.unreachable).length;
const unreachable = coverage.length - reachable;
const templates = new Set(coverage.map((m) => m.template)).size;
const cell = (s) => s.replaceAll("|", "\\|");
const coverageTable = coverage
  .map(
    (m, i) =>
      `| ${i + 1} | \`${m.site}\` | \`${cell(m.template)}\` | ${m.unreachable ? "—" : m.kind} | ${
        m.unreachable
          ? `unreachable: ${m.unreachable}`
          : m.goldens.map((g) => `\`${g}\``).join(", ")
      } |`,
  )
  .join("\n");

// --- README --------------------------------------------------------------------

const count = (source) =>
  written.filter((w) => w.id.startsWith(`${source}/`)).length;
const readme = `# TypeScript goldens

What the TypeScript reference build says about every conformance pipeline, every test fixture and
the hand-written broken definitions in \`testdata/ts-golden-src/\`. The Go packages are checked against these files word for word. **Do not edit them by hand**: change the
TypeScript reference or the generator and regenerate.

## Regenerate

\`\`\`sh
npm ci && npm run build
node scripts/ts-golden.mjs
\`\`\`

The script deletes this folder and writes it again. It is deterministic: a sorted file walk, no
timestamps, no machine paths. Running it twice gives no diff.

Its input \`testdata/ts-golden-src/\` is written by hand: one folder per broken definition, with
neutral roles and \`demo.\` host names. \`briefs-escape/briefs/link.md\` is a symbolic link out of
its pipeline's folder; a checkout without symbolic links turns it into a plain file and changes
that golden.

## Contents

${written.length} pipelines: ${count("conformance")} conformance cases (\`conformance/\`), ${count("fixtures")} test fixtures (\`fixtures/\`) and
${count("negative")} broken definitions (\`negative/\`). Each has a folder
\`<source>/<name>/\` with:

| File | What it holds |
|------|---------------|
| \`problems.json\` | \`loadDefinitionSync(file).problems\`, in order. A problem starting \`yaml: \` quotes the YAML parser after that prefix; compare its prefix only. |
| \`hash.txt\` | \`loaded.hash\` and a newline. |
| \`definition.json\` | \`JSON.stringify(loaded.def, null, 2)\`, key order as TypeScript inserts it. |
| \`findings.json\` | \`runChecks\` with the full registry and capabilities \`${JSON.stringify(CAPABILITIES)}\`. |
| \`findings-nocaps.json\` | The same with no capabilities. |
| \`findings-smallcap.json\` | The same with capabilities \`${JSON.stringify(SMALL_CAPABILITIES)}\`, so a turn cap above a minute is reported. |
| \`findings-unregistered.json\` | An empty registry and the first capabilities: every check, action and fact is reported as not registered, as an error. |
| \`findings-unregistered-warn.json\` | The same with \`unregisteredAs: "warning"\`. |
| \`mermaid.mmd\` | \`renderMermaid(def)\`. Written as UTF-8 by Node: where the 60-unit guard cut splits a surrogate pair, the lone surrogate is written as U+FFFD (\`negative/render-guards\`). |
| \`mermaid-run.mmd\` | \`renderMermaid(def, {current, taken})\`: \`current\` is the definition's \`start\`; \`taken\` holds the id (\`edgeId\` of \`src/checks/edges.ts\`) of the first edge of \`edgesOf(def)\` that leaves \`start\`, or nothing when no edge leaves it. |

The full registry holds every check, action and poll fact the definition names (as functions that
are never called). No run has host checks; \`unregisteredAs\` is the default except where stated.
JSON files are \`JSON.stringify(value, null, 2)\` plus a newline.

\`guards.json\` has one entry per distinct guard source, sorted by UTF-16 code unit: \`source\`;
\`from\`, where it was found; then either \`ast\` (\`parseGuard\`'s tree; the TypeScript tree keeps
no positions besides each node's \`text\`), \`references\` (\`guardReferences\`) and \`bounds\`
(\`guardBounds\`), or \`error\` (the \`GuardSyntaxError\` message) and \`column\`. Fields that do not
apply are \`null\`. ${guardEntries.length} guards: the branch guards of the pipelines below, the ${literalCount} string
literals that \`${GUARD_TESTS}\` passes to \`parseGuard\`, \`run\` or \`b\` (both parse their
argument), and the ${computed.length} cases that file builds with expressions, rebuilt the same way.

## Message coverage

Every message the TypeScript code can emit from \`src/format/\`, \`src/checks/\` and
\`src/guard/parse.ts\`, and the goldens that record it. The table has ${coverage.length} rows for ${templates} distinct message templates: a
template a check reports as an error or a warning has a row for each, and a template two sites emit
(\`brief <path>: cannot be read\`) has a row for each site. ${reachable} rows are recorded; ${unreachable} cannot be
produced from a definition file, for the reason given. The \`schema/error\` row is every load
problem again, as a finding. The generator fails when a listed golden does not record its row's
message, or when a golden records a message no row describes. Kind \`problem\` is a load problem,
\`guard\` a \`parseGuard\` error in \`guards.json\`, and \`<check>/<severity>\` a finding in one of
the \`findings*.json\` runs. A message quoting a third-party engine matches up to that quote only:
the YAML parser's text after \`yaml: \`, and the JavaScript regular expression engine's text after
\`invalid pattern: \`. The second comes from the V8 bundled with Node, so regenerating on another
Node major can change it.

A duration too long for a double (\`negative/duration-overflow\`) loads as \`Infinity\`, which
\`definition.json\` writes as \`null\` and the timing check prints as \`Infinitys\`.

| # | Site | Message | Kind | Recorded in |
|---|------|---------|------|-------------|
${coverageTable}

## Pipelines

| Golden | Source | Problems | Findings | Taken edge |
|--------|--------|----------|----------|------------|
${written.map((w) => `| \`${w.id}\` | \`${w.file}\` | ${w.problems} | ${w.findings} | ${w.taken.map((t) => `\`${t}\``).join(", ") || "none"} |`).join("\n")}

## Files read but not recorded

Every other file under \`conformance/cases/\`, \`test/fixtures/defs/\` and \`testdata/ts-golden-src/\`:

| File | Why |
|------|-----|
${skipped.map(([f, why]) => `| \`${f}\` | ${why} |`).join("\n")}

Every \`pipeline.yaml\` in those folders and in \`testdata/ts-golden-src/\` is recorded. A shorthand field named \`__proto__\`, which the TypeScript loader drops
from \`properties\`, would have to be: no source uses one.

## Author

d3vn0mi
`;
writeFileSync(path.join(out, "README.md"), readme);

console.log(
  `ts-golden: ${written.length} pipelines, ${guardEntries.length} guards -> ${rel(out)}`,
);
