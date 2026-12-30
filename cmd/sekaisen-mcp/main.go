// Command sekaisen-mcp serves stage_complete and stage_progress to an agent
// over MCP on stdio, from a completion-only engine on a PostgreSQL or SQLite
// store that a dispatching engine owns.
//
//	sekaisen-mcp --store <dsn> --schema <name> --harness <name> --owner <role> [--agent <id>]
//	sekaisen-mcp --store sqlite:<path> --harness <name> [--agent <id>]
//
// It holds no token secret and no pipeline definitions: a completion is
// checked by its token's hash in the store, against the definition pinned
// there. It attaches to the schema or file and never creates or migrates it.
// For PostgreSQL, the role it connects as needs only USAGE on the schema,
// SELECT on its tables, and INSERT and UPDATE on stage_runs, runs and
// transitions; the connection string must not carry a password, nor may
// PGPASSWORD be set. For SQLite, the store file has no grants: an agent with a
// shell or file-write tool has full write access to all engine state, including
// gates and limits. Only a host that embeds sqlitestore.Open creates the file.
//
//	sekaisen-mcp --operator --control <socket> --actor <name> [--read-only]
//
// The second form serves the operator tools (pipeline_list, pipeline_status,
// pipeline_start, pipeline_cancel, gate_resolve, turn_answer,
// pipeline_reload) over a
// running serve's control socket. It holds no database credential: its power
// is the socket's. --read-only serves only pipeline_list and pipeline_status.
// Every change is made as the --actor; a tool takes no actor. --operator
// excludes --store, --schema, --harness, --owner and --agent, and they
// exclude --control, --actor and --read-only.
//
//	sekaisen-mcp --socket <path> --agent <id>
//
// The third form serves the stage tools through a socket of a running serve,
// its shared socket as a rule, which must answer the complete and progress
// calls. It holds no database credential and no token secret: a completion
// is checked by serve's engine as with --store. --agent is required: the
// shared socket refuses a completion that names no agent. --socket excludes
// --store, --schema, --harness, --owner and every flag of --operator.
//
// sekaisen-mcp --version prints the version and exits 0, whatever else
// follows and without the flags above.
//
// It exits 0 when its input ends or its output closes, 1 when the store
// cannot be opened or serving fails, and 2 on a bad flag, a password in
// --store or a PGPASSWORD.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/completion"
	"github.com/d3vn0mi/sekaisen/completion/mcpserver"
	"github.com/d3vn0mi/sekaisen/completion/operator"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/pgdsn"
	"github.com/d3vn0mi/sekaisen/internal/storedsn"
	"github.com/d3vn0mi/sekaisen/serve"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

const usage = "usage: sekaisen-mcp --store <dsn> --schema <name> --harness <name> --owner <role> [--agent <id>]\n" +
	"       sekaisen-mcp --store sqlite:<path> --harness <name> [--agent <id>]\n" +
	"       sekaisen-mcp --operator --control <socket> --actor <name> [--read-only]\n" +
	"       sekaisen-mcp --socket <path> --agent <id>\n" +
	"With sqlite:, the store file has no grants: an agent with a shell or file-write tool\n" +
	"has full write access to all engine state, including gates and limits."

// version is set at link time with -ldflags "-X main.version=<version>".
var version string

// resolveVersion is the linked version when there is one, else the main
// module's version from the build information when it has one, else "(devel)".
func resolveVersion(linked string, read func() (*debug.BuildInfo, bool)) string {
	if linked != "" {
		return linked
	}
	if info, ok := read(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(devel)"
}

// attachTimeout bounds connecting and checking the schema.
const attachTimeout = 30 * time.Second

func main() {
	// A closed stdout is then a failed write, which ends the server, rather
	// than a signal that kills it.
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run is the command: it serves until the input ends and returns the exit
// code.
func run(ctx context.Context, args []string, in io.Reader, out, errw io.Writer) int {
	if len(args) > 0 && args[0] == "--version" {
		if _, err := fmt.Fprintf(out, "sekaisen-mcp %s\n", resolveVersion(version, debug.ReadBuildInfo)); err != nil {
			return 1
		}
		return 0
	}
	fs := flag.NewFlagSet("sekaisen-mcp", flag.ContinueOnError)
	fs.SetOutput(errw)
	fs.Usage = func() { say(errw, "%s\n", usage) }
	dsn := fs.String("store", "", "PostgreSQL connection string, without a password, or sqlite:<path>")
	schema := fs.String("schema", "", "the schema the dispatching engine opened")
	harness := fs.String("harness", "", "the harness instance the schema is bound to")
	owner := fs.String("owner", "", "the role that owns the schema")
	operatorMode := fs.Bool("operator", false, "serve the operator tools over a control socket instead of the stage tools")
	control := fs.String("control", "", "with --operator: the control socket of a running serve")
	actor := fs.String("actor", "", "with --operator: the name every change is recorded under")
	readOnly := fs.Bool("read-only", false, "with --operator: serve only the tools that read")
	agent := fs.String("agent", "", "the agent this connection belongs to; any agent with the token when absent")
	socket := fs.String("socket", "", "serve the stage tools through this socket of a running serve instead of a store")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	schemaGiven, ownerGiven, socketGiven := false, false, false
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "schema":
			schemaGiven = true
		case "owner":
			ownerGiven = true
		case "socket":
			socketGiven = true
		}
	})
	if socketGiven {
		return runSocket(ctx, fs, *socket, *agent, in, out, errw)
	}
	if *operatorMode {
		return runOperator(ctx, fs, operatorFlags{control: *control, actor: *actor, readOnly: *readOnly}, in, out, errw)
	}
	if *control != "" || *actor != "" || *readOnly {
		say(errw, "sekaisen-mcp: --control, --actor and --read-only belong to --operator\n")
		say(errw, "%s\n", usage)
		return 2
	}
	if fs.NArg() > 0 || *dsn == "" || *harness == "" {
		say(errw, "%s\n", usage)
		return 2
	}
	var tools []completion.Tool
	var closeStore func()
	var code int
	if sqlitePath, isSQLite, err := storedsn.ParseSQLite(*dsn); isSQLite {
		tools, closeStore, code = openSQLiteStore(ctx, errw, sqlitePath, err, schemaGiven || ownerGiven, *harness)
	} else {
		tools, closeStore, code = openPostgresStore(ctx, errw, *dsn, *schema, *owner, *harness)
	}
	if closeStore == nil {
		return code
	}
	defer closeStore()
	if err := mcpserver.Serve(ctx, tools, completion.Caller{Agent: *agent}, in, out); err != nil && ctx.Err() == nil {
		say(errw, "sekaisen-mcp: %v\n", err)
		return 1
	}
	return 0
}

type operatorFlags struct {
	control, actor string
	readOnly       bool
}

// runOperator serves the operator tools over the control socket until the
// input ends. The socket is not opened here: each call dials it, so a serve
// that restarts is reached again without a restart of this process.
func runOperator(ctx context.Context, fs *flag.FlagSet, f operatorFlags, in io.Reader, out, errw io.Writer) int {
	var excluded []string
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "store", "schema", "harness", "owner", "agent":
			excluded = append(excluded, "--"+fl.Name)
		}
	})
	if len(excluded) > 0 {
		say(errw, "sekaisen-mcp: --operator serves no stage tools and cannot be combined with %s\n", strings.Join(excluded, ", "))
		say(errw, "%s\n", usage)
		return 2
	}
	if fs.NArg() > 0 || f.control == "" || strings.TrimSpace(f.actor) == "" {
		say(errw, "sekaisen-mcp: --operator needs --control and --actor\n")
		say(errw, "%s\n", usage)
		return 2
	}
	tools := operator.Tools(serve.NewClient(f.control), f.actor, f.readOnly)
	if err := mcpserver.Serve(ctx, tools, completion.Caller{}, in, out); err != nil && ctx.Err() == nil {
		say(errw, "sekaisen-mcp: %v\n", err)
		return 1
	}
	return 0
}

// runSocket serves the stage tools through serve's socket until the input
// ends. Each call dials the socket, so a serve that restarts is reached
// again without a restart of this process.
func runSocket(ctx context.Context, fs *flag.FlagSet, socket, agent string,
	in io.Reader, out, errw io.Writer,
) int {
	var excluded []string
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "store", "schema", "harness", "owner", "operator", "control", "actor", "read-only":
			excluded = append(excluded, "--"+fl.Name)
		}
	})
	if len(excluded) > 0 {
		say(errw, "sekaisen-mcp: --socket cannot be combined with %s\n", strings.Join(excluded, ", "))
		say(errw, "%s\n", usage)
		return 2
	}
	if fs.NArg() > 0 || socket == "" || strings.TrimSpace(agent) == "" {
		say(errw, "sekaisen-mcp: --socket needs a path and --agent\n")
		say(errw, "%s\n", usage)
		return 2
	}
	tools := completion.ToolsOver(socketCalls{c: serve.NewClient(socket), path: socket})
	if err := mcpserver.Serve(ctx, tools, completion.Caller{Agent: agent}, in, out); err != nil && ctx.Err() == nil {
		say(errw, "sekaisen-mcp: %v\n", err)
		return 1
	}
	return 0
}

// socketCalls makes the two stage calls through serve's socket.
type socketCalls struct {
	c    *serve.Client
	path string
}

func (s socketCalls) Complete(ctx context.Context, p engine.CompleteParams) (engine.Result, error) {
	res, err := s.c.Complete(ctx, p)
	return res, s.failed(err)
}

func (s socketCalls) Progress(ctx context.Context, p engine.ProgressParams) (engine.Result, error) {
	res, err := s.c.Progress(ctx, p)
	return res, s.failed(err)
}

// failed is the error a tool shows for err: a refusal of serve's in its
// own words, anything else as a socket that gave no usable answer. The engine
// takes a repeated completion or note with the same token as the first, so
// the agent may call again.
func (s socketCalls) failed(err error) error {
	if err == nil {
		return nil
	}
	var ce *serve.ControlError
	if errors.As(err, &ce) {
		return errors.New(ce.Message)
	}
	return fmt.Errorf("serve gave no usable answer on %s (%w); calling again with the same token is safe", s.path, err)
}

// say writes a diagnostic line.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...) // stderr is where failures are reported; its own has nowhere to go
}

// openSQLiteStore checks the flags of a sqlite: store (parseErr is the
// storedsn verdict on the path) and attaches to it. A nil close function means
// the problem was reported and code is the exit code.
func openSQLiteStore(ctx context.Context, errw io.Writer, path string, parseErr error, pgFlagsGiven bool, harness string) (tools []completion.Tool, closeStore func(), code int) {
	if parseErr != nil {
		say(errw, "sekaisen-mcp: %v\n", parseErr)
		say(errw, "%s\n", usage)
		return nil, nil, 2
	}
	if pgFlagsGiven {
		say(errw, "sekaisen-mcp: --schema and --owner are PostgreSQL-only and cannot be used with a sqlite: store\n")
		say(errw, "%s\n", usage)
		return nil, nil, 2
	}
	tools, closeStore, err := openSQLite(ctx, path, sqlitestore.Options{Harness: harness})
	if err != nil {
		say(errw, "sekaisen-mcp: cannot open the store: %v\n", err)
		return nil, nil, 1
	}
	return tools, closeStore, 0
}

// openPostgresStore checks the flags and the environment of a PostgreSQL store
// and attaches to it. A nil close function means the problem was reported and
// code is the exit code.
func openPostgresStore(ctx context.Context, errw io.Writer, dsn, schema, owner, harness string) (tools []completion.Tool, closeStore func(), code int) {
	if schema == "" || owner == "" {
		say(errw, "%s\n", usage)
		return nil, nil, 2
	}
	if os.Getenv("PGPASSWORD") != "" {
		say(errw, "sekaisen-mcp: PGPASSWORD is set; an agent's environment must not hold the database password: give the credentials through peer authentication or a passfile (PGPASSFILE) instead\n")
		return nil, nil, 2
	}
	hasPw, err := pgdsn.HasPassword(dsn)
	if err != nil {
		// pgx's message can quote the string; the string is the host's.
		say(errw, "sekaisen-mcp: --store cannot be read as a connection string\n")
		say(errw, "%s\n", usage)
		return nil, nil, 2
	}
	if hasPw {
		say(errw, "sekaisen-mcp: --store carries a password; give the credentials through peer authentication or a passfile (PGPASSFILE) instead\n")
		say(errw, "%s\n", usage)
		return nil, nil, 2
	}
	tools, closeStore, err = open(ctx, dsn, pgstore.Options{Schema: schema, Harness: harness, Owner: owner})
	if err != nil {
		say(errw, "sekaisen-mcp: cannot open the store: %v\n", err)
		return nil, nil, 1
	}
	return tools, closeStore, 0
}

// openSQLite attaches to an existing SQLite file and returns the completion
// tools over a completion-only engine on it.
func openSQLite(ctx context.Context, path string, o sqlitestore.Options) ([]completion.Tool, func(), error) {
	actx, cancel := context.WithTimeout(ctx, attachTimeout)
	defer cancel()
	st, err := sqlitestore.Attach(actx, path, o)
	if err != nil {
		return nil, nil, err
	}
	closeAll := func() {
		_ = st.Close() // error ignored: every commit is already on disk (synchronous=FULL)
	}
	e, err := engine.New(engine.Options{Store: st, CompletionOnly: true})
	if err != nil {
		closeAll()
		return nil, nil, err
	}
	return completion.Tools(e), closeAll, nil
}

// open attaches to the schema and returns the tools over a completion-only
// engine on it, and how to close the store and its pool.
func open(ctx context.Context, dsn string, o pgstore.Options) ([]completion.Tool, func(), error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		// pgx's message can quote the string it could not read; the string
		// is the host's, so it is left out.
		return nil, nil, errors.New("the connection string cannot be read")
	}
	cfg.MaxConns = 2
	actx, cancel := context.WithTimeout(ctx, attachTimeout)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(actx, cfg)
	if err != nil {
		return nil, nil, err
	}
	st, err := pgstore.Attach(actx, pool, o)
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	closeAll := func() {
		_ = st.Close() // the process is ending; nothing is left to flush
		pool.Close()
	}
	e, err := engine.New(engine.Options{Store: st, CompletionOnly: true})
	if err != nil {
		closeAll()
		return nil, nil, err
	}
	return completion.Tools(e), closeAll, nil
}
