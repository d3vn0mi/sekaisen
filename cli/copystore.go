package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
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
// gates, transitions and pinned definition, and every limit, into the store
// --to names, which must hold no run and no limit: read in one read-only
// transaction, written in one transaction and compared with the source before
// it commits. A destination that exists is read first and refused before
// anything opens it for writing; one that does not is created, bound to the
// source's harness. It prints one line of counts and exits 0; 1 when a store
// cannot be opened, read or written, the destination is not empty or the copy
// differs from the source, with no row written; 2 on a usage error.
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
	// Two PostgreSQL schemas of one name, on two servers or databases:
	// each line names its side as well.
	if !fromSQLite && !toSQLite && from.Schema == to.Schema {
		from.side, to.side = "--from", "--to"
	}
	for _, side := range []struct {
		flag     string
		f        StoreFlags
		isSQLite bool
	}{{"--from", from, fromSQLite}, {"--to", to, toSQLite}} {
		if side.isSQLite {
			continue
		}
		hasPassword, err := pgdsn.HasPassword(side.f.DSN)
		if err != nil {
			return emit(std.Err, storePrefix(side.f)+pgdsn.ErrUnreadable.Error()+"\n", 1)
		}
		if hasPassword {
			return c.usageError("sekaisen: " + side.flag + " carries a password; give it through PGPASSWORD, a passfile (PGPASSFILE) or peer authentication instead")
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
	snap, err := storecopy.Read(ctx, src)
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

// sameStore reports whether the two sides name one store: one SQLite file
// however its paths are spelled (through links too), or one schema of one
// database on one server however the connection strings are spelled.
func sameStore(fromSQLite bool, fromPath string, toSQLite bool, toPath string, from, to StoreFlags) bool {
	if fromSQLite != toSQLite {
		return false
	}
	if fromSQLite {
		a, errA := os.Stat(fromPath)
		b, errB := os.Stat(toPath)
		if errA == nil && errB == nil {
			return os.SameFile(a, b)
		}
		absA, errA := filepath.Abs(fromPath)
		absB, errB := filepath.Abs(toPath)
		return errA == nil && errB == nil && absA == absB
	}
	if from.Schema != to.Schema {
		return false
	}
	a, errA := pgconn.ParseConfig(from.DSN)
	b, errB := pgconn.ParseConfig(to.DSN)
	if errA != nil || errB != nil {
		return from.DSN == to.DSN
	}
	return a.Host == b.Host && a.Port == b.Port && a.Database == b.Database
}

// sidePrefix starts each line about one side: its SQLite path, or its
// schema's name, never the connection string, followed by the side's flag
// when both sides are schemas of one name.
func sidePrefix(f StoreFlags, isSQLite bool, path string) string {
	if isSQLite {
		return path + ": error store "
	}
	return storePrefix(f)
}

// openDestination opens the store to write the copy into, bound to harness.
// A store that exists is first read with Inspect, which changes nothing: one
// that holds a run or a limit is storecopy.ErrNotEmpty, and one Inspect
// refuses (another schema version, say) is refused, before Open could
// migrate it or record anything. Then Open: sqlitestore.Open on the path,
// which creates the file, or pgstore.Open on the schema, which creates it,
// over a pool of the connection string. Opening gets openTimeout.
func openDestination(ctx context.Context, f StoreFlags, isSQLite bool, path, harness string) (store.Store, func(), error) {
	octx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	if isSQLite {
		if err := checkEmpty(octx, func() (store.Store, error) { return sqlitestore.Inspect(octx, path, sqlitestore.Options{}) }); err != nil {
			return nil, nil, err
		}
		st, err := sqlitestore.Open(octx, path, sqlitestore.Options{Harness: harness})
		if err != nil {
			return nil, nil, err
		}
		return st, func() {
			_ = st.Close() // the copy has committed or rolled back: nothing is left to flush
		}, nil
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
	if err := checkEmpty(octx, func() (store.Store, error) {
		return pgstore.Inspect(octx, pool, pgstore.Options{Schema: f.Schema})
	}); err != nil {
		pool.Close()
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

// checkEmpty inspects a destination with inspect: nil when it has not been
// created or holds no run and no limit, storecopy.ErrNotEmpty when it holds
// one, and inspect's error otherwise.
func checkEmpty(ctx context.Context, inspect func() (store.Store, error)) error {
	st, err := inspect()
	if errors.Is(err, sqlitestore.ErrNotCreated) || errors.Is(err, pgstore.ErrNotCreated) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		_ = st.Close() // read only: nothing to flush
	}()
	return storecopy.Empty(ctx, st)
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
