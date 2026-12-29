# Security policy

sekaisen sits between AI agents and the decisions about what happens next in a pipeline, so what an
agent may and may not do is part of the design, not an afterthought. This policy covers what is
supported, how to report a vulnerability, how to verify a release, and what counts as one.

## Supported versions

sekaisen is 0.x. Its latest release candidate, 0.1.0-rc.4, is out; 0.1.0 is not. Until 0.1.0,
report against the latest release candidate or the default branch.

| Version | Supported |
|---|---|
| The default branch | Reports about a flaw in the design or in the code are welcome now |
| 0.1.0-rc.4 | Reports are welcome; fixes go into the next release candidate or 0.1.0 |
| 0.1.0-rc.3 | Superseded by 0.1.0-rc.4; report against it instead |
| 0.1.0-rc.2 | Superseded by 0.1.0-rc.4; report against it instead |
| 0.1.0-rc.1 | Superseded by 0.1.0-rc.4; report against it instead |
| 0.x, once released | The latest minor release receives security fixes; earlier ones do not |

## Reporting a vulnerability

**Please do not report a security problem in a public issue, discussion or pull request.**

Report it privately, through GitHub's private vulnerability reporting:

- open the repository's **Security** tab and choose **Report a vulnerability**; or
- go straight to
  [github.com/d3vn0mi/sekaisen/security/advisories/new](https://github.com/d3vn0mi/sekaisen/security/advisories/new).

Please include:

- what you found, and its impact;
- the sekaisen version or commit (`sekaisen --version` prints it), and the adapter in use;
- your OS, and the Go version you built with, or the release archive you used and whether its
  attestation verified ([below](#verifying-a-release));
- your PostgreSQL version, if the store is involved;
- a reproduction with a minimal definition and a simulation script, or the adapter calls that show
  it. **Never send private prompts, transcripts, secrets or database dumps**, not even in a private
  report.

**What happens next:**

1. The maintainer aims to acknowledge your report within 7 days.
2. Together, you confirm the problem and agree a fix and a disclosure date.
3. The fix ships with a GitHub security advisory. The advisory credits you, unless you prefer not to
   be named, and a CVE is requested where one is warranted.

## Verifying a release

Each release has one archive per platform holding both binaries, an SPDX SBOM
`<archive>.sbom.json` for each archive, `checksums.txt` listing the archives and the SBOMs, and the
schema `format-1.json`. The release
workflow attests the build provenance of the archives, `checksums.txt` and `format-1.json` on GitHub
Actions. Before you use a release, check the archive's attestation with the GitHub CLI, then the
checksums:

```sh
gh attestation verify sekaisen_0.1.0_linux_amd64.tar.gz --repo d3vn0mi/sekaisen \
  --signer-workflow d3vn0mi/sekaisen/.github/workflows/release.yml
gh attestation verify checksums.txt --repo d3vn0mi/sekaisen \
  --signer-workflow d3vn0mi/sekaisen/.github/workflows/release.yml
sha256sum --ignore-missing -c checksums.txt        # Linux
grep ' sekaisen_0.1.0_darwin_arm64.tar.gz$' checksums.txt | shasum -a 256 -c    # macOS
```

A verified attestation says the file was built by this repository's release workflow, which runs
only for a pushed version tag: `--signer-workflow` rejects an attestation that another workflow of
the repository signed. The SPDX SBOM of each archive is covered through `checksums.txt`. A release
binary's `--version` prints its tag.

## The model: agent output is untrusted input

Everything an agent sends to the engine is treated as untrusted input to typed completion. An agent
can choose among the outcomes its stage declares, and nothing more. In 0.1:

- **Completion tokens are scoped.** Each attempt of each stage run gets its own token, derived with
  HMAC-SHA-256 from a secret only the dispatching host holds and the attempt's idempotency key. Only
  its SHA-256 hash is stored, and a process that only takes completions, such as `sekaisen-mcp`,
  never holds the secret. A retry, a deadline or a cancellation retires a token, and a call with a
  retired token is refused and logged, never applied.
- **The caller is checked where it is known.** Where the harness reports who is calling,
  `stage_complete` and `stage_progress` accept a call only from the agent the stage was dispatched
  to. Through `sekaisen-mcp`, that holds only when it runs with `--agent <id>`; without it, any agent
  that holds a stage's live token can complete that stage.
- **Outcomes and fields are validated.** An undeclared outcome, a missing field, a wrong type, a
  non-object `fields` or an oversized payload is a precise tool error, and nothing is stored.
- **Agents cannot steer past the engine.** No completion tool can skip a stage, resolve or cancel a
  gate, or write state directly. Gates are resolved only through the host's own surfaces, and every
  resolution records who resolved it.
- **Definitions run no code.** Guards are a small fixed expression language, evaluated by the engine.
  Brief templates substitute values and nothing else. Host behaviour enters only by name, as checks,
  actions and polled facts the host has registered.
- **The engine makes no network call of its own.** It talks to the harness only through the
  adapter, and to its state only through the store. Only the PostgreSQL store and an adapter
  connect, and only to what the host configures. There is no telemetry and no update check.
- **The agents' database role is narrow, not harmless.** The role `sekaisen-mcp` connects as can
  insert and update rows of `runs`, `stage_runs` and `transitions`, so with plain SQL it can move
  or end any run. Its credential stays out of the agents' reach: see
  [roles and grants](docs/store.md#roles-and-grants).

## What counts as a vulnerability

**In scope:**

- **Completing what you were not given.** A `stage_complete` or `stage_progress` that takes effect
  with a retired token, for another stage run or attempt, or from an agent other than the one
  dispatched, where the harness reports the caller.
- **Escaping the declared outcomes.** An outcome the stage does not declare, or fields that fail
  their schema, reaching the store or moving the run.
- **Steering past a gate.** Any path by which an agent's tool call resolves, cancels or skips a gate
  or a stage, or writes run state directly.
- **Code execution.** A definition, a brief, a guard or an agent's fields that makes code run in the
  engine's process, beyond the host-registered names.
- **Token exposure.** A plaintext completion token written to the store, the transition log or a log
  line outside the brief it was rendered into.
- **Credential exposure.** A database credential reaching an agent through sekaisen's output, logs,
  briefs or environment handling.
- **Checks that pass a violation.** A definition that `sekaisen check` accepts although a stage marked
  `deploys: true` is reachable without an operator gate.
- **Resource exhaustion** from agent input beyond the documented limits, such as the cap on `fields`.

**Out of scope** (please open a normal issue instead):

- an agent that picks a declared outcome that is wrong: the engine guarantees the shape of a
  completion, not its truth;
- prompt injection inside the harness, or the harness's own security;
- anyone who can already write the definitions or the host's registered code, or who holds the
  engine's (owner) database credential: they are trusted by design;
- an agent that has been handed the credential of the database role `sekaisen-mcp` connects as on
  purpose. That role can move or end any run with plain SQL, as
  [roles and grants](docs/store.md#roles-and-grants) says, and the credential is meant to stay out
  of the agents' reach. A way for an agent to obtain it through sekaisen (a password logged, echoed,
  or accepted from an agent's environment) is in scope;
- a vulnerability in a harness itself: please report it upstream, and tell us too if the way sekaisen
  calls it makes it reachable.

Good-faith research on your own machine, with your own or synthetic pipelines, is welcome.
