package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/d3vn0mi/sekaisen/internal/storecopy"
	"github.com/d3vn0mi/sekaisen/internal/storecopy/copytest"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

// sqliteFixture plays the store scenario into a new SQLite file bound to
// the harness cli@test and returns its path and the fixture.
func sqliteFixture(t *testing.T) (string, storeFixture) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.db")
	st, err := sqlitestore.Open(context.Background(), path, sqlitestore.Options{Harness: "cli@test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return path, makeStoreOn(t, st, fixtureOptions{})
}

// sameStatus fails t when status prints anything different for the runs of
// fx on the two stores, in text and JSON.
func sameStatus(t *testing.T, fx storeFixture, a, b []string) {
	t.Helper()
	for _, run := range []string{fx.done, fx.gated} {
		for _, extra := range [][]string{nil, {"--json"}} {
			ra := cliWith(t, Options{}, append(append([]string{"status", run}, a...), extra...)...)
			rb := cliWith(t, Options{}, append(append([]string{"status", run}, b...), extra...)...)
			if ra.code != 0 || rb.code != 0 || ra.out != rb.out {
				t.Errorf("status %s %v:\n%+v\nthe source:\n%+v", run, extra, rb, ra)
			}
		}
	}
}

const copiedLine = "copied 2 runs, 11 stage runs, 34 transitions, 1 gates, 0 limits, 1 definitions\n"

// A SQLite file into a new one: the success line, then status reads the
// same runs from both; a second copy into it is refused.
func TestCopyStoreSQLite(t *testing.T) {
	from, fx := sqliteFixture(t)
	to := filepath.Join(t.TempDir(), "copy.db")
	r := cliWith(t, Options{}, "copy-store", "--from", "sqlite:"+from, "--to", "sqlite:"+to)
	if r.code != 0 || r.err != "" || r.out != copiedLine {
		t.Fatalf("got %+v", r)
	}
	sameStatus(t, fx, []string{"--store", "sqlite:" + from}, []string{"--store", "sqlite:" + to})

	copied, err := sqlitestore.Inspect(context.Background(), to, sqlitestore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if h := copied.Harness(); h != "cli@test" {
		t.Errorf("the copy is bound to %q", h)
	}
	_ = copied.Close()

	again := cliWith(t, Options{}, "copy-store", "--from", "sqlite:"+from, "--to", "sqlite:"+to)
	if again.code != 1 || again.out != "" ||
		again.err != to+": error store the destination holds runs or scheduler pauses; copy-store writes only to an empty store\n" {
		t.Errorf("a second copy: %+v", again)
	}
}

// A destination that exists is read before it is opened for writing: one
// that holds runs is refused as such, though it is bound to another harness
// (which Open would refuse first), and keeps its file as it was.
func TestCopyStoreChecksBeforeOpening(t *testing.T) {
	from, _ := sqliteFixture(t)
	to := filepath.Join(t.TempDir(), "busy.db")
	busy, err := sqlitestore.Open(context.Background(), to, sqlitestore.Options{Harness: "other@host"})
	if err != nil {
		t.Fatal(err)
	}
	if err := busy.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertRun(ctx, store.Run{ID: "mine", PipelineID: "p", DefHash: "h", Status: store.RunWorking, CreatedAt: fixtureStart, UpdatedAt: fixtureStart})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = busy.Close()
	before, err := os.ReadFile(to) //nolint:gosec // the test's own temporary file
	if err != nil {
		t.Fatal(err)
	}
	r := cliWith(t, Options{}, "copy-store", "--from", "sqlite:"+from, "--to", "sqlite:"+to)
	if r.code != 1 || r.err != to+": error store the destination holds runs or scheduler pauses; copy-store writes only to an empty store\n" {
		t.Errorf("got %+v", r)
	}
	after, err := os.ReadFile(to) //nolint:gosec // the test's own temporary file
	if err != nil || string(after) != string(before) {
		t.Errorf("the destination changed: %v", err)
	}
}

func TestCopyStoreUsage(t *testing.T) {
	dir := t.TempDir()
	a, b := "sqlite:"+filepath.Join(dir, "a.db"), "sqlite:"+filepath.Join(dir, "b.db")
	usage := "usage: " + copyStoreUsage + "\n"
	for _, c := range []struct {
		argv []string
		err  string
	}{
		{[]string{"--from", a}, usage},
		{[]string{"--to", b}, usage},
		{[]string{"--from", a, "--to", b, "extra"}, usage},
		{[]string{"--from", a, "--to", b, "--from-schema", "s"},
			"sekaisen: --from-schema and --from-owner are PostgreSQL-only and cannot be used with a sqlite: store\n" + usage},
		{[]string{"--from", a, "--to", b, "--from-owner", "o"},
			"sekaisen: --from-schema and --from-owner are PostgreSQL-only and cannot be used with a sqlite: store\n" + usage},
		{[]string{"--from", a, "--to", b, "--to-schema", "s"},
			"sekaisen: --to-schema is PostgreSQL-only and cannot be used with a sqlite: store\n" + usage},
		{[]string{"--from", a, "--to", "sqlite:" + filepath.Join(dir, ".", "a.db")}, "sekaisen: --from and --to name the same store\n" + usage},
		{[]string{"--from", "host=h dbname=d", "--to", "host=h dbname=d"}, "sekaisen: --from and --to name the same store\n" + usage},
		{[]string{"--from", "host=h dbname=d", "--to", "postgres://h:5432/d"}, "sekaisen: --from and --to name the same store\n" + usage},
		{[]string{"--from", "host=h dbname=d", "--to", "host=h dbname=d", "--to-schema", "other"}, ""},
		{[]string{"--from", "host=h dbname=d password=pw", "--to", b},
			"sekaisen: --from carries a password; give it through PGPASSWORD, a passfile (PGPASSFILE) or peer authentication instead\n" + usage},
		{[]string{"--from", a, "--to", "host=h dbname=d password=pw"},
			"sekaisen: --to carries a password; give it through PGPASSWORD, a passfile (PGPASSFILE) or peer authentication instead\n" + usage},
		{[]string{"--from", "", "--to", b}, usage},
		{[]string{"--from", a, "--to", ""}, usage},
	} {
		if c.err == "" {
			continue // not a usage error: checked by the tests that connect
		}
		r := cli(t, append([]string{"copy-store"}, c.argv...)...)
		if r.code != 2 || r.out != "" || r.err != c.err {
			t.Errorf("%q: %+v\nwant %q", c.argv, r, c.err)
		}
	}
	// One file reached through a linked folder is still the same store.
	target := filepath.Join(dir, "real")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "s.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := cli(t, "copy-store", "--from", "sqlite:"+filepath.Join(target, "s.db"), "--to", "sqlite:"+filepath.Join(dir, "link", "s.db")); r.code != 2 ||
		r.err != "sekaisen: --from and --to name the same store\n"+usage {
		t.Errorf("through a link: %+v", r)
	}
	if r := cli(t, "copy-store", "--help"); r.code != 0 || r.out != usage {
		t.Errorf("--help: %+v", r)
	}
}

// harnessed is a memstore that says which harness it is bound to, as the
// stores' Harness does.
type harnessed struct{ store.Store }

func (harnessed) Harness() string { return "cli@test" }

// Failures name the side: the source that cannot be opened or does not say
// its harness, a destination that cannot be opened.
func TestCopyStoreFailures(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.db")
	to := "sqlite:" + filepath.Join(dir, "to.db")
	if r := cliWith(t, Options{}, "copy-store", "--from", "sqlite:"+missing, "--to", to); r.code != 1 || r.out != "" ||
		!strings.HasPrefix(r.err, missing+": error store ") {
		t.Errorf("a missing source: %+v", r)
	}
	plain := (&opener{st: memstore.New()}).options()
	if r := cliWith(t, plain, "copy-store", "--from", memDSN, "--to", to); r.code != 1 || r.out != "" ||
		r.err != "sekaisen: error store the source does not say which harness it is bound to\n" {
		t.Errorf("a source without a harness: %+v", r)
	}
	fx := makeStore(t, fixtureOptions{})
	o := Options{OpenStore: func(context.Context, StoreFlags) (store.Store, func(), error) {
		return harnessed{fx.st}, func() {}, nil
	}}
	bad := filepath.Join(dir, "no-such-dir", "to.db")
	if r := cliWith(t, o, "copy-store", "--from", memDSN, "--to", "sqlite:"+bad); r.code != 1 || r.out != "" ||
		!strings.HasPrefix(r.err, bad+": error store ") {
		t.Errorf("a destination that cannot be opened: %+v", r)
	}
	if r := cliWith(t, o, "copy-store", "--from", memDSN, "--to", to); r.code != 0 || r.out != copiedLine {
		t.Errorf("from a memstore: %+v", r)
	}
	if r := cliWith(t, o, "copy-store", "--from", memDSN, "--to", "host=127.0.0.1 port=1 dbname=d user=u sslmode=disable connect_timeout=1",
		"--to-schema", "copy"); r.code != 1 || r.out != "" || !strings.HasPrefix(r.err, "copy: error store ") {
		t.Errorf("a PostgreSQL destination that cannot be reached: %+v", r)
	}
	// Two PostgreSQL schemas of one name, on two servers: each line names
	// its side too.
	unreachable := "host=127.0.0.1 port=1 dbname=d user=u sslmode=disable connect_timeout=1"
	if r := cliWith(t, o, "copy-store", "--from", memDSN, "--to", unreachable); r.code != 1 || r.out != "" ||
		!strings.HasPrefix(r.err, "sekaisen (--to): error store ") {
		t.Errorf("a destination schema named as the source's: %+v", r)
	}
	if r := cliWith(t, Options{}, "copy-store", "--from", strings.Replace(unreachable, "port=1", "port=2", 1), "--to", unreachable); r.code != 1 || r.out != "" ||
		!strings.HasPrefix(r.err, "sekaisen (--from): error store ") {
		t.Errorf("a source schema named as the destination's, that cannot be reached: %+v", r)
	}
	if r := cliWith(t, plain, "copy-store", "--from", memDSN, "--to", unreachable); r.code != 1 || r.out != "" ||
		r.err != "sekaisen (--from): error store the source does not say which harness it is bound to\n" {
		t.Errorf("a source schema named as the destination's: %+v", r)
	}
}

// PostgreSQL to SQLite and back to a new schema: status reads the same runs
// from all three.
func TestCopyStorePostgres(t *testing.T) {
	r := newPGRig(t)
	cc := pgAdminCfg.ConnConfig
	t.Setenv("PGPASSWORD", cc.Password)
	admin := fmt.Sprintf("host=%s port=%d dbname=%s user=%s sslmode=disable", cc.Host, cc.Port, cc.Database, cc.User)
	file := filepath.Join(t.TempDir(), "copy.db")
	back := randomName(t, "t_")
	t.Cleanup(func() {
		_, _ = pgAdmin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{back}.Sanitize()+" CASCADE")
	})

	if c := cliWith(t, Options{}, "copy-store", "--from", admin, "--from-schema", r.main, "--to", "sqlite:"+file); c.code != 0 ||
		c.out != copiedLine || c.err != "" {
		t.Fatalf("PostgreSQL to SQLite: %+v", c)
	}
	if c := cliWith(t, Options{}, "copy-store", "--from", "sqlite:"+file, "--to", admin, "--to-schema", back); c.code != 0 ||
		c.out != copiedLine || c.err != "" {
		t.Fatalf("SQLite to PostgreSQL: %+v", c)
	}
	pgFlags := func(schema string) []string { return []string{"--store", admin, "--schema", schema} }
	sameStatus(t, r.fx, pgFlags(r.main), []string{"--store", "sqlite:" + file})
	sameStatus(t, r.fx, pgFlags(r.main), pgFlags(back))

	st, err := pgstore.Inspect(context.Background(), pgAdmin, pgstore.Options{Schema: back})
	if err != nil {
		t.Fatal(err)
	}
	if h := st.Harness(); h != "fake@test" {
		t.Errorf("the copy is bound to %q", h)
	}
	if c := cliWith(t, Options{}, "copy-store", "--from", "sqlite:"+file, "--to", admin, "--to-schema", back); c.code != 1 ||
		c.err != back+": error store the destination holds runs or scheduler pauses; copy-store writes only to an empty store\n" {
		t.Errorf("a second copy: %+v", c)
	}
}

// Every kind of row, every field set, through a PostgreSQL schema both ways:
// memstore to PostgreSQL to SQLite reads the same.
func TestCopyEveryRowThroughPostgres(t *testing.T) {
	pool := pg(t)
	ctx := context.Background()
	schema := randomName(t, "t_")
	t.Cleanup(func() {
		_, _ = pgAdmin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})
	src := memstore.New()
	copytest.Fill(t, src)
	mid, err := pgstore.Open(ctx, pool, pgstore.Options{Schema: schema, Harness: "copy@test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mid.Close() })
	back, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "back.db"), sqlitestore.Options{Harness: "copy@test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = back.Close() })
	for _, step := range []struct{ from, to store.Store }{{src, mid}, {mid, back}} {
		snap, err := storecopy.Read(ctx, step.from)
		if err != nil {
			t.Fatal(err)
		}
		if err := storecopy.Write(ctx, step.to, snap); err != nil {
			t.Fatal(err)
		}
	}
	want := copytest.Read(t, src)
	copytest.Same(t, want, copytest.Read(t, mid))
	copytest.Same(t, want, copytest.Read(t, back))
}
