package cli

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/d3vn0mi/sekaisen/internal/pgdsn"
	"github.com/d3vn0mi/sekaisen/store"
)

// defaultSchema is the schema runs and status read when --schema is absent,
// as in pgstore.Options.
const defaultSchema = "sekaisen"

// refusedStoreLine is the line a --store holding a password gets. Command
// lines are readable by every user of the machine and stay in shell history;
// the environment is not.
const refusedStoreLine = "sekaisen: --store carries a password; give it through PGPASSWORD, a passfile (PGPASSFILE) or peer authentication instead"

// errNoOpener is what a store open without an opener answers.
var errNoOpener = errors.New("no store opener is set")

// withStoreOptions is opts with the store flags runs and status share.
func withStoreOptions(opts optionSet) optionSet {
	opts["store"] = stringOption
	opts["schema"] = stringOption
	opts["owner"] = stringOption
	return opts
}

// storeFlags reads the store flags as given, the schema defaulted; given is
// false when --store is absent.
func storeFlags(p parsedArgs) (f StoreFlags, given bool) {
	f.DSN, given = p.lookup("store")
	f.Schema = defaultSchema
	if s, ok := p.lookup("schema"); ok {
		f.Schema = s
	}
	f.Owner = p.value("owner")
	return f, given
}

// storePrefix starts every line about the store: the schema's name, never
// the connection string, which can carry a host name and credentials.
func storePrefix(f StoreFlags) string {
	if f.Schema == "" {
		return defaultSchema + ": error store "
	}
	return f.Schema + ": error store "
}

// openStore checks the connection string and opens the store. An empty
// string is a usage error, since it would connect through the libpq
// environment without saying so; a password in it is refused before
// anything connects; a string that cannot be read is reported in fixed words,
// never in the parser's, which can quote it. When done is true the problem
// has been reported and code is the exit code; otherwise the caller reads st
// and calls closeStore.
func (c command) openStore(ctx context.Context, f StoreFlags, o Options) (st store.Store, closeStore func(), code int, done bool) {
	if f.DSN == "" {
		return nil, nil, c.usageError(""), true
	}
	hasPassword, err := pgdsn.HasPassword(f.DSN)
	if err != nil {
		return nil, nil, emit(c.std.Err, storePrefix(f)+pgdsn.ErrUnreadable.Error()+"\n", 1), true
	}
	if hasPassword {
		return nil, nil, c.usageError(refusedStoreLine), true
	}
	if o.OpenStore == nil {
		return nil, nil, emit(c.std.Err, storePrefix(f)+errNoOpener.Error()+"\n", 1), true
	}
	st, closeStore, err = o.OpenStore(ctx, f)
	if err != nil {
		return nil, nil, emit(c.std.Err, storePrefix(f)+openError(err, f.DSN)+"\n", 1), true
	}
	return st, closeStore, 0, false
}

// openError is the text of an opener's error. pgx's own parsers quote the
// whole connection string when they refuse it, and the pool's parser refuses
// keys the password check's parser lets through (pool_max_conns=abc): such
// an error, and any other that holds the string, is reported in the fixed
// words of a string that cannot be read.
func openError(err error, dsn string) string {
	var parse *pgconn.ParseConfigError
	if errors.As(err, &parse) || strings.Contains(err.Error(), dsn) {
		return pgdsn.ErrUnreadable.Error()
	}
	return err.Error()
}

// iso writes t as JavaScript's Date.prototype.toISOString does, in UTC with
// milliseconds.
func iso(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// isoOrNull is iso(t) for JSON, null for the zero time.
func isoOrNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return iso(t)
}

// isoOrDash is iso(t) for text, "-" for the zero time.
func isoOrDash(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return iso(t)
}

// stringOrNull is s for JSON, null when empty: the store keeps no empty
// string distinct from an absent value.
func stringOrNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}
