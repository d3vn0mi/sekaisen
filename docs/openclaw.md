# The OpenClaw adapter

`adapter/openclaw` runs pipelines on an [OpenClaw](https://openclaw.ai) gateway. The engine runs as
its own process beside the gateway and drives it from outside, as a client of the gateway's
WebSocket API; no plugin is loaded into the gateway. Agents finish a stage by calling
`stage_complete` on `sekaisen-mcp`, which the gateway runs as one of its MCP servers. For the
interface this adapter implements, see [the harness adapter](adapter.md).

## What it needs from a gateway

- **Protocol 4** of the gateway's WebSocket API. The adapter asks for exactly that version; a
  gateway that speaks another stops `Run` with an error naming both versions when the gateway
  states its own, and the gateway's message otherwise.
- **The scopes `operator.read` and `operator.write`**, and no others. The adapter sends no model
  override, so it never needs `operator.admin`. A gateway that grants less is reported through
  `Options.OnError`, and the requests that need the missing scope are refused.
- **A loopback address, or TLS.** A `ws://` URL must name a loopback host; any other host needs
  `wss://`. The URL carries no user information, query or fragment: credentials come from files.

It uses these gateway methods:

| Adapter call | Gateway method | Notes |
|---|---|---|
| `Capabilities` | none | Reported from `Options` |
| `OpenSession` | none | The first turn creates the session |
| `StartTurn` | `tasks.list`, then `agent` | The ledger is read first, so a key already there is not sent again |
| `ReadRunOutcome` | `tasks.list`, `tasks.get`, `sessions.describe` | The task ledger decides; the session names the runtime |
| `AbortTurn` | `sessions.abort` | Scoped to the run |
| `Deliver` | none | Not supported, below |

## Pairing and the credential files

The adapter pairs with the gateway as an ordinary operator device:

1. On its first run it creates an Ed25519 device identity in the file `Options.Identity`. It signs
   the gateway's connect challenge with it on every connect.
2. Until the device is paired, it connects with the gateway token, read from the file
   `Options.BootstrapToken`. The gateway holds the pairing until the owner approves it once on the
   gateway host; meanwhile the adapter reports that it waits, with the request id to approve
   (`openclaw devices approve <id>`), and keeps trying. `State()` reports the same while it waits:
   not paired, with the request id in `PairingRequest`.
3. Once approved, the gateway issues a device token. The adapter writes it to the file
   `Options.DeviceToken` and connects with it from then on. If the gateway later refuses the device
   token, the adapter pairs again with the gateway token; with no `BootstrapToken`, `Run` stops with
   an error.

Every credential is a path, never a value, and nothing the files hold is logged or quoted in an
error. Each file is read only when it is a regular file that neither the group nor others may read
or write. The identity and the device token are written whole, with mode 0600: a temporary file in
the same folder, synced, then renamed, so a crash leaves the old file or the new one. The gateway
token file holds one line: the bare token, or `NAME=token` as an environment file has it. An empty
file, a second line, whitespace, `NAME=` with nothing after it and a quoted value are refused.

## `Options`

<!-- declaration: adapter/openclaw -->
```go
type Options struct {
	// URL is the gateway's WebSocket address, such as ws://127.0.0.1:18789.
	// A ws:// address must be a loopback one; any other host needs wss://.
	// Required.
	URL string
	// Identity is the path of the device's Ed25519 identity, created on
	// first run. Required.
	Identity string
	// DeviceToken is the path of the device token, written once the gateway
	// issues one after pairing. Required.
	DeviceToken string
	// BootstrapToken is the path of the gateway token, sent only while there
	// is no device token.
	BootstrapToken string
	// Agents are the agents pipelines may use; a turn for any other is
	// refused.
	Agents []string
	// TurnCap is the longest turn, reported in Capabilities; 90 minutes
	// when zero.
	TurnCap time.Duration
	// MaxConcurrent is how many turns may run at once, reported in
	// Capabilities; 8 when zero.
	MaxConcurrent int
	// SubscriptionProvider is the provider that counts as the subscription;
	// "claude-cli" when empty.
	SubscriptionProvider string
	// RequestTimeout is how long a request may wait for its answer beyond
	// any wait the request itself asks the gateway for, and how long it
	// waits for a connection; 10s when zero.
	RequestTimeout time.Duration
	// Backoff, when set, is both the floor and the cap of the reconnect
	// backoff. Zero keeps the 1s to 30s doubling.
	Backoff time.Duration
	// OnError receives what the client carried on past: a lost connection,
	// a refused handshake, a pairing waiting for approval. When nil, the
	// message goes to stderr, prefixed "sekaisen: openclaw: ".
	OnError func(msg string, err error)
	// OnLedgerRead, when set, is told of each turn ReadRunOutcome reads in
	// its session's task ledger, and whether a ledger row carried it.
	OnLedgerRead func(idempotencyKey string, fromLedger bool)
}

func New(o Options) (*Adapter, error)

func (a *Adapter) Run(ctx context.Context) error

func (a *Adapter) Reconnected() <-chan struct{}

func (a *Adapter) State() State

type State struct {
	Connected      bool
	Paired         bool
	PairingRequest string
}
```

`New` checks the options and connects to nothing; `Run` connects. One adapter call makes several
requests in turn (a ledger of several pages, then a send), so keep `RequestTimeout` well below the
engine's `CallTimeout` (30 seconds by default), or the engine gives up on a call that is still
working.

## Session keys

The engine's session keys map to OpenClaw session keys, lowercased:

| Engine key | OpenClaw key |
|---|---|
| `run:<runId>:<agent>` | `agent:<agent>:pipe-<runid>` |
| `project:<p>:<agent>` | `agent:<agent>:proj-<p>` |

In a project name, every character outside `[a-z0-9_-]` becomes `-` after lowercasing (two for a
character outside the Basic Multilingual Plane), so `project:Site A/v2:drafter` maps to
`agent:drafter:proj-site-a-v2`. Two names that differ only in those characters share a session.

The run id the adapter hands the engine is the OpenClaw session key and the turn's idempotency key,
joined by `|`, so a turn can be read again with no memory of its start, after a restart of either
process.

## Starting a turn

`StartTurn` refuses an agent that is not in `Options.Agents`. It then looks the idempotency key up
in the session's task ledger; a turn already there is returned as started and nothing is sent, so a
gateway restart that lost the gateway's in-memory dedupe of the key cannot start it twice. Otherwise
it sends an `agent` request with the key as `idempotencyKey` (the gateway runs the turn under it as
its run id), `deliver: false`, and the turn's cap as `timeout`, in whole seconds rounded up. It waits
only for the gateway's acceptance, never for the turn.

- A request that may have reached the gateway without its answer coming back (the connection
  dropped, or the answer timed out after it was sent) returns an error wrapping
  `adapter.ErrMaybeStarted`, so the stage run keeps its reservation; see [the harness
  adapter](adapter.md#startturn). So does an acceptance under another run id than the key.
- An `UNAVAILABLE` answer (a gateway starting, draining or at capacity), or no connection, wraps
  `openclaw.ErrUnavailable`: try again, never a turn's failure.
- `StartTurn.Tools` is not sent: the gateway grants an agent's tools from its own configuration.

## Reading a turn

`ReadRunOutcome` reads the run's newest row in its session's task ledger:

| Ledger row | Outcome |
|---|---|
| none | `unknown` |
| `queued`, `running` | `running` |
| `completed` | `ended`, `ok` |
| `failed` | `ended`, `error` |
| `timed_out` | `ended`, `timeout` |
| `cancelled` | `ended`, `killed` |
| an error that is the gateway's own restart, drain or lost-task text | `ended`, `lost` |

A run this adapter aborted reads `killed` once its row has ended, whatever the ending; while the row
is `queued` or `running` it reads `running`. The error of an ended turn is the
gateway's own error field, read again with `tasks.get` when the ledger cut it to 120 characters, and
never the turn's summary: the summary carries the agent's output, and an agent writing a usage-limit
line there must not be able to pause every pipeline on a provider. The runtime is read with
`sessions.describe`: the active fallback's provider and model when the gateway names one, else the
session's own, and none when either is missing.

## Completion through `sekaisen-mcp`

Add `sekaisen-mcp` to the gateway's MCP server list, so the pipeline agents can call
`stage_complete` and `stage_progress`:

```text
sekaisen-mcp --store "host=/run/postgresql dbname=demo user=demo_agent" \
  --schema demo --harness openclaw@demo --owner demo_owner [--agent <id>]
```

It attaches to the schema the engine opened, as the agent-facing role, which needs only `USAGE` on
the schema, `SELECT` on its tables, and `INSERT` and `UPDATE` on `stage_runs`, `runs` and
`transitions` ([roles and grants](store.md#roles-and-grants)). No password reaches the agent's
environment: `sekaisen-mcp` refuses one in `--store` and refuses a set `PGPASSWORD`, so the
credentials come from peer authentication or a passfile. `sekaisen-mcp` takes the caller from
`--agent` alone, so pass `--agent <id>` when a server entry serves one agent; without it, any agent
that holds a stage's token may complete it.

The brief's footer tells the agent to call `stage_complete`, and `StartTurn.Tools` lists
`stage_complete` and `stage_progress`. If the gateway shows the server's tools to the agent under
other names, for instance prefixed with the server's name (`openclaw mcp probe <name>` lists them),
give the engine those names in `engine.Options.CompletionTools`, such as
`{Complete: "sekaisen__stage_complete", Progress: "sekaisen__stage_progress"}`; `serve` takes them
as `gateway.completion_tool` and `gateway.completion_progress_tool`. The server itself keeps serving
`stage_complete` and `stage_progress`: only the names the engine writes change.

Through `sekaisen-mcp` a caller can complete, or report progress on, only the stage whose live
token it presents, and only its own stage when the entry passes `--agent`. The role itself is
broader: it can insert and update rows of `runs`, `stage_runs` and `transitions` with plain SQL, and
so move or end any run of the schema. An agent whose
tools run a shell as the same operating-system user as `sekaisen-mcp` reaches that identity. So run
`sekaisen-mcp` as a user the agents' own tools do not run as, and connect with peer authentication
mapped to the role (`pg_ident.conf`) or a passfile only that user can read. How the gateway starts
the server as that user is the host's configuration.

## `Run`, `Reconnected` and `Engine.Resettle`

`Run` connects, keeps connected and reconnects with a backoff doubling from one second to 30 seconds
(or after the delay a gateway that is starting asks for), until its `ctx` ends; it then returns nil.
It returns an error only for what reconnecting cannot mend: an unusable credential file, a refused
device token with no gateway token to pair again with, or a gateway that speaks another protocol
version.

The engine outlives the gateway. A turn the gateway cut by restarting or draining reads `lost`, so
the engine ends the attempt `lost` on its next tick and the stage's retry policy applies. A turn the
gateway accepted but never wrote to its ledger reads `unknown`, which a normal tick leaves to its
deadline. So a host calls `Engine.Resettle` on each value from `Reconnected()`, which settles every
turn in flight again and ends such turns `lost`. `Reconnected()` receives a value after every
connection but the first; it holds one value and coalesces, so a host that reads late still sees
that a reconnect happened.

**Check one live turn first.** Before wiring `Resettle` to `Reconnected()`, run one live turn on
the gateway's version and confirm that its task-ledger row shows up, carrying the turn's idempotency
key as its run id. If the row does not show, every read is `unknown`, and a reconnect would end
every turn in flight `lost`. The read-only probe in the repository,
`go run ./adapter/openclaw/internal/liveprobe --token-file PATH --state-dir DIR`, checks the
pairing, the handshake, the task ledger and the session description without starting a turn. It
keeps its own device identity in `--state-dir`, so it pairs as a device of its own, which the owner
approves separately from the host's.

A host can collect the same evidence from its own turns with `Options.OnLedgerRead`: it is told of
each turn `ReadRunOutcome` reads, with the turn's idempotency key and whether a ledger row carried
it (false when the read was `unknown`). A read that fails, or of a run id this adapter did not hand
out, is not reported. The callback runs on a goroutine of its own, one report at a time in the order
of the reads, so it never holds up a read. Reports that pile up behind a slow callback past a queue
of 64 are dropped, and told through `Options.OnError` at most once a minute, as
`1 ledger read report was dropped: the OnLedgerRead callback is behind` or
`<n> ledger read reports were dropped: the OnLedgerRead callback is behind`; a callback that panics
is ignored. `State()` reports the connection (live or
not), whether the gateway has accepted the device, and the pairing request waiting for approval; it
holds no credential and is safe to call from any goroutine.

[`sekaisen serve`](serve.md#the-rollout-check) makes this check visible without a program of its
own: it logs the first turn it reads after it starts, as `ledger row seen for <idempotency key>` or
`no ledger row for <idempotency key>: the read was unknown`, reports the same read in its health
call, and calls `Resettle` on each reconnect only once its configuration sets
`gateway.resettle_on_reconnect: true`.

## Provider policy

The gateway names the model it selected for a session, and names a fallback only while a fallback
notice is active, which no check has yet shown for every fallback. So the adapter reports
`ReportsRuntime: false`, until a live check shows that a fallback to another provider appears there.
Until then a pipeline with `providers: subscription` or `providers: allow` is refused on this
adapter: the checks report it as an error, and `Engine.StartRun` refuses it with a message saying
why. `providers: fleet` pipelines run. A run already started under such a policy is not stopped:
if a schema's harness name stays the same while the adapter behind it is swapped for this one, its
pinned `subscription` or `allow` runs keep dispatching, and their policy goes unchecked. Finish or
cancel such runs before the swap.

## Turn cap

`Capabilities` reports `Options.TurnCap`, 90 minutes when unset; `MaxConcurrent`, 8 when unset; and
`SubscriptionProvider`, `claude-cli` when unset. Each turn carries its cap to the gateway as the
`agent` request's `timeout`. Set `TurnCap` no higher than the gateway lets an agent's turn run: it is
the cap of every turn whose stage sets none, and the timing check compares each stage's cap with it.

## Cancel

`AbortTurn` sends `sessions.abort` with the run's session key and run id, so it stops that run only.
It reports the turn aborted only when the gateway says it aborted it; a turn that was no longer
running is not. A run this adapter aborted reads `killed` from then on, for the life of the
process, once its ledger row has ended, whatever the ending.

`Deliver` is not supported and returns an error: the gateway's transcript-only message needs
`operator.admin`, which this adapter never asks for, and its other way to tell a session something
starts a turn. The engine does not call it.

For a tool that looks at a gateway without driving it, `Adapter.ReadCall` sends only the read
methods `sessions.list`, `tasks.list` and `sessions.describe`, `Adapter.Hello` returns what the
gateway granted on the live connection, and `Adapter.DeviceID` the device's id.

## The host wiring

A host opens the store, builds the adapter and the engine, reconciles, runs both, and calls
`Resettle` on each reconnect. [`sekaisen serve`](serve.md) is this wiring as a ready-made program,
configured by a file, which runs the pipeline's checks, actions and facts as commands. The file is
`adapter/openclaw/example_host_test.go`; `go vet` compiles it with the rest of the package, and it
is not run, since it needs a gateway and a database.

<!-- example: adapter/openclaw/example_host_test.go -->
```go
// A host that runs the engine as its own service beside an OpenClaw gateway:
// it opens the store, builds the adapter and the engine, reconciles, runs
// both, and settles the turns again each time the adapter reconnects. It
// needs a gateway and a database, so it is compiled but not run.
package openclaw_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/adapter/openclaw"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

const (
	// hostStateDir holds the host's credential files, each mode 0600 and
	// readable only by the host's user: the gateway token, and the device
	// identity and device token the adapter writes there itself.
	hostStateDir = "/var/lib/demo-pipelines"
	// hostPipelineFile is the one pipeline this host runs.
	hostPipelineFile = "/etc/demo-pipelines/review/pipeline.yaml"
)

// onePipeline is the engine's definition source for a single pipeline.
type onePipeline struct{ loaded *format.Loaded }

func (d onePipeline) Current(pipelineID string) (*format.Loaded, bool) {
	return d.loaded, pipelineID == d.loaded.Def.ID
}

func Example() {
	if err := runHost(context.Background()); err != nil {
		log.Fatal(err)
	}
}

// runHost serves until it is told to stop, or the adapter meets what it
// cannot mend.
func runHost(ctx context.Context) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The store, as the role that owns the schema: peer authentication over
	// the local socket, with the host's operating-system user mapped to
	// demo_owner, and no password. Open creates or migrates the schema and
	// binds it to this harness.
	pool, err := pgxpool.New(ctx, "host=/run/postgresql dbname=demo user=demo_owner")
	if err != nil {
		return err
	}
	defer pool.Close()
	st, err := pgstore.Open(ctx, pool, pgstore.Options{Schema: "demo", Harness: "openclaw@demo"})
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }() // Close only marks the store closed; it cannot fail

	// The adapter: credentials are paths, never values. The gateway token is
	// sent only until the owner approves the pairing once; the device token
	// the gateway then issues is used from there on.
	gateway, err := openclaw.New(openclaw.Options{
		URL:            "ws://127.0.0.1:18789",
		Identity:       hostStateDir + "/identity.json",
		DeviceToken:    hostStateDir + "/device-token.json",
		BootstrapToken: hostStateDir + "/gateway-token",
		Agents:         []string{"drafter", "checker"},
	})
	if err != nil {
		return err
	}

	// The engine: the token secret is kept out of the store, in a file only
	// this host reads.
	secret, err := os.ReadFile(hostStateDir + "/token-secret")
	if err != nil {
		return err
	}
	loaded, err := format.Load(hostPipelineFile)
	if err != nil {
		return err
	}
	if len(loaded.Problems) > 0 {
		return fmt.Errorf("%s: %v", hostPipelineFile, loaded.Problems)
	}
	registry := host.NewRegistry() // register the pipeline's checks, actions and facts here
	eng, err := engine.New(engine.Options{
		Store:       st,
		Harness:     gateway,
		Registry:    registry,
		Definitions: onePipeline{loaded},
		TokenSecret: secret,
	})
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	var gatewayErr error
	wg.Go(func() {
		// Run returns early only for what reconnecting cannot mend: an
		// unusable credential file or another protocol version.
		if err := gateway.Run(ctx); err != nil {
			gatewayErr = err
			cancel()
		}
	})
	wg.Go(func() {
		// A gateway restart cuts the turns in flight. On each reconnect,
		// Resettle reads them again: a turn the gateway cut or no longer
		// knows ends lost, and its stage's retry policy applies. Wire this
		// only once a live turn has shown its ledger row on this gateway's
		// version: where the row does not show, every read is unknown and a
		// reconnect ends every turn in flight lost.
		for {
			select {
			case <-ctx.Done():
				return
			case <-gateway.Reconnected():
				if err := eng.Resettle(ctx); err != nil && ctx.Err() == nil {
					log.Print(err)
				}
			}
		}
	})

	// Settle what was in flight when the engine last stopped, then tick
	// until ctx ends. Run reconciles too; calling Reconcile first stops the
	// host on a failure before any tick.
	err = eng.Reconcile(ctx)
	if err == nil {
		err = eng.Run(ctx)
	}
	cancel()
	wg.Wait()
	if errors.Is(err, context.Canceled) {
		err = nil
	}
	return errors.Join(gatewayErr, err)
}
```
