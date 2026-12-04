package cli

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

// storeOf is the options that open fx's store for every call.
func storeOf(fx storeFixture) Options {
	return (&opener{st: fx.st}).options()
}

var isoTime = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`)

func TestRunsMostRecentlyUpdatedFirst(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	r := cliWith(t, storeOf(fx), "runs", "--store", memDSN)
	lines := r.lines()
	if r.code != 0 || r.err != "" || len(lines) != 2 {
		t.Fatalf("got %+v", r)
	}
	first, second := strings.Split(lines[0], " "), strings.Split(lines[1], " ")
	if !slices.Equal(first[:4], []string{fx.gated, "fix-loop", "input_required", "review"}) ||
		!slices.Equal(second[:4], []string{fx.done, "fix-loop", "completed", "done"}) {
		t.Fatalf("lines %q", lines)
	}
	if !isoTime.MatchString(first[4]) || first[4] <= second[4] {
		t.Errorf("times %q, %q", first[4], second[4])
	}
}

func TestRunsStatusFilters(t *testing.T) {
	o := storeOf(makeStore(t, fixtureOptions{}))
	for _, c := range []struct {
		status []string
		lines  int
	}{
		{[]string{"completed"}, 1},
		{[]string{"completed", "input_required"}, 2},
		{[]string{"completed,input_required"}, 2},
		{[]string{"failed"}, 0},
		{[]string{"working,canceled", "failed"}, 0},
	} {
		argv := []string{"runs", "--store", memDSN}
		for _, s := range c.status {
			argv = append(argv, "--status", s)
		}
		r := cliWith(t, o, argv...)
		n := strings.Count(r.out, "\n")
		if r.code != 0 || r.err != "" || n != c.lines {
			t.Errorf("%q: %d lines, got %+v", c.status, n, r)
		}
	}
}

func TestRunsLimit(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	o := storeOf(fx)
	for _, c := range []struct {
		limit string
		lines int
	}{
		{"1", 1}, {"001", 1}, {"2", 2}, {"9007199254740991", 2},
	} {
		r := cliWith(t, o, "runs", "--store", memDSN, "--limit", c.limit)
		if r.code != 0 || len(r.lines()) != c.lines || !strings.HasPrefix(r.out, fx.gated+" ") {
			t.Errorf("--limit %s: got %+v", c.limit, r)
		}
	}
	for _, bad := range []string{"0", "000", "abc", "", "1e3", " 1", "1 ", "+1", "1.0", "٣", "9007199254740992", "99999999999999999999999"} {
		r := cliWith(t, o, "runs", "--store", memDSN, "--limit="+bad)
		if r.code != 2 || r.out != "" || r.err != "--limit must be a positive integer\nusage: "+runsUsage+"\n" {
			t.Errorf("--limit %q: got %+v", bad, r)
		}
	}
}

func TestRunsJSON(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	r := cliWith(t, storeOf(fx), "runs", "--store", memDSN, "--json")
	v, err := format.DecodeJSON([]byte(r.out))
	if r.code != 0 || err != nil {
		t.Fatalf("got %+v, %v", r, err)
	}
	rows, _ := v.([]any)
	var ids []any
	for _, row := range rows {
		o := row.(*format.Object)
		if !slices.Equal(o.Keys(), []string{"run_id", "pipeline", "status", "current_stage", "updated_at"}) {
			t.Errorf("keys %q", o.Keys())
		}
		id, _ := o.Get("run_id")
		ids = append(ids, id)
	}
	if !slices.Equal(ids, []any{fx.gated, fx.done}) {
		t.Errorf("ids %v", ids)
	}
	// No run is an empty array.
	r = cliWith(t, storeOf(fx), "runs", "--store", memDSN, "--json", "--status", "failed")
	if r.code != 0 || r.out != "[]\n" {
		t.Errorf("no run: %+v", r)
	}
}

// The reference prints a run's values raw; Go makes them printable, as status
// does.
func TestRunsPrintable(t *testing.T) {
	st := handStore(t, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertRun(ctx, store.Run{ID: "r_\x1b[2J", PipelineID: "p\nq", DefHash: "h", Status: store.RunWorking,
			CurrentStage: "a\u009b", CreatedAt: handTime, UpdatedAt: handTime.Add(123 * time.Millisecond)})
		return err
	})
	o := (&opener{st: st}).options()
	r := cliWith(t, o, "runs", "--store", memDSN)
	if r.code != 0 || r.out != "r_[2J p q working a 2023-11-14T22:13:20.123Z\n" {
		t.Errorf("text: %+v", r)
	}
	r = cliWith(t, o, "runs", "--store", memDSN, "--json")
	if r.code != 0 || !strings.Contains(r.out, `"run_id": "r_\u001b[2J"`) || !strings.Contains(r.out, `"pipeline": "p\nq"`) {
		t.Errorf("json: %+v", r)
	}
}

func TestRunsNeverWrites(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	writes := 0
	o := (&opener{st: readOnly{fx.st, &writes}}).options()
	for _, argv := range [][]string{
		{"runs", "--store", memDSN},
		{"runs", "--store", memDSN, "--json", "--status", "completed"},
	} {
		if r := cliWith(t, o, argv...); r.code != 0 {
			t.Errorf("%q: %+v", argv, r)
		}
	}
	if writes != 0 {
		t.Errorf("%d writes", writes)
	}
}

func TestRunsUsageErrors(t *testing.T) {
	for _, c := range []struct {
		argv []string
		what string // the line before the usage, if any
	}{
		{[]string{"runs"}, ""},
		{[]string{"runs", "--store", "x", "--status", "bogus"}, `unknown status "bogus"; one of working, input_required, completed, failed, canceled`},
		{[]string{"runs", "--store", "x", "--status", ""}, `unknown status ""; one of working, input_required, completed, failed, canceled`},
		{[]string{"runs", "--store", "x", "--status", "completed,"}, `unknown status ""; one of working, input_required, completed, failed, canceled`},
		{[]string{"runs", "--store", "x", "--status", "completed", "--status", "Completed"}, `unknown status "Completed"; one of working, input_required, completed, failed, canceled`},
		{[]string{"runs", "--store", "x", "--limit", "0"}, "--limit must be a positive integer"},
		{[]string{"runs", "--store", "x", "--limit", "abc"}, "--limit must be a positive integer"},
		{[]string{"runs", "--store", "x", "extra"}, ""},
		{[]string{"runs", "--nope"}, "unknown option --nope"},
	} {
		op := &opener{}
		r := cliWith(t, op.options(), c.argv...)
		want := "usage: " + runsUsage + "\n"
		if c.what != "" {
			want = c.what + "\n" + want
		}
		if r.code != 2 || r.out != "" || r.err != want || len(op.calls) != 0 {
			t.Errorf("%q: got %+v", c.argv, r)
		}
	}
}

func TestRunsHelp(t *testing.T) {
	r := cliWith(t, Options{}, "runs", "--help", "--nothing-else-matters=no")
	if r.code != 2 {
		t.Errorf("a parse error first: %+v", r)
	}
	r = cliWith(t, Options{}, "runs", "--help", "extra", "--limit", "0")
	if r.code != 0 || r.out != "usage: "+runsUsage+"\n" || r.err != "" {
		t.Errorf("got %+v", r)
	}
}

// The store flags, for both commands: an empty --store, a password, a string
// pgx cannot read and a failing open, each reported before anything is
// read, and none printing the connection string.
func TestStoreArguments(t *testing.T) {
	const secret = "s3cr3t-pw"
	usage := map[string]string{"runs": runsUsage, "status": statusUsage}
	for _, name := range []string{"runs", "status"} {
		argv := func(store string, more ...string) []string {
			a := []string{name}
			if name == "status" {
				a = append(a, "r_1")
			}
			return append(append(a, "--store", store), more...)
		}
		for _, c := range []struct {
			name     string
			argv     []string
			code     int
			err      string
			openFail error
		}{
			{"empty", argv(""), 2, "usage: " + usage[name] + "\n", nil},
			{"empty, a schema", argv("", "--schema", "demo"), 2, "usage: " + usage[name] + "\n", nil},
			{"a password in key=value", argv("host=/nonexistent password=" + secret), 2, refusedStoreLine + "\nusage: " + usage[name] + "\n", nil},
			{"an empty password", argv("host=/nonexistent password="), 2, refusedStoreLine + "\nusage: " + usage[name] + "\n", nil},
			{"a password in a URL", argv("postgres://reader:" + secret + "@demo.db/demo"), 2, refusedStoreLine + "\nusage: " + usage[name] + "\n", nil},
			{"unreadable", argv("x"), 1, "sekaisen: error store the connection string cannot be read\n", nil},
			{"unreadable URL", argv("postgres://reader:" + secret + "@%zz/demo"), 1, "sekaisen: error store the connection string cannot be read\n", nil},
			{"unreadable, a schema", argv("x", "--schema", "demo"), 1, "demo: error store the connection string cannot be read\n", nil},
			{"an empty schema", argv(memDSN, "--schema="), 2, "usage: " + usage[name] + "\n", nil},
			{"an empty schema, a separate value", argv(memDSN, "--schema", ""), 2, "usage: " + usage[name] + "\n", nil},
			{"an empty schema, an unreadable string", argv("x", "--schema="), 2, "usage: " + usage[name] + "\n", nil},
			{"the open fails", argv("host=/nonexistent dbname=" + secret), 1, "sekaisen: error store could not connect\n", errors.New("could not connect")},
			{"the open fails, a schema", argv(memDSN, "--schema", "demo"), 1, "demo: error store could not connect\n", errors.New("could not connect")},
		} {
			calls := 0
			o := Options{OpenStore: func(context.Context, StoreFlags) (store.Store, func(), error) {
				calls++
				return nil, nil, c.openFail
			}}
			r := cliWith(t, o, c.argv...)
			if r.code != c.code || r.out != "" || r.err != c.err {
				t.Errorf("%s %s: got %+v", name, c.name, r)
			}
			if opened := c.openFail != nil; opened != (calls == 1) {
				t.Errorf("%s %s: OpenStore called %d times", name, c.name, calls)
			}
			if strings.Contains(r.err, secret) || strings.Contains(r.err, "host=") || strings.Contains(r.err, "postgres:") {
				t.Errorf("%s %s: the connection string is printed: %q", name, c.name, r.err)
			}
		}
		// A status word or the limit is checked before the store flag's
		// value, as the reference checks them before it opens the store.
		if name == "runs" {
			for _, a := range [][]string{argv("", "--status", "bogus"), argv("x", "--limit", "0"), argv("postgres://u:"+secret+"@h/d", "--limit", "0")} {
				if r := cliWith(t, Options{}, a...); r.code != 2 || strings.HasPrefix(r.err, "usage:") || strings.Contains(r.err, "password") {
					t.Errorf("%q: got %+v", a, r)
				}
			}
		}
		// Without an opener the command connects to PostgreSQL, here a
		// socket that does not exist; the line names no part of the string.
		r := cliWith(t, Options{}, argv(memDSN)...)
		if r.code != 1 || r.out != "" || !strings.HasPrefix(r.err, "sekaisen: error store pgstore: inspect: ") ||
			strings.Count(r.err, "\n") != 1 || strings.Contains(r.err, "host=") || strings.Contains(r.err, "dbname=") {
			t.Errorf("%s without an opener: %+v", name, r)
		}
	}
}

// Each command reads in one transaction, so status shows one snapshot of a
// run.
func TestStoreOneTransaction(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	for _, argv := range [][]string{
		{"runs", "--store", memDSN},
		{"runs", "--store", memDSN, "--json", "--status", "completed"},
		{"status", fx.gated, "--store", memDSN},
		{"status", fx.gated, "--store", memDSN, "--json"},
		{"status", fx.gated, "--store", memDSN, "--mermaid"},
		{"status", fx.done, "--store", memDSN, "--json", "--mermaid"},
		{"status", "nope", "--store", memDSN},
	} {
		op := &opener{st: fx.st}
		cliWith(t, op.options(), argv...)
		if op.txs != 1 {
			t.Errorf("%q: %d transactions", argv, op.txs)
		}
	}
}

// An opener's error that quotes the connection string, such as the pool
// parser's for a key the password check lets through, is never printed: the
// line is the fixed one of a string that cannot be read.
func TestStoreOpenErrorNeverEchoesTheString(t *testing.T) {
	const dsn = "host=/nonexistent dbname=demo user=reader pool_max_conns=abc"
	_, parseErr := pgxpool.ParseConfig(dsn)
	var pe *pgconn.ParseConfigError
	if !errors.As(parseErr, &pe) || !strings.Contains(parseErr.Error(), dsn) {
		t.Fatalf("the pool parser's error: %v", parseErr)
	}
	for _, c := range []struct {
		name string
		err  error
	}{
		{"the pool parser's error", parseErr},
		{"a wrapped parse error", fmt.Errorf("open: %w", &pgconn.ParseConfigError{})},
		{"an error quoting the string", fmt.Errorf("cannot parse `%s`: x", dsn)},
	} {
		for _, argv := range [][]string{{"runs", "--store", dsn}, {"status", "r_1", "--store", dsn, "--schema", "demo"}} {
			o := Options{OpenStore: func(context.Context, StoreFlags) (store.Store, func(), error) { return nil, nil, c.err }}
			r := cliWith(t, o, argv...)
			want := "sekaisen: error store the connection string cannot be read\n"
			if argv[0] == "status" {
				want = "demo: error store the connection string cannot be read\n"
			}
			if r.code != 1 || r.out != "" || r.err != want || strings.Contains(r.err, "reader") {
				t.Errorf("%s, %s: %+v", c.name, argv[0], r)
			}
		}
	}
}

// OpenStore gets the store flags as given, the schema defaulted, and the
// store is closed once the command has read it.
func TestStoreFlagsReachTheOpener(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	for _, c := range []struct {
		argv []string
		want StoreFlags
	}{
		{[]string{"runs", "--store", memDSN}, StoreFlags{DSN: memDSN, Schema: "sekaisen"}},
		{[]string{"runs", "--owner", "reader", "--store=" + memDSN, "--schema", "demo_1"}, StoreFlags{DSN: memDSN, Schema: "demo_1", Owner: "reader"}},
		{[]string{"status", fx.done, "--store", "dbname=demo", "--schema=s_1"}, StoreFlags{DSN: "dbname=demo", Schema: "s_1"}},
		{[]string{"status", "--schema", "a", "--schema", "b", fx.done, "--store", memDSN}, StoreFlags{DSN: memDSN, Schema: "b"}},
	} {
		var got []StoreFlags
		closed := 0
		o := Options{OpenStore: func(_ context.Context, f StoreFlags) (store.Store, func(), error) {
			got = append(got, f)
			return fx.st, func() { closed++ }, nil
		}}
		if r := cliWith(t, o, c.argv...); r.code != 0 {
			t.Errorf("%q: %+v", c.argv, r)
		}
		if len(got) != 1 || got[0] != c.want || closed != 1 {
			t.Errorf("%q: opener got %+v, closed %d times", c.argv, got, closed)
		}
	}
}

// A store that fails a read is `<schema>: error store …`, exit 1.
func TestStoreReadFails(t *testing.T) {
	o := Options{OpenStore: func(context.Context, StoreFlags) (store.Store, func(), error) {
		return failingStore{}, func() {}, nil
	}}
	for _, argv := range [][]string{
		{"runs", "--store", memDSN},
		{"status", "r_1", "--store", memDSN, "--schema", "demo"},
	} {
		r := cliWith(t, o, argv...)
		want := "sekaisen: error store the read failed\n"
		if argv[0] == "status" {
			want = "demo: error store the read failed\n"
		}
		if r.code != 1 || r.out != "" || r.err != want {
			t.Errorf("%q: %+v", argv, r)
		}
	}
}

// failingStore fails every transaction.
type failingStore struct{ store.Store }

func (failingStore) InTx(context.Context, func(context.Context, store.Tx) error) error {
	return errors.New("the read failed")
}

// A read that fails after the open, with an error holding the connection
// string (a reconnect's, say), is worded as the open's errors are.
func TestStoreReadErrorNeverEchoesTheString(t *testing.T) {
	const dsn = "host=/nonexistent dbname=demo user=reader"
	o := Options{OpenStore: func(context.Context, StoreFlags) (store.Store, func(), error) {
		return quotingStore{dsn: dsn}, func() {}, nil
	}}
	for _, argv := range [][]string{
		{"runs", "--store", dsn},
		{"status", "r_1", "--store", dsn, "--schema", "demo"},
	} {
		r := cliWith(t, o, argv...)
		want := "sekaisen: error store the connection string cannot be read\n"
		if argv[0] == "status" {
			want = "demo: error store the connection string cannot be read\n"
		}
		if r.code != 1 || r.out != "" || r.err != want || strings.Contains(r.err, "reader") {
			t.Errorf("%q: %+v", argv, r)
		}
	}
}

// quotingStore fails every transaction with an error that quotes dsn.
type quotingStore struct {
	store.Store
	dsn string
}

func (q quotingStore) InTx(context.Context, func(context.Context, store.Tx) error) error {
	return fmt.Errorf("reconnect to `%s`: refused", q.dsn)
}
