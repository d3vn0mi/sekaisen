package simulate

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
)

// exploreCall is one recorded `sekaisen simulate --explore` call.
type exploreCall struct {
	Argv   []string `json:"argv"`
	Code   int      `json:"code"`
	Stdout string   `json:"stdout"`
	Stderr string   `json:"stderr"`
}

// The pipeline fixtures sat under recordedFixtureDefs when the CLI goldens
// were recorded and sit under fixtureDefs now: the same pair as
// recordedFixtureDefs and fixtureDefs in cli/golden_test.go.
const (
	recordedFixtureDefs = "test/fixtures/defs/"
	fixtureDefs         = "testdata/fixtures/defs/"
)

// exploreArgs reads a recorded explore call's file and limits, at the
// command's defaults where the call gives none, and whether it asked for
// JSON. A file under the recorded fixture prefix is opened where the
// fixtures sit now.
func exploreArgs(t *testing.T, argv []string) (string, ExploreOptions, bool) {
	t.Helper()
	if len(argv) < 3 || argv[0] != "simulate" || argv[2] != "--explore" {
		t.Fatalf("not an explore call: %q", argv)
	}
	o := ExploreOptions{MaxDepth: 40, MaxPaths: 2000, MaxSteps: ExploreMaxSteps}
	asJSON := false
	for i := 3; i < len(argv); i++ {
		if argv[i] == "--json" {
			asJSON = true
			continue
		}
		if i+1 >= len(argv) {
			t.Fatalf("%q: %s has no value", argv, argv[i])
		}
		n, err := strconv.Atoi(argv[i+1])
		if err != nil {
			t.Fatal(err)
		}
		switch argv[i] {
		case "--max-depth":
			o.MaxDepth = n
		case "--max-paths":
			o.MaxPaths = n
		case "--max-steps":
			o.MaxSteps = n
		default:
			t.Fatalf("%q: unknown flag %s", argv, argv[i])
		}
		i++
	}
	file := argv[1]
	if rest, ok := strings.CutPrefix(file, recordedFixtureDefs); ok {
		file = fixtureDefs + rest
	}
	return filepath.Join("..", filepath.FromSlash(file)), o, asJSON
}

// exploreJSON is the result as the command prints it with --json.
func exploreJSON(t *testing.T, r *ExploreResult) []byte {
	t.Helper()
	b, err := r.JSON()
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

func loadDefinition(t *testing.T, file string) *format.Loaded {
	t.Helper()
	l, err := format.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Problems) > 0 {
		t.Fatalf("%s: %q", file, l.Problems)
	}
	return l
}

// TestExploreGoldens reproduces every --json call recorded under
// cli/explore: the indented result is the call's stdout, and a search that
// failed fails with the text the command printed after "error explore ".
func TestExploreGoldens(t *testing.T) {
	want := map[string]int{"conformance": 9, "fixtures": 7, "handwritten": 5}
	for source, n := range want {
		files, err := filepath.Glob(filepath.Join(goldenDir, "cli", "explore", source, "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != n {
			t.Fatalf("%d recorded definitions under %s, want %d", len(files), source, n)
		}
		for _, file := range files {
			data, err := os.ReadFile(file) //nolint:gosec // a golden file of this repository
			if err != nil {
				t.Fatal(err)
			}
			var calls []exploreCall
			if err := json.Unmarshal(data, &calls); err != nil {
				t.Fatal(err)
			}
			name := source + "/" + strings.TrimSuffix(filepath.Base(file), ".json")
			jsonCalls := 0
			for _, c := range calls {
				pipeline, o, asJSON := exploreArgs(t, c.Argv)
				if !asJSON {
					continue
				}
				jsonCalls++
				t.Run(name+"/"+strings.Join(c.Argv[3:], " "), func(t *testing.T) {
					t.Parallel()
					l := loadDefinition(t, pipeline)
					r, err := Explore(context.Background(), l, o)
					if c.Stdout == "" {
						prefix := c.Argv[1] + ": error explore "
						msg, ok := strings.CutPrefix(c.Stderr, prefix)
						if !ok || c.Code != 1 {
							t.Fatalf("unexpected recorded call: %+v", c)
						}
						if err == nil || err.Error()+"\n" != msg {
							t.Fatalf("error %v, want %q", err, msg)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if got := exploreJSON(t, r); string(got) != c.Stdout {
						t.Errorf("got:\n%s\nwant:\n%s", got, c.Stdout)
					}
					if code := min(len(r.Problems), 1); code != c.Code {
						t.Errorf("%d problems, recorded exit code %d", len(r.Problems), c.Code)
					}
				})
			}
			if jsonCalls == 0 {
				t.Errorf("%s: no --json call", file)
			}
		}
	}
}

// TestExploreNoPruneGoldens reproduces the unpruned searches of the
// pruning test byte for byte.
func TestExploreNoPruneGoldens(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(goldenDir, "simulate", "explore", "*-noprune.json"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, strings.TrimSuffix(filepath.Base(f), "-noprune.json"))
	}
	if !slices.Equal(slices.Sorted(slices.Values(names)), slices.Sorted(slices.Values(pruneFixtures))) {
		t.Fatalf("recorded unpruned searches %q, want %q", names, pruneFixtures)
	}
	for _, name := range pruneFixtures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := loadDefinition(t, filepath.Join("..", "testdata", "fixtures", "defs", name, "pipeline.yaml"))
			r, err := Explore(context.Background(), l, ExploreOptions{MaxDepth: 3, MaxPaths: 100_000, noPrune: true})
			if err != nil {
				t.Fatal(err)
			}
			sameGolden(t, filepath.Join(goldenDir, "simulate", "explore", name+"-noprune.json"), exploreJSON(t, r))
		})
	}
}
