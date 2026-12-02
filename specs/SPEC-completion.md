# Spec: completion — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 5. Ports `src/completion/tools.ts`,
`src/mcp/server.ts`, `src/mcp/main.ts` and `test/unit/mcp/server.test.ts`.

## Objective

An agent finishes a stage by calling `stage_complete` or `stage_progress`
([the completion contract](../docs/adapter.md#the-completion-contract)). This step ships those two
tools as harness-neutral handlers over the engine, and `sekaisen-mcp`, a stdio MCP server that serves
only them from a completion-only engine on the shared store. A harness that loads MCP servers needs
nothing else for completion, and completions keep landing while the dispatching engine is down.

## Interface

```go
package completion // github.com/d3vn0mi/sekaisen/completion

type Tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage // the reference's schema, byte for byte
	Handle      func(ctx context.Context, args json.RawMessage, caller Caller) Result
}
type Caller struct{ Agent string } // "" when the harness does not say
type Result struct { Text string; IsError bool }

// Tools returns stage_complete and stage_progress over e (dispatching or completion-only).
func Tools(e *engine.Engine) []Tool
```

```go
package mcpserver // github.com/d3vn0mi/sekaisen/completion/mcpserver

// Serve serves the tools over the given streams until in closes or ctx ends.
func Serve(ctx context.Context, tools []completion.Tool, caller completion.Caller, in io.Reader, out io.Writer) error
```

`cmd/sekaisen-mcp` is the binary:

```text
sekaisen-mcp --store <dsn> --schema <name> --harness <name> --owner <role> [--agent <id>]
```

## Behaviour

- **The tools** are the reference's: names, descriptions and input schemas byte for byte. Arguments
  are decoded with `format.DecodeJSON` (key order kept) and handed to `Engine.Complete` /
  `Engine.Progress`; a result is the reference's text. An engine error becomes the tool error
  `the pipeline engine failed: <error>`, never a failed call. An argument object that is not an
  object, a missing `token`/`outcome`/`note`, a wrong type: the reference's messages.
- **Caller.** `--agent` names the connection's agent and is passed as `CallerAgent`; without it the
  caller is absent (`""`) and the per-attempt token is the only check, as the contract allows
  (owner decision 2026-12-02: the token is enough).
- **The server** uses the official MCP Go SDK (`github.com/modelcontextprotocol/go-sdk`, named in
  `SPEC-go-port.md`) over stdio: `initialize`, `tools/list`, `tools/call`. Only protocol messages go
  to stdout; diagnostics go to stderr. A request larger than 1 MiB is refused with a JSON-RPC error
  before it is decoded (the reference's arguments are bounded at 64 KiB; the margin covers
  framing). Requests are answered in arrival order, as in the reference; one call at a time.
- **No secret, no definitions.** The engine runs `CompletionOnly`: it checks a token by its hash in
  the store and completions against the definitions pinned there. The binary refuses a
  `--token-secret` or any definitions flag; there is none.
- **The store.** `--store` is a PostgreSQL connection string; `--schema`, `--harness` and
  `--owner` are what `pgstore.Attach` checks (they must match the dispatching engine's schema).
  `Attach` never creates or migrates: an agent turn can never upgrade the schema ahead of the
  engines (see the upgrade rule in `SPEC-store-pg.md`), and the agent-facing role needs DML on the
  schema's tables only, no DDL and no ownership. A binary built for another schema version
  refuses to start.
  The connection string must not carry a password: credentials come from peer authentication on a
  socket or from a passfile (`PGPASSFILE`, a path, not a secret), so an agent process never holds a
  database secret in its environment or arguments. `--store` with a password is refused with an
  error that says so.
- **Deadlines.** Each call runs under a 30 s deadline (a completion is one short transaction), so a
  harness's own tool watchdogs never see a call hang. A deadline that passes returns the tool error
  `the pipeline engine failed: …` and commits nothing.
- **Exit.** End of input or a closed stdout ends the server with 0; a bad flag with 2 and the usage
  line; a store that cannot be opened with 1 and the error.

## Tests

- The intent of `server.test.ts`, case for case: initialize, list, call each tool, unknown tool,
  bad params, a tool error, nothing committed once the output has failed.
- Tool schemas and descriptions equal the reference's (golden from the TypeScript build).
- End to end on PostgreSQL: a dispatching engine starts a turn; `sekaisen-mcp` (built and run as a
  child process over pipes) completes it with the derived token; the run advances. With `--agent`
  another agent's completion is refused; without it, it is accepted by token.
- A 1 MiB + 1 byte request is refused without decoding; a call past its deadline commits nothing.
- `--store` with a password is refused; a bad flag exits 2.
- `Attach` with a DML-only role: completes; never creates a missing schema; refuses an older or
  newer schema version, another harness and a schema owned by another role than `--owner`.

## Success Criteria

- The tests above pass with `-race`; conformance 9/9 and goldens unchanged.
- `completion` imports `engine` and `format`; `mcpserver` imports `completion` and the MCP SDK; the
  binary imports `pgstore`.
- One new dependency, the MCP Go SDK, named in the PR with why; `go.mod` keeps `go 1.26.0` (checked:
  v1.9.0 keeps it).

## Out of Scope (Deferred)

A trusted caller id from the harness (a plugin, or one server entry per agent with per-agent tool
policy); HTTP transport; gate answers through tools.

## Decisions

- **What the token protects.** The per-attempt token keeps an agent from completing another
  agent's stage by mistake or confusion. It is not a boundary against an agent that can run
  commands as the OS user `sekaisen-mcp` runs as: that agent can use the same database role
  directly (and read whatever else that user can). A host that wants a boundary runs `sekaisen-mcp`
  and the engine as OS users its agents are not. The agent-facing role gets only `USAGE` on the
  schema, `SELECT` on all tables and `INSERT, UPDATE` on `stage_runs`, `runs` and `transitions`, so
  even then it cannot answer gates, write limits, definitions or the schema version.

- The token is enough to complete (owner, 2026-12-02); `--agent` stays for hosts that can give each
  agent its own server entry.
- No password in an agent's environment or arguments: a host whose agents run under an
  environment check (no secret-shaped variable may reach an agent) stays clean.
