# The PostgreSQL store

`store/pgstore` keeps an engine's runs in PostgreSQL, so they outlive the process and several engine
processes can share them. The in-memory store, `store/memstore`, is for simulation and tests. For
the engine around it see [the design](design.md); for the agent side of a schema, [the harness
adapter](adapter.md#completion-only-mode-and-the-mcp-server).

## What it needs

- **PostgreSQL 15 or later**, on a database whose encoding is `UTF8`: the JSON columns keep text byte
  for byte only then. An older server, or another encoding, is refused.
- **A `pgxpool.Pool` from the host.** The pool stays the host's: `Store.Close` does not close it. It
  may run in any of pgx's query modes, `exec` and `simple_protocol` included, as a host behind a
  pooler in transaction mode needs.

## A schema per program

Each program that runs pipelines gets a schema of its own, `sekaisen` by default. No row is shared
across schemas, so programs on one database upgrade and fail separately, and a role can be granted
one schema only. A schema name matches `[a-z_][a-z0-9_]{0,50}` and does not start with `pg_`.

A schema is **bound to one harness instance**, named by `Options.Harness` (1 to 64 characters of
`[A-Za-z0-9_.@:-]`, such as `openclaw@demo`). The first `Open` records it, and a later `Open` or
`Attach` with another name is refused: an engine reconciling through a harness that never saw a
turn would read it as unknown and end it `lost`.

The tables are `meta`, `definitions`, `briefs`, `runs`, `stage_runs`, `transitions`, `gates` and
`limits`, created by the embedded migrations in `store/pgstore/migrations`.

<!-- declaration: store/pgstore -->
```go
// Options configures Open, Attach and Inspect.
type Options struct {
	// Schema holds sekaisen's tables; default "sekaisen".
	Schema string
	// Harness names the harness instance the engines on this schema
	// dispatch through. Required by Open and Attach.
	Harness string
	// Owner is the role that owns the schema and its tables; required by
	// Attach, ignored by Open, optional for Inspect.
	Owner string
}

func Open(ctx context.Context, pool *pgxpool.Pool, o Options) (*Store, error)

func Attach(ctx context.Context, pool *pgxpool.Pool, o Options) (*Store, error)

func Inspect(ctx context.Context, pool *pgxpool.Pool, o Options) (*Store, error)

func (s *Store) Channel() string

func (s *Store) Close() error
```

## Three ways to open a schema

| Call | Who | What it does |
|---|---|---|
| `Open` | the dispatching engine | Creates the schema if it is missing, migrates it, records the harness name or compares it with the recorded one |
| `Attach` | an agent-facing process, such as `sekaisen-mcp` | Opens a schema that exists, at exactly this sekaisen's version and bound to the harness named; creates and migrates nothing |
| `Inspect` | an operator's tool, such as `sekaisen runs` and `sekaisen status` | As `Attach`, without the harness name; every transaction is `REPEATABLE READ READ ONLY`, so a write fails |

`Open` refuses a schema written by a newer sekaisen, a schema bound to another harness, and a schema
or table owned by a role the current user is not a member of: on a database several programs share,
another role could create the schema first and plant tables in it. `Attach` refuses a missing schema,
one at any other version than its own, older or newer, and one whose schema or tables are not owned
by `Options.Owner`. `Inspect` checks the owner against `Options.Owner` when it is set, and as `Open`
does otherwise.

## Roles and grants

Three roles, one per way of opening. The owner runs the dispatching engine; it owns the schema and
everything in it. `Open` needs `CREATE` on the database to create a missing schema; an administrator
can instead create the schema for it, and `Open` then only creates the tables.

```sql
CREATE ROLE demo_owner LOGIN;
CREATE SCHEMA demo AUTHORIZATION demo_owner;

-- After the first Open has created the tables:
CREATE ROLE demo_agent LOGIN;
GRANT USAGE ON SCHEMA demo TO demo_agent;
GRANT SELECT ON ALL TABLES IN SCHEMA demo TO demo_agent;
GRANT INSERT, UPDATE ON demo.stage_runs, demo.runs, demo.transitions TO demo_agent;

CREATE ROLE demo_reader LOGIN;
GRANT USAGE ON SCHEMA demo TO demo_reader;
GRANT SELECT ON ALL TABLES IN SCHEMA demo TO demo_reader;
```

- **The agent role** (`Attach`) needs only `USAGE` on the schema, `SELECT` on its tables, and
  `INSERT` and `UPDATE` on `stage_runs`, `runs` and `transitions`: enough to commit a completion or a
  progress note. It has no DDL, no `DELETE` anywhere and no sequence privilege, and it cannot write
  `gates` (where a gate's answer is kept), `limits`, `definitions`, `briefs` or `meta` (the schema
  version).
- **What that does and does not protect.** Through `sekaisen-mcp`, a caller can complete, or report
  progress on, only the stage whose live token it presents; run with `--agent <id>`, it is also
  refused a stage dispatched to another agent, and without `--agent` any agent that holds a stage's
  token can complete that stage. The role itself can do more: it can insert and update rows of
  `runs`, `stage_runs` and `transitions` with plain SQL, and so move or end any run of the schema,
  past a gate included. So keep the role's credential out of the agents'
  reach. Run `sekaisen-mcp`, like the engine, as an operating-system user the agents' own tools do
  not run as, and connect with peer authentication mapped to the role through `pg_ident.conf`, or
  with a passfile only that user can read. A host whose `serve` runs as a user of its own needs no
  agent role at all: `sekaisen-mcp --socket` completes stages through `serve`'s [shared
  socket](serve.md#the-shared-socket), and the role serves only `sekaisen-mcp --store`.
- **The reader role** (`Inspect`) needs `USAGE` on the schema and `SELECT` on its tables, nothing
  more. It is not a member of the owner role, so name the owner: `Inspect` with `Options.Owner`, or
  `sekaisen runs` and `sekaisen status` with `--owner demo_owner`. Without it, `Inspect` checks
  membership as `Open` does and refuses the schema.

`GRANT ... ON ALL TABLES` covers the tables that exist when it runs; grant again after an upgrade
that adds a table.

## Passwords

No password in a connection string. Give it through a passfile (`PGPASSFILE`, or `~/.pgpass`), or use
peer authentication over the local socket, as in `host=/run/postgresql dbname=demo`, where the
operating-system user and the role share a name. `sekaisen runs` and `sekaisen status` refuse a
password in `--store` and accept `PGPASSWORD`. `sekaisen-mcp` refuses both, since it runs in an
agent's environment: a passfile or peer authentication only.

## Upgrading

`Open` applies the migrations a schema lacks, in one transaction, under a lock on the schema name,
so several `Open` calls at once apply them once. An engine already running keeps the rules it
started with, and `Attach` and `Inspect` accept only a schema at exactly their own version. So to
upgrade:

1. stop every engine on the schema, the `sekaisen-mcp` processes the gateway or harness runs
   included;
2. install the new version of the engine, `sekaisen-mcp` and the `sekaisen` CLI together;
3. start the dispatching engine, whose `Open` migrates the schema.

When a release adds a migration, a newly started `sekaisen-mcp`, `sekaisen runs` or
`sekaisen status` of the new version refuses the schema until it is migrated, and one of the old
version refuses it once it is. `Attach` checks the version once, when it opens the schema, so a
`sekaisen-mcp` started before the migration would go on writing to the migrated schema: stop it in
step 1. There is no downgrade: `Open` refuses a schema written by a newer sekaisen, so to go back,
restore the backup taken before the upgrade.

## The `NOTIFY` channel

Each transition, on commit, sends a `NOTIFY` on the channel `<schema>_transitions`
(`Store.Channel`), with the payload `<transition id>:<run id>`. A rolled-back transaction sends
nothing. The engine does not listen; the channel is for a host that wants to wake on a change. Any
role connected to the database can listen to it, and send a forged payload on it, so a payload is
only a wake-up hint: re-read the store before acting on one.

The lock `Open` takes on the schema name is database-wide too, and any role can hold it, so it can
delay another program's `Open`. Bound `Open` with its `ctx`.

## Several engines on one schema

Engines in several processes, on one host or several, may share a schema; they coordinate only
through it, with compare-and-set writes. An engine reserves an agent stage run before it sends the
turn, under a lease of three call timeouts (`engine.Options.CallTimeout`, 30 seconds by default, so
90 seconds): a crashed or abandoned reservation waits that long before any engine sends it again.
The lease is compared with each engine's own clock, so **engines on different hosts need clocks
within one call timeout of each other**.

Give every engine on a schema the same `TokenSecret`. With different secrets, or the random one an
engine uses when none is given, a turn resent by another engine carries a new token under a new turn
key, and a second turn starts.

## Moving to another store

`sekaisen copy-store` copies a schema into a SQLite file, a SQLite file into a schema, or either into a
new one of its own kind ([the CLI](cli.md#copy-store)). To move a program:

1. stop every engine, `sekaisen serve` and `sekaisen-mcp` on the old store;
2. run `sekaisen copy-store --from <old> --to <new>`; the new store must hold no run, and is bound to
   the old one's harness;
3. start them on the new store with the same `TokenSecret`, so an agent's call for a turn that was in
   flight is still accepted.

The copy is written in one transaction and compared with the source before it commits, so a failed
copy writes no row; a new store it created is left created and empty. A new store that already holds
runs is refused without being changed. The old store is not changed; keep it until the new one has run.

