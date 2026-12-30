// Command sekaisen checks, draws and simulates pipeline definitions, and
// lists and shows the runs a PostgreSQL store holds:
//
//	sekaisen check <file...> [--json]
//	sekaisen render <file> [--current <stage>]
//	sekaisen simulate <file> --script <yaml> [--json]
//	sekaisen simulate <file> --explore [--max-depth N] [--max-paths N] [--max-steps N] [--json]
//	sekaisen runs --store <dsn> [--schema <name>] [--owner <role>] [--status <s>[,<s>…]]… [--limit N] [--json]
//	sekaisen status <run_id> --store <dsn> [--schema <name>] [--owner <role>] [--json] [--mermaid] [--follow [--interval <duration>]]
//	sekaisen copy-store --from <dsn|sqlite:path> --to <dsn|sqlite:path> [--from-schema <name>] [--from-owner <role>] [--to-schema <name>]
//	sekaisen serve --config <file>
//	sekaisen pipelines | start | cancel | resolve | reload --control <socket> ...
//
// runs and status read the schema in a read-only transaction, as a role that
// needs only USAGE on the schema and SELECT on its tables. --store is a
// PostgreSQL connection string without a password: the password comes from
// PGPASSWORD, a passfile (PGPASSFILE) or peer authentication, since a command
// line is readable by every user of the machine. No output repeats the
// connection string; a connection error may name the host, the user and the
// database.
//
// sekaisen --version prints the version and exits 0.
//
// It exits 0 on success, 1 for a finding, a failed run, a problem or a
// failure, and 2 for a usage error.
package main

import (
	"context"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/d3vn0mi/sekaisen/cli"
)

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

// reloadOnHangup calls reload on each SIGHUP until the function it returns
// is called. SIGHUP is caught only while serve runs.
func reloadOnHangup(reload func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			select {
			case <-ch:
				reload()
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
		<-finished
	}
}

// stopContext ends on the first SIGINT or SIGTERM, then stops catching
// them, so a second one ends the process however long the shutdown takes.
func stopContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	return ctx, stop
}

func main() {
	// SIGINT and SIGTERM end the command's context; the command shuts down.
	ctx, stop := stopContext()
	opts := cli.Options{Version: resolveVersion(version, debug.ReadBuildInfo), OnServe: reloadOnHangup}
	code := cli.Main(ctx, os.Args[1:], cli.IO{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}, opts)
	stop()
	os.Exit(code)
}
