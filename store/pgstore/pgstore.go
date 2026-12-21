// Package pgstore is a PostgreSQL implementation of the store: a persistent
// store several engine processes can share. A schema belongs to one program,
// bound to one harness instance, so programs on one database upgrade and fail
// separately.
package pgstore

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// defaultSchema holds the tables when Options.Schema is empty.
	defaultSchema = "sekaisen"
	// channelSuffix follows the schema name in the NOTIFY channel; the two
	// must fit PostgreSQL's 63-byte identifier, which bounds the schema name.
	channelSuffix = "_transitions"
	// minServerVersion is PostgreSQL 15, the oldest supported release.
	minServerVersion = 150000

	metaSchemaVersion = "schema_version"
	metaEngineVersion = "engine_version"
	metaHarness       = "harness"
)

var (
	schemaPattern  = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,50}$`)
	harnessPattern = regexp.MustCompile(`^[A-Za-z0-9_.@:-]{1,64}$`)
)

// Options configures Open.
type Options struct {
	// Schema holds sekaisen's tables; default "sekaisen". It must match
	// [a-z_][a-z0-9_]{0,50}: with the "_transitions" suffix the channel name
	// fits PostgreSQL's 63 bytes. It must not start with "pg_", which
	// PostgreSQL reserves.
	Schema string
	// Harness names the harness instance the engines on this schema dispatch
	// through, such as "openclaw@host-a". Required; 1 to 64 characters of
	// [A-Za-z0-9_.@:-]. The first Open records it; a later Open with another
	// name is refused.
	Harness string
	// Owner is the role that owns the schema and its tables; required by
	// Attach, ignored by Open. A role that only commits completions or reads
	// needs USAGE on the schema, SELECT on its tables, and INSERT and UPDATE
	// on stage_runs, runs and transitions: nothing else. It then cannot write
	// gates, limits, definitions, briefs or meta, and deletes nothing. It can
	// still change runs, stage runs and transitions with plain SQL, and so
	// move or end any run of the schema: keep its credential out of the
	// agents' reach.
	Owner string
}

// ErrNotCreated is the error, by errors.Is, of Attach and Inspect on a schema
// that does not exist or holds no sekaisen tables yet: nothing has Opened it.
var ErrNotCreated = errors.New("pgstore: not created")

// notCreated is an ErrNotCreated with its own words.
type notCreated struct{ msg string }

func (e notCreated) Error() string      { return e.msg }
func (notCreated) Is(target error) bool { return target == ErrNotCreated }

// Store is the PostgreSQL store of one schema. The pool stays the host's.
//
// No row is shared across schemas, but two things are database-wide and need
// no privilege. Any role connected to the database can listen to the
// schema's NOTIFY channel, so it sees each transition's id and run id, and
// can send a forged payload on it: a payload is only a wake-up hint, and a
// listener re-reads the store before it acts. Any role can also hold the
// advisory lock Open takes for the schema name, and so delay another
// program's Open; a host bounds Open with its ctx.
type Store struct {
	pool    *pgxpool.Pool
	schema  string // quoted identifier
	name    string // the schema name, for the advisory lock key
	channel string
	closed  atomic.Bool
	// readOnly makes every transaction REPEATABLE READ READ ONLY (Inspect).
	readOnly bool
	// harness is the harness name the schema is bound to.
	harness string
}

// Open checks the server, creates or migrates the schema, and returns the
// store. The pool stays the host's: Close does not close it, and it may run
// in any of pgx's query modes, exec and simple_protocol included, as a host
// behind a pooler in transaction mode needs. Open refuses a
// database whose encoding is not UTF8, a schema or table owned by a role the
// current user is not a member of, a server older than PostgreSQL 15, a
// schema written by a newer sekaisen, and a schema bound to another harness.
// Open waits for a lock on the schema name, which any role on the database
// can hold, so a host bounds it with ctx.
func Open(ctx context.Context, pool *pgxpool.Pool, o Options) (*Store, error) {
	if pool == nil {
		return nil, errors.New("pgstore: Open needs a pool")
	}
	if o.Schema == "" {
		o.Schema = defaultSchema
	}
	if !schemaPattern.MatchString(o.Schema) || strings.HasPrefix(o.Schema, "pg_") {
		return nil, fmt.Errorf("pgstore: schema %q must match %s and not start with pg_, which PostgreSQL reserves", o.Schema, schemaPattern)
	}
	if !harnessPattern.MatchString(o.Harness) {
		return nil, fmt.Errorf("pgstore: harness %q must match %s", o.Harness, harnessPattern)
	}
	migrations, err := loadMigrations()
	if err != nil {
		return nil, err
	}
	return openWith(ctx, pool, o, migrations)
}

// openWith is Open with the migrations this sekaisen knows, so a test can
// open a schema as an older one would.
func openWith(ctx context.Context, pool *pgxpool.Pool, o Options, migrations []migration) (*Store, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("pgstore: open: begin: %w", err)
	}
	defer rollback(ctx, tx)

	if err := checkServer(ctx, tx); err != nil {
		return nil, err
	}
	// One lock per schema name, held to the end of this transaction, so
	// several Open calls end with the schema applied once.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('sekaisen:' || $1::text, 0))`, o.Schema); err != nil {
		return nil, fmt.Errorf("pgstore: open: lock: %w", err)
	}
	quoted := pgx.Identifier{o.Schema}.Sanitize()
	// PostgreSQL checks the database's CREATE privilege before it looks for
	// the schema, even with IF NOT EXISTS, so a schema an administrator
	// created for the role is looked up first and only a missing one created.
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, o.Schema).Scan(&exists); err != nil {
		return nil, fmt.Errorf("pgstore: open: look for schema: %w", err)
	}
	if !exists {
		if _, err := tx.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+quoted); err != nil {
			return nil, fmt.Errorf("pgstore: open: create schema: %w", err)
		}
	}

	if err := checkOwners(ctx, tx, o.Schema); err != nil {
		return nil, err
	}
	current, recorded, err := readMeta(ctx, tx, quoted)
	if err != nil {
		return nil, err
	}
	if latest := migrations[len(migrations)-1].version; current > latest {
		return nil, fmt.Errorf("pgstore: schema %s is at version %d, written by a newer sekaisen than this one (version %d)", o.Schema, current, latest)
	}
	if current > 0 && recorded != o.Harness {
		return nil, fmt.Errorf("pgstore: schema %s is bound to harness %q, not %q", o.Schema, recorded, o.Harness)
	}
	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		if _, err := tx.Exec(ctx, m.render(o.Schema)); err != nil {
			return nil, fmt.Errorf("pgstore: open: apply %s: %w", m.name, err)
		}
		current = m.version
	}
	if err := writeMeta(ctx, tx, quoted, current, o.Harness); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("pgstore: open: commit: %w", err)
	}
	return &Store{pool: pool, schema: quoted, name: o.Schema, channel: o.Schema + channelSuffix, harness: o.Harness}, nil
}

// Attach opens a schema that already exists, for a process that only commits
// completions or reads, and holds no right to change it: it never creates the
// schema, a table or a row of meta, and never migrates. It refuses a missing
// schema, a schema at any version but the one this sekaisen writes, older or
// newer, a schema bound to another harness, a server older than PostgreSQL
// 15, and a database whose encoding is not UTF8. The schema and every table
// in it must be owned by o.Owner, a name it is given rather than the current
// role, which owns nothing. It waits while an Open holds the schema's
// lock, so it never reads a version a migration is about to change; a host
// bounds it with ctx. The pool stays the host's, as with Open.
func Attach(ctx context.Context, pool *pgxpool.Pool, o Options) (*Store, error) {
	if pool == nil {
		return nil, errors.New("pgstore: Attach needs a pool")
	}
	if err := checkSchemaName(&o); err != nil {
		return nil, err
	}
	if !harnessPattern.MatchString(o.Harness) {
		return nil, fmt.Errorf("pgstore: harness %q must match %s", o.Harness, harnessPattern)
	}
	if o.Owner == "" {
		return nil, errors.New("pgstore: Attach needs Options.Owner, the role that owns the schema")
	}
	return attachTo(ctx, pool, o, false)
}

// checkSchemaName defaults an empty schema name and refuses an invalid one.
func checkSchemaName(o *Options) error {
	if o.Schema == "" {
		o.Schema = defaultSchema
	}
	if !schemaPattern.MatchString(o.Schema) || strings.HasPrefix(o.Schema, "pg_") {
		return fmt.Errorf("pgstore: schema %q must match %s and not start with pg_, which PostgreSQL reserves", o.Schema, schemaPattern)
	}
	return nil
}

// Inspect opens a schema that already exists for an operator's tool that only
// reads it: it checks what Attach checks except the harness name, which it
// neither needs nor compares, and every transaction of the returned store is
// REPEATABLE READ READ ONLY, so one InTx reads one snapshot and any write
// fails with SQLSTATE 25006. The owner is checked against o.Owner when it is
// set and otherwise as Open does, a role the current user is a member of. The
// role needs USAGE on the schema and SELECT on its tables, nothing more. It
// never creates or migrates anything, waits while an Open holds the schema's
// lock, and leaves the pool to the host, as Attach does.
func Inspect(ctx context.Context, pool *pgxpool.Pool, o Options) (*Store, error) {
	if pool == nil {
		return nil, errors.New("pgstore: Inspect needs a pool")
	}
	if err := checkSchemaName(&o); err != nil {
		return nil, err
	}
	return attachTo(ctx, pool, o, true)
}

// attachTo is what Attach and Inspect share: both check the server, wait for
// Open's lock and require a schema at exactly the version this sekaisen
// writes. Attach also checks the harness and the owner it is given; Inspect
// returns a read-only store.
func attachTo(ctx context.Context, pool *pgxpool.Pool, o Options, inspect bool) (*Store, error) {
	verb := "attach"
	if inspect {
		verb = "inspect"
	}
	migrations, err := loadMigrations()
	if err != nil {
		return nil, err
	}
	latest := migrations[len(migrations)-1].version
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("pgstore: %s: begin: %w", verb, err)
	}
	defer rollback(ctx, tx)
	if err := checkServer(ctx, tx); err != nil {
		return nil, err
	}
	// Open's lock, shared: an Open that is migrating the schema is waited
	// for, so the version read below is the one it committed.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('sekaisen:' || $1::text, 0))`, o.Schema); err != nil {
		return nil, fmt.Errorf("pgstore: %s: lock: %w", verb, err)
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, o.Schema).Scan(&exists); err != nil {
		return nil, fmt.Errorf("pgstore: %s: look for schema: %w", verb, err)
	}
	if !exists {
		return nil, notCreated{fmt.Sprintf("pgstore: schema %s does not exist; the program that owns it must Open it first", o.Schema)}
	}
	if inspect && o.Owner == "" {
		err = checkOwners(ctx, tx, o.Schema)
	} else {
		err = checkOwnedBy(ctx, tx, o.Schema, o.Owner)
	}
	if err != nil {
		return nil, err
	}
	quoted := pgx.Identifier{o.Schema}.Sanitize()
	current, recorded, err := readMeta(ctx, tx, quoted)
	if err != nil {
		return nil, err
	}
	switch {
	case current == 0:
		return nil, notCreated{fmt.Sprintf("pgstore: schema %s holds no sekaisen tables; the program that owns it must Open it first", o.Schema)}
	case current < latest:
		return nil, fmt.Errorf("pgstore: schema %s is at version %d, older than this sekaisen's version %d; the program that owns it must Open it to migrate", o.Schema, current, latest)
	case current > latest:
		return nil, fmt.Errorf("pgstore: schema %s is at version %d, written by a newer sekaisen than this one (version %d)", o.Schema, current, latest)
	case !inspect && recorded != o.Harness:
		return nil, fmt.Errorf("pgstore: schema %s is bound to harness %q, not %q", o.Schema, recorded, o.Harness)
	}
	return &Store{pool: pool, schema: quoted, name: o.Schema, channel: o.Schema + channelSuffix, readOnly: inspect, harness: recorded}, nil
}

// Channel is the NOTIFY channel of the schema: "<schema>_transitions". Its
// payloads are wake-up hints any role on the database can read or forge, so a
// listener re-reads the store before it acts on one.
func (s *Store) Channel() string { return s.channel }

// Harness is the harness name the schema is bound to: the one Open recorded,
// as Open, Attach and Inspect read it.
func (s *Store) Harness() string { return s.harness }

// Close marks the store closed: a later InTx returns an error. The pool
// stays the host's, so it is not closed. Closing twice is fine.
func (s *Store) Close() error {
	s.closed.Store(true)
	return nil
}

// checkServer refuses a server older than PostgreSQL 15 and a database whose
// encoding is not UTF8: the json columns keep text byte for byte only when
// the server encoding is UTF8.
func checkServer(ctx context.Context, tx pgx.Tx) error {
	var num, enc string
	if err := tx.QueryRow(ctx, `SELECT current_setting('server_version_num'), current_setting('server_encoding')`).Scan(&num, &enc); err != nil {
		return fmt.Errorf("pgstore: open: read server settings: %w", err)
	}
	if err := checkVersionNum(num); err != nil {
		return err
	}
	if enc != "UTF8" {
		return fmt.Errorf("pgstore: the database encoding is %s, sekaisen needs UTF8", enc)
	}
	return nil
}

// checkVersionNum checks the server_version_num setting, such as "150020".
func checkVersionNum(num string) error {
	n, err := strconv.Atoi(num)
	if err != nil {
		return fmt.Errorf("pgstore: unreadable server_version_num %q", num)
	}
	if n < minServerVersion {
		return fmt.Errorf("pgstore: PostgreSQL %d.%d is too old, sekaisen needs 15 or newer", n/10000, n%10000)
	}
	return nil
}

// checkOwners refuses a schema, or anything in it, owned by a role the
// current user is not a member of. On a database several programs share,
// another role could create the schema first and plant tables, triggers or
// functions in it for this program to run.
func checkOwners(ctx context.Context, tx pgx.Tx, schema string) error {
	var kind, name, owner string
	err := tx.QueryRow(ctx, `
		SELECT 'schema', n.nspname::text, pg_get_userbyid(n.nspowner)::text
		  FROM pg_namespace n
		 WHERE n.nspname = $1 AND NOT pg_has_role(current_user, n.nspowner, 'MEMBER')
		UNION ALL
		SELECT 'table', c.relname::text, pg_get_userbyid(c.relowner)::text
		  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = $1 AND NOT pg_has_role(current_user, c.relowner, 'MEMBER')
		 ORDER BY 1, 2
		 LIMIT 1`, schema).Scan(&kind, &name, &owner)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("pgstore: open: check owners: %w", err)
	case kind == "schema":
		return fmt.Errorf("pgstore: schema %s is owned by role %q, which the current user is not a member of", schema, owner)
	}
	return fmt.Errorf("pgstore: table %s.%s is owned by role %q, which the current user is not a member of", schema, name, owner)
}

// checkOwnedBy refuses a schema, or a table or sequence in it (anything in
// pg_class), whose owner is not the role named: a role that can create
// relations in the schema could plant one for the attaching process to
// use. Functions and types are not checked; the store qualifies its
// tables with the schema and pg_catalog comes first in the search path, so
// a function planted in the schema cannot shadow a built-in.
func checkOwnedBy(ctx context.Context, tx pgx.Tx, schema, owner string) error {
	var kind, name, actual string
	err := tx.QueryRow(ctx, `
		SELECT 'schema', n.nspname::text, pg_get_userbyid(n.nspowner)::text
		  FROM pg_namespace n
		 WHERE n.nspname = $1 AND pg_get_userbyid(n.nspowner)::text <> $2
		UNION ALL
		SELECT 'table', c.relname::text, pg_get_userbyid(c.relowner)::text
		  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = $1 AND pg_get_userbyid(c.relowner)::text <> $2
		 ORDER BY 1, 2
		 LIMIT 1`, schema, owner).Scan(&kind, &name, &actual)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("pgstore: attach: check owners: %w", err)
	case kind == "schema":
		return fmt.Errorf("pgstore: schema %s is owned by role %q, not %q", schema, actual, owner)
	}
	return fmt.Errorf("pgstore: table %s.%s is owned by role %q, not %q", schema, name, actual, owner)
}

// readMeta returns the recorded schema version and harness name, or 0 and
// "" for a schema without tables yet.
func readMeta(ctx context.Context, tx pgx.Tx, quoted string) (version int, harness string, err error) {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, quoted+".meta").Scan(&exists); err != nil {
		return 0, "", fmt.Errorf("pgstore: open: look for meta: %w", err)
	}
	if !exists {
		return 0, "", nil
	}
	rows, err := tx.Query(ctx, "SELECT key, value FROM "+quoted+".meta")
	if err != nil {
		return 0, "", fmt.Errorf("pgstore: open: read meta: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return 0, "", fmt.Errorf("pgstore: open: read meta: %w", err)
		}
		switch k {
		case metaSchemaVersion:
			if version, err = strconv.Atoi(v); err != nil {
				return 0, "", fmt.Errorf("pgstore: recorded schema version %q is not a number", v)
			}
		case metaHarness:
			harness = v
		}
	}
	if err := rows.Err(); err != nil {
		return 0, "", fmt.Errorf("pgstore: open: read meta: %w", err)
	}
	return version, harness, nil
}

// writeMeta records the schema version, the engine version and the harness.
func writeMeta(ctx context.Context, tx pgx.Tx, quoted string, version int, harness string) error {
	const upsert = ` ON CONFLICT (key) DO UPDATE SET value = excluded.value`
	insert := "INSERT INTO " + quoted + ".meta (key, value) VALUES ($1, $2)" + upsert
	for _, kv := range [][2]string{
		{metaSchemaVersion, strconv.Itoa(version)},
		{metaEngineVersion, engineVersion()},
		{metaHarness, harness},
	} {
		if _, err := tx.Exec(ctx, insert, kv[0], kv[1]); err != nil {
			return fmt.Errorf("pgstore: open: record %s: %w", kv[0], err)
		}
	}
	return nil
}

// engineVersion is the sekaisen module version this binary was built with,
// or "devel" when the build carries none.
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
