# Spec: serve hooks — V1

Solution status: implemented (proposed 2026-12-21 with the defaults the owner asked for)

Adds host commands to `sekaisen serve`: a `hooks:` section in its configuration names commands that
`serve` registers as the host's checks, actions and facts, so a pipeline with a `check` stage, an
`action` stage or a poll gate runs under `serve` without a host program written in Go. Follows
[serve](SPEC-serve.md), whose deferred list named this the next step.

## Objective

Today `serve` checks every pipeline against an empty host registry, so a definition with a `check`
stage, an `action` stage or a poll gate is refused (`action demo.publish is not registered by the
host`), and a team that needs one writes its own Go host around the library.

After this step:

- `serve.yaml` maps a check, action or fact name to a command; `serve` fills one `host.Registry` with
  them and gives it to both the pipelines folder (so the checks see the names) and the engine (so the
  calls find them).
- A hook command reads one JSON object on stdin, what the stage is and what the run knows, and answers
  on stdout and with its exit status.
- Pipelines whose names are all covered by hooks load and run; a name no hook covers is refused as
  today.

The pipeline format, the schema, the conformance suite and the goldens do not change: a hook only
fills a name format 1 already lets a definition use.

## Interface

### The configuration file

A new optional top-level key, read with the rest of the file at start:

```yaml
hooks:
  checks:
    ci.green:
      command: [/usr/local/bin/ci-green, --repo, main]
  actions:
    demo.publish:
      command: [/usr/local/bin/publish]
      timeout: 10s                # optional, under the engine's call timeout (30s)
  facts:
    pr.merged:
      command: [/usr/local/bin/pr-merged]
```

- `checks`, `actions` and `facts` are mappings from a name to a hook. A name is the host's own string,
  as in the library (`demo.publish`); it is not empty and has no control character. A name may appear
  in more than one kind: they are separate registries in the library too.
- `command` is a non-empty list whose first element is an absolute path, checked at start as
  `notify.command` is; a program that is missing or not executable fails each call, and the failure
  is logged. Nothing is passed through a shell.
- The engine's call timeout (30s) bounds every host function, a hook included: when it passes, the
  command is killed with its process group and the attempt ends as `timeout`. A hook's own optional
  `timeout`, a positive duration under the call timeout, kills it sooner; that is the hook failing, so
  the attempt ends as `turn_error` with `timed out after <timeout>` as the error.
- Unknown keys are refused, as everywhere in the file.

### What a hook reads

One JSON object on stdin, then end of file:

```json
{
  "kind": "action",
  "name": "demo.publish",
  "run": "run_01J…",
  "stage": "publish",
  "now": "2026-12-21T09:00:00.000Z",
  "inputs": { "repo": "main" },
  "stages": { "build": { "pr_url": "https://…" } },
  "idempotency_key": "…"
}
```

- `inputs` are the run's inputs; `stages` holds, for each stage that has completed in the run, the
  fields of its latest completion, keyed by stage id. Both keep the key order they were stored with.
- `idempotency_key` is present for an action only: the stage run's `<run>:<stage>:<attempt>`
  (`<run>:cancel` for the `on_cancel` action), the same when an attempt's call is made again, as
  after a restart, and new for each attempt.
- Nothing is passed on the command line beyond the configured arguments.

### What a hook answers

| Kind | Success | Answer |
|---|---|---|
| check | exit 0 | stdout is one JSON object `{"outcome": "<name>"}` |
| action | exit 0 | stdout is ignored |
| fact | exit 0 | stdout is one JSON object `{"holds": true}` or `{"holds": false}` |

Anything else is an error: a non-zero exit, a kill, stdout over 64 KiB, stdout that is not exactly
one JSON object of that shape (unknown keys refused, keys matched exactly and given once), or a missing or wrongly typed value. The error
text is the exit status and the first line of stderr that is not blank, at most 200 bytes, with
control characters removed. The engine then treats the error as it treats a Go function's:

- a check or an action ends its attempt as `turn_error` (as `timeout` when the engine's call timeout
  passed), and the stage's `retry` decides what happens next; a check that names an outcome the stage does not declare ends
  its attempt as `check_invalid_outcome`, as in the library;
- a fact is polled again after the poll gate's backoff, and writes `poll_error` as
  [docs/format.md](../docs/format.md#poll-gates) describes.

### How a hook runs

As the notify command does: the environment of the `serve` process without any variable whose name
holds `TOKEN`, `SECRET`, `PASSWORD` or `KEY` (in any case), a working folder of `/`, its own process
group, killed with everything it started when its own timeout passes or the call's ends. The first 2 KiB of
its stderr are kept for the log line of a failed call. Calls run concurrently: each call is its own
process, and two runs, or two polls, may run the same hook at the same time. There is no queue and no
retry inside `serve`; retries are the stage's.

## Behaviour

- **Start-up.** Hooks are read and validated with the configuration, before the store opens. The
  registry is filled once, then given to `OpenFolder` and to `engine.Options.Registry`. It is never
  changed while `serve` runs: SIGHUP and `reload` re-read the pipelines folder, not the configuration,
  so adding a hook needs a restart. `docs/serve.md` says so.
- **Logging.** A failed call logs one line at `WARN` with the kind, the name, the run, the stage, the
  exit status or `timeout`, and the stderr head. A successful call logs nothing.
- **The host API.** `host.StageCtx` gains `Stages func() map[string]any`: every completed stage's
  latest fields, keyed by stage id, a fresh copy on each call, as `Field` already copies. It is
  additive; `Field` is unchanged. The engine fills it from the snapshot it already reads for `Field`.

### Security

- A hook runs as the user `serve` runs as, with that user's files. A hook is the operator's code: the
  configuration file is trusted as it is for `notify.command`.
- What a hook reads on stdin is run data, inputs and agent-reported fields, which an agent can shape.
  `docs/serve.md` tells hook authors to treat it as untrusted: never pass it to a shell, never use it
  as a path or a command without checking it.
- The environment filter keeps credentials passed through the environment out by name, as for
  notify; the store credentials and the token secret are files `serve` reads, never passed to a hook.

## Tests

- Configuration: each key, refusals (unknown key, relative program, empty command, empty or control-character name, a timeout that is not positive or not under the
  call timeout).
- The runner, with small scripts in `serve/testdata`: each kind's success; each malformed answer
  (non-JSON, two objects, unknown key, wrong type, oversized stdout); non-zero exit with the stderr
  head in the error; timeout kills the process group; environment filtering; stdin carries the run,
  stage, inputs, stages and, for an action only, the idempotency key.
- Folder: a pipeline with a check, an action and a poll gate loads when hooks cover their names, and
  is refused, as today, when one is missing.
- Engine: `StageCtx.Stages` returns the latest fields of each completed stage, and a change to the
  returned value reaches neither the store nor a later call.
- End to end (PostgreSQL in testcontainers, the fake gateway): a pipeline with an agent stage, a check
  hook, an action hook and a poll gate on a fact hook runs to its end under `serve`; a failing action
  hook retries and ends the run in its `on_exhausted` target.

## Success Criteria

- A team runs a pipeline with `check` and `action` stages and a poll gate under `serve`, with the
  checks, actions and facts written as commands in any language, without writing Go.
- `docs/serve.md` documents `hooks:`, the stdin object, the answers, the error handling, the
  restart rule and the hook author's security notes; the CHANGELOG's Unreleased section has the line.
- No change to format 1, the schema, `conformance/` or the goldens.

## Out of Scope (Deferred)

- Host checks (verifying a whole definition) as commands.
- `sekaisen check --config serve.yaml`, to check a pipeline against a `serve` configuration's hooks
  before deploying it; today `serve` reports the refusal at load and on `reload`.
- Long-running hook processes (one process answering many calls over a pipe) for facts polled often.
  One process per call is the cost of the simple contract; a fact's `every` bounds it.
- Reloading hooks without a restart.
- Actions that outlast the call timeout. (Later: jobs, in [serve jobs](SPEC-serve-jobs.md).)

## Decisions

1. **How a command learns the run's fields.**
   - (a) **Chosen:** add `Stages func() map[string]any` to `host.StageCtx`, and pass every completed
     stage's fields. A hook author writes no configuration beyond the command, and the change to the
     library is additive.
   - Not chosen: (b) each hook lists the field paths it wants in the configuration, read through
     `Field`: no library change, but every hook carries a list that must follow the pipeline.
2. **The protocol.**
   - (a) **Chosen:** one process per call, JSON on stdin, JSON on stdout for checks and facts, the
     exit status for success. Any language, testable by hand with `echo '{…}' | hook`.
   - Not chosen: (b) an HTTP call to a URL: needs a listener the host runs; (c) a long-lived process
     speaking JSON lines: faster for frequent facts, but a supervisor for it, and a stuck process
     blocks every call (deferred).
3. **Timeouts.**
   - (a) **Chosen:** the engine's call timeout bounds every hook, as it bounds a Go function, and its
     ending is `timeout`; an optional per-hook `timeout` under it fails the call sooner, as
     `turn_error`. The command is killed through the call's ctx, so it never outlives the call.
   - Not chosen: (b) a `serve`-wide hook timeout under the call timeout: a second knob that changes
     the ending of every slow hook from `timeout` to `turn_error`; (c) raising the engine's call
     timeout for hooks: it bounds harness calls too.
4. **Reuse.** The process handling (environment filter, process group, kill, stderr head, wait delay)
   moves out of the notifier into one helper that both use. The notifier keeps its queue: a hook call
   is synchronous and concurrent, a notification is neither.
