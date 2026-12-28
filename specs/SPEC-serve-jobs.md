# Spec: serve jobs — V1

Solution status: implemented (proposed 2026-12-28 with the defaults the owner asked for)

Adds jobs to the `hooks:` section of `sekaisen serve`: work that takes longer than one host call,
started by one command and followed by another, with the handle between them kept by `serve`.
Follows [serve hooks](SPEC-serve-hooks.md), whose deferred list named this; answers issue #24 with
the approach that changes nothing in the format.

## Objective

A hook runs one process per call, and the engine's call timeout (30s) bounds it. An action that
takes minutes, such as starting a deploy or a CI run on another system and waiting for its result,
cannot be one hook call. The workaround is three hooks, an action that starts the work, a fact
polled by a gate, and a check that reads the result, each keeping its own state outside sekaisen.

After this step one job in `serve.yaml` gives a pipeline those three names, and `serve` keeps the
state between them:

```yaml
stages:
  deploy:
    type: action
    action: deploy.start
    next: deployed
  deployed:
    type: gate
    poll: { fact: deploy.done, every: 30s }
    timeout: 2h
    on_timeout: { next: failed }
    outcomes: { over: { next: result } }
  result:
    type: check
    check: deploy.result
    outcomes: { succeeded: done, failed: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
```

The pipeline format, the schema, the conformance suite and the goldens do not change: a job only
registers checks, actions and facts, which format 1 already lets a definition use. The gate's
`timeout` is the job's deadline and its `every` the poll interval.

## Interface

### The configuration file

```yaml
hooks:
  state_dir: /var/lib/sekaisen/jobs
  jobs:
    deploy:
      start:  { command: [/usr/local/bin/deploy-start], timeout: 20s }
      poll:   { command: [/usr/local/bin/deploy-poll] }
      cancel: { command: [/usr/local/bin/deploy-cancel] }   # optional
```

- `jobs` maps a job name to its commands. A job name follows the rule of a hook name.
- `start` and `poll` are required, `cancel` is optional. Each is a hook (`command`, `timeout`) with
  the rules of the other hooks: an absolute program, no shell, a `timeout` of at most 28s.
- `state_dir` is required when `jobs` is not empty: an absolute path, cleaned before it is used.
  `serve` creates it with mode 0700 when missing, and refuses to start when it cannot write there,
  when it is a link or not a folder, when another user owns it, or when it is open to other users
  (any group or other permission bit).
- A job registers the action `<job>.start`, the fact `<job>.done`, the check `<job>.result` and, with
  a `cancel`, the action `<job>.cancel`. When any job has a `cancel`, `serve` also registers the
  action `jobs.cancel`. A name that is also a configured hook of the same kind, or a name two jobs
  would both register, is refused at start.

### What the commands read

The hook request, with `kind` `job`, `name` the job, and two more keys:

- `step`: `start`, `poll` or `cancel`;
- `handle`: for `poll` and `cancel`, what `start` printed.

`idempotency_key` is the key of the `<job>.start` call on all three steps, so a command can match
its records to the attempt that started the job. `stage` is the stage being run: the action stage
for `start`, the gate or the check for `poll`, the stage that cancels for `cancel`.

### What the commands answer

| Step | Success | Answer |
|---|---|---|
| start | exit 0 | `{"handle": "<1 to 4096 bytes>"}` |
| poll | exit 0 | `{"done": false}`, or `{"done": true, "outcome": "<name>"}` |
| cancel | exit 0 | stdout is ignored |

The rules for anything else are a hook's: a non-zero exit, a kill, stdout over 64 KiB, or an answer
not of that shape is an error, logged with the head of stderr. `outcome` is given only with
`"done": true`, and must then be a non-empty string.

## Behaviour

- **`<job>.start`.** Runs `start` and keeps the handle with the call's idempotency key, under the
  run and the job. When the run already holds a handle for this job under the same key, the call
  is a repeat, as after a restart: `start` is not run again and the call succeeds. A handle under
  another key is an earlier start in the same run, as a loop back or a retry: when the job has a
  `cancel` and the earlier one has not ended, `cancel` runs on it at the same time as `start` (a
  failure is logged, not returned), and the new handle replaces the old one. The two run together
  so that each has the whole call timeout for its own `timeout`. When the new handle cannot be
  kept, the call fails and, with a `cancel`, the job it started is canceled rather than left
  running unknown.
- **`<job>.done`.** Without a handle for the run, it fails: `job deploy has not started in run …`,
  which the poll gate writes as `poll_error` and polls again after its backoff. With an outcome
  already kept, it holds without running `poll`. Otherwise it runs `poll`; when the job is done the
  outcome is kept and the fact holds.
- **`<job>.result`.** Returns the outcome kept by `<job>.done`. Without one it runs `poll`; a job
  that is done gives its outcome, which is kept; one still running is an error (`job deploy is
  still running`). An outcome the check stage does not declare ends it as
  `check_invalid_outcome`, as for any check.
- **`<job>.cancel` and `jobs.cancel`.** `<job>.cancel` runs `cancel` on the run's handle for the
  job, unless the job has ended (an outcome is kept, or it was canceled): then it succeeds and does
  nothing. It also marks the run's job as to be canceled, with a state of its own when there is no
  handle yet: a `start` still running when the run was canceled, as after a call timeout or in
  another `serve` on the same store, cancels the job it started as soon as it ends, whatever state
  an earlier job left, and fails when that cancel fails; a repeat of that `start` tries the cancel
  again. `jobs.cancel` does the same for every job that has a `cancel`, all at
  once, so one `on_cancel` stage covers every job and each cancel has the whole call timeout; the
  errors of the jobs it could not cancel, a state that cannot be read among them, are returned
  together, and stop no other job's cancel.
- **The state.** One file per run and job under `state_dir`, named from hashes of the run id and the
  job name, mode 0600, written to a temporary file, synced, renamed into place, and its folder
  synced. It holds the run, the job, the key, the handle, when it started, and the outcome or the
  cancel once known. Every read and write holds a lock: a mutex in the process and an `flock` on
  `state_dir/.lock`, so two `serve` processes on one store can share the folder.
- **Sweeping.** An hour after start and then once a day, `serve` removes the state of each run that
  has ended (completed, failed or canceled) more than 24 hours ago. The hour lets an `on_cancel`
  left pending while `serve` was down find its jobs first. A run the store does not know is left
  alone, so `serve` processes with different stores may share one folder. A failure to read or
  remove is logged at `WARN` and the sweep goes on.
- **Exactly once is the commands' work.** `serve` writes the handle after `start` exits. When it
  stops between the two, the repeat runs `start` again with the same key: `start` must use the key
  to recognise work it has already started. `docs/serve.md` says so.

## Security

- A handle may be a credential for the other system: the folder is 0700, and one open to others is
  refused, each file is 0600, and the handle is passed on stdin, never on the command line or in the
  log.
- File names are hashes: a job name or run id never forms a path.
- The commands run as every hook runs, with the filtered environment and the same request data,
  which an agent can shape.

## Tests

- Configuration: each key; refusals (no `start`, no `poll`, relative programs, a timeout over 28s, a
  missing or relative `state_dir`, a job name that is empty or has a control character, a derived
  name that clashes with a hook or with another job's).
- The registry: the names a job registers, with and without `cancel`, and `jobs.cancel`.
- Start: the handle is kept; a repeat with the same key does not run `start` again; a new key runs
  `cancel` on the old handle alongside `start`; a handle that cannot be kept cancels the new job; a
  bad answer (no handle, empty, over 4096 bytes, an unknown key) fails.
- Poll: not started; running; done keeps the outcome and later calls do not run `poll`; the request
  carries the step, the handle and the start's key; an outcome with `"done": false`, or a missing
  outcome with `"done": true`, fails.
- Result: the kept outcome; polls when none is kept; still running fails.
- Cancel: nothing started; a start that ends after the cancel; ended; runs `cancel` once; `jobs.cancel` cancels each live job at once,
  joins the errors, and goes on past a state that cannot be read.
- The state: the file mode, the folder mode, an open folder, a link and a file refused, a state file that cannot be
  read is an error, the handle never in the log.
- Sweeping: an ended run's state goes, a live run's and an unknown run's stay, a run that ended an
  hour ago stays.
- End to end (the store, a fake harness): a pipeline with `deploy.start`, a poll gate on
  `deploy.done` and a check on `deploy.result` runs to its end under `serve`.

## Success Criteria

- A team runs an action that takes minutes under `serve` with three small commands and no state of
  its own.
- `docs/serve.md` documents `jobs`, `state_dir`, the steps' requests and answers, the names, the
  exactly-once rule, sweeping, and that the state is local to the host; the CHANGELOG has the line.
- No change to format 1, the schema, `conformance/` or the goldens.

## Out of Scope (Deferred)

- An action the engine itself keeps open, one stage instead of three, with the deadline, the retry
  and the cancel of the stage covering the whole job, and the handle in the store so it moves with
  `copy-store` and shows in `status`. It changes the format; tracked in issue #32 until a
  pipeline needs it.
- State in the store instead of a folder.
- Facts and checks that run long: a job covers actions only.

## Decisions

1. **Where the handle lives.**
   - (a) **Chosen:** a folder `serve` owns, one file per run and job. No store schema change.
   - Not chosen: (b) a table in the store: survives a move to another host and is copied by
     `copy-store`, but adds a migration to both stores for a `serve`-only feature.
2. **What the job registers.**
   - (a) **Chosen:** three names (`start`, `done`, `result`) and, with a cancel command, two more.
     The pipeline keeps three stages; the gate gives the deadline and the poll interval.
   - Not chosen: (b) one action that blocks until the job ends: bounded by the call timeout, the
     problem itself.
3. **A second start in the same run.**
   - (a) **Chosen:** replace the handle, cancelling the earlier job first when it has a cancel
     command and has not ended. A loop that restarts a job does not leave the earlier one running.
   - Not chosen: (b) refuse it: a retry or a loop back would fail on its own earlier attempt.
4. **The kept outcome.**
   - (a) **Chosen:** the poll that passes the gate keeps the outcome, and the check reads it, so the
     check does not depend on the other system still knowing the job.
   - Not chosen: (b) the check always polls: a job the other system has already forgotten would fail.
5. **Cleaning up.**
   - (a) **Chosen:** sweep the state of runs that ended more than a day ago, at start and daily. A
     check called again after a restart still finds its outcome, and an `on_cancel` action that runs
     after the run ends still finds the handle.
   - Not chosen: (b) remove the state as soon as the check reads it: a repeat of the check after a
     restart would find nothing.
