package checks

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
)

func goldenSource(t *testing.T, source, name string) string {
	t.Helper()
	switch source {
	case "conformance":
		return filepath.Join("..", "conformance", "cases", name, "pipeline.yaml")
	case "fixtures":
		return filepath.Join("..", "testdata", "fixtures", "defs", name, "pipeline.yaml")
	case "negative":
		return filepath.Join("..", "testdata", "ts-golden-src", name, "pipeline.yaml")
	}
	t.Fatalf("unknown golden source %q", source)
	return ""
}

// fullRegistry knows every check, action and poll fact the definition names.
func fullRegistry(t *testing.T, d *format.Definition) *host.Registry {
	t.Helper()
	reg := host.NewRegistry()
	for _, stage := range d.Stages.All() {
		var err error
		switch s := stage.(type) {
		case *format.CheckStage:
			err = reg.RegisterCheck(s.Check, func(context.Context, host.StageCtx) (string, error) { return "", nil })
		case *format.ActionStage:
			err = reg.RegisterAction(s.Action, func(context.Context, host.StageCtx, string) error { return nil })
		case *format.GateStage:
			if s.Poll != nil {
				err = reg.RegisterFact(s.Poll.Fact, func(context.Context, host.StageCtx) (bool, error) { return false, nil })
			}
		}
		// Two stages may name the same function; the reference registry
		// simply sets it again.
		if err != nil && !errors.Is(err, host.ErrDuplicate) {
			t.Fatal(err)
		}
	}
	return reg
}

// sameMessage compares a message with the recorded one; a load problem that
// quotes the YAML parser or the regular expression engine is compared up to
// that quote. Only schema findings carry such problems.
func sameMessage(check, got, want string) bool {
	if check != "schema" {
		return got == want
	}
	const parser = "yaml: "
	if strings.HasPrefix(want, parser) {
		return strings.HasPrefix(got, parser)
	}
	const engine = "invalid pattern: "
	if i := strings.Index(want, engine); i >= 0 {
		return strings.HasPrefix(got, want[:i+len(engine)])
	}
	return got == want
}

// except is fs without the findings of one check.
func except(fs []diag.Finding, check string) []diag.Finding {
	out := []diag.Finding{}
	for _, f := range fs {
		if f.Check != check {
			out = append(out, f)
		}
	}
	return out
}

// TestFindingsGoldens runs the checks over every golden pipeline, with each
// registry, capability and severity setting the goldens record, and
// compares every finding, finding by finding and in order. The reference's
// harness always reports which provider ran a turn, so the capabilities do.
func TestFindingsGoldens(t *testing.T) {
	caps := &adapter.Capabilities{TurnCap: 30 * time.Minute, MaxConcurrent: 4, CanAbort: true, ReportsRuntime: true}
	small := &adapter.Capabilities{TurnCap: time.Minute, MaxConcurrent: 4, CanAbort: true, ReportsRuntime: true}
	compared, skipped, excluded := 0, 0, 0
	for _, source := range []string{"conformance", "fixtures", "negative"} {
		dirs, err := os.ReadDir(filepath.Join("..", "testdata", "ts-golden", source))
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range dirs {
			name := d.Name()
			t.Run(source+"/"+name, func(t *testing.T) {
				file := goldenSource(t, source, name)
				if name == "briefs-escape" {
					// The golden needs the symbolic link stored in git.
					if err := os.Symlink("target", filepath.Join(t.TempDir(), "link")); err != nil {
						skipped++
						t.Skipf("the platform cannot make symbolic links: %v", err)
					}
				}
				l, err := format.Load(file)
				if err != nil {
					t.Fatal(err)
				}
				variants := map[string]Options{
					"findings.json":                   {Registry: fullRegistry(t, l.Def), Capabilities: caps},
					"findings-nocaps.json":            {Registry: fullRegistry(t, l.Def)},
					"findings-smallcap.json":          {Registry: fullRegistry(t, l.Def), Capabilities: small},
					"findings-unregistered.json":      {Registry: host.NewRegistry(), Capabilities: caps},
					"findings-unregistered-warn.json": {Registry: host.NewRegistry(), Capabilities: caps, UnregisteredAs: diag.Warning},
				}
				for _, file := range []string{"findings.json", "findings-nocaps.json", "findings-smallcap.json", "findings-unregistered.json", "findings-unregistered-warn.json"} {
					raw, err := os.ReadFile(filepath.Join("..", "testdata", "ts-golden", source, name, file)) //nolint:gosec // a golden folder of this repository
					if err != nil {
						t.Fatal(err)
					}
					var want []diag.Finding
					if err := json.Unmarshal(raw, &want); err != nil {
						t.Fatal(err)
					}
					fs, err := Run(context.Background(), l, variants[file])
					if err != nil {
						t.Fatal(err)
					}
					got := fs
					if name == "duration-overflow" {
						// A deliberate difference: the reference loads the
						// 400-digit turn cap as Infinity and reports "turn cap
						// Infinitys" from the timing check; Go cannot hold the
						// duration and reports the reference's unparseable-
						// duration problem as a schema error instead. Only the
						// rows both have are compared here;
						// TestDurationOverflowFindings pins Go's whole list.
						got, want = except(got, "schema"), except(want, "timing")
					}
					same := len(got) == len(want)
					for i := 0; same && i < len(got); i++ {
						g, w := got[i], want[i]
						same = g.Check == w.Check && g.Severity == w.Severity && g.Stage == w.Stage && sameMessage(w.Check, g.Message, w.Message)
					}
					if !same {
						t.Errorf("%s:\ngot%s\nwant%s", file, show(got), show(want))
					}
				}
				if name == "duration-overflow" {
					excluded++
				} else {
					compared++
				}
			})
		}
	}
	if !t.Failed() && (compared+skipped+excluded != 33 || excluded != 1) {
		t.Errorf("compared %d goldens, skipped %d and compared %d in part, want 33 with 1 in part", compared, skipped, excluded)
	}
}

// The duration-overflow golden: Go cannot hold the 400-digit turn cap, so
// the definition gets the reference's unparseable-duration problem as a
// schema error, keeps its stages for the other checks, and has no turn cap
// for the timing check to compare.
func TestDurationOverflowFindings(t *testing.T) {
	l, err := format.Load(filepath.Join("..", "testdata", "ts-golden-src", "duration-overflow", "pipeline.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	caps := &adapter.Capabilities{TurnCap: 30 * time.Minute, ReportsRuntime: true}
	fs, err := Run(context.Background(), l, Options{Registry: fullRegistry(t, l.Def), Capabilities: caps})
	if err != nil {
		t.Fatal(err)
	}
	wantEqual(t, fs,
		diag.Finding{Check: "schema", Severity: diag.Error, Message: `invalid duration: "` + strings.Repeat("9", 400) + `s"`},
		diag.Finding{Check: "policy", Severity: diag.Info, Message: "providers: fleet"},
	)
	if l.Def.Stages.Len() == 0 {
		t.Fatal("the stages are gone")
	}
}
