# Spec: the shared socket — V1

Solution status: implemented (proposed 2026-12-30 with the defaults the owner asked for)

Lets `sekaisen serve` run as a user of its own while the agents' user keeps the calls it needs, with
no store credential and no way to start runs or reload pipelines. Follows
[serve](SPEC-serve.md) and the "A separate user for `serve`" section of `docs/serve.md`, which this
replaces for the agents' side.

## Objective

`docs/serve.md` already describes `serve` under a user of its own. Two things still tie the agents'
user to the engine's power:

- The stage tools reach the store as the agent role. That role can insert and update `stage_runs`,
  `runs` and `transitions` directly, so whoever holds its password can write a finished stage
  without a token.
- The operator tools reach the control socket only as `serve`'s user, through a sudo rule that
  hands the whole socket to every process of the agents' user.

After this step `serve` can open a second socket, the **shared socket**, for a group it names. It
answers only the calls the configuration lists, and it takes completions and progress notes, so a
stage tool needs neither the store nor the agent role. The agents' user gets reads, completions and
the calls the host chooses, and never `start` or `reload` unless the host lists them.

## Configuration

```yaml
control:
  socket: /var/lib/sekaisen/control/control.sock
  shared:
    socket: /run/sekaisen/shared.sock
    group: agents
    calls: [read, complete, progress, gate, answer, cancel]
```

- `shared` is optional; without it nothing changes.
- `shared.socket` is an absolute path in another folder than `control.socket`.
- `shared.group` names a group `serve`'s user is a member of. A group that does not exist, or one
  `serve` is not in, is refused at load with what to do.
- `shared.calls` lists what the socket answers, from: `read` (`GET /v1/pipelines`, `GET /v1/runs`,
  `GET /v1/runs/{id}`, `GET /v1/health`), `complete`, `progress`, `gate`, `answer`, `cancel`,
  `start`, `reload`. It may not be empty; an unknown name is refused; a name twice is refused.

## The socket

- Its folder must exist, belong to `serve`'s user, have the group `shared.group`, and have mode
  0750: the group can enter it and never write to it, so it cannot replace the socket. Another
  owner, group or mode, or a link, is refused and never changed. `serve` does not make the folder
  (its owner and group are the host's to set, for instance with a unit's `ExecStartPre`).
- The group can enter the folder, so the socket must never be reachable by it, or by anyone, with
  a mode the umask left. `serve` binds it inside a fresh staging folder of its own, mode 0700, in
  the same folder; sets its group to `shared.group` and its mode to 0660 there; renames it to its
  final path; and removes the staging folder. A Unix socket keeps working when renamed. The group
  can connect only once the socket is in place with its final group and mode, whatever the umask.
- It has its own lock (`<socket>.lock`), stale-socket handling and close, as the control socket.
- `serve` listens on both sockets and stops both on shutdown. A failure to open the shared socket
  fails the start, as the control socket's does.

## Calls

**On both sockets:**

- `POST /v1/stages/complete` with `{"token", "agent", "outcome", "fields", "artifacts"}` and
  `POST /v1/stages/progress` with `{"token", "agent", "note"}` run the engine's completion and
  progress, whose refusals are unchanged. The answer is the engine's result,
  `{"ok", "next", "applied", "error", "retry"}`, so a client words it as the completion tools do
  today. A refusal is a `200` with `ok: false`: the engine answered; it is not a socket error.

**On the shared socket only:**

- A call whose name is not in `calls` is answered `403` with the new error kind `forbidden` and a
  message that names the call, before the engine sees it.
- `complete` and `progress` need a non-empty `agent`; an empty one is answered `invalid`. The agent
  is the caller's word, checked against the stage's agent like `sekaisen-mcp --agent`: it stops a
  mistake, not a caller who lies.
- Every call that changes something (`complete`, `progress`, `gate`, `answer`, `cancel`, and
  `start` and `reload` when listed) is logged by `serve` at info level with the call, the run or the
  stage, and the actor or agent, so the log tells the two sockets apart. The transitions are
  unchanged.

The control socket keeps answering every call, as today.

## `sekaisen-mcp --socket`

A third form serves the stage tools over a socket:

```
sekaisen-mcp --socket <path> --agent <id>
```

- `--agent` is required and must not be empty. `--socket` excludes `--store`, `--schema`,
  `--harness`, `--owner` and `--operator`.
- The tools, their names, schemas and texts are those of the `--store` form; a refusal reads the
  same. A socket that cannot be reached is a tool error that says so and changes nothing.
- `--operator --control <shared socket>` works unchanged; a call the socket refuses comes back as
  the tool's error with the `forbidden` message.

## CLI

- `sekaisen runs` and `sekaisen status` take `--control <socket>` as well as `--store`; they exclude
  each other. Over a socket:
  - `runs` takes `--status`, `--limit` (at most 200, the API's bound; more is a usage error) and
    `--json`, and prints what it prints over a store. It sends its own default limit, 20, so both
    forms list as many runs.
  - `status` takes `--json` and `--follow [--interval]`. `--mermaid` needs `--store`: the API does
    not serve definitions. The API's view holds less than a store, so the socket form shows less:
    the last 20 transitions without their place in the whole log, a stage named only while its
    stage run was live at a read (any other by the stage run's id), no providers, no retry index
    and no edge coverage. `--json` prints the API's own object. `--follow` says on stderr when
    more transitions came between two reads than one view holds, and stops when the run ends.
- `sekaisen start --inputs-file -` reads the inputs from stdin, so an operator running the command
  as `serve`'s user need not make a file that user can read.

## Docs

- `docs/serve.md`: a section "The shared socket"; "A separate user for `serve`" rewritten around
  it (the stage tools entry uses `--socket`, the operator tools entry uses the shared socket, the
  agent role is not needed, the sudo rule goes).
- `docs/cli.md`: `--control` on `runs` and `status`, `--inputs-file -`.
- The `sekaisen-mcp` usage text and wherever its forms are documented.
- `docs/store.md` "Roles and grants": the agent role is needed only by the `--store` form.
- CHANGELOG under Added.

## Testing

- Config: each refusal above (group missing or not joined, folder mode, owner, group, link, empty or
  unknown or doubled call, same folder as the control socket).
- Socket: mode 0660 and group set; a second `serve` refused by the lock; stale socket removed.
- Calls: every call not listed answers `forbidden`; `complete` and `progress` through both sockets,
  including a wrong token, a wrong agent and an empty agent; the log line for a changing call.
- `sekaisen-mcp --socket`: a stage completed and a progress note recorded against a real `serve`;
  an unreachable socket; flag exclusions.
- CLI: `runs` and `status` over a socket against a running `serve`; `--mermaid` with `--control`
  refused; `--inputs-file -`.
- End to end: a run whose agent stage is completed through `sekaisen-mcp --socket`, with a gate
  answered and a cancel refused or allowed as `calls` says.

## Boundaries

- The format, the schema, the conformance cases, the transition log and the goldens do not change.
- The store's schema does not change. The agent role stays for the `--store` form.
- No change to the control socket's rules or calls, other than the two completion calls.

## Deferred

- Authenticating the caller of the shared socket (for instance by peer credentials per agent).
- Serving definitions over the API, for `--mermaid` and edge coverage over a socket.
