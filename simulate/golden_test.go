package simulate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/store"
)

const goldenDir = "../testdata/ts-golden"

// goldenSim is one recorded simulation: its pipeline and script.
type goldenSim struct{ id, pipeline, script string }

func goldenSims(t *testing.T) []goldenSim {
	t.Helper()
	var sims []goldenSim
	cases, err := os.ReadDir(filepath.Join(goldenDir, "simulate", "conformance"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		dir := filepath.Join("..", "conformance", "cases", c.Name())
		sims = append(sims, goldenSim{"conformance/" + c.Name(), filepath.Join(dir, "pipeline.yaml"), filepath.Join(dir, "script.yaml")})
	}
	fixtures, err := os.ReadDir(filepath.Join(goldenDir, "simulate", "fixtures"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fixtures {
		scripts, err := os.ReadDir(filepath.Join(goldenDir, "simulate", "fixtures", f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join("..", "testdata", "fixtures", "defs", f.Name())
		for _, s := range scripts {
			sims = append(sims, goldenSim{"fixtures/" + f.Name() + "/" + s.Name(), filepath.Join(dir, "pipeline.yaml"),
				filepath.Join(dir, "scripts", s.Name()+".yaml")})
		}
	}
	if len(sims) != 11 {
		t.Fatalf("%d recorded simulations, want 11", len(sims))
	}
	return sims
}

func loadScript(t *testing.T, pipeline, script string) (*format.Loaded, *Script) {
	t.Helper()
	l, err := format.Load(pipeline)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Problems) > 0 {
		t.Fatalf("%s: %q", pipeline, l.Problems)
	}
	data, err := os.ReadFile(script) //nolint:gosec // a script of this repository
	if err != nil {
		t.Fatal(err)
	}
	s, err := ParseScript(data, l.Def)
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	return l, s
}

// indented is v as JSON.stringify(v, null, 2) writes it, with a final
// newline.
func indented(t *testing.T, v any) []byte {
	t.Helper()
	b, err := format.EncodeJSON(v)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, b, "", "  "); err != nil {
		t.Fatal(err)
	}
	out.WriteByte('\n')
	return out.Bytes()
}

func sameGolden(t *testing.T, file string, got []byte) {
	t.Helper()
	want, err := os.ReadFile(file) //nolint:gosec // a golden file of this repository
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs\ngot:\n%s\nwant:\n%s", file, got, want)
	}
}

// rawID is a run or stage-run id as an engine draws it.
var rawID = regexp.MustCompile(`\b[rs]_[0-9A-HJKMNP-TV-Z]{12}\b`)

// idNormaliser replaces each id with r_<n> or s_<n>, numbered per prefix
// in the order the ids are first met.
func idNormaliser() func(string) string {
	ids := map[string]string{}
	next := map[byte]int{}
	return func(text string) string {
		return rawID.ReplaceAllStringFunc(text, func(raw string) string {
			if _, ok := ids[raw]; !ok {
				next[raw[0]]++
				ids[raw] = raw[:1] + "_" + itoa(next[raw[0]])
			}
			return ids[raw]
		})
	}
}

// normalised is o with every string value passed through norm, key order
// kept.
func normalised(o *format.Object, norm func(string) string) *format.Object {
	out := format.NewObject()
	for k, v := range o.All() {
		if s, ok := v.(string); ok {
			v = norm(s)
		}
		out.Set(k, v)
	}
	return out
}

// maskToken replaces the message's one completion token with <token>.
func maskToken(t *testing.T, message string) string {
	t.Helper()
	prefix, suffix, _ := strings.Cut(tokenLineOf(t), "{token}")
	var found []string
	for line := range strings.SplitSeq(message, "\n") {
		if strings.HasPrefix(line, prefix) && strings.HasSuffix(line, suffix) {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d token lines in %q", len(found), message)
	}
	token := found[0][len(prefix) : len(found[0])-len(suffix)]
	return strings.ReplaceAll(message, token, "<token>")
}

func tokenLineOf(t *testing.T) string {
	t.Helper()
	for line := range strings.SplitSeq(brief.Footer, "\n") {
		if strings.Contains(line, "{token}") {
			return line
		}
	}
	t.Fatal("the footer has no token line")
	return ""
}

func nullable64(s string) any { return nullable(s) }

// recorded is the store's transitions and the harness's turns, as the
// golden records them.
func recorded(t *testing.T, sim *simulation) (transitions, messages []any) {
	t.Helper()
	ctx := context.Background()
	var run store.Run
	var ts []store.Transition
	if err := sim.store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		if run, _, err = tx.Run(ctx, sim.runID); err != nil {
			return err
		}
		ts, err = tx.Transitions(ctx, sim.runID, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	norm := idNormaliser()
	for _, tr := range ts {
		o := format.NewObject()
		o.Set("id", tr.ID)
		o.Set("runId", tr.RunID)
		o.Set("stageRunId", nullable64(tr.StageRunID))
		o.Set("fromState", nullable64(tr.From))
		o.Set("toState", tr.To)
		o.Set("event", tr.Event)
		o.Set("outcome", nullable64(tr.Outcome))
		o.Set("actor", tr.Actor)
		o.Set("at", tr.At.Sub(run.CreatedAt).Milliseconds())
		transitions = append(transitions, normalised(o, norm))
	}
	for _, c := range sim.harness.Calls() {
		o := format.NewObject()
		o.Set("agent", c.Agent)
		o.Set("sessionKey", c.SessionKey)
		o.Set("message", maskToken(t, c.Message))
		o.Set("capMs", c.Cap.Milliseconds())
		o.Set("idempotencyKey", c.IdempotencyKey)
		messages = append(messages, normalised(o, norm))
	}
	return transitions, messages
}

func TestGoldenSimulations(t *testing.T) {
	for _, g := range goldenSims(t) {
		t.Run(g.id, func(t *testing.T) {
			t.Parallel()
			l, s := loadScript(t, g.pipeline, g.script)
			r, sim, err := simulate(context.Background(), l, s, Options{})
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(goldenDir, "simulate", g.id)
			out, err := r.JSON()
			if err != nil {
				t.Fatal(err)
			}
			var result bytes.Buffer
			if err := json.Indent(&result, out, "", "  "); err != nil {
				t.Fatal(err)
			}
			result.WriteByte('\n')
			sameGolden(t, filepath.Join(dir, "result.json"), result.Bytes())
			transitions, messages := recorded(t, sim)
			sameGolden(t, filepath.Join(dir, "transitions.json"), indented(t, append([]any{}, transitions...)))
			sameGolden(t, filepath.Join(dir, "messages.json"), indented(t, append([]any{}, messages...)))

			again, err := Simulate(context.Background(), l, s, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(again, r) {
				t.Errorf("a second run differs:\n%+v\n%+v", again, r)
			}
		})
	}
}

func TestGoldenScriptProblems(t *testing.T) {
	l, err := format.Load("../testdata/fixtures/defs/fix-loop/pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(goldenDir, "script-problems", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 15 {
		t.Fatalf("%d recorded broken scripts, want 15", len(files))
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		t.Run(name, func(t *testing.T) {
			var want []string
			data, err := os.ReadFile(file) //nolint:gosec // a golden file of this repository
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &want); err != nil {
				t.Fatal(err)
			}
			src, err := os.ReadFile(filepath.Join("..", "testdata", "ts-golden-src", "scripts", name+".yaml")) //nolint:gosec // a script of this repository
			if err != nil {
				t.Fatal(err)
			}
			_, err = ParseScript(src, l.Def)
			var se *ScriptError
			if !asScriptError(err, &se) {
				t.Fatalf("err = %v, want a *ScriptError", err)
			}
			if len(se.Problems) != len(want) {
				t.Fatalf("problems:\n%s\nwant:\n%s", strings.Join(se.Problems, "\n"), strings.Join(want, "\n"))
			}
			for i, w := range want {
				got := se.Problems[i]
				// A problem quoting the YAML parser is compared up to the quote.
				if strings.HasPrefix(w, "yaml: ") {
					if !strings.HasPrefix(got, "yaml: ") {
						t.Errorf("problem %d = %q, want the prefix yaml: ", i, got)
					}
					continue
				}
				if got != w {
					t.Errorf("problem %d = %q\nwant %q", i, got, w)
				}
			}
		})
	}
}

func asScriptError(err error, target **ScriptError) bool { return errors.As(err, target) }
