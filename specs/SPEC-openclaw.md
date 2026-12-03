# Spec: openclaw — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 5. Replaces the TypeScript in-process plugin
(`src/openclaw/`, [`docs/openclaw.md`](../docs/openclaw.md)) with an out-of-process adapter.

## The out-of-process question (answered before code, as `SPEC-go-port.md` requires)

**Can an engine outside the OpenClaw gateway drive it, or must a JavaScript plugin call the Go
engine?** It can, for every call the engine needs, on OpenClaw 2026.9.2's public gateway API
(WebSocket, protocol v4), checked against the installed package and its documentation:

| Adapter call | Gateway API | Notes |
|---|---|---|
| `Capabilities` | the adapter's own options | turn cap, concurrency, subscription provider come from configuration |
| `OpenSession` | none needed | the first turn creates the session; keys as in the reference |
| `StartTurn` | `agent` (`operator.write`) with `idempotencyKey`, `deliver: false`, `timeout` | the gateway uses the idempotency key as the run id; its dedupe is in memory for 5 minutes, so the adapter checks the task ledger for the key before it sends again |
| `ReadRunOutcome` | `tasks.list` by session key (paged), then `tasks.get` | the durable ledger; `agent.wait` alone never decides a state (an unknown run reads as a timeout) |
| runtime provider/model | `sessions.describe` | `activeModelProvider` when set, else `modelProvider`; reported only when known |
| `AbortTurn` | `sessions.abort` with `runId` | scoped to the run; `CanAbort: true` |
| `Deliver` | none under read/write scopes | `chat.inject` needs `operator.admin` and `sessions.send` starts a turn; returns "not supported" as the reference did; not called by the engine |
| completion | `sekaisen-mcp` in the gateway's MCP server list | see `SPEC-completion.md` |

Only optional capabilities need code inside the gateway: a trusted caller id on completion, a
tool-call guard, gate buttons. None is in this step (owner decisions 2026-12-02). So the engine runs
as its own process and no plugin ships.

## Objective

`adapter/openclaw` implements `adapter.Harness` as a gateway WebSocket client, so a host runs the Go
engine as its own service beside an OpenClaw gateway.

## Interface

```go
package openclaw // github.com/d3vn0mi/sekaisen/adapter/openclaw

type Options struct {
	URL          string        // ws://127.0.0.1:<port>; loopback by default
	Identity     string        // path of the persisted Ed25519 device identity (created on first run)
	DeviceToken  string        // path of the persisted device token (written after pairing)
	BootstrapToken string      // path of the gateway token, used only until paired
	Agents       []string      // the agents pipelines may use
	TurnCap      time.Duration // reported in Capabilities
	MaxConcurrent int
	SubscriptionProvider string
	RequestTimeout time.Duration // client-side, above every server-side wait
}

func New(o Options) (*Adapter, error)
func (a *Adapter) Run(ctx context.Context) error           // connect, keep connected, reconnect with backoff
func (a *Adapter) Reconnected() <-chan struct{}            // a value after every reconnect but the first
// *Adapter implements adapter.Harness.
```

Secrets are passed as file paths, never values, and are never logged. The gateway-token file holds
the bare token on one line, or one `NAME=value` line whose value is used; anything else is refused.
Also: `Options.OnError` (reports what the client carried on past) and a required `URL`; a protocol
mismatch stops `Run`. The client identifies itself as `gateway-client` in `cli` mode; the live check
confirms the gateway accepts it (it is pinned at pairing).

## Behaviour

- **Protocol.** WebSocket JSON frames; the first is `connect` with protocol 4..4; the device signs the
  gateway's challenge (Ed25519, the documented v3 payload); bootstrap with the gateway token until a
  human approves the pairing once, then the persisted device token. The adapter never uses the
  internal backend client path the gateway reserves for itself. A protocol other than 4 is refused
  with an error naming both versions.
- **Scopes.** `operator.read` and `operator.write` only. No model override, so no `operator.admin`
  (owner decision: no model pins in this step).
- **Requests.** Every request has a client timeout above any server-side wait it carries (the
  two-timeout trap); `UNAVAILABLE` (a gateway starting or draining) is "try again", never a turn
  failure.
- **Session keys** as the reference: `agent:<agent>:pipe-<run>` for a run session,
  `agent:<agent>:proj-<project>` for a project session.
- **Outcomes.** A ledger row maps to `running`, `ended` (`ok`, `error`, `timeout`, `killed`, with the
  error text: `tasks.get` when the summary's 120 characters may have cut it), or `unknown` when no row
  carries the run id. A turn cut by a gateway restart (its error is the gateway's restart or drain
  text) is `ended` with ending `lost`, so the engine ends the attempt `lost` on its next tick
  whichever way it meets the turn: reading it, or finding it in the ledger on a resend (the key is
  then returned as started, and its next read is `lost`).
- **Gateway restarts.** The engine outlives the gateway. Cut turns read `lost` (above); a turn the
  gateway accepted but never wrote to its ledger reads `unknown`, which a normal tick leaves to its
  deadline. So a host calls `Engine.Resettle(ctx)` (`SPEC-engine.md`) on each value from
  `Reconnected()`, which ends such turns `lost`. `Reconnected()` has a buffer of one and coalesces,
  so a slow host never misses a restart.
- **Ambiguous starts.** A connection that drops after an `agent` request was sent and before its
  acceptance arrived returns an error wrapping `adapter.ErrMaybeStarted`, so the turn keeps its
  reservation lease (the step-4 single-holder rule); a refused request is an ordinary error.
- **Resend.** Before sending a key again, the adapter looks it up in the ledger; a turn already there
  is returned as started, so a gateway restart that lost the in-memory dedupe cannot start a key
  twice. (A sub-second window between the gateway accepting a turn and writing its ledger row
  remains; the reservation lease keeps other engines out of it.)
- **Moving runs.** A run already pinned with `providers: subscription` or `allow` keeps dispatching
  if its schema's harness changes to one that cannot report the runtime; a host moves such runs to
  this adapter only after the live check enables the policy.
- **Provider policy.** The runtime is reported only when the gateway says which provider ran.
  Until a live check confirms that a fallback to another provider shows there, the adapter reports
  `ReportsRuntime: false`, so the engine refuses a pipeline with `providers: subscription` or
  `allow` with a message saying why (`fleet` pipelines run). Fail-safe: nothing for a host to
  forget.
- **Credential files.** The identity and device-token files are created with mode 0600 and written
  atomically; an existing one that is group- or world-readable is refused.

## Engine and adapter changes

`Engine.Resettle`, the `lost` ending, `adapter.ErrMaybeStarted` and `Capabilities.ReportsRuntime`
are specified in `SPEC-engine.md` and `SPEC-adapter.md`.

## Tests

- Every frame the client sends and the fake gateway answers validates against the gateway's
  published `protocol.schema.json` at a pinned version (vendored if its licence permits, else
  fetched by the test from the pinned package), so a misread of the protocol fails on both sides.
- A fake gateway (a WebSocket server in the test speaking the protocol subset from recorded frames):
  handshake and pairing (bootstrap, then device token), challenge signing against the documented
  payload, protocol mismatch, each adapter call's request and its mapping of answers, `UNAVAILABLE`,
  request timeouts, reconnect with backoff, `Reconnected()`.
- Resend after a simulated gateway restart: the ledger has the key, nothing is sent again.
- Outcome mapping: every ledger status, a cut error text, restart, drain and lost-task texts → ended `lost`; a refusal line only from the gateway's error,
  never from the summary or result (agent output).
- `Engine.Resettle`: in-flight turns settled after a reconnect; a running one kept; shared with a
  reconciliation in progress.
- End to end with the fake gateway, PostgreSQL and `sekaisen-mcp`: a run of the conformance
  `happy` pipeline completes; a gateway restart mid-turn ends the attempt `lost` and the retry
  completes; a gateway restart between the dispatch's first commit and the record (the resend finds
  the cut row) does the same; a connection dropped before the acceptance keeps the lease.
- **Live check before merge (owner-approved, read-only):** pairing approval, the handshake,
  `tasks.list` and `sessions.describe` against the real gateway; no turns. If it is not run, the PR
  says plainly that the adapter is unverified against a live gateway.

## Success Criteria

- The tests above pass with `-race`; conformance 9/9 and goldens unchanged.
- `adapter/openclaw` imports `adapter` (and `engine` nowhere); one new dependency,
  `github.com/coder/websocket` (a small, maintained WebSocket client), named in the PR with why;
  `go.mod` keeps `go 1.26.0`.
- `docs/openclaw.md` describes the Go adapter in step 7, when the TypeScript tree goes; until then
  this spec is the reference.

## Out of Scope (Deferred)

The optional in-gateway plugin (trusted caller id, tool guard, gate buttons); model pins; turning
on `providers: subscription`/`allow` (after the live check); host wiring for a particular
deployment (a service unit, a database, pairing), which belongs to the host.

## Decisions

- Out of process, no plugin (owner, 2026-12-02): every required call is on the public API; a plugin
  would add a second language and a gateway restart per change for optional features only.
- Secrets by path, minimal scopes, loopback by default.
