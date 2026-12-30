package cli

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

const runsUsage = "sekaisen runs (--store <dsn|sqlite:path> [--schema <name>] [--owner <role>] | --control <socket>) [--status <s>[,<s>…]]… [--limit N] [--json]"

// defaultRunsLimit is how many runs runs lists when --limit is absent.
const defaultRunsLimit = 20

// maxRunsLimit is the largest --limit: JavaScript's largest safe integer,
// the reference implementation's bound.
const maxRunsLimit = 1<<53 - 1

// runStatuses are the words --status takes, in the order the usage error
// names them.
var runStatuses = []store.RunStatus{
	store.RunWorking, store.RunInputRequired, store.RunCompleted, store.RunFailed, store.RunCanceled,
}

// runsOptions are the options of runs.
var runsOptions = withStoreOptions(optionSet{
	"status": listOption, "limit": stringOption, "json": boolOption, "help": boolOption, "control": stringOption,
})

// Runs lists the runs of a store, most recently updated first, one line each
// (`<run_id> <pipeline> <status> <current_stage> <updated_at>`, every value
// made printable), or as a JSON array with --json. --status keeps the runs
// of the statuses it names, given as repeated flags or joined by commas;
// --limit bounds the list, 20 by default. It reads in one transaction and
// never writes. Exit 1 when the store cannot be opened or read, 2 on a usage
// error.
//
// The arguments are checked in the reference implementation's order: the
// store flag and positionals, the status words, the limit, then the
// connection string, all before anything is opened.
//
// With --control instead of the store flags it lists the runs a running
// serve reads, through its socket, printed the same way; --limit is then at
// most 200, the control API's bound.
func Runs(ctx context.Context, args []string, std IO, o Options) int {
	c := command{usage: runsUsage, std: std}
	p, code, done := c.parse(args, runsOptions)
	if done {
		return code
	}
	socket, viaSocket := p.lookup("control")
	flags, pgOnly, given := storeFlags(p)
	switch {
	case viaSocket && storeFlagGiven(p):
		return c.usageError(controlExcludes)
	case viaSocket && (socket == "" || len(p.positionals) > 0):
		return c.usageError("")
	case !viaSocket && (!given || len(p.positionals) > 0):
		return c.usageError("")
	}
	var statuses []store.RunStatus
	for _, value := range p.list("status") {
		for word := range strings.SplitSeq(value, ",") {
			if !slices.Contains(runStatuses, store.RunStatus(word)) {
				return c.usageError("unknown status " + jsonString(word) + "; one of " + statusList())
			}
			statuses = append(statuses, store.RunStatus(word))
		}
	}
	limit := defaultRunsLimit
	if v, ok := p.lookup("limit"); ok {
		if limit, ok = runsLimit(v); !ok {
			return c.usageError("--limit must be a positive integer")
		}
	}
	if viaSocket {
		if limit > maxSocketRunsLimit {
			return c.usageError("--limit must be at most " + strconv.Itoa(maxSocketRunsLimit) + " with --control")
		}
		return runsOverSocket(ctx, std, socket, statuses, limit, p.flag("json"))
	}

	st, closeStore, code, done := c.openStore(ctx, flags, pgOnly, o)
	if done {
		return code
	}
	defer closeStore()
	var runs []store.Run
	err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		runs, err = tx.ListRuns(ctx, store.RunFilter{Status: statuses, Recent: true, Limit: limit})
		return err
	})
	if err != nil {
		return emit(std.Err, storePrefix(flags)+openError(err, flags.DSN)+"\n", 1)
	}
	return printRuns(std, runs, p.flag("json"))
}

// printRuns writes the runs one line each, or as a JSON array.
func printRuns(std IO, runs []store.Run, asJSON bool) int {
	if asJSON {
		rows := make([]any, 0, len(runs))
		for _, r := range runs {
			row := format.NewObject()
			row.Set("run_id", r.ID)
			row.Set("pipeline", r.PipelineID)
			row.Set("status", string(r.Status))
			row.Set("current_stage", r.CurrentStage)
			row.Set("updated_at", isoOrNull(r.UpdatedAt))
			rows = append(rows, row)
		}
		return emitJSONView(std, rows)
	}
	var b strings.Builder
	for _, r := range runs {
		b.WriteString(Printable(r.ID) + " " + Printable(r.PipelineID) + " " + Printable(string(r.Status)) + " " +
			Printable(r.CurrentStage) + " " + isoOrDash(r.UpdatedAt) + "\n")
	}
	return emit(std.Out, b.String(), 0)
}

// runsLimit reads --limit: ASCII digits, leading zeros allowed, with a value
// from 1 to maxRunsLimit.
func runsLimit(v string) (int, bool) {
	if v == "" || strings.Trim(v, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil || n < 1 || n > maxRunsLimit {
		return 0, false
	}
	return int(n), true
}

// statusList names the run statuses for a usage error.
func statusList() string {
	words := make([]string, len(runStatuses))
	for i, s := range runStatuses {
		words[i] = string(s)
	}
	return strings.Join(words, ", ")
}

// jsonString is s as JSON.stringify writes it.
func jsonString(s string) string {
	raw, err := format.EncodeJSON(s)
	if err != nil {
		// A string always encodes; keep the words readable if it ever
		// does not.
		return strconv.Quote(s)
	}
	return string(raw)
}

// emitJSONView writes v indented, and a newline, on Out with exit code 0.
func emitJSONView(std IO, v any) int {
	text, err := indentJSON(v)
	if err != nil {
		return emit(std.Err, "sekaisen: "+err.Error()+"\n", 1)
	}
	return emit(std.Out, text, 0)
}
