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
const GUARD_TESTS = "test/unit/guard/guard.test.ts";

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

  const edges = edgesOf(def);
  const first = edges.find((e) => e.from === def.start);
  const taken = new Set(first ? [edgeId(first)] : []);
  for (const e of edges) {
    if (e.guard !== undefined) addGuard(e.guard, `${id}: ${edgeId(e)}`);
  }

  writeFileSync(path.join(dir, "problems.json"), json(loaded.problems));
  writeFileSync(path.join(dir, "hash.txt"), `${loaded.hash}\n`);
  writeFileSync(path.join(dir, "definition.json"), json(def));
  writeFileSync(path.join(dir, "findings.json"), json(findings));
  writeFileSync(path.join(dir, "findings-nocaps.json"), json(findingsNoCaps));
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

// --- README --------------------------------------------------------------------

const count = (source) =>
  written.filter((w) => w.id.startsWith(`${source}/`)).length;
const readme = `# TypeScript goldens

What the TypeScript reference build says about every conformance pipeline and test fixture. The Go
packages are checked against these files word for word. **Do not edit them by hand**: change the
TypeScript reference or the generator and regenerate.

## Regenerate

\`\`\`sh
npm ci && npm run build
node scripts/ts-golden.mjs
\`\`\`

The script deletes this folder and writes it again. It is deterministic: a sorted file walk, no
timestamps, no machine paths. Running it twice gives no diff.

## Contents

${written.length} pipelines: ${count("conformance")} conformance cases and ${count("fixtures")} test fixtures. Each has a folder
\`<source>/<name>/\` with:

| File | What it holds |
|------|---------------|
| \`problems.json\` | \`loadDefinitionSync(file).problems\`, in order. A problem starting \`yaml: \` quotes the YAML parser after that prefix; compare its prefix only. |
| \`hash.txt\` | \`loaded.hash\` and a newline. |
| \`definition.json\` | \`JSON.stringify(loaded.def, null, 2)\`, key order as TypeScript inserts it. |
| \`findings.json\` | \`runChecks\` with capabilities \`${JSON.stringify(CAPABILITIES)}\`. |
| \`findings-nocaps.json\` | \`runChecks\` with no capabilities. |
| \`mermaid.mmd\` | \`renderMermaid(def)\`. |
| \`mermaid-run.mmd\` | \`renderMermaid(def, {current, taken})\`: \`current\` is the definition's \`start\`; \`taken\` holds the id (\`edgeId\` of \`src/checks/edges.ts\`) of the first edge of \`edgesOf(def)\` that leaves \`start\`, or nothing when no edge leaves it. |

Both \`runChecks\` calls use a registry holding every check, action and poll fact the definition
names (as functions that are never called), no host checks, and the default \`unregisteredAs\`.
JSON files are \`JSON.stringify(value, null, 2)\` plus a newline.

\`guards.json\` has one entry per distinct guard source, sorted by UTF-16 code unit: \`source\`;
\`from\`, where it was found; then either \`ast\` (\`parseGuard\`'s tree; the TypeScript tree keeps
no positions besides each node's \`text\`), \`references\` (\`guardReferences\`) and \`bounds\`
(\`guardBounds\`), or \`error\` (the \`GuardSyntaxError\` message) and \`column\`. Fields that do not
apply are \`null\`. ${guardEntries.length} guards: the branch guards of the pipelines below, the ${literalCount} string
literals that \`${GUARD_TESTS}\` passes to \`parseGuard\`, \`run\` or \`b\` (both parse their
argument), and the ${computed.length} cases that file builds with expressions, rebuilt the same way.

## Pipelines

| Golden | Source | Problems | Findings | Taken edge |
|--------|--------|----------|----------|------------|
${written.map((w) => `| \`${w.id}\` | \`${w.file}\` | ${w.problems} | ${w.findings} | ${w.taken.map((t) => `\`${t}\``).join(", ") || "none"} |`).join("\n")}

## Files read but not recorded

Every other file under \`conformance/cases/\` and \`test/fixtures/defs/\`:

| File | Why |
|------|-----|
${skipped.map(([f, why]) => `| \`${f}\` | ${why} |`).join("\n")}

No pipeline is left out. A shorthand field named \`__proto__\`, which the TypeScript loader drops
from \`properties\`, would have to be: no source uses one.

## Author

d3vn0mi
`;
writeFileSync(path.join(out, "README.md"), readme);

console.log(
  `ts-golden: ${written.length} pipelines, ${guardEntries.length} guards -> ${rel(out)}`,
);
