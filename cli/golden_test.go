package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
)

// goldenCall is one call of the reference implementation's command, as
// testdata/ts-golden/cli records it: the arguments, run from the repository
// root, and what came back.
type goldenCall struct {
	Argv   []string `json:"argv"`
	Code   int      `json:"code"`
	Stdout string   `json:"stdout"`
	Stderr string   `json:"stderr"`
}

// goldenRoot is where the CLI goldens sit, from the repository root.
const goldenRoot = "testdata/ts-golden/cli"

// The pipeline fixtures sat under recordedFixtureDefs when the goldens were
// recorded and sit under fixtureDefs now. readGolden maps the one to the
// other in each call's arguments, stdout and stderr.
const (
	recordedFixtureDefs = "test/fixtures/defs/"
	fixtureDefs         = "testdata/fixtures/defs/"
)

// mapFixtures returns c with every from in its arguments, stdout and stderr
// replaced by to.
func mapFixtures(c goldenCall, from, to string) goldenCall {
	argv := make([]string, len(c.Argv))
	for i, a := range c.Argv {
		argv[i] = strings.ReplaceAll(a, from, to)
	}
	return goldenCall{
		Argv:   argv,
		Code:   c.Code,
		Stdout: strings.ReplaceAll(c.Stdout, from, to),
		Stderr: strings.ReplaceAll(c.Stderr, from, to),
	}
}

// toRoot makes the repository root the working directory for the rest of
// the test, as the goldens were recorded there. Tests that call it cannot
// run in parallel.
func toRoot(t *testing.T) {
	t.Helper()
	t.Chdir("..")
}

// readGolden reads the recorded calls of one golden file, rel being its
// path under goldenRoot, with the fixture prefix mapped to where the
// fixtures sit now.
func readGolden(t *testing.T, rel string) []goldenCall {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(goldenRoot, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	var calls []goldenCall
	if err := json.Unmarshal(raw, &calls); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	if len(calls) == 0 {
		t.Fatalf("%s records no call", rel)
	}
	for i, c := range calls {
		calls[i] = mapFixtures(c, recordedFixtureDefs, fixtureDefs)
	}
	return calls
}

// goldenFiles lists the golden files of one folder under goldenRoot, by
// name, and fails unless there are exactly want of them.
func goldenFiles(t *testing.T, dir string, want int) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(goldenRoot, filepath.FromSlash(dir)))
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			files = append(files, dir+"/"+e.Name())
		}
	}
	sort.Strings(files)
	if len(files) != want {
		t.Fatalf("%s holds %d golden files, want %d", dir, len(files), want)
	}
	return files
}

// runCLI runs Main as the binary would and records what it printed.
func runCLI(t *testing.T, argv []string, o Options) goldenCall {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Main(context.Background(), argv, IO{Out: &out, Err: &errOut}, o)
	return goldenCall{Argv: argv, Code: code, Stdout: out.String(), Stderr: errOut.String()}
}

// difference is a call whose Go output differs from the recorded one on
// purpose. The Go output is pinned in full instead.
type difference struct {
	file string // the golden file, under goldenRoot
	argv []string
	want goldenCall // Go's output; its Argv is unused
	why  string
}

const (
	reviewLoop       = fixtureDefs + "review-loop/pipeline.yaml"
	durationOverflow = "testdata/ts-golden-src/duration-overflow/pipeline.yaml"
)

// durationProblem is how Go loads the 400-digit turn cap the reference reads
// as Infinity: a duration it cannot hold is a load problem.
var durationProblem = `invalid duration: "` + strings.Repeat("9", 400) + `s"`

// differences are every call whose output is not compared with the
// reference's. Each one is still run, and must still differ.
var differences = []difference{
	{
		file: "render/errors.json",
		argv: []string{"render", reviewLoop, "--current", "constructor"},
		want: goldenCall{Code: 1, Stderr: reviewLoop + ": error no stage named constructor\n"},
		why:  "JavaScript's `in` finds Object.prototype names among the stages; Go looks at the stage ids only",
	},
	{
		file: "check/negative/duration-overflow.json",
		argv: []string{"check", durationOverflow},
		want: goldenCall{Code: 1, Stdout: durationOverflow + ": error schema " + durationProblem + "\n" +
			durationOverflow + ": info policy providers: fleet\ncheck: 1 errors, 0 warnings\n"},
		why: "Go cannot hold the 400-digit turn cap and reports a load problem where the reference loads Infinity",
	},
	{
		file: "check/negative/duration-overflow.json",
		argv: []string{"check", "--json", durationOverflow},
		want: goldenCall{Code: 1, Stdout: `[
  {
    "file": "` + durationOverflow + `",
    "check": "schema",
    "severity": "error",
    "message": "invalid duration: \"` + strings.Repeat("9", 400) + `s\""
  },
  {
    "file": "` + durationOverflow + `",
    "check": "policy",
    "severity": "info",
    "message": "providers: fleet"
  }
]
`},
		why: "as the text form",
	},
	{
		file: "render/negative/duration-overflow.json",
		argv: []string{"render", durationOverflow},
		want: goldenCall{Code: 1, Stderr: durationOverflow + ": error load " + durationProblem + "\n"},
		why:  "the load problem Go reports; a file that loads with problems is not drawn",
	},
	{
		file: "render/negative/duration-overflow.json",
		argv: []string{"render", durationOverflow, "--current", "long"},
		want: goldenCall{Code: 1, Stderr: durationOverflow + ": error load " + durationProblem + "\n"},
		why:  "as without --current",
	},
}

// differenceFor returns the difference entry for a call, if there is one.
func differenceFor(file string, argv []string) (difference, bool) {
	for _, d := range differences {
		if d.file == file && slices.Equal(d.argv, argv) {
			return d, true
		}
	}
	return difference{}, false
}

// The main usage's runs and status lines: the reference reads a SQLite file,
// Go a PostgreSQL schema or a SQLite file (SPEC-cli, SPEC-store-sqlite), and
// Go's status takes --follow (SPEC-status-follow); copy-store and answer are
// Go's own (SPEC-copy-store, SPEC-turn-input).
const (
	referenceStoreUsage = `  runs --store <path> [--status <s>[,<s>…]]… [--limit N] [--json]
                             list runs, most recently updated first
  status <run_id> --store <path> [--json] [--mermaid]
                             show one run (the store is opened read-only)
`
	goStoreUsage = `  runs --store <dsn|sqlite:path> [--schema <name>] [--owner <role>] [--status <s>[,<s>…]]… [--limit N] [--json]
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
`
)

// The main usage ends with its --help line. Go's usage adds a --version line
// after it, which the reference has no such option for; that one line is the
// only difference.
const (
	referenceHelpLine = `  --help                     show this text
`
	goHelpLines = `  --help                     show this text
  --version                  print the version
`
)

// The parts of a recorded output that Go writes in its own words. Each is
// found in the recorded text and matched by a pattern in Go's; every other
// byte is compared exactly.
var (
	// The text of an error from reading a file: Node.js's, such as
	// "ENOENT: no such file or directory, open '…'", where Go writes the
	// OS error's.
	readErrorTail = regexp.MustCompile(`(?m): error load (E[A-Z]+: [^\n]*)$`)
	// The YAML parser's message after "yaml: ". The reference's parser
	// writes the line and column, then the lines around the error and a
	// line of carets, each ended by a newline.
	yamlTail = regexp.MustCompile(`: error (?:schema|load|script) yaml: ([^\n]*:\n\n(?:[^\n]*\n)*?[ ]*\^+\n|[^\n]*)`)
	// The regular expression engine's message after "invalid pattern: ":
	// V8's in the reference, Go's own here.
	patternTail = regexp.MustCompile(`(?m): error schema [^\n]*?: invalid pattern: ([^\n]*)$`)
	// A parse error: Node.js's util.parseArgs text, one to three lines,
	// before the usage line.
	parseErrorHead = regexp.MustCompile(`^(?:Unknown option '([^'\n]*)'|Option '(--[^' \n]*)(?: <value>)?' (does not take an argument|argument missing|argument is ambiguous\.))[^\n]*\n(?:[^\n]*\n)*?(?:usage: )`)
)

// patternQuote starts the regular expression engine's own message.
const patternQuote = ": invalid pattern: "

// span is a part of a recorded text that Go's text matches by pattern.
type span struct {
	start, end int
	pattern    string
}

// textPattern is the pattern Go's text must match in full for the recorded
// text want: want's bytes, but each part Go writes in its own words
// replaced by the pattern of what Go writes there.
func textPattern(want string) *regexp.Regexp {
	want = strings.ReplaceAll(want, referenceStoreUsage, goStoreUsage)
	want = strings.ReplaceAll(want, referenceHelpLine, goHelpLines)
	var spans []span
	for _, m := range readErrorTail.FindAllStringSubmatchIndex(want, -1) {
		spans = append(spans, span{m[2], m[3], `[^\n]+`})
	}
	for _, m := range patternTail.FindAllStringSubmatchIndex(want, -1) {
		spans = append(spans, span{m[2], m[3], `[^\n]+`})
	}
	for _, m := range yamlTail.FindAllStringSubmatchIndex(want, -1) {
		spans = append(spans, span{m[2], m[3], `[^\n]+`})
	}
	if m := parseErrorHead.FindStringSubmatchIndex(want); m != nil {
		// Go's own line, in the form that answers Node.js's kind of error,
		// naming the same option; the usage line after it is compared.
		spans = append(spans, span{0, m[1] - len("usage: "), goParseError(want, m)})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	var b strings.Builder
	b.WriteString(`^`)
	at := 0
	for _, s := range spans {
		b.WriteString(regexp.QuoteMeta(want[at:s.start]))
		b.WriteString(s.pattern)
		at = s.end
	}
	b.WriteString(regexp.QuoteMeta(want[at:]))
	b.WriteString(`$`)
	return regexp.MustCompile(b.String())
}

// goParseError is the pattern of Go's line for the parse error whose head
// the recorded text want has, found at the submatch indexes m of
// parseErrorHead: one kind of error stands for the same kind only.
func goParseError(want string, m []int) string {
	if m[2] >= 0 {
		return "unknown option " + regexp.QuoteMeta(want[m[2]:m[3]]) + `\n`
	}
	name := regexp.QuoteMeta(want[m[4]:m[5]])
	switch want[m[6]:m[7]] {
	case "does not take an argument":
		return "option " + name + ` takes no value\n`
	case "argument missing":
		return "option " + name + ` needs a value\n`
	}
	return "option " + name + ` needs a value; [^\n]+\n`
}

// sameText reports whether Go's text got matches the recorded text want.
func sameText(want, got string) bool {
	return textPattern(want).MatchString(got)
}

// findingKeys are a check --json row's keys in diag.Finding's order.
var findingKeys = []string{"file", "check", "severity", "stage", "message"}

// nodeReadError is the start of Node.js's text for a file that cannot be read.
var nodeReadError = regexp.MustCompile(`^E[A-Z]+: `)

// sameCheckJSON returns nil when Go's `check --json` output got matches the
// recorded want, and else what differs. The recorded text must first come
// back byte for byte from the encoder the command uses, so the comparison
// below holds the reference's bytes and not the encoder's. Then each
// recorded row is rewritten in diag.Finding's key order (the reference
// writes some references rows with the message before the stage; no other
// row may need it, and no row may hold another key), its message replaced
// by Go's where Go writes it in its own words (a file that cannot be read,
// the YAML parser's text, the regular expression engine's), and the whole is
// compared with got byte for byte.
func sameCheckJSON(want, got string) error {
	wantRows := decodeRows(want)
	if wantRows == nil {
		return errors.New("the recorded output is not an array of rows")
	}
	plain := make([]any, 0, len(wantRows))
	for _, w := range wantRows {
		plain = append(plain, w)
	}
	again, err := indentJSON(plain)
	if err != nil {
		return err
	}
	if again != want {
		return fmt.Errorf("the recorded output does not come back from the encoder:\n%q\n%q", want, again)
	}
	gotRows := decodeRows(got)
	if gotRows == nil || len(gotRows) != len(wantRows) {
		return errors.New("a different number of rows, or not rows")
	}
	rows := make([]any, 0, len(wantRows))
	for i, w := range wantRows {
		check, _ := w.Get("check")
		o := format.NewObject()
		for _, k := range findingKeys {
			if v, ok := w.Get(k); ok {
				o.Set(k, v)
			}
		}
		if o.Len() != w.Len() {
			return fmt.Errorf("row %d: a key outside %q: %q", i, findingKeys, w.Keys())
		}
		if check != "references" && !slices.Equal(o.Keys(), w.Keys()) {
			return fmt.Errorf("row %d: a %v row in another key order: %q", i, check, w.Keys())
		}
		msg, _ := w.Get("message")
		gotMsg, _ := gotRows[i].Get("message")
		m, _ := msg.(string)
		g, _ := gotMsg.(string)
		switch {
		case check == "load" && nodeReadError.MatchString(m) && g != "":
			o.Set("message", g)
		case check == "schema" && strings.HasPrefix(m, "yaml: ") && strings.HasPrefix(g, "yaml: "):
			o.Set("message", g)
		case check == "schema" && strings.Contains(m, patternQuote) &&
			strings.HasPrefix(g, m[:strings.Index(m, patternQuote)+len(patternQuote)]):
			o.Set("message", g)
		}
		rows = append(rows, o)
	}
	text, err := indentJSON(rows)
	if err != nil {
		return err
	}
	if text != got {
		return errors.New("the rows differ")
	}
	return nil
}

// decodeRows decodes check's JSON rows in their key order; nil when text is
// not such an array.
func decodeRows(text string) []*format.Object {
	v, err := format.DecodeJSON([]byte(text))
	if err != nil {
		return nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	rows := make([]*format.Object, 0, len(list))
	for _, item := range list {
		o, ok := item.(*format.Object)
		if !ok {
			return nil
		}
		rows = append(rows, o)
	}
	return rows
}

// isCheckJSON reports whether a call is `check --json` that got as far as
// printing its rows.
func isCheckJSON(c goldenCall) bool {
	return len(c.Argv) > 0 && c.Argv[0] == "check" && slices.Contains(c.Argv[1:], "--json") && c.Code != 2
}

// compareCall compares Go's call got with the recorded want under the rules
// above, or with Go's pinned output for an expected difference.
func compareCall(t *testing.T, file string, want, got goldenCall) {
	t.Helper()
	if d, ok := differenceFor(file, want.Argv); ok {
		if got.Code != d.want.Code || got.Stdout != d.want.Stdout || got.Stderr != d.want.Stderr {
			t.Errorf("%s %q (an expected difference: %s):\ngot  %d\n%s\n%s\nwant %d\n%s\n%s", file, want.Argv, d.why,
				got.Code, got.Stdout, got.Stderr, d.want.Code, d.want.Stdout, d.want.Stderr)
		}
		if want.Code == d.want.Code && want.Stdout == d.want.Stdout && want.Stderr == d.want.Stderr {
			t.Errorf("%s %q: listed as a difference but the reference agrees", file, want.Argv)
		}
		return
	}
	sameOut := false
	if isCheckJSON(want) {
		err := sameCheckJSON(want.Stdout, got.Stdout)
		if err != nil {
			t.Logf("%s %q: %v", file, want.Argv, err)
		}
		sameOut = err == nil
	} else {
		sameOut = sameText(want.Stdout, got.Stdout)
	}
	if got.Code != want.Code || !sameOut || !sameText(want.Stderr, got.Stderr) {
		t.Errorf("%s %q:\ngot  %d\nstdout %q\nstderr %q\nwant %d\nstdout %q\nstderr %q", file, want.Argv,
			got.Code, got.Stdout, got.Stderr, want.Code, want.Stdout, want.Stderr)
	}
}

// replayGolden runs every call of one golden file and compares it; it
// returns how many it compared and records each expected difference it met
// in seen.
func replayGolden(t *testing.T, file string, seen map[string]bool) int {
	t.Helper()
	n := 0
	for _, want := range readGolden(t, file) {
		if _, ok := differenceFor(file, want.Argv); ok {
			seen[file+"\x00"+strings.Join(want.Argv, "\x00")] = true
		}
		compareCall(t, file, want, runCLI(t, want.Argv, Options{}))
		n++
	}
	return n
}

// checkDifferencesSeen fails unless every expected difference of the files
// under prefix was met.
func checkDifferencesSeen(t *testing.T, prefix string, seen map[string]bool) {
	t.Helper()
	for _, d := range differences {
		if strings.HasPrefix(d.file, prefix) && !seen[d.file+"\x00"+strings.Join(d.argv, "\x00")] {
			t.Errorf("the expected difference %s %q was not met", d.file, d.argv)
		}
	}
}

// TestCheckGoldens: `check` and `check --json` on each of the 33 golden
// pipelines, and on a clean, a broken and a missing file together.
func TestCheckGoldens(t *testing.T) {
	toRoot(t)
	seen := map[string]bool{}
	calls := 0
	for _, dir := range []struct {
		name  string
		files int
	}{{"check/conformance", 9}, {"check/fixtures", 7}, {"check/negative", 17}} {
		for _, file := range goldenFiles(t, dir.name, dir.files) {
			calls += replayGolden(t, file, seen)
		}
	}
	calls += replayGolden(t, "check/mixed.json", seen)
	if calls != 2*33+2 {
		t.Errorf("compared %d calls, want %d", calls, 2*33+2)
	}
	checkDifferencesSeen(t, "check/", seen)
}

// TestRenderGoldens: `render` and `render --current <start>` on each golden
// pipeline that loads without a problem, and the error cases.
func TestRenderGoldens(t *testing.T) {
	toRoot(t)
	seen := map[string]bool{}
	calls := 0
	for _, dir := range []struct {
		name  string
		files int
	}{{"render/conformance", 9}, {"render/fixtures", 7}, {"render/negative", 10}} {
		for _, file := range goldenFiles(t, dir.name, dir.files) {
			calls += replayGolden(t, file, seen)
		}
	}
	calls += replayGolden(t, "render/errors.json", seen)
	if calls != 2*26+3 {
		t.Errorf("compared %d calls, want %d", calls, 2*26+3)
	}
	checkDifferencesSeen(t, "render/", seen)
}

// TestMainGoldens: the program's own usage cases, and each command's
// --help and usage errors.
func TestMainGoldens(t *testing.T) {
	toRoot(t)
	seen := map[string]bool{}
	calls := replayGolden(t, "main.json", seen)
	if calls != 47 {
		t.Errorf("compared %d calls, want 47", calls)
	}
	checkDifferencesSeen(t, "main.json", seen)
}

// TestSimulateGoldens: `simulate --script`, text and --json, for each
// conformance case and fixture script, and the script and load errors.
func TestSimulateGoldens(t *testing.T) {
	toRoot(t)
	seen := map[string]bool{}
	calls := 0
	for _, dir := range []struct {
		name  string
		files int
	}{{"simulate/conformance", 9}, {"simulate/fixtures/fix-loop", 2}} {
		for _, file := range goldenFiles(t, dir.name, dir.files) {
			calls += replayGolden(t, file, seen)
		}
	}
	if calls != 2*11 {
		t.Errorf("compared %d scripted calls, want %d", calls, 2*11)
	}
	if n := replayGolden(t, "simulate/errors.json", seen); n != 17 {
		t.Errorf("compared %d error calls, want 17", n)
	}
	checkDifferencesSeen(t, "simulate/", seen)
}

// TestExploreGoldens: `simulate --explore`, text and --json, at the defaults
// for every conformance case, fixture and hand-written definition, and for
// the fixtures also with --max-depth 0, --max-paths 3 and --max-steps 1, and
// slow-merge with --max-depth 8 --max-steps 15.
func TestExploreGoldens(t *testing.T) {
	toRoot(t)
	seen := map[string]bool{}
	calls := 0
	for _, dir := range []struct {
		name  string
		files int
	}{{"explore/conformance", 9}, {"explore/fixtures", 7}, {"explore/handwritten", 5}} {
		for _, file := range goldenFiles(t, dir.name, dir.files) {
			calls += replayGolden(t, file, seen)
		}
	}
	if want := 2*(9+7+5) + 2*3*7 + 2; calls != want {
		t.Errorf("compared %d calls, want %d", calls, want)
	}
	checkDifferencesSeen(t, "explore/", seen)
}

// rawID is an id the engine draws, as the golden generator finds one.
var rawID = regexp.MustCompile(`\b[rs]_[0-9A-HJKMNP-TV-Z]{12}\b`)

// idNumbers numbers ids as the golden generator does: r_<n> and s_<n>,
// counted per prefix in the order each id first appears.
type idNumbers struct {
	n    map[string]string
	next map[byte]int
}

func newIDNumbers() *idNumbers {
	return &idNumbers{n: map[string]string{}, next: map[byte]int{}}
}

// normalise replaces each id in text by its number, numbering new ones.
func (m *idNumbers) normalise(text string) string {
	return rawID.ReplaceAllStringFunc(text, func(raw string) string {
		if _, ok := m.n[raw]; !ok {
			m.next[raw[0]]++
			m.n[raw] = raw[:2] + strconv.Itoa(m.next[raw[0]])
		}
		return m.n[raw]
	})
}

// storeCaller runs a store golden's calls on one store: dsn replaces the
// recorded <store>, extra is appended to each call's arguments (a schema
// and an owner, which the recorded calls leave to their defaults), and run
// runs the call.
type storeCaller struct {
	dsn   string
	extra []string
	run   func(t *testing.T, argv []string) goldenCall
}

// memCaller runs the calls on fx's memstore through Options.OpenStore.
func memCaller(fx storeFixture) storeCaller {
	op := &opener{st: fx.st}
	return storeCaller{dsn: memDSN, run: func(t *testing.T, argv []string) goldenCall {
		t.Helper()
		return runCLI(t, argv, op.options())
	}}
}

// replayStore replays the calls of files, in order, on fx's store through
// Options.OpenStore, and compares stdout, stderr and the exit code; it
// returns how many calls it compared. Each expected difference it meets is
// recorded in seen.
func replayStore(t *testing.T, fx storeFixture, seen map[string]bool, files ...string) int {
	t.Helper()
	return replayStoreWith(t, fx, memCaller(fx), seen, files...)
}

// replayStoreWith is replayStore through c. The recorded argv names the
// store <store> and the runs by number: each call is rebuilt with c's
// connection string and the engine's own ids. Ids are numbered in the
// generator's scan order, one numbering for all of files: each call's argv,
// then its stdout, then its stderr. The gated run comes first in both stores
// (in the first runs listing, or in the first status call's argv), which the
// numbering must confirm.
func replayStoreWith(t *testing.T, fx storeFixture, c storeCaller, seen map[string]bool, files ...string) int {
	t.Helper()
	ids := newIDNumbers()
	byNumber := map[string]string{"r_1": fx.gated, "r_2": fx.done}
	n := 0
	for _, file := range files {
		for _, want := range readGolden(t, file) {
			if _, ok := differenceFor(file, want.Argv); ok {
				seen[file+"\x00"+strings.Join(want.Argv, "\x00")] = true
			}
			argv := make([]string, len(want.Argv), len(want.Argv)+len(c.extra))
			for i, a := range want.Argv {
				switch raw, isID := byNumber[a]; {
				case a == "<store>":
					argv[i] = c.dsn
				case isID:
					argv[i] = raw
				default:
					argv[i] = a
				}
			}
			argv = append(argv, c.extra...)
			got := c.run(t, argv)
			for _, a := range argv {
				ids.normalise(a)
			}
			got.Stdout = ids.normalise(got.Stdout)
			got.Stderr = ids.normalise(got.Stderr)
			got.Argv = want.Argv
			compareCall(t, file, want, got)
			n++
		}
	}
	for number, raw := range byNumber {
		if ids.n[raw] != number {
			t.Errorf("%q: run %s was numbered %q, want %s", files, raw, ids.n[raw], number)
		}
	}
	return n
}

// TestStoreGoldens: runs and status on the store scenario, played by the
// engine on a memstore, and status on its control-character variant.
func TestStoreGoldens(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	control := makeControlStore(t)
	toRoot(t)
	files := goldenFiles(t, "store", 3)
	if !slices.Equal(files, []string{"store/control-chars.json", "store/runs.json", "store/status.json"}) {
		t.Fatalf("store goldens %q", files)
	}
	seen := map[string]bool{}
	calls := replayStore(t, fx, seen, "store/runs.json", "store/status.json")
	if calls != 7+9 {
		t.Errorf("compared %d calls on the scenario's store, want %d", calls, 7+9)
	}
	if calls := replayStore(t, control, seen, "store/control-chars.json"); calls != 4 {
		t.Errorf("compared %d calls on the control-character store, want 4", calls)
	}
	checkDifferencesSeen(t, "store/", seen)
}

// The rules above, each shown to let Go's own words through and to keep
// every other byte.
func TestGoldenRules(t *testing.T) {
	for _, c := range []struct {
		name, want, got string
		same            bool
	}{
		{"exact", "a\nb\n", "a\nb\n", true},
		{"one byte", "a\nb\n", "a\nc\n", false},
		{"read error", "x: error load ENOENT: no such file or directory, open 'x'\n", "x: error load open x: no such file or directory\n", true},
		{"read error, other file", "x: error load ENOENT: no such file, open 'x'\n", "y: error load open y: no such file\n", false},
		{"read error, empty", "x: error load ENOENT: no such file, open 'x'\n", "x: error load \n", false},
		{"load problem", "x: error load stage a: unknown type\n", "x: error load stage a: unknown\n", false},
		{"yaml", "f: error schema yaml: Map keys must be unique at line 5, column 1:\n\nstart: a\nstart: b\n^\n\ncheck: 1 errors, 0 warnings\n",
			"f: error schema yaml: map keys must be unique\ncheck: 1 errors, 0 warnings\n", true},
		{"yaml, the summary still compared", "f: error schema yaml: Map keys at line 5, column 1:\n\nstart: a\n^\n\ncheck: 1 errors, 0 warnings\n",
			"f: error schema yaml: map keys\ncheck: 2 errors, 0 warnings\n", false},
		{"yaml, one line", "f: error schema yaml: bad\ng: info policy x\n", "f: error schema yaml: worse\ng: info policy x\n", true},
		{"yaml, not a file name", "f.yaml: error graph [a] no end\n", "f.yaml: error graph [a] no exit\n", false},
		{"pattern", "f: error schema /p: invalid pattern: Invalid regular expression: /(/: Unterminated group\n",
			"f: error schema /p: invalid pattern: error parsing regexp: missing closing )\n", true},
		{"pattern, the path still compared", "f: error schema /p: invalid pattern: V8\n", "f: error schema /q: invalid pattern: Go\n", false},
		{"parse error", "Option '--current' argument is ambiguous.\nDid you forget?\nTo specify use '--current=-XYZ'.\nusage: sekaisen render <file>\n",
			"option --current needs a value; to give one that starts with a dash, write --current=-x\nusage: sekaisen render <file>\n", true},
		{"parse error, unknown option", "Unknown option '--nope'. To specify …\nusage: u\n", "unknown option --nope\nusage: u\n", true},
		{"parse error, Node's text", "Unknown option '--nope'. To specify …\nusage: u\n", "Unknown option '--nope'\nusage: u\n", false},
		{"parse error, a missing value", "Option '--current <value>' argument missing\nusage: u\n", "option --current needs a value\nusage: u\n", true},
		{"parse error, a missing value said as unknown", "Option '--current <value>' argument missing\nusage: u\n", "unknown option --current\nusage: u\n", false},
		{"parse error, a missing value said as no value", "Option '--current <value>' argument missing\nusage: u\n", "option --current takes no value\nusage: u\n", false},
		{"parse error, no value taken", "Option '--json' does not take an argument\nusage: u\n", "option --json takes no value\nusage: u\n", true},
		{"parse error, no value taken said as missing", "Option '--json' does not take an argument\nusage: u\n", "option --json needs a value\nusage: u\n", false},
		{"parse error, ambiguous", "Option '--script' argument is ambiguous.\nDid you forget?\nusage: u\n", "option --script needs a value; to give one that starts with a dash, write --script=-x\nusage: u\n", true},
		{"parse error, ambiguous said as plain missing", "Option '--script' argument is ambiguous.\nusage: u\n", "option --script needs a value\nusage: u\n", false},
		{"parse error, another option", "Option '--script' argument missing\nusage: u\n", "option --current needs a value\nusage: u\n", false},
		{"parse error, another unknown option", "Unknown option '--nope'. To specify …\nusage: u\n", "unknown option --other\nusage: u\n", false},
		{"parse error, two lines", "Unknown option '--nope'.\nusage: u\n", "unknown option --nope\nmore\nusage: u\n", false},
		{"parse error, the usage still compared", "Unknown option '--nope'.\nusage: u\n", "unknown option --nope\nusage: v\n", false},
		{"value error", "--max-depth takes a whole number\nusage: u\n", "unknown option --max-depth\nusage: u\n", false},
		{"store usage", "x\n" + referenceStoreUsage + "y\n", "x\n" + goStoreUsage + "y\n", true},
		{"store usage, the reference's", "x\n" + referenceStoreUsage + "y\n", "x\n" + referenceStoreUsage + "y\n", false},
		{"help line", "x\n" + referenceHelpLine, "x\n" + goHelpLines, true},
		{"help line, the reference's", "x\n" + referenceHelpLine, "x\n" + referenceHelpLine, false},
		{"help line, another version line", "x\n" + referenceHelpLine, "x\n" + referenceHelpLine + "  --version                  show it\n", false},
	} {
		if got := sameText(c.want, c.got); got != c.same {
			t.Errorf("%s: sameText = %v", c.name, got)
		}
	}
}

func TestGoldenCheckJSONRule(t *testing.T) {
	row := func(check string, keys ...string) string {
		values := map[string]string{"file": "f", "check": check, "severity": "error", "stage": "a", "message": "m → n", "extra": "e"}
		var b strings.Builder
		b.WriteString("  {\n")
		for i, k := range keys {
			b.WriteString(`    "` + k + `": "` + values[k] + `"`)
			if i < len(keys)-1 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		b.WriteString("  }")
		return b.String()
	}
	array := func(rows ...string) string { return "[\n" + strings.Join(rows, ",\n") + "\n]\n" }
	reference := array(row("references", "file", "check", "severity", "message", "stage"))
	finding := array(row("references", "file", "check", "severity", "stage", "message"))
	same := func(want, got string) bool { return sameCheckJSON(want, got) == nil }
	if !same(reference, finding) {
		t.Error("the reference's key order is not read as diag.Finding's")
	}
	if same(reference, reference) {
		t.Error("Go's rows in the reference's order pass")
	}
	if same(finding, strings.Replace(finding, "m → n", "m → o", 1)) {
		t.Error("a message is not compared")
	}
	if same(finding, strings.Replace(finding, "\n  }", "}", 1)) {
		t.Error("the bytes are not compared")
	}
	if same(finding, strings.Replace(finding, "→", `\u2192`, 1)) {
		t.Error("an escape JSON.stringify does not write passes")
	}
	// The recorded text must be what the encoder writes, or the encoder
	// would stand in for the reference's bytes.
	escaped := strings.Replace(finding, "→", `\u2192`, 1)
	if same(escaped, escaped) || same(escaped, finding) {
		t.Error("a recorded text the encoder does not write back is accepted")
	}
	for _, other := range []string{"[]\n", "{}", "[1]", "nope"} {
		if same(finding, other) {
			t.Errorf("%q passes", other)
		}
		if same(other, finding) {
			t.Errorf("a recorded %q passes", other)
		}
	}
	// Only references rows may have the message before the stage.
	graph := array(row("graph", "file", "check", "severity", "message", "stage"))
	if err := sameCheckJSON(graph, array(row("graph", "file", "check", "severity", "stage", "message"))); err == nil || !strings.Contains(err.Error(), "another key order") {
		t.Errorf("a graph row in another order: %v", err)
	}
	// A key diag.Finding does not have is never dropped.
	extra := array(row("references", "file", "check", "severity", "stage", "message", "extra"))
	if err := sameCheckJSON(extra, finding); err == nil || !strings.Contains(err.Error(), "a key outside") {
		t.Errorf("an extra key: %v", err)
	}
	load := `[
  {
    "file": "x",
    "check": "load",
    "severity": "error",
    "message": "ENOENT: no such file or directory, open 'x'"
  }
]
`
	if !same(load, strings.Replace(load, "ENOENT: no such file or directory, open 'x'", "open x: no such file or directory", 1)) {
		t.Error("Go's read error is refused")
	}
	if same(load, strings.Replace(load, `"file": "x"`, `"file": "y"`, 1)) {
		t.Error("the file of a read error is not compared")
	}
}

// sameCall reports whether two calls hold the same arguments, code and text.
func sameCall(a, b goldenCall) bool {
	return slices.Equal(a.Argv, b.Argv) && a.Code == b.Code && a.Stdout == b.Stdout && a.Stderr == b.Stderr
}

// TestFixturePrefixMapping: over every CLI golden, the new fixture prefix is
// in no recorded byte, a mapped call keeps the recorded prefix in none of its
// arguments, stdout and stderr, mapping a call there and back gives the
// recorded call exactly, the calls change in exactly the 27 files that hold
// the recorded prefix, and readGolden returns the mapped calls.
func TestFixturePrefixMapping(t *testing.T) {
	toRoot(t)
	files, changed := 0, 0
	err := filepath.WalkDir(goldenRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") {
			return err
		}
		files++
		raw, err := os.ReadFile(path) //nolint:gosec // a golden file of this repository
		if err != nil {
			return err
		}
		if bytes.Contains(raw, []byte(fixtureDefs)) {
			t.Errorf("%s holds the new prefix %q", path, fixtureDefs)
		}
		var recorded []goldenCall
		if err := json.Unmarshal(raw, &recorded); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		rel, err := filepath.Rel(goldenRoot, path)
		if err != nil {
			return err
		}
		read := readGolden(t, filepath.ToSlash(rel))
		if len(read) != len(recorded) {
			t.Fatalf("%s: readGolden returned %d calls, want %d", path, len(read), len(recorded))
		}
		differs := false
		for i, c := range recorded {
			mapped := mapFixtures(c, recordedFixtureDefs, fixtureDefs)
			for _, text := range append([]string{mapped.Stdout, mapped.Stderr}, mapped.Argv...) {
				if strings.Contains(text, recordedFixtureDefs) {
					t.Errorf("%s call %d: the recorded prefix is left in %q", path, i, text)
				}
			}
			if !sameCall(read[i], mapped) {
				t.Errorf("%s call %d: readGolden does not map the prefix", path, i)
			}
			if back := mapFixtures(mapped, fixtureDefs, recordedFixtureDefs); !sameCall(back, c) {
				t.Errorf("%s call %d: mapped back, %+v, want %+v", path, i, back, c)
			}
			if !sameCall(mapped, c) {
				differs = true
			}
		}
		if holds := bytes.Contains(raw, []byte(recordedFixtureDefs)); differs != holds {
			t.Errorf("%s: mapping changes it %v, holds the recorded prefix %v", path, differs, holds)
		}
		if differs {
			changed++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files == 0 || changed != 27 {
		t.Errorf("mapping changed %d of %d golden files, want 27", changed, files)
	}
}
