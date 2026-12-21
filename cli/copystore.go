package cli

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/internal/pgdsn"
	"github.com/d3vn0mi/sekaisen/internal/storecopy"
	"github.com/d3vn0mi/sekaisen/internal/storedsn"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

const copyStoreUsage = "sekaisen copy-store --from <dsn|sqlite:path> --to <dsn|sqlite:path> [--from-schema <name>] [--from-owner <role>] [--to-schema <name>]"

var copyStoreOptions = optionSet{
	"from": stringOption, "from-schema": stringOption, "from-owner": stringOption,
	"to": stringOption, "to-schema": stringOption, "help": boolOption,
}

// harnessBound is a store that says which harness it is bound to, as
// pgstore's and sqlitestore's do.
type harnessBound interface{ Harness() string }

// CopyStore copies every run of the store --from names, with its stage runs,
// gates, transitions and pinned definition, and the limits in force, into the
// store --to names, which must hold no run: read in one read-only transaction,
// written in one transaction and compared with the source before it commits.
// The destination is opened for writing (created when missing) and bound to
// the source's harness. It prints one line of counts and exits 0; 1 when a
// store cannot be opened, read or written, the destination holds runs or the
// copy differs from the source, with nothing written; 2 on a usage error.
func CopyStore(ctx context.Context, args []string, std IO, o Options) int {
	c := command{usage: copyStoreUsage, std: std}
	p, code, done := c.parse(args, copyStoreOptions)
	if done {
		return code
	}
	fromDSN, hasFrom := p.lookup("from")
	toDSN, hasTo := p.lookup("to")
	if !hasFrom || !hasTo || fromDSN == "" || toDSN == "" || len(p.positionals) > 0 {
		return c.usageError("")
	}
	from := StoreFlags{DSN: fromDSN, Schema: defaultSchema}
	to := StoreFlags{DSN: toDSN, Schema: defaultSchema}
	fromPG := false
	if s, ok := p.lookup("from-schema"); ok {
		from.Schema, fromPG = s, true
	}
	if s, ok := p.lookup("from-owner"); ok {
		from.Owner, fromPG = s, true
	}
	toPG := false
	if s, ok := p.lookup("to-schema"); ok {
		to.Schema, toPG = s, true
	}
	fromPath, fromSQLite, _ := storedsn.ParseSQLite(from.DSN)
	toPath, toSQLite, toErr := storedsn.ParseSQLite(to.DSN)
	switch {
	case fromSQLite && fromPG:
		return c.usageError("sekaisen: --from-schema and --from-owner are PostgreSQL-only and cannot be used with a sqlite: store")
	case toSQLite && toPG:
		return c.usageError("sekaisen: --to-schema is PostgreSQL-only and cannot be used with a sqlite: store")
	case toSQLite && toErr != nil:
		return c.usageError("sekaisen: " + toErr.Error())
	case !toSQLite && to.Schema == "":
		return c.usageError("")
	case sameStore(fromSQLite, fromPath, toSQLite, toPath, from, to):
		return c.usageError("sekaisen: --from and --to name the same store")
	}
	if !toSQLite {
		hasPassword, err := pgdsn.HasPassword(to.DSN)
		if err != nil {
			return emit(std.Err, storePrefix(to)+pgdsn.ErrUnreadable.Error()+"\n", 1)
		}
		if hasPassword {
			return c.usageError(refusedStoreLine)
		}
	}

	src, closeSrc, code, done := c.openStore(ctx, from, false, o)
	if done {
		return code
	}
	defer closeSrc()
	fromPrefix := sidePrefix(from, fromSQLite, fromPath)
	hb, ok := src.(harnessBound)
	if !ok {
		return emit(std.Err, fromPrefix+"the source does not say which harness it is bound to\n", 1)
	}
	snap, err := storecopy.Read(ctx, src, time.Now())
	if err != nil {
		return emit(std.Err, fromPrefix+openError(err, from.DSN)+"\n", 1)
	}

	toPrefix := sidePrefix(to, toSQLite, toPath)
	dst, closeDst, err := openDestination(ctx, to, toSQLite, toPath, hb.Harness())
	if err != nil {
		return emit(std.Err, toPrefix+destinationError(err, to, toSQLite, toPath)+"\n", 1)
	}
	defer closeDst()
	if err := storecopy.Write(ctx, dst, snap); err != nil {
		return emit(std.Err, toPrefix+openError(err, to.DSN)+"\n", 1)
	}
	n := snap.Counts()
	return emit(std.Out, "copied "+strconv.Itoa(n.Runs)+" runs, "+strconv.Itoa(n.StageRuns)+" stage runs, "+
		strconv.Itoa(n.Transitions)+" transitions, "+strconv.Itoa(n.Gates)+" gates, "+strconv.Itoa(n.Limits)+" limits, "+
		strconv.Itoa(n.Definitions)+" definitions\n", 0)
}

// sameStore reports whether the two sides name one store: the same SQLite
// file, or the same connection string and schema.
func sameStore(fromSQLite bool, fromPath string, toSQLite bool, toPath string, from, to StoreFlags) bool {
	if fromSQLite != toSQLite {
		return false
	}
	if fromSQLite {
		a, errA := filepath.Abs(fromPath)
		b, errB := filepath.Abs(toPath)
		return errA == nil && errB == nil && a == b
	}
	return from.DSN == to.DSN && from.Schema == to.Schema
}

// sidePrefix starts each line about one side: its SQLite path, or its
// schema's name, never the connection string.
func sidePrefix(f StoreFlags, isSQLite bool, path string) string {
	if isSQLite {
		return path + ": error store "
	}
	return storePrefix(f)
}

// openDestination opens the store to write the copy into, bound to harness:
// sqlitestore.Open on the path, which creates the file, or pgstore.Open on
// the schema, which creates or migrates it, over a pool of the connection
// string. Opening gets openTimeout.
func openDestination(ctx context.Context, f StoreFlags, isSQLite bool, path, harness string) (store.Store, func(), error) {
	octx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	if isSQLite {
		st, err := sqlitestore.Open(octx, path, sqlitestore.Options{Harness: harness})
		if err != nil {
			return nil, nil, err
		}
		return st, func() { _ = st.Close() }, nil
	}
	cfg, err := pgxpool.ParseConfig(f.DSN)
	if err != nil {
		return nil, nil, err
	}
	cfg.MaxConns, cfg.MinConns = 2, 0
	pool, err := pgxpool.NewWithConfig(octx, cfg)
	if err != nil {
		return nil, nil, err
	}
	st, err := pgstore.Open(octx, pool, pgstore.Options{Schema: f.Schema, Harness: harness})
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	return st, func() {
		_ = st.Close() // only marks the store closed
		pool.Close()
	}, nil
}

// destinationError is the text of openDestination's error: a SQLite
// store's without the path its line already starts with, a PostgreSQL
// store's as openError words it.
func destinationError(err error, f StoreFlags, isSQLite bool, path string) string {
	if isSQLite {
		msg := strings.TrimPrefix(err.Error(), "sqlitestore: ")
		return strings.TrimPrefix(msg, path+" ")
	}
	return openError(err, f.DSN)
}
