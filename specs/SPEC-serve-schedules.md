# Spec: serve schedules — V1

Solution status: implemented (proposed 2026-12-23 with the defaults the owner asked for)

Adds schedules to `sekaisen serve`: a `schedules:` section in its configuration starts a pipeline at
the times a cron expression names, with the inputs and priority it gives, so a team runs a nightly
or hourly pipeline without a timer of its own. Follows [serve](SPEC-serve.md), whose deferred list
named it.

## Objective

Today a run starts only when someone or something calls the control socket: an operator with
`sekaisen start`, an agent with `pipeline_start`, or a timer the host sets up (a systemd timer, a cron
job) that calls `sekaisen start`. A host that wants a pipeline every night writes and maintains that
timer beside `serve`, with its own logging and its own idea of the time zone.

After this step:

- `serve.yaml` names schedules; each starts one pipeline at the times its cron expression matches.
- A scheduled start goes through the same path as `sekaisen start`: the pipeline must be loaded and
  ready, the inputs are checked against its definition, and the run's first transitions name the
  schedule as their actor.
- A start that fails is logged and does not stop `serve` or the schedule.

The pipeline format, the store's schema, the conformance suite and the goldens do not change: a
schedule only calls `Engine.StartRun`, as the control socket does.

## Interface

### The configuration file

A new optional top-level key, read with the rest of the file at start:

```yaml
schedules:
  nightly-audit:
    pipeline: audit
    cron: "0 3 * * *"            # minute hour day-of-month month day-of-week
    timezone: Europe/Athens      # optional, UTC by default
    inputs: { repo: main }       # optional
    priority: 5                  # optional
```

- `schedules` is a mapping from a name to a schedule. A name matches `^[A-Za-z0-9_.-]{1,64}$`.
- `pipeline` is required: the id of a pipeline in the pipelines folder. It is not checked against the
  folder when the configuration is read (a pipeline may arrive with a reload); `serve` logs at start a
  schedule whose pipeline is missing or refused.
- `cron` is required: five fields separated by spaces, minute (0–59), hour (0–23), day of the month
  (1–31), month (1–12) and day of the week (0–7, 0 and 7 both Sunday). A field is `*`, or a list,
  separated by commas, of numbers, ranges `a-b`, and steps `*/n` or `a-b/n`. When both day fields
  are restricted (neither starts with `*`), a day matches when either matches, as in classic cron.
  Names (`mon`, `jan`), macros (`@daily`) and a sixth field are refused. An expression that matches
  no day in the calendar's 400-year cycle (`0 0 31 2 *`) is refused; any other fires, however many
  years apart its days are (`0 0 29 2 */7`, a 29 February that is a Sunday).
- `timezone` is an IANA time zone name, read with `time.LoadLocation` from the zone database built
  into the program, so a host without zone files reads it too; the fields are read as wall time there.
  Unknown names, and `Local`, are refused. Without it the fields are UTC.
- `inputs` is a mapping, the run's inputs; left out, the run has none (an empty object). It is read
  from the YAML tree: a key is its text (`404:` is the key `"404"`), a date or a time is the text the
  file gives, any other scalar what YAML reads (quote a number with a leading zero to keep it as
  text). A value that cannot be JSON (an infinite number) or a key that is not a plain value is
  refused, without quoting the inputs. Its keys are stored sorted.
- `priority` is an integer; left out, the definition's default priority applies, as for
  `sekaisen start`.
- Unknown keys are refused, as everywhere in the file.

## Behaviour

- **When a schedule fires.** At start, each schedule's next time is the first minute after the
  current one that its expression matches. When that time comes the schedule starts a run, then
  takes the first matching minute after the current one. A wall time that a daylight-saving change
  skips is skipped that day; one that a change repeats fires once, at either occurrence.
- **Missed times are not made up.** A time that passes while `serve` is stopped is not started when
  it comes back; a restart a few seconds after a fire does not fire again. When `serve` wakes late
  (the machine slept, the clock was set forward), a schedule whose time has passed fires once, then
  takes the first matching minute after the current one. `serve` checks the clock at least once a
  minute, so a clock set forward or back is followed within a minute.
- **Starting.** The start is the one `sekaisen start` makes, through the code the control socket
  uses: a pipeline not in the folder, or refused, is not started; otherwise `Engine.StartRun` with the
  schedule's inputs and priority, and the actor `schedule:<name>`; then the engine is woken so the
  first stage goes out at once.
- **Overlap.** A schedule starts a run at every time it matches, whether or not its last run has
  ended, as a timer calling `sekaisen start` would.
- **Failure.** A start that is refused or fails (a missing or refused pipeline, inputs that do not
  validate, a store error) logs one line at `WARN`, `schedule failed`, with the schedule, the
  pipeline and the reason, and is not tried again; the schedule fires at its next time. A started run
  logs one line at `INFO`, `schedule started a run`, with the schedule, the pipeline and the run, even
  when `serve` is stopping; a start that failed because `serve` was stopping logs nothing.
- **Start-up.** Schedules are read and validated with the configuration, before the store opens. They
  begin once the control socket is open, and stop when `serve` stops; a start in flight ends with the
  store call it is in. `serve` logs each schedule at start with its next time, and a `WARN` for a
  schedule whose pipeline is missing or refused at that moment.
- **Reload.** `SIGHUP` and `sekaisen reload` read the pipelines folder again, not the configuration:
  a reload changes which definition a schedule starts, and a changed schedule takes a restart.

### Security

- The configuration file is trusted, as it is for hooks and the notify command: a schedule can start
  any pipeline in the folder with any inputs.
- A scheduled run is recorded with the actor `schedule:<name>`, so the transition log says which
  schedule started it.

## Tests

- The expression: each field's bounds, lists, ranges, steps, `7` as Sunday, the classic day rule,
  refusals (names, macros, six fields, out of range, a reversed range, a zero step, an expression
  that never matches), the next time across month ends, a leap day and a year end, a match decades
  away, and in time zones east and west of UTC across a spring and an autumn daylight-saving change.
- Configuration: every key, the defaults, refusals (unknown key, a bad name, no pipeline, no cron, an
  unknown time zone, `Local`, inputs that are not a mapping or do not convert, with no input quoted);
  dates, number keys and aliases in the inputs.
- The loop, with a manual clock: it fires at each matching minute, once after a late wake, never on
  a restart in the same minute, and stops when its context ends; a start that fails is logged and the
  next time still fires.
- Starting: the actor, the inputs and the priority reach the run; a missing pipeline, a refused one
  and invalid inputs are logged as `schedule failed`; the control socket's start keeps its replies.
- End to end (PostgreSQL in testcontainers, the fake gateway): a schedule starts a run under `serve`,
  its first transition names `schedule:<name>`, and its first stage is dispatched.

## Success Criteria

- A team runs a pipeline at fixed times under `serve` with a few lines of configuration, without a
  timer of its own.
- `docs/serve.md` documents `schedules:`, the expression, the time zone, missed times, overlap and
  failure; the CHANGELOG's Unreleased section has the line.
- No change to format 1, the store's schema, `conformance/` or the goldens.

## Out of Scope (Deferred)

- Skipping a fire while the schedule's last run is still live. Telling a schedule's runs apart needs
  the run's actor in a run filter, which the store does not have.
- Making up times missed while `serve` was stopped: it needs the last fire kept in the store.
- Listing schedules and their next times through the control socket, the command line and MCP; today
  the log has them.
- Pausing a schedule without a restart, reloading schedules with the pipelines.
- Month and day names, macros (`@daily`), seconds, jitter, intervals (`every: 6h`).
- Checking a schedule's inputs against its pipeline before its first fire.
- A notify event for a failed scheduled start.

## Decisions

1. **Where schedules live.**
   - (a) **Chosen:** in `serve.yaml`. A schedule is how one host runs a pipeline, not part of the
     pipeline, and format 1 does not change.
   - Not chosen: (b) a `schedule:` key in `pipeline.yaml`: a change to the format and its schema, and
     every host that loads the pipeline would run it on that schedule.
2. **The expression.**
   - (a) **Chosen:** five-field cron, numbers only, parsed in `serve`. Operators know it, it covers
     nightly, hourly and weekday schedules, and it needs no new dependency.
   - Not chosen: (b) a cron library: a dependency for a hundred lines; (c) intervals (`every: 6h`):
     without a stored last fire an interval restarts from each start of `serve`.
3. **Time zone.**
   - (a) **Chosen:** UTC unless `timezone` names one. UTC has no skipped or repeated times; a team that
     wants 03:00 local names its zone.
   - Not chosen: (b) the machine's local zone: the same file would fire at other times on another
     host.
4. **Missed times.**
   - (a) **Chosen:** not made up; the next time is always after the current minute. No state is kept,
     and a restart cannot start a run twice.
   - Not chosen: (b) making up the last missed time at start: needs the last fire in the store, and a
     store change, for a case the operator can cover with `sekaisen start`.
5. **Overlap.**
   - (a) **Chosen:** always start, as a timer calling `sekaisen start` does.
   - Not chosen: (b) skip while the last run is live: deferred, above.
6. **One start path.** The control socket's start (folder check, `StartRun`, wake) moves into one
   function that both the socket and the schedules call, so a scheduled start is refused for the same
   reasons, in the same words.
