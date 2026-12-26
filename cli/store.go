package cli

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/internal/pgdsn"
	"github.com/d3vn0mi/sekaisen/internal/storedsn"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

// defaultSchema is the schema runs and status read when --schema is absent,
// as in pgstore.Options.
const defaultSchema = "sekaisen"

// refusedStoreLine is the line a --store holding a password gets. Command
// lines are readable by every user of the machine and stay in shell history;
// the environment is not.
const refusedStoreLine = "sekaisen: --store carries a password; give it through PGPASSWORD, a passfile (PGPASSFILE) or peer authentication instead"

// openTimeout bounds connecting to PostgreSQL (or opening a SQLite file) and
// checking the schema.
// The reads that follow are bounded by the caller's context only.
var openTimeout = 30 * time.Second

// withStoreOptions is opts with the store flags runs and status share.
func withStoreOptions(opts optionSet) optionSet {
	opts["store"] = stringOption
	opts["schema"] = stringOption
	opts["owner"] = stringOption
	return opts
}

// storeFlags reads the store flags as given, the schema defaulted; given is
// false when --store is absent, and pgOnly true when --schema or --owner is
// present, even with an empty value.
func storeFlags(p parsedArgs) (f StoreFlags, pgOnly, given bool) {
	f.DSN, given = p.lookup("store")
	f.Schema = defaultSchema
	if s, ok := p.lookup("schema"); ok {
		f.Schema = s
		pgOnly = true
	}
	if o, ok := p.lookup("owner"); ok {
		f.Owner = o
		pgOnly = true
	}
	return f, pgOnly, given
}

// storePrefix starts every line about a PostgreSQL store (a SQLite store's
// lines start with its file path instead): the schema's name,
// never the connection string, which can carry a host name and credentials.
func storePrefix(f StoreFlags) string {
	if f.side != "" {
		return f.Schema + " (" + f.side + "): error store "
	}
	return f.Schema + ": error store "
}

// openStore checks the connection string and opens the store. For sqlite:
// paths, explicit --schema or --owner flags are refused (exit 2), pgdsn
// password checks are skipped, and Options{}.OpenStore opens read-only via
// sqlitestore.Inspect. For PostgreSQL DSNs, an empty string or empty --schema
// is a usage error, a password in it is refused before anything connects, and
// a string that cannot be read is reported in fixed words.
func (c command) openStore(ctx context.Context, f StoreFlags, pgOnly bool, o Options) (st store.Store, closeStore func(), code int, done bool) {
	if f.DSN == "" {
		return nil, nil, c.usageError(""), true
	}
	if path, isSQLite, err := storedsn.ParseSQLite(f.DSN); isSQLite {
		if err != nil {
			return nil, nil, c.usageError("sekaisen: " + err.Error()), true
		}
		if pgOnly {
			return nil, nil, c.usageError("sekaisen: --schema and --owner are PostgreSQL-only and cannot be used with a sqlite: store"), true
		}
		open := o.OpenStore
		if open == nil {
			open = openSQLite
		}
		st, closeStore, err = open(ctx, f)
		if err != nil {
			// A SQLite file path carries no credentials.
			msg := strings.TrimPrefix(err.Error(), "sqlitestore: "+path+" ") // the line already starts with the path
			return nil, nil, emit(c.std.Err, path+": error store "+msg+"\n", 1), true
		}
		return st, closeStore, 0, false
	}
	if f.Schema == "" {
		return nil, nil, c.usageError(""), true
	}
	hasPassword, err := pgdsn.HasPassword(f.DSN)
	if err != nil {
		return nil, nil, emit(c.std.Err, storePrefix(f)+pgdsn.ErrUnreadable.Error()+"\n", 1), true
	}
	if hasPassword {
		return nil, nil, c.usageError(refusedStoreLine), true
	}
	open := o.OpenStore
	if open == nil {
		open = openPostgres
	}
	st, closeStore, err = open(ctx, f)
	if err != nil {
		return nil, nil, emit(c.std.Err, storePrefix(f)+openError(err, f.DSN)+"\n", 1), true
	}
	return st, closeStore, 0, false
}

// openSQLite opens an existing SQLite file read-only via sqlitestore.Inspect.
func openSQLite(ctx context.Context, f StoreFlags) (store.Store, func(), error) {
	path, _, err := storedsn.ParseSQLite(f.DSN)
	if err != nil {
		return nil, nil, err
	}
	octx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	st, err := sqlitestore.Inspect(octx, path, sqlitestore.Options{})
	if err != nil {
		return nil, nil, err
	}
	return st, func() {
		_ = st.Close() // error ignored: a read-only store has nothing to flush
	}, nil
}

// openPostgres is the opener of Options{}: a pool of one connection on
// f.DSN and pgstore.Inspect on f.Schema, so every transaction is REPEATABLE
// READ READ ONLY. Connecting and the schema's checks get openTimeout; the
// pool is closed when the open fails and by the returned close otherwise.
// Its errors are openError's to word: the parser's, which quote the string,
// are returned as they are so it can recognise them.
func openPostgres(ctx context.Context, f StoreFlags) (store.Store, func(), error) {
	cfg, err := poolConfig(f.DSN)
	if err != nil {
		return nil, nil, err
	}
	octx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(octx, cfg)
	if err != nil {
		return nil, nil, err
	}
	st, err := pgstore.Inspect(octx, pool, pgstore.Options{Schema: f.Schema, Owner: f.Owner})
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	return st, func() {
		_ = st.Close() // only marks the store closed; it holds nothing else
		pool.Close()
	}, nil
}

// poolConfig is the pool the default opener connects with: one connection,
// since a command reads in a single transaction.
func poolConfig(dsn string) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 1
	cfg.MinConns = 0
	return cfg, nil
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
