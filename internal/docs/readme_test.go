package docs

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/checks"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
)

func TestReadmeExamplePassesChecks(t *testing.T) {
	root, _ := repository(t)
	for _, p := range checkReadme(t.Context(), root, "README.md") {
		t.Error(p)
	}
}

// checkReadme loads the first yaml block of doc, a file under root, as a pipeline whose
// briefs all exist, and runs the checks on it with the action demo.notify registered. A load
// problem or a finding above info is a problem, at the block's line.
func checkReadme(ctx context.Context, root, doc string) []problem {
	src, _, err := readDoc(root, doc)
	if err != nil {
		return []problem{{doc, 0, err.Error()}}
	}
	_, blocks := parseMarkdown(src)
	i := slices.IndexFunc(blocks, func(b fencedBlock) bool { return b.info == "yaml" })
	if i < 0 {
		return []problem{{doc, 0, "no yaml block holds the example pipeline"}}
	}
	b := blocks[i]
	at := func(format string, a ...any) problem { return problem{doc, b.line, fmt.Sprintf(format, a...)} }
	brief := func(string) ([]byte, error) { return []byte("Do the work.\n"), nil }
	loaded, err := format.LoadBytes(filepath.Join(root, "pipeline.yaml"), []byte(b.body), brief)
	if err != nil {
		return []problem{at("the example does not load: %v", err)}
	}
	var problems []problem
	for _, p := range loaded.Problems {
		problems = append(problems, at("the example does not load: %s", p))
	}
	reg := host.NewRegistry()
	if err := reg.RegisterAction("demo.notify", func(context.Context, host.StageCtx, string) error { return nil }); err != nil {
		return []problem{at("register demo.notify: %v", err)}
	}
	findings, err := checks.Run(ctx, loaded, checks.Options{Registry: reg})
	if err != nil {
		return append(problems, at("the checks did not run: %v", err))
	}
	for _, f := range findings {
		// The schema findings are the load problems, reported above.
		if f.Severity != diag.Info && f.Check != "schema" {
			problems = append(problems, at("the example has a finding above info: %s %s: %s", f.Severity, f.Check, f.Message))
		}
	}
	return problems
}

// readmePipeline is a pipeline that passes the checks with demo.notify registered, with what
// may replace its notify stage's action.
func readmePipeline(action string) string {
	return "format: 1\nid: demo\nversion: 1\nstart: draft\nstages:\n" +
		"  draft:\n    type: agent\n    agent: drafter\n    session: run\n    brief: briefs/draft.md\n" +
		"    outcomes:\n      drafted: { next: notify }\n" +
		"  notify: { type: action, action: " + action + ", next: done }\n" +
		"  done: { type: end, status: completed }\n  failed: { type: end, status: failed }\n"
}

func TestReadmeFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		readme string
		want   []string
	}{
		"passes": {
			readme: "# Demo\n\n```text\nnot this\n```\n\n```yaml\n" + readmePipeline("demo.notify") + "```\n\n```yaml\nnot: [this\n```\n",
		},
		"no yaml block": {
			readme: "# Demo\n\n```yml\n" + readmePipeline("demo.notify") + "```\n",
			want:   []string{"README.md:0: no yaml block holds the example pipeline"},
		},
		"a load problem": {
			readme: "# Demo\n\n```yaml\n" + strings.Replace(readmePipeline("demo.notify"), "start: draft", "start: [draft", 1) + "```\n",
			want: []string{
				"README.md:3: the example does not load: yaml: line 3: did not find expected ',' or ']'",
			},
		},
		"an unregistered action": {
			readme: "# Demo\n\n```yaml\n" + readmePipeline("demo.other") + "```\n",
			want: []string{
				"README.md:3: the example has a finding above info: error references: action demo.other is not registered by the host",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, _ := writeTree(t, map[string]string{"README.md": tc.readme})
			got := problemStrings(checkReadme(t.Context(), root, "README.md"))
			if !slices.Equal(got, tc.want) {
				t.Errorf("problems:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

func TestReadmeMissing(t *testing.T) {
	got := problemStrings(checkReadme(t.Context(), t.TempDir(), "README.md"))
	if len(got) != 1 || !strings.HasPrefix(got[0], "README.md:0: lstat ") {
		t.Errorf("problems %q, want the README's read error", got)
	}
}
