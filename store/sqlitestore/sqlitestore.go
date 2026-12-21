// Package sqlitestore is a SQLite 3 implementation of the store backed by
// pure-Go modernc.org/sqlite. It persists a single program's state in one file
// (or ":memory:") with no external database server and no CGo.
package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
	sqlitelib "modernc.org/sqlite/lib"
)

const (
	defaultBusyTimeout = 5 * time.Second
	memoryPath         = ":memory:"

	metaSchemaVersion = "schema_version"
	metaEngineVersion = "engine_version"
	metaHarness       = "harness"
)

var harnessPattern = regexp.MustCompile(`^[A-Za-z0-9_.@:-]{1,64}$`)

// Options configures Open, Attach and Inspect.
type Options struct {
	// Harness names the harness instance the engines on this file dispatch
	// through, such as "openclaw@host-a". Required by Open and Attach (1 to 64
	// characters of [A-Za-z0-9_.@:-]); ignored by Inspect. Open records it on
	// a new file and refuses a later Open or Attach with another name.
	Harness string

	// BusyTimeout bounds how long SQLite waits on a write lock before
	// returning SQLITE_BUSY. InTx asks again for up to six such waits, then
	// returns store.ErrConflict. Zero defaults to 5s; negative is refused.
	BusyTimeout time.Duration
}

// ErrNotCreated is the error, by errors.Is, of Attach and Inspect on a file
// that does not exist or holds no sekaisen tables yet: nothing has Opened it.
var ErrNotCreated = errors.New("sqlitestore: not created")

// notCreated is an ErrNotCreated with its own words.
type notCreated struct{ msg string }

func (e notCreated) Error() string      { return e.msg }
func (notCreated) Is(target error) bool { return target == ErrNotCreated }

// Store is the SQLite store for one file (or ":memory:"). It owns its *sql.DB
// and closes it in Close.
type Store struct {
	db          *sql.DB
	path        string
	busyTimeout time.Duration
	closed      atomic.Bool
	// readOnly makes every transaction BEGIN DEFERRED on a mode=ro + query_only=ON
	// connection (Inspect).
	readOnly bool
	// harness is the harness name the file is bound to.
	harness string
}

// Open opens or creates the SQLite file at path (or ":memory:"), switches
// file-backed databases to WAL with synchronous=FULL, applies embedded
// migrations in one IMMEDIATE transaction, checks or records the harness name,
// and returns the store. Refuses an empty path, a malformed harness, a
// negative BusyTimeout, a file written by a newer sekaisen, and a file bound
// to another harness.
func Open(ctx context.Context, path string, o Options) (*Store, error) {
	timeout, err := validateOpenArgs(path, o, true)
	if err != nil {
		return nil, err
	}
	migrations, err := loadMigrations()
	if err != nil {
		return nil, err
	}
	return openWith(ctx, path, o, timeout, migrations)
}

// openWith is Open with the migrations this sekaisen knows, so a test can open
// a file as an older or newer build would.
func openWith(ctx context.Context, path string, o Options, timeout time.Duration, migrations []migration) (*Store, error) {
	if len(migrations) == 0 {
		return nil, errors.New("sqlitestore: no migrations to apply")
	}
	isMem := path == memoryPath
	if !isMem {
		if err := checkPrivate(path); err != nil {
			return nil, err
		}
		// Create the file owner-only; SQLite gives -wal and -shm the main
		// file's permissions.
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|noFollow, 0o600) //nolint:gosec // the operator names the store file
		if err != nil {
			return nil, fmt.Errorf("sqlitestore: open: create %s: %w", path, err)
		}
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("sqlitestore: open: create %s: %w", path, err)
		}
	}
	dsn, err := buildURI(path, "rwc", timeout, false)
	if err != nil {
		return nil, fmt.Errorf("sqlitestore: open: %w", err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlitestore: open: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	keep := false
	defer func() {
		if !keep {
			_ = db.Close() // error ignored: returning primary open error
		}
	}()

	if !isMem {
		// SQLite's busy_timeout does not cover the initial journal-mode
		// transition when multiple processes open a new file simultaneously.
		if err := retryWhileBusy(ctx, timeout, func() error {
			var mode string
			if err := db.QueryRowContext(ctx, `PRAGMA journal_mode = WAL`).Scan(&mode); err != nil {
				return err
			}
			if !strings.EqualFold(mode, "wal") {
				return fmt.Errorf("journal mode is %q; the filesystem does not support WAL", mode)
			}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("sqlitestore: open: enable WAL: %w", err)
		}
	}

	tx, err := beginImmediate(ctx, db, timeout)
	if err != nil {
		return nil, fmt.Errorf("sqlitestore: open: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // error ignored: no-op after commit

	current, recorded, err := readMeta(ctx, tx)
	if err != nil {
		return nil, err
	}
	latest := migrations[len(migrations)-1].version
	if current > latest {
		return nil, fmt.Errorf("sqlitestore: %s is at schema version %d, written by a newer sekaisen than this one (version %d)", path, current, latest)
	}
	if current > 0 && recorded == "" {
		return nil, errForeign(path)
	}
	if current > 0 && recorded != o.Harness {
		return nil, fmt.Errorf("sqlitestore: %s is bound to harness %q, not %q", path, recorded, o.Harness)
	}
	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			return nil, fmt.Errorf("sqlitestore: open: apply %s: %w", m.name, err)
		}
		current = m.version
	}
	if err := writeMeta(ctx, tx, current, o.Harness); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("sqlitestore: open: commit: %w", err)
	}
	keep = true
	return &Store{db: db, path: path, busyTimeout: timeout, harness: o.Harness}, nil
}

// Attach opens an existing SQLite file for a process that only commits
// completions or reads (mode=rw): it never creates the file or migrates it,
// refuses ":memory:", a missing file, a schema version other than this build's,
// and another harness name.
func Attach(ctx context.Context, path string, o Options) (*Store, error) {
	timeout, err := validateOpenArgs(path, o, true)
	if err != nil {
		return nil, err
	}
	return attachTo(ctx, path, o, timeout, false)
}

// Inspect opens an existing SQLite file read-only (mode=ro, PRAGMA query_only = ON)
// for operator tools: it checks what Attach checks except the harness name, and
// every transaction runs as a read-only WAL snapshot (BEGIN DEFERRED), so one
// InTx reads one snapshot and any write fails.
func Inspect(ctx context.Context, path string, o Options) (*Store, error) {
	timeout, err := validateOpenArgs(path, o, false)
	if err != nil {
		return nil, err
	}
	return attachTo(ctx, path, o, timeout, true)
}

func attachTo(ctx context.Context, path string, o Options, timeout time.Duration, inspect bool) (*Store, error) {
	verb := "attach"
	mode := "rw"
	if inspect {
		verb = "inspect"
		mode = "ro"
	}
	if path == memoryPath {
		return nil, fmt.Errorf("sqlitestore: %s does not support %q", verb, memoryPath)
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, notCreated{fmt.Sprintf("sqlitestore: %s does not exist; the program that owns it must Open it first", path)}
		}
		return nil, fmt.Errorf("sqlitestore: %s: stat %s: %w", verb, path, err)
	}
	if err := checkPrivate(path); err != nil {
		return nil, err
	}
	migrations, err := loadMigrations()
	if err != nil {
		return nil, err
	}
	latest := migrations[len(migrations)-1].version

	// The check runs on a query_only connection with deferred transactions, so
	// an Attach never takes the write lock just to read the metadata.
	dsn, err := buildURI(path, mode, timeout, true)
	if err != nil {
		return nil, fmt.Errorf("sqlitestore: %s: %w", verb, err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlitestore: %s: %w", verb, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	keep := false
	defer func() {
		if !keep {
			_ = db.Close() // error ignored: returning primary error
		}
	}()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("sqlitestore: %s: begin: %w", verb, err)
	}
	defer func() { _ = tx.Rollback() }() // error ignored: read-only check tx

	current, recorded, err := readMeta(ctx, tx)
	if err != nil {
		return nil, err
	}
	switch {
	case current == 0:
		return nil, notCreated{fmt.Sprintf("sqlitestore: %s holds no sekaisen tables; the program that owns it must Open it first", path)}
	case recorded == "":
		return nil, errForeign(path)
	case current < latest:
		return nil, fmt.Errorf("sqlitestore: %s is at schema version %d, older than this sekaisen's version %d; the program that owns it must Open it to migrate", path, current, latest)
	case current > latest:
		return nil, fmt.Errorf("sqlitestore: %s is at schema version %d, written by a newer sekaisen than this one (version %d)", path, current, latest)
	case !inspect && recorded != o.Harness:
		return nil, fmt.Errorf("sqlitestore: %s is bound to harness %q, not %q", path, recorded, o.Harness)
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return nil, fmt.Errorf("sqlitestore: %s: rollback: %w", verb, err)
	}
	if !inspect {
		// Swap the check connection for the read-write one the Store uses.
		if err := db.Close(); err != nil {
			return nil, fmt.Errorf("sqlitestore: %s: close check: %w", verb, err)
		}
		rwDSN, err := buildURI(path, mode, timeout, false)
		if err != nil {
			return nil, fmt.Errorf("sqlitestore: %s: %w", verb, err)
		}
		rw, err := sql.Open("sqlite", rwDSN)
		if err != nil {
			return nil, fmt.Errorf("sqlitestore: %s: %w", verb, err)
		}
		rw.SetMaxOpenConns(1)
		rw.SetMaxIdleConns(1)
		keep = true
		return &Store{db: rw, path: path, busyTimeout: timeout, harness: recorded}, nil
	}
	keep = true
	return &Store{db: db, path: path, busyTimeout: timeout, readOnly: inspect, harness: recorded}, nil
}

// Harness is the harness name the file is bound to: the one Open recorded,
// as Open, Attach and Inspect read it.
func (s *Store) Harness() string { return s.harness }

// errForeign refuses a versioned database that records no harness: this store
// always records one, and the TypeScript build's files never did.
func errForeign(path string) error {
	return fmt.Errorf("sqlitestore: %s records no harness, so this store did not write it; a database of the TypeScript build cannot be read", path)
}

// Close closes the owned *sql.DB. Calling Close more than once is safe; later
// InTx calls fail.
func (s *Store) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	return s.db.Close()
}

func validateOpenArgs(path string, o Options, requireHarness bool) (time.Duration, error) {
	if path == "" {
		return 0, errors.New("sqlitestore: path must not be empty")
	}
	if requireHarness && !harnessPattern.MatchString(o.Harness) {
		return 0, fmt.Errorf("sqlitestore: harness %q must match %s", o.Harness, harnessPattern)
	}
	if o.BusyTimeout < 0 {
		return 0, fmt.Errorf("sqlitestore: busy timeout %s must not be negative", o.BusyTimeout)
	}
	if o.BusyTimeout == 0 {
		return defaultBusyTimeout, nil
	}
	return o.BusyTimeout, nil
}

// buildURI constructs a SQLite URI DSN carrying per-connection pragmas so even
// a reconnected connection inherits busy_timeout, synchronous and query_only.
func buildURI(path, mode string, timeout time.Duration, readOnly bool) (string, error) {
	busyMS := timeout.Milliseconds()
	if busyMS <= 0 {
		busyMS = 1
	}
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyMS))
	if readOnly {
		q.Add("_pragma", "query_only(ON)")
	} else {
		q.Add("_pragma", "synchronous(FULL)")
		q.Set("_txlock", "immediate")
	}
	if path == memoryPath {
		return "file::memory:?" + q.Encode(), nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", path, err)
	}
	q.Set("mode", mode)
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(abs),
		RawQuery: q.Encode(),
	}
	return u.String(), nil
}

func beginImmediate(ctx context.Context, db *sql.DB, timeout time.Duration) (*sql.Tx, error) {
	var tx *sql.Tx
	err := retryWhileBusy(ctx, timeout, func() error {
		var bErr error
		tx, bErr = db.BeginTx(ctx, nil)
		return bErr
	})
	if err != nil {
		return nil, err
	}
	return tx, nil
}

func retryWhileBusy(ctx context.Context, timeout time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	delay := 2 * time.Millisecond
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if !isBusyError(err) || time.Now().After(deadline) {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if delay < 50*time.Millisecond {
			delay *= 2
		}
	}
}

func isBusyError(err error) bool {
	code, ok := sqliteCode(err)
	if !ok {
		return false
	}
	primary := code & 0xff
	return primary == sqlitelib.SQLITE_BUSY || primary == sqlitelib.SQLITE_LOCKED
}

func sqliteCode(err error) (int, bool) {
	var sErr *sqlite.Error
	if errors.As(err, &sErr) {
		return sErr.Code(), true
	}
	return 0, false
}

// readMeta returns the recorded schema version and harness name, or 0 and ""
// for a database without sekaisen tables yet.
func readMeta(ctx context.Context, tx *sql.Tx) (version int, harness string, err error) {
	var name string
	err = tx.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'meta'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("sqlitestore: look for meta: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM meta`)
	if err != nil {
		return 0, "", fmt.Errorf("sqlitestore: read meta: %w", err)
	}
	defer func() { _ = rows.Close() }() // error ignored: rows.Err checked below
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return 0, "", fmt.Errorf("sqlitestore: read meta: %w", err)
		}
		switch k {
		case metaSchemaVersion:
			if version, err = strconv.Atoi(v); err != nil {
				return 0, "", fmt.Errorf("sqlitestore: recorded schema version %q is not a number", v)
			}
		case metaHarness:
			harness = v
		}
	}
	if err := rows.Err(); err != nil {
		return 0, "", fmt.Errorf("sqlitestore: read meta: %w", err)
	}
	return version, harness, nil
}

// writeMeta records the schema version, the engine version and the harness.
func writeMeta(ctx context.Context, tx *sql.Tx, version int, harness string) error {
	const upsert = `INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`
	for _, kv := range [][2]string{
		{metaSchemaVersion, strconv.Itoa(version)},
		{metaEngineVersion, engineVersion()},
		{metaHarness, harness},
	} {
		if _, err := tx.ExecContext(ctx, upsert, kv[0], kv[1]); err != nil {
			return fmt.Errorf("sqlitestore: open: record %s: %w", kv[0], err)
		}
	}
	return nil
}

// engineVersion is the sekaisen module version this binary was built with, or
// "devel" when the build carries none.
func engineVersion() string {
	info, _ := debug.ReadBuildInfo()
	return versionFrom(info)
}

// versionFrom finds the sekaisen module in a binary's build information,
// whether it is the main module or a dependency of the host's.
func versionFrom(info *debug.BuildInfo) string {
	const mod = "github.com/d3vn0mi/sekaisen"
	if info == nil {
		return "devel"
	}
	if info.Main.Path == mod && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	for _, d := range info.Deps {
		if d.Path == mod && d.Version != "" {
			return d.Version
		}
	}
	return "devel"
}
