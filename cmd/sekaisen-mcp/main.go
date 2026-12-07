// Command sekaisen-mcp serves stage_complete and stage_progress to an agent
// over MCP on stdio, from a completion-only engine on a PostgreSQL store
// that a dispatching engine owns.
//
//	sekaisen-mcp --store <dsn> --schema <name> --harness <name> --owner <role> [--agent <id>]
//
// It holds no token secret and no pipeline definitions: a completion is
// checked by its token's hash in the store, against the definition pinned
// there. It attaches to the schema and never creates or migrates it, so the
// role it connects as needs only USAGE on the schema, SELECT on its tables,
// and INSERT and UPDATE on stage_runs, runs and transitions. The connection
// string must not carry a password, nor may PGPASSWORD be set: the
// credentials come from peer authentication or a passfile, so an agent
// process holds no database secret in its arguments or environment.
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
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/completion"
	"github.com/d3vn0mi/sekaisen/completion/mcpserver"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/pgdsn"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

const usage = "usage: sekaisen-mcp --store <dsn> --schema <name> --harness <name> --owner <role> [--agent <id>]"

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
	dsn := fs.String("store", "", "PostgreSQL connection string, without a password")
	schema := fs.String("schema", "", "the schema the dispatching engine opened")
	harness := fs.String("harness", "", "the harness instance the schema is bound to")
	owner := fs.String("owner", "", "the role that owns the schema")
	agent := fs.String("agent", "", "the agent this connection belongs to; any agent with the token when absent")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 || *dsn == "" || *schema == "" || *harness == "" || *owner == "" {
		say(errw, "%s\n", usage)
		return 2
	}
	if os.Getenv("PGPASSWORD") != "" {
		say(errw, "sekaisen-mcp: PGPASSWORD is set; an agent's environment must not hold the database password: give the credentials through peer authentication or a passfile (PGPASSFILE) instead\n")
		return 2
	}
	hasPw, err := pgdsn.HasPassword(*dsn)
	if err != nil {
		// pgx's message can quote the string; the string is the host's.
		say(errw, "sekaisen-mcp: --store cannot be read as a connection string\n")
		say(errw, "%s\n", usage)
		return 2
	}
	if hasPw {
		say(errw, "sekaisen-mcp: --store carries a password; give the credentials through peer authentication or a passfile (PGPASSFILE) instead\n")
		say(errw, "%s\n", usage)
		return 2
	}
	tools, closeStore, err := open(ctx, *dsn, pgstore.Options{Schema: *schema, Harness: *harness, Owner: *owner})
	if err != nil {
		say(errw, "sekaisen-mcp: cannot open the store: %v\n", err)
		return 1
	}
	defer closeStore()
	if err := mcpserver.Serve(ctx, tools, completion.Caller{Agent: *agent}, in, out); err != nil && ctx.Err() == nil {
		say(errw, "sekaisen-mcp: %v\n", err)
		return 1
	}
	return 0
}

// say writes a diagnostic line.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...) // stderr is where failures are reported; its own has nowhere to go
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
