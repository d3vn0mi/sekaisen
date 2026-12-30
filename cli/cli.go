// Package cli is the sekaisen command: check, render, simulate, runs, status,
// serve and the operator commands, each a function a host can call or wrap in its own binary.
// cmd/sekaisen is the plain binary on top.
//
// Each command prints what the reference implementation's command prints,
// with the same exit codes: 0 for success, 1 for a finding, a failed run, a
// problem or a failure, 2 for a usage error. A command builds its output
// first and writes it once, so a failure never leaves half a report.
package cli

import (
	"context"
	"io"
	"strings"

	"github.com/d3vn0mi/sekaisen/store"
)

// IO is where a command reads and writes: In for what start --inputs-file -
// reads (nil when there is no input to read), Out for its result and
// --help, Err for usage errors and failures.
type IO struct {
	In       io.Reader
	Out, Err io.Writer
}

// Options carry what the binary and the tests choose; the zero value is the
// binary's.
type Options struct {
	// OpenStore opens the store runs and status read. Nil opens PostgreSQL
	// read-only: a pool of one connection on the --store string and
	// pgstore.Inspect on the schema, 30 s for connecting and the schema's
	// checks, the pool closed once the command has read. Tests pass one that
	// returns a memstore.
	OpenStore func(ctx context.Context, s StoreFlags) (store.Store, func(), error)
	// Version is what --version prints after the program's name. Empty
	// prints "(devel)".
	Version string
	// OnServe is called by serve with the function that reads its pipelines
	// folder again, once the configuration is loaded and before it runs. It
	// returns the function serve calls when it stops. The binary uses it to
	// reload on SIGHUP; nil does nothing.
	OnServe func(reload func()) (stop func())
}

// StoreFlags are the store flags of runs and status, as given.
type StoreFlags struct {
	DSN    string // --store
	Schema string // --schema; "sekaisen" when absent
	Owner  string // --owner; "" when absent
	// side, when set, follows the schema's name in an error line, as
	// copy-store's two schemas of one name need.
	side string
}

// usage is the text of sekaisen --help.
const usage = `usage: sekaisen <command> [options]

commands:
  check <file...> [--json]   verify pipeline definitions
  render <file> [--current <stage>]   print a Mermaid diagram
  simulate <file> --script <yaml> [--json]   run a scripted simulation
  simulate <file> --explore [--max-depth N] [--max-paths N] [--max-steps N] [--json]
                             explore every path up to a bound
                             (each path at most --max-steps ticks, 200 by default)
  runs --store <dsn|sqlite:path> [--schema <name>] [--owner <role>] [--status <s>[,<s>…]]… [--limit N] [--json]
                             list runs, most recently updated first
  runs --control <socket> [--status <s>[,<s>…]]… [--limit N] [--json]
                             the same, through a running serve
  status <run_id> --store <dsn|sqlite:path> [--schema <name>] [--owner <role>] [--json] [--mermaid] [--follow [--interval <duration>]]
                             show one run (read in a read-only transaction)
  status <run_id> --control <socket> [--json] [--follow [--interval <duration>]]
                             show one run through a running serve
  copy-store --from <dsn|sqlite:path> --to <dsn|sqlite:path> [--from-schema <name>] [--from-owner <role>] [--to-schema <name>]
                             copy every run of one store into an empty one
  serve --config <file>      run the engine as a service
  pipelines --control <socket> [--json]
                             list the pipelines of a running serve
  start <pipeline> --control <socket> [--input key=value]... [--inputs-file <json>|-] [--actor <name>]
                             start a run
  cancel <run_id> --control <socket> [--reason <text>] [--actor <name>]
                             cancel a run
  resolve <run_id> <outcome> --control <socket> [--note <text>] [--actor <name>]
                             answer a run's operator gate
  answer <run_id> --text <text> --question <text> --control <socket> [--actor <name>]
                             answer the question a run's turn waits on
  reload --control <socket> [--actor <name>]
                             read the pipelines folder again

  --help                     show this text
  --version                  print the version
`

// commands are the commands Main knows, by name.
var commands = map[string]func(ctx context.Context, args []string, std IO, o Options) int{
	"check": func(ctx context.Context, args []string, std IO, _ Options) int {
		return Check(ctx, args, std)
	},
	"render": func(ctx context.Context, args []string, std IO, _ Options) int {
		return Render(ctx, args, std)
	},
	"simulate": func(ctx context.Context, args []string, std IO, _ Options) int {
		return Simulate(ctx, args, std)
	},
	"runs":       Runs,
	"status":     Status,
	"copy-store": CopyStore,
	"serve":      Serve,
	"pipelines":  Pipelines,
	"start":      Start,
	"cancel":     Cancel,
	"resolve":    Resolve,
	"answer":     Answer,
	"reload":     Reload,
}

// Main runs the command argv names (argv without the program name) and
// returns the exit code. --help or -h as the first argument prints the usage
// whatever follows, and --version as the first argument prints the program's
// name and version whatever follows; no command or an unknown one is a usage
// error.
func Main(ctx context.Context, argv []string, std IO, o Options) int {
	if len(argv) == 0 {
		return emit(std.Err, usage, 2)
	}
	name := argv[0]
	if name == "--help" || name == "-h" {
		return emit(std.Out, usage, 0)
	}
	if name == "--version" {
		v := o.Version
		if v == "" {
			v = "(devel)"
		}
		return emit(std.Out, "sekaisen "+v+"\n", 0)
	}
	run, ok := commands[name]
	if !ok {
		return emit(std.Err, "unknown command: "+name+"\n"+usage, 2)
	}
	return run(ctx, argv[1:], std, o)
}

// emit writes text to w in one write and returns code, or 1 when the write
// fails: output that did not arrive is a failure, whatever the command found.
func emit(w io.Writer, text string, code int) int {
	if _, err := io.WriteString(w, text); err != nil {
		return 1
	}
	return code
}

// command is what every command shares: its usage line and how it reports
// a usage error.
type command struct {
	usage string // without the leading "usage: "
	std   IO
}

// parse reads args with opts. On a parse error it writes the error and the
// usage to Err and returns exit code 2; on --help, whatever else was given,
// it writes the usage to Out and returns 0. Otherwise done is false and
// the command goes on.
func (c command) parse(args []string, opts optionSet) (p parsedArgs, code int, done bool) {
	p, err := parseArgs(args, opts)
	if err != nil {
		return p, c.usageError(err.Error()), true
	}
	if p.flag("help") {
		return p, emit(c.std.Out, "usage: "+c.usage+"\n", 0), true
	}
	return p, 0, false
}

// usageError writes what is wrong, when there is a line to say it, and the
// usage to Err, and returns exit code 2.
func (c command) usageError(what string) int {
	var b strings.Builder
	if what != "" {
		b.WriteString(what + "\n")
	}
	b.WriteString("usage: " + c.usage + "\n")
	return emit(c.std.Err, b.String(), 2)
}
