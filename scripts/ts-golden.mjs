// Records what the TypeScript build says about every conformance pipeline and
// test fixture, so another implementation can be checked against it word for
// word. Writes testdata/ts-golden/ from scratch; never edit its files by hand.
// Usage: npm run build && node scripts/ts-golden.mjs
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import os from "node:os";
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
const {
  createRegistry,
  loadDefinitionSync,
  parseScript,
  renderMermaid,
  runChecks,
  simulate,
} = await load("index.js");
const { ScriptError } = await load("simulate/script.js");
const { FakeAdapter } = await load("adapter/fake.js");
const { BRIEF_FOOTER } = await load("engine/brief.js");
const { parseReset } = await load("engine/classify.js");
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
/** { source, name, pipeline, script } for every run script, simulated below. */
const simulations = [];
/** Broken scripts, each read against BROKEN_SCRIPT_DEF. */
const brokenScripts = [];
/** Hand-written input tables, each recorded row by row in the golden of the same name. */
const INPUT_TABLES = ["resets.json", "json-values.json"];
const tables = [];
/** { name, file } for each hand-written explore definition. */
const handwritten = [];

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
  } else if (
    base === "script.yaml" &&
    path.dirname(path.dirname(file)) === casesDir
  ) {
    simulations.push({
      source: "conformance",
      name: path.basename(path.dirname(file)),
      pipeline: path.join(path.dirname(file), "pipeline.yaml"),
      script: file,
    });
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
    const fixture = path.dirname(path.dirname(file));
    simulations.push({
      source: "fixtures",
      name: `${rel(fixture).slice(rel(defsDir).length + 1)}/${base.slice(0, -".yaml".length)}`,
      pipeline: path.join(fixture, "pipeline.yaml"),
      script: file,
    });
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
  if (r.startsWith(`${rel(negativeDir)}/explore/`)) {
    // Hand-written definitions for the explorer: recorded by the CLI section
    // alone, so they are no pipeline of the 33 and have no folder of findings.
    if (base === "pipeline.yaml") {
      handwritten.push({
        name: path.basename(path.dirname(file)),
        file,
      });
    } else if (r.includes("/briefs/")) {
      skipped.push([r, "a brief, read through its pipeline"]);
    } else {
      skipped.push([r, "not a pipeline definition"]);
    }
  } else if (base === "pipeline.yaml") {
    pipelines.push({
      source: "negative",
      name: rel(path.dirname(file)).slice(rel(negativeDir).length + 1),
      file,
    });
  } else if (
    r.startsWith(`${rel(negativeDir)}/scripts/`) &&
    base.endsWith(".yaml")
  ) {
    brokenScripts.push({ name: base.slice(0, -".yaml".length), file });
  } else if (INPUT_TABLES.includes(path.relative(negativeDir, file))) {
    tables.push(file);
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

// --- simulations -----------------------------------------------------------------

/** A run id or stage-run id as the TypeScript engine draws them (Crockford base 32). */
const RAW_ID = /\b[rs]_[0-9A-HJKMNP-TV-Z]{12}\b/g;
const hasRawId = (text) => text.match(RAW_ID) !== null;
const TOKEN_LINE = BRIEF_FOOTER.split("\n").find((l) => l.includes("{token}"));
const [TOKEN_PREFIX, TOKEN_SUFFIX] = TOKEN_LINE.split("{token}");

/**
 * Replaces each id with `r_<n>` or `s_<n>`, numbered per prefix in the order
 * the ids are first met. One per simulation, shared by its files.
 */
function idNormaliser() {
  const ids = new Map();
  const next = { r: 0, s: 0 };
  return (text) =>
    text.replace(RAW_ID, (raw) => {
      if (!ids.has(raw)) ids.set(raw, `${raw[0]}_${++next[raw[0]]}`);
      return ids.get(raw);
    });
}

/** The message with its one completion token replaced by `<token>`. */
function maskToken(message, where) {
  const lines = message
    .split("\n")
    .filter((l) => l.startsWith(TOKEN_PREFIX) && l.endsWith(TOKEN_SUFFIX));
  if (lines.length !== 1) {
    console.error(`ts-golden: ${where}: ${lines.length} token lines`);
    process.exit(1);
  }
  const token = lines[0].slice(
    TOKEN_PREFIX.length,
    lines[0].length - TOKEN_SUFFIX.length,
  );
  return message.replaceAll(token, "<token>");
}

/** Every string value of a flat record passed through `f`, key order kept. */
const mapStrings = (record, f) =>
  Object.fromEntries(
    Object.entries(record).map(([k, v]) => [
      k,
      typeof v === "string" ? f(v) : v,
    ]),
  );

// Every startTurn call the simulator's harness receives, resends included.
// The simulator subclasses FakeAdapter and calls super.startTurn, so this
// wrapper sees each call.
let turnCalls;
const fakeStartTurn = FakeAdapter.prototype.startTurn;
FakeAdapter.prototype.startTurn = function (p) {
  turnCalls?.push({
    agent: p.agent,
    sessionKey: p.sessionKey,
    message: p.message,
    capMs: p.capMs,
    idempotencyKey: p.idempotencyKey,
  });
  return fakeStartTurn.call(this, p);
};

const simulated = [];
for (const s of simulations) {
  const id = `${s.source}/${s.name}`;
  const dir = path.join(out, "simulate", s.source, s.name);
  mkdirSync(dir, { recursive: true });
  const loaded = loadDefinitionSync(s.pipeline);
  const script = parseScript(readFileSync(s.script, "utf8"), loaded.def);
  turnCalls = [];
  let stored;
  const result = await simulate(loaded, script, {
    inspect: (store, runId) => {
      stored = store.tx((t) => ({
        run: t.getRun(runId),
        rows: t.transitions(runId),
      }));
    },
  });
  const calls = turnCalls;
  turnCalls = undefined;

  const norm = idNormaliser();
  const start = stored.run.createdAt;
  const transitions = stored.rows.map(({ detail: _detail, ...row }) =>
    mapStrings({ ...row, at: row.at - start }, norm),
  );
  const messages = calls.map((c, i) =>
    mapStrings(
      { ...c, message: maskToken(c.message, `${id} turn ${i + 1}`) },
      norm,
    ),
  );
  const files = {
    "result.json": json(result),
    "transitions.json": json(transitions),
    "messages.json": json(messages),
  };
  for (const [name, text] of Object.entries(files)) {
    if (hasRawId(text)) {
      console.error(`ts-golden: ${id}/${name} still holds a raw id`);
      process.exit(1);
    }
    writeFileSync(path.join(dir, name), text);
  }
  simulated.push({
    id,
    pipeline: rel(s.pipeline),
    script: rel(s.script),
    status: result.status,
    log: result.log.length,
    transitions: transitions.length,
    messages: messages.length,
    problems: result.problems.length,
    notes: result.notes.length,
  });
}
FakeAdapter.prototype.startTurn = fakeStartTurn;

// --- broken scripts ----------------------------------------------------------------

const BROKEN_SCRIPT_DEF = path.join(defsDir, "fix-loop/pipeline.yaml");
const brokenDef = loadDefinitionSync(BROKEN_SCRIPT_DEF).def;
mkdirSync(path.join(out, "script-problems"), { recursive: true });
const scriptProblems = [];
for (const b of brokenScripts) {
  let problems;
  try {
    parseScript(readFileSync(b.file, "utf8"), brokenDef);
  } catch (e) {
    if (!(e instanceof ScriptError)) throw e;
    problems = e.problems;
  }
  if (problems === undefined) {
    console.error(`ts-golden: ${rel(b.file)} is a valid script`);
    process.exit(1);
  }
  writeFileSync(
    path.join(out, "script-problems", `${b.name}.json`),
    json(problems),
  );
  scriptProblems.push({
    name: b.name,
    file: rel(b.file),
    problems: problems.length,
  });
}

// --- input tables ------------------------------------------------------------------

if (tables.length !== INPUT_TABLES.length) {
  console.error(`ts-golden: missing input tables (${INPUT_TABLES.join(", ")})`);
  process.exit(1);
}
const table = (name) =>
  JSON.parse(readFileSync(path.join(negativeDir, name), "utf8"));
const iso = (ms, where) => {
  if (!Number.isFinite(ms)) {
    console.error(`ts-golden: ${where}: ${ms} is not an instant`);
    process.exit(1);
  }
  return new Date(ms).toISOString();
};

const resets = table("resets.json").map((r) => {
  const now = Date.parse(r.now);
  const at = parseReset(r.error, now);
  return {
    case: r.case,
    error: r.error,
    now: iso(now, r.case),
    reset: iso(at, r.case),
    afterMs: at - now,
  };
});
writeFileSync(path.join(out, "resets.json"), json(resets));

const jsonValues = table("json-values.json").map((r) => {
  const stringify = JSON.stringify(JSON.parse(r.text));
  return {
    case: r.case,
    text: r.text,
    stringify,
    bytes: Buffer.byteLength(stringify, "utf8"),
  };
});
writeFileSync(path.join(out, "json-values.json"), json(jsonValues));

// --- completion tools -----------------------------------------------------------
// The two tools src/completion/tools.ts serves, as an MCP server lists them, and
// what they answer for each shape of argument and each answer of the engine. The
// engine is a stub that records the call it receives and answers or throws as the
// case says.

const { stageCompleteTool, stageProgressTool } = await load(
  "completion/tools.js",
);

const stubEngine = (reply) => {
  const state = { call: null };
  const answer = async (a) => {
    state.call = a;
    if (reply.throws !== undefined) throw reply.throws;
    return reply.result;
  };
  return { state, engine: { complete: answer, progress: answer } };
};
const OK_NOW = { ok: true, next: "check", applied: "now" };
const completionCases = [];
const completionCase = (name, tool, args, opts = {}) => ({
  name,
  tool,
  args,
  ...opts,
});
const TOKEN_ARGS = { token: "t0k", outcome: "drafted" };
for (const c of [
  completionCase("complete-null", "stage_complete", null),
  completionCase("complete-array", "stage_complete", []),
  completionCase("complete-string", "stage_complete", "text"),
  completionCase("complete-number", "stage_complete", 5),
  completionCase("complete-no-token", "stage_complete", { outcome: "drafted" }),
  completionCase("complete-token-number", "stage_complete", {
    token: 5,
    outcome: "drafted",
  }),
  completionCase("complete-token-null", "stage_complete", {
    token: null,
    outcome: "drafted",
  }),
  completionCase("complete-no-outcome", "stage_complete", { token: "t0k" }),
  completionCase("complete-outcome-number", "stage_complete", {
    token: "t0k",
    outcome: 1,
  }),
  completionCase("complete-artifacts-string", "stage_complete", {
    ...TOKEN_ARGS,
    artifacts: "a",
  }),
  completionCase("complete-artifacts-null", "stage_complete", {
    ...TOKEN_ARGS,
    artifacts: null,
  }),
  completionCase("complete-artifacts-mixed", "stage_complete", {
    ...TOKEN_ARGS,
    artifacts: ["a", 2],
  }),
  completionCase("complete-artifacts-object", "stage_complete", {
    ...TOKEN_ARGS,
    artifacts: { a: "b" },
  }),
  completionCase("complete-recorded", "stage_complete", TOKEN_ARGS, {
    reply: { result: OK_NOW },
  }),
  completionCase("complete-already", "stage_complete", TOKEN_ARGS, {
    reply: { result: { ok: true, next: "check", applied: "already" } },
  }),
  completionCase(
    "complete-everything",
    "stage_complete",
    {
      token: "t0k",
      outcome: "drafted",
      fields: { b: 1, a: [true, null, "x"], c: { z: 1, y: 2 } },
      artifacts: ["s3://one", "two"],
    },
    { caller: { agent: "drafter" }, reply: { result: OK_NOW } },
  ),
  completionCase(
    "complete-fields-not-object",
    "stage_complete",
    { ...TOKEN_ARGS, fields: 5, artifacts: [] },
    { reply: { result: OK_NOW } },
  ),
  completionCase(
    "complete-fields-null",
    "stage_complete",
    {
      ...TOKEN_ARGS,
      fields: null,
    },
    { reply: { result: OK_NOW } },
  ),
  completionCase("complete-refused", "stage_complete", TOKEN_ARGS, {
    reply: { result: { ok: false, error: "that token is not valid" } },
  }),
  completionCase("complete-engine-error", "stage_complete", TOKEN_ARGS, {
    reply: { throws: new Error("the store is closed") },
  }),
  completionCase("progress-null", "stage_progress", null),
  completionCase("progress-array", "stage_progress", [1]),
  completionCase("progress-no-token", "stage_progress", { note: "n" }),
  completionCase("progress-token-number", "stage_progress", {
    token: 1,
    note: "n",
  }),
  completionCase("progress-no-note", "stage_progress", { token: "t0k" }),
  completionCase("progress-note-number", "stage_progress", {
    token: "t0k",
    note: 1,
  }),
  completionCase(
    "progress-saved",
    "stage_progress",
    { token: "t0k", note: "half done" },
    { caller: { agent: "drafter" }, reply: { result: { ok: true } } },
  ),
  completionCase(
    "progress-refused",
    "stage_progress",
    { token: "t0k", note: "half done" },
    { reply: { result: { ok: false, error: "note is required" } } },
  ),
  completionCase(
    "progress-engine-error",
    "stage_progress",
    { token: "t0k", note: "half done" },
    { reply: { throws: new Error("deadline exceeded") } },
  ),
]) {
  const make =
    c.tool === "stage_complete" ? stageCompleteTool : stageProgressTool;
  const { state, engine } = stubEngine(
    c.reply ?? { throws: new Error("the engine must not be called") },
  );
  const result = await make(engine).handler(c.args, c.caller);
  completionCases.push({
    name: c.name,
    tool: c.tool,
    args: c.args,
    caller: c.caller ?? null,
    call: state.call,
    text: result.text,
    isError: result.isError,
  });
}
const completionToolList = [stageCompleteTool({}), stageProgressTool({})].map(
  (t) => ({
    name: t.name,
    description: t.description,
    inputSchema: t.inputSchema,
  }),
);
writeFileSync(
  path.join(out, "completion-tools.json"),
  json({ tools: completionToolList, cases: completionCases }),
);

// --- the command line ----------------------------------------------------------------

// `main(argv, io)` of dist/cli/main.js, in process, from the repository root.
// Each case records {argv, code, stdout, stderr}; a path of this machine in an
// output becomes `<root>`, and one that is left is a bug of this script.
const { main: cliMain } = await load("cli/main.js");
const { explore } = await load("index.js");
const { Engine, loadDefinition, openSqliteStore } = await load("index.js");
const { VirtualClock } = await load("engine/clock.js");

const home = os.homedir();
const tmp = os.tmpdir();

/** Fails when `text` holds a path of this machine, a raw id or a `:main` session key. */
function assertPortable(where, text, extra = []) {
  const found = [root, home, tmp, ...extra].filter((p) => text.includes(p));
  if (found.length > 0) {
    console.error(`ts-golden: ${where} still holds a machine path: ${found}`);
    process.exit(1);
  }
  if (hasRawId(text)) {
    console.error(`ts-golden: ${where} still holds a raw id`);
    process.exit(1);
  }
  if (/:main\b/.test(text)) {
    console.error(`ts-golden: ${where} holds a session key ending in :main`);
    process.exit(1);
  }
}

/** One call of the command line. `argv` is what main receives. */
async function cliCall(argv) {
  let stdout = "";
  let stderr = "";
  const code = await cliMain(argv, {
    out: (t) => {
      stdout += t;
    },
    err: (t) => {
      stderr += t;
    },
  });
  const scrub = (s) => s.split(root).join("<root>");
  return { argv, code, stdout: scrub(stdout), stderr: scrub(stderr) };
}

const cliWritten = [];
/** Writes cli/<name>.json holding `cases`, after the machine checks. */
function writeCli(name, cases, extra = []) {
  const text = json(cases);
  assertPortable(`cli/${name}.json`, text, extra);
  const file = path.join(out, "cli", `${name}.json`);
  mkdirSync(path.dirname(file), { recursive: true });
  writeFileSync(file, text);
  cliWritten.push({ name, cases: cases.length });
}

const withText = async (argv, tails) => {
  const cases = [];
  for (const tail of tails) cases.push(await cliCall([...argv, ...tail]));
  return cases;
};

const cliAll = async (list) => {
  const cases = [];
  for (const argv of list) cases.push(await cliCall(argv));
  return cases;
};

const startDir = process.cwd();
process.chdir(root);
const FIX_LOOP_REL = "test/fixtures/defs/fix-loop/pipeline.yaml";
const REVIEW_LOOP_REL = "test/fixtures/defs/review-loop/pipeline.yaml";
const UNBOUNDED_REL = "test/fixtures/defs/unbounded/pipeline.yaml";
const HAPPY_REL = "test/fixtures/defs/fix-loop/scripts/happy.yaml";

// cli/main.json: the dispatcher and each usage error.
const mainArgs = [
  [],
  ["--help"],
  ["-h"],
  ["--help", "x"],
  ["frobnicate"],
  ["check", "--help"],
  ["check"],
  ["check", "--nope", REVIEW_LOOP_REL],
  ["check", "--json=1", REVIEW_LOOP_REL],
  ["check", "-x", REVIEW_LOOP_REL],
  ["check", "-h"],
  ["render", "--help"],
  ["render"],
  ["render", REVIEW_LOOP_REL, "extra"],
  ["render", REVIEW_LOOP_REL, "--current"],
  ["render", REVIEW_LOOP_REL, "--current", "-x"],
  ["render", REVIEW_LOOP_REL, "--current", "--json"],
  ["render", REVIEW_LOOP_REL, "--nope"],
  ["render", "-x", REVIEW_LOOP_REL],
  ["render", "-h"],
  ["render", "--json=1", REVIEW_LOOP_REL],
  ["simulate", "--help"],
  ["simulate"],
  ["simulate", FIX_LOOP_REL],
  ["simulate", FIX_LOOP_REL, "extra", "--script", HAPPY_REL],
  ["simulate", FIX_LOOP_REL, "--script", HAPPY_REL, "--nope"],
  ["simulate", FIX_LOOP_REL, "--script", HAPPY_REL, "--explore"],
  ["simulate", FIX_LOOP_REL, "--script", HAPPY_REL, "--max-paths", "5"],
  ["simulate", FIX_LOOP_REL, "--script", HAPPY_REL, "--max-depth", "5"],
  ["simulate", FIX_LOOP_REL, "--script", HAPPY_REL, "--max-steps", "5"],
  ["simulate", FIX_LOOP_REL, "--script"],
  ["simulate", FIX_LOOP_REL, "--script", "--json"],
  ["simulate", FIX_LOOP_REL, "--script", "-x"],
  ["simulate", FIX_LOOP_REL, "--script=-x"],
  ["simulate", FIX_LOOP_REL, "-x"],
  ["simulate", FIX_LOOP_REL, "-h"],
  ["simulate", FIX_LOOP_REL, "--json=1", "--explore"],
  ["simulate", FIX_LOOP_REL, "--explore", "--max-depth"],
  ["simulate", FIX_LOOP_REL, "--explore", "--max-depth", "-1"],
  ["simulate", FIX_LOOP_REL, "--explore", "--max-depth", "x"],
  ["simulate", FIX_LOOP_REL, "--explore", "--max-depth", "1.5"],
  ["simulate", FIX_LOOP_REL, "--explore", "--max-paths", "0"],
  ["simulate", FIX_LOOP_REL, "--explore", "--max-paths", "1.5"],
  ["simulate", FIX_LOOP_REL, "--explore", "--max-steps", "0"],
  ["simulate", FIX_LOOP_REL, "--explore", "--max-steps", "-"],
  ["simulate", FIX_LOOP_REL, "--explore", "--max-steps", ""],
  ["simulate", FIX_LOOP_REL, "--explore", "--max-steps", "1e3"],
];
writeCli("main", await cliAll(mainArgs));

// cli/check: every pipeline, and a mixed list.
const problemsOf = new Map(written.map((w) => [w.id, w.problems]));
const rows = (p) => `${rel(p.file)}`;
for (const p of pipelines) {
  writeCli(
    `check/${p.source}/${p.name}`,
    await withText(["check"], [[rows(p)], ["--json", rows(p)]]),
  );
}
writeCli(
  "check/mixed",
  await withText(
    ["check"],
    [
      [REVIEW_LOOP_REL, UNBOUNDED_REL, "/nonexistent/p.yaml"],
      ["--json", REVIEW_LOOP_REL, UNBOUNDED_REL, "/nonexistent/p.yaml"],
    ],
  ),
);

// cli/render: pipelines with no load problem, from the start stage and plain.
for (const p of pipelines) {
  if (problemsOf.get(`${p.source}/${p.name}`) !== 0) continue;
  const start = loadDefinitionSync(p.file).def.start;
  writeCli(
    `render/${p.source}/${p.name}`,
    await withText(["render", rows(p)], [[], ["--current", start]]),
  );
}
writeCli(
  "render/errors",
  await cliAll([
    ["render", REVIEW_LOOP_REL, "--current", "nowhere"],
    ["render", REVIEW_LOOP_REL, "--current", "constructor"],
    ["render", "/nonexistent/p.yaml"],
  ]),
);

// cli/simulate: each simulation golden, text and JSON; then the broken ones.
for (const s of simulations) {
  writeCli(
    `simulate/${s.source}/${s.name}`,
    await withText(
      ["simulate", rel(s.pipeline), "--script", rel(s.script)],
      [[], ["--json"]],
    ),
  );
}
const brokenCases = [];
for (const b of brokenScripts) {
  brokenCases.push(
    await cliCall([
      "simulate",
      rel(BROKEN_SCRIPT_DEF),
      "--script",
      rel(b.file),
    ]),
  );
}
brokenCases.push(
  await cliCall(["simulate", "/nonexistent/p.yaml", "--script", HAPPY_REL]),
  await cliCall(["simulate", FIX_LOOP_REL, "--script", "/nonexistent/s.yaml"]),
);
writeCli("simulate/errors", brokenCases);

// The hand-written explore definitions are the edits explore.test.ts makes to a
// definition in memory, written as files. Each must say what its test expects.
const exploreSources = [
  ...pipelines
    .filter((p) => p.source !== "negative")
    .map((p) => ({ source: p.source, name: p.name, file: p.file })),
  ...handwritten.map((h) => ({ source: "handwritten", ...h })),
];
const mustBe = (what, ok) => {
  if (!ok) {
    console.error(`ts-golden: hand-written explore definition: ${what}`);
    process.exit(1);
  }
};
const handLoaded = async (name) => {
  const h = handwritten.find((x) => x.name === name);
  mustBe(`${name} is missing`, h !== undefined);
  const loaded = loadDefinitionSync(h.file);
  mustBe(`${name} has load problems`, loaded.problems.length === 0);
  return loaded;
};
const baseDef = (fixture) =>
  structuredClone(
    loadDefinitionSync(path.join(defsDir, fixture, "pipeline.yaml")).def,
  );
const sameDef = (name, loaded, edited) => {
  const { id: _id, ...mine } = JSON.parse(JSON.stringify(loaded.def));
  const { id: _base, ...theirs } = JSON.parse(JSON.stringify(edited));
  mustBe(
    `${name} differs from its in-memory edit`,
    JSON.stringify(mine) === JSON.stringify(theirs),
  );
};
const LIMITS = { maxDepth: 40, maxPaths: 2000 };
{
  const loaded = await handLoaded("review-loop-no-end");
  const def = baseDef("review-loop");
  def.stages.check.outcomes.fail = {
    ...def.stages.check.outcomes.fail,
    next: [{ if: "check.findings > 1", to: "draft" }, { to: "failed" }],
  };
  sameDef("review-loop-no-end", loaded, def);
  const r = await explore(loaded, LIMITS);
  mustBe(
    "review-loop-no-end lacks its no_end path",
    r.problems.some(
      (p) =>
        p.problem === "no_end" &&
        p.stage === "check" &&
        p.path.join() === "draft:drafted,check:fail",
    ) && r.problems.every((p) => p.problem === "no_end"),
  );
}
{
  const loaded = await handLoaded("deploy-ungated-timeout");
  const def = baseDef("deploy-ungated");
  def.stages.review.onTimeout = { next: "release" };
  sameDef("deploy-ungated-timeout", loaded, def);
  const r = await explore(loaded, LIMITS);
  mustBe(
    "deploy-ungated-timeout lacks its ~timeout path",
    r.problems.some(
      (p) =>
        p.problem === "policy" &&
        p.stage === "release" &&
        p.path.join() === "check:unsure,review:~timeout,release:released",
    ) && !r.problems.some((p) => p.path.includes("review:approve")),
  );
}
{
  const loaded = await handLoaded("review-loop-unsatisfiable");
  const def = baseDef("review-loop");
  def.stages.check.outcomes.fail = {
    ...def.stages.check.outcomes.fail,
    fields: {
      type: "object",
      properties: { url: { type: "string", pattern: "^https://" } },
      required: ["url"],
    },
  };
  sameDef("review-loop-unsatisfiable", loaded, def);
  let message;
  try {
    await explore(loaded, LIMITS);
  } catch (e) {
    message = e.message;
  }
  mustBe(
    "review-loop-unsatisfiable does not fail as expected",
    message ===
      "check:fail: field url: no minimal string matches pattern ^https://",
  );
}

// Two hand-written definitions pin the pruning where no fixture does: an
// operator's answer ends the collection of ungated deploys (gated-merge: the
// deploy entered after it must not split the two ways into m), and a state
// already branched is not branched again by a later path with ticks to spare
// (slow-merge, at its own bounds: the slow way reaches m first, the fast way
// later with fewer ticks used).
const SLOW_MERGE_BOUNDS = ["--max-depth", "8", "--max-steps", "15"];
{
  const loaded = await handLoaded("gated-merge");
  const r = await explore(loaded, LIMITS);
  mustBe(
    "gated-merge does not explore 36 clean paths",
    r.paths === 36 && !r.truncated && r.problems.length === 0,
  );
}
{
  const loaded = await handLoaded("slow-merge");
  const r = await explore(loaded, {
    maxDepth: 8,
    maxPaths: 2000,
    maxSteps: 15,
  });
  mustBe(
    "slow-merge does not explore 20 paths at its bounds",
    r.paths === 20 && !r.truncated,
  );
}

// cli/explore: the defaults, text and JSON; the fixtures also at three bounds.
const FIXTURE_BOUNDS = [
  ["--max-depth", "0"],
  ["--max-paths", "3"],
  ["--max-steps", "1"],
];
for (const e of exploreSources) {
  const tails = [[], ["--json"]];
  if (e.source === "fixtures") {
    for (const bound of FIXTURE_BOUNDS) tails.push(bound, [...bound, "--json"]);
  }
  if (e.source === "handwritten" && e.name === "slow-merge") {
    tails.push(SLOW_MERGE_BOUNDS, [...SLOW_MERGE_BOUNDS, "--json"]);
  }
  writeCli(
    `explore/${e.source}/${e.name}`,
    await withText(["simulate", rel(e.file), "--explore"], tails),
  );
}

// simulate/explore: the library with pruning off, for the six fixtures of the
// pruning test.
const NOPRUNE = [
  "review-loop",
  "fix-loop",
  "deploy-ungated",
  "deploy-merge",
  "check-cycle",
  "unbounded",
];
mkdirSync(path.join(out, "simulate/explore"), { recursive: true });
for (const name of NOPRUNE) {
  const loaded = loadDefinitionSync(path.join(defsDir, name, "pipeline.yaml"));
  const full = await explore(loaded, {
    maxDepth: 3,
    maxPaths: 100_000,
    prune: false,
  });
  mustBe(`${name} without pruning was truncated`, full.truncated === false);
  writeFileSync(
    path.join(out, "simulate/explore", `${name}-noprune.json`),
    json(full),
  );
}

// cli/store: the store-fixture scenario, built with the TypeScript engine on a
// temporary SQLite file.
const tokenOf = (message) => {
  const line = message
    .split("\n")
    .find((l) => l.startsWith(TOKEN_PREFIX) && l.endsWith(TOKEN_SUFFIX));
  return line.slice(TOKEN_PREFIX.length, line.length - TOKEN_SUFFIX.length);
};

/** A store written by the engine on fix-loop: one run completed, one at the review gate. */
async function makeStore(dir, name, opts = {}) {
  const file = path.join(dir, name);
  const store = openSqliteStore(file);
  const adapter = new FakeAdapter();
  const clock = new VirtualClock(1_700_000_000_000);
  const loaded = await loadDefinition(
    path.join(defsDir, "fix-loop/pipeline.yaml"),
  );
  const registry = createRegistry();
  registry.actions.set("demo.publish", async () => undefined);
  const engine = new Engine({
    store,
    adapter,
    registry,
    clock,
    definitions: {
      current: (id) => (id === loaded.def.id ? loaded : undefined),
    },
  });
  const finish = async (outcome) => {
    await engine.tick();
    const call = adapter.calls.at(-1);
    const r = await engine.complete({
      token: tokenOf(call.message),
      outcome,
    });
    if (!r.ok) throw new Error(r.error);
  };
  const done = (await engine.startRun("fix-loop", { topic: "rust" })).runId;
  await engine.tick();
  adapter.setOutcome("fr_1", {
    state: "ended",
    ending: "ok",
    runtime: {
      provider: opts.provider ?? "demo-provider",
      model: "demo-model",
    },
  });
  await engine.tick();
  await finish("drafted");
  await finish("pass");
  await engine.tick();
  clock.advance(60_000);
  const gated = (
    await engine.startRun("fix-loop", { topic: opts.gatedTopic ?? "go" })
  ).runId;
  for (let i = 0; i < 3; i++) {
    await finish("drafted");
    await finish("fail");
  }
  await engine.tick();
  store.close();
  return { file, done, gated };
}

/** Runs `tails` against `fx`, recording argv with `<store>` and ids from `norm`. */
async function storeCases(fx, norm, calls) {
  const cases = [];
  for (const call of calls) {
    const argv = call.map((a) =>
      a === "$store"
        ? fx.file
        : a === "$done"
          ? fx.done
          : a === "$gated"
            ? fx.gated
            : a,
    );
    const r = await cliCall(argv);
    cases.push({
      argv: argv.map((a) => (a === fx.file ? "<store>" : norm(a))),
      code: r.code,
      stdout: norm(r.stdout),
      stderr: norm(r.stderr),
    });
  }
  return cases;
}

const scratch = mkdtempSync(path.join(tmp, "sekaisen-golden-"));
// process.exit (a failed check) skips finally; an exit handler runs either way.
process.on("exit", () => rmSync(scratch, { recursive: true, force: true }));
try {
  const fx = await makeStore(scratch, "runs.sqlite");
  const norm = idNormaliser();
  const R = ["runs", "--store", "$store"];
  const S = (id, ...flags) => ["status", id, "--store", "$store", ...flags];
  writeCli(
    "store/runs",
    await storeCases(fx, norm, [
      R,
      [...R, "--status", "completed"],
      [...R, "--status", "completed", "--status", "input_required"],
      [...R, "--status", "completed,input_required"],
      [...R, "--status", "failed"],
      [...R, "--limit", "1"],
      [...R, "--json"],
    ]),
    [scratch],
  );
  writeCli(
    "store/status",
    await storeCases(fx, norm, [
      S("$done"),
      S("$done", "--json"),
      S("$done", "--mermaid"),
      S("$done", "--json", "--mermaid"),
      S("$gated"),
      S("$gated", "--json"),
      S("$gated", "--mermaid"),
      S("$gated", "--json", "--mermaid"),
      S("nope"),
    ]),
    [scratch],
  );

  // A run whose agent-derived text holds control characters.
  const own = await makeStore(scratch, "control.sqlite", {
    gatedTopic: "go\u001b[2J\nstatus: completed\u009b31m\u0007",
    provider: "demo\u001b]0;title\u0007-provider",
  });
  const store = openSqliteStore(own.file);
  store.tx((t) => {
    t.appendTransition({
      runId: own.gated,
      stageRunId: null,
      fromState: "input_required",
      toState: "input_required",
      event: "note\u001b[1m",
      outcome: null,
      actor: "agent:intruder\u001b[31m\r\u0085",
      at: 1_700_000_100_000,
      detail: null,
    });
  });
  store.close();
  const normOwn = idNormaliser();
  const cases = await storeCases(own, normOwn, [
    S("$gated"),
    S("$gated", "--json"),
    S("$done"),
    S("$done", "--json"),
  ]);
  // The text view must carry no control character but the line feed.
  for (const c of cases.filter((c) => !c.argv.includes("--json"))) {
    mustBe(
      "a text status holds a control character",
      [...c.stdout].every((ch) => {
        const n = ch.codePointAt(0);
        return n === 0x0a || (n >= 0x20 && (n < 0x7f || n > 0x9f));
      }),
    );
  }
  writeCli("store/control-chars", cases, [scratch]);
} finally {
  rmSync(scratch, { recursive: true, force: true });
}
process.chdir(startDir);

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
the hand-written broken definitions in \`testdata/ts-golden-src/\`; how it simulates every
conformance case and fixture script; and what it answers for a set of broken scripts, reset
phrases and JSON texts. The Go packages are checked against these files word for word. **Do not edit them by hand**: change the
TypeScript reference or the generator and regenerate.

## Regenerate

\`\`\`sh
npm ci && npm run build
node scripts/ts-golden.mjs
\`\`\`

The script deletes this folder and writes it again. It is deterministic: a sorted file walk, no
timestamps, no machine paths. Running it twice gives no diff.

Its input \`testdata/ts-golden-src/\` is written by hand: one folder per broken definition, with
neutral roles and \`demo.\` host names; \`scripts/\`, the broken simulation scripts; and the input
tables ${INPUT_TABLES.map((t) => `\`${t}\``).join(" and ")}. \`briefs-escape/briefs/link.md\` is a symbolic link out of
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

## Simulations

${simulated.length} simulations: every conformance case's \`script.yaml\` (${simulated.filter((s) => s.id.startsWith("conformance/")).length}) and every script under a
fixture's \`scripts/\` (${simulated.filter((s) => s.id.startsWith("fixtures/")).length}), each run with \`simulate(loaded, parseScript(script, loaded.def))\` and no
options. Each has a folder \`simulate/<source>/<name>/\` with:

| File | What it holds |
|------|---------------|
| \`result.json\` | The whole \`SimulationResult\`, keys in TypeScript order: \`status\`, \`reachedEnd\`, \`log\`, \`coverage\`, \`problems\`, \`notes\`, \`elapsedMs\`. |
| \`transitions.json\` | Every transition row of the run, oldest first, as the store returns it without \`detail\`: \`id\` (the store's sequence, from 1), \`runId\`, \`stageRunId\`, \`fromState\`, \`toState\`, \`event\`, \`outcome\`, \`actor\`, and \`at\` as milliseconds after the run was created. |
| \`messages.json\` | Every \`startTurn\` call the harness received, in order, resends under a known key included: \`agent\`, \`sessionKey\`, \`message\`, \`capMs\`, \`idempotencyKey\` (\`tools\` is left out). The completion token is replaced by \`<token>\`, before ids are replaced. |

The TypeScript engine draws ids at random (\`r_\` or \`s_\` and 12 Crockford base-32 characters).
In \`transitions.json\` and \`messages.json\` each id is replaced by \`r_<n>\` or \`s_<n>\`, numbered per
prefix in the order of first appearance: \`transitions.json\` read first, row by row and key by key,
then \`messages.json\`, call by call and key by key, inside every string. \`result.json\` holds no id.
Details are not recorded: the reasons they carry are messages, pinned by the engine's own tests.

| Golden | Pipeline | Script | Status | Log lines | Turns sent | Problems | Notes |
|--------|----------|--------|--------|-----------|------------|----------|-------|
${simulated.map((s) => `| \`simulate/${s.id}\` | \`${s.pipeline}\` | \`${s.script}\` | ${s.status} | ${s.log} | ${s.messages} | ${s.problems} | ${s.notes} |`).join("\n")}

## Script problems

\`script-problems/<name>.json\` holds the \`problems\` of the \`ScriptError\` that
\`parseScript(text, def)\` throws for \`testdata/ts-golden-src/scripts/<name>.yaml\`, in order, with
\`def\` the definition of \`${rel(BROKEN_SCRIPT_DEF)}\` (the one the TypeScript script tests use).
A problem starting \`yaml: \` quotes the YAML parser after that prefix; compare its prefix only.
The generator fails when a broken script parses.

| Golden | Script | Problems |
|--------|--------|----------|
${scriptProblems.map((p) => `| \`script-problems/${p.name}.json\` | \`${p.file}\` | ${p.problems} |`).join("\n")}

## Reset phrases

\`resets.json\` has ${resets.length} rows, one per row of \`testdata/ts-golden-src/resets.json\`, in order:
\`case\`; \`error\`, the harness error; \`now\`, the input instant as \`toISOString()\`; \`reset\`,
\`parseReset(error, now)\` (\`src/engine/classify.ts\`) as \`toISOString()\`; and \`afterMs\`, \`reset\`
minus \`now\`. Zone rows read the time-zone data of the ICU bundled with Node, and ISO rows go
through V8's \`Date.parse\` (it reads February 30 as March 2 and drops fraction digits past the
third), so regenerating on another Node major can change them. \`Intl\` folds the case of a zone
name, so the lower-case zone rows read the zone they name.

## JSON values

\`json-values.json\` has ${jsonValues.length} rows, one per row of \`testdata/ts-golden-src/json-values.json\`, in order:
\`case\`; \`text\`, a JSON text; \`stringify\`, \`JSON.stringify(JSON.parse(text))\`; and \`bytes\`, the
length of \`stringify\` in UTF-8. A lone surrogate is written as its \`\\uXXXX\` escape by
\`JSON.stringify\`, so every \`stringify\` is well-formed UTF-16.

## Command line

\`cli/\` holds what \`main(argv, io)\` of \`dist/cli/main.js\` does, called in process from the repository
root with paths relative to it: for each case \`{argv, code, stdout, stderr}\`, in a JSON array. The
repository root in an output (a Node file error) is written \`<root>\`; a path a case's own argv names
(\`/nonexistent/p.yaml\`) is kept. The generator fails when the root, the home directory or the
temporary directory of the store still appears in a file, and when an id is raw. ${cliWritten.length} files, ${cliWritten.reduce((n, f) => n + f.cases, 0)} cases:

| File | Cases |
|------|-------|
| \`cli/main.json\` | No argument, \`--help\`, \`-h\`, \`--help x\`, an unknown command; for check, render and simulate, \`--help\` and each usage error: an unknown option, \`--json=1\`, \`-x\`, \`-h\`, a missing value, an ambiguous value, missing and extra positionals, the simulate mode and count errors. |
| \`cli/check/<source>/<name>.json\` | \`check <file>\` and \`check --json <file>\` for each of the ${written.length} pipelines. \`cli/check/mixed.json\`: a clean file, a broken one and \`/nonexistent/p.yaml\` in one call. |
| \`cli/render/<source>/<name>.json\` | \`render <file>\` and \`render <file> --current <start stage>\`, for each pipeline with no load problem. \`cli/render/errors.json\`: an unknown stage, \`constructor\` (the reference reads it as a stage of every object), a missing file. |
| \`cli/simulate/<source>/<name>.json\` | \`simulate <file> --script <script>\`, text and \`--json\`, for each simulation. \`cli/simulate/errors.json\`: each broken script of \`testdata/ts-golden-src/scripts/\`, a missing pipeline and a missing script. |
| \`cli/explore/<source>/<name>.json\` | \`simulate <file> --explore\`, text and \`--json\`, for each conformance case and fixture and the ${handwritten.length} hand-written definitions (source \`handwritten\`); the fixtures also at \`--max-depth 0\`, \`--max-paths 3\` and \`--max-steps 1\`, text and JSON; \`slow-merge\` also at \`--max-depth 8 --max-steps 15\`, text and JSON. |
| \`cli/store/*.json\` | The store scenario below: \`runs.json\` (plain, one status, two statuses by two flags and by a comma, a status no run has, \`--limit 1\`, \`--json\`), \`status.json\` (each run as text, \`--json\`, \`--mermaid\` and both, and an unknown run) and \`control-chars.json\` (the text and JSON of both runs of a store whose agent-derived text holds control characters). |

Three of the hand-written explore definitions in \`testdata/ts-golden-src/explore/\` are the edits
\`explore.test.ts\` makes to a definition in memory, written as files with a copy of their fixture's
\`briefs/\`: \`review-loop-no-end\` (a failing guard: a \`no_end\` path), \`deploy-ungated-timeout\` (a gate's
timeout leading to a deploy: a \`policy\` path through \`review:~timeout\`) and \`review-loop-unsatisfiable\`
(fields no minimal value satisfies: \`<file>: error explore check:fail: field url: no minimal string matches pattern ^https://\`).
The generator checks that each file loads to its in-memory edit, and that its result is what its test expects.
Two more pin the pruning where no fixture does, each written for it: \`gated-merge\` (an operator gate,
then two ways into \`m\`, one through a deploy: 36 clean paths, because a deploy entered after the
operator's answer does not split the state at \`m\`) and \`slow-merge\` (a slow poll-gate way and a fast
way into \`m\`: 20 paths at \`--max-depth 8 --max-steps 15\`, because a state branched once is not
branched again by a later path with ticks to spare). The generator checks those counts.
They are no pipelines of the ${written.length} above and have no folder of findings.

**The store scenario.** The generator writes the store of \`test/unit/cli/store-fixture.ts\` with the
TypeScript engine on a temporary SQLite file: a virtual clock at 1700000000000 ms, the fake adapter, the
\`fix-loop\` fixture, one run that completes after a drafter turn reporting \`demo-provider\` and
\`demo-model\`, and a minute later a run held at the review gate after three failed checks. Run ids are
replaced by the generator's \`r_<n>\` numbering, one numbering per store, in the order of first appearance
(argv, then stdout, then stderr, case by case). \`argv\` holds \`<store>\` for the file's path: the Go test
rebuilds each call with its own store and ids, and compares stdout, stderr and the exit code only.

\`simulate/explore/<name>-noprune.json\` holds the library's \`explore(loaded, {maxDepth: 3, maxPaths:
100000, prune: false})\` for the six fixtures of the pruning test (\`${NOPRUNE.join("`, `")}\`): an
\`ExploreResult\`, \`JSON.stringify(result, null, 2)\` and a newline.

## Files read but not recorded

Every other file under \`conformance/cases/\`, \`test/fixtures/defs/\` and \`testdata/ts-golden-src/\`:

| File | Why |
|------|-----|
${skipped.map(([f, why]) => `| \`${f}\` | ${why} |`).join("\n")}

Every \`pipeline.yaml\` in those folders and in \`testdata/ts-golden-src/\` is recorded (the hand-written ones under \`explore/\` by the command line section), and so is every run
script, broken script and input table named above. A shorthand field named \`__proto__\`, which the TypeScript loader drops
from \`properties\`, would have to be: no source uses one.

## Author

d3vn0mi
`;
writeFileSync(path.join(out, "README.md"), readme);

console.log(
  `ts-golden: ${written.length} pipelines, ${guardEntries.length} guards, ${simulated.length} simulations, ${scriptProblems.length} broken scripts, ${resets.length} resets, ${jsonValues.length} JSON values -> ${rel(out)}`,
);
