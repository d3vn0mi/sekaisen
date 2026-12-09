package format

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// goldenSource is the pipeline file a golden folder records.
func goldenSource(t testing.TB, source, name string) string {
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

type golden struct {
	source, name string
	file         string // the pipeline file the golden records
	problems     []string
	hash         string
	definition   []byte
	pipeline     []byte
}

func readGoldens(t testing.TB) []golden {
	t.Helper()
	var out []golden
	for _, source := range []string{"conformance", "fixtures", "negative"} {
		dirs, err := os.ReadDir(filepath.Join("..", "testdata", "ts-golden", source))
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range dirs {
			dir := filepath.Join("..", "testdata", "ts-golden", source, d.Name())
			g := golden{source: source, name: d.Name()}
			p, err := os.ReadFile(filepath.Join(dir, "problems.json")) //nolint:gosec // a golden folder of this repository
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(p, &g.problems); err != nil {
				t.Fatal(err)
			}
			if g.definition, err = os.ReadFile(filepath.Join(dir, "definition.json")); err != nil { //nolint:gosec // a golden folder of this repository
				t.Fatal(err)
			}
			h, err := os.ReadFile(filepath.Join(dir, "hash.txt")) //nolint:gosec // a golden folder of this repository
			if err != nil {
				t.Fatal(err)
			}
			g.hash = strings.TrimSuffix(string(h), "\n")
			g.file = goldenSource(t, source, d.Name())
			if g.pipeline, err = os.ReadFile(g.file); err != nil {
				t.Fatal(err)
			}
			out = append(out, g)
		}
	}
	return out
}

func noCheck(*Schema) error { return nil }

// TestNormalizeGoldens normalises every golden pipeline that passes the
// format schema and compares its definition byte for byte, with the real
// schema check. Brief problems do not change the definition, so those
// goldens are compared too; bad-schemas, whose problems all come from the
// schema check, is compared problem for problem.
func TestNormalizeGoldens(t *testing.T) {
	compared, empty := 0, 0
	for _, g := range readGoldens(t) {
		if g.name == "duration-overflow" {
			// Records a reference bug that is not ported; TestDurationOverflow
			// pins the Go behaviour.
			continue
		}
		t.Run(g.source+"/"+g.name, func(t *testing.T) {
			onlyBriefs := true
			for _, p := range g.problems {
				if !strings.HasPrefix(p, "brief ") {
					onlyBriefs = false
				}
			}
			parsed, err := DecodeYAML(g.pipeline)
			var got *Definition
			switch {
			case onlyBriefs || g.name == "bad-schemas":
				if err != nil {
					t.Fatal(err)
				}
				doc, ext := splitExtensions(parsed.(*Object))
				var problems []string
				got, problems = normalize(doc, ext, checkSchema)
				want := g.problems
				if onlyBriefs {
					want = nil
				}
				if !sameProblems(problems, want) {
					t.Fatalf("problems:\n%s\nwant:\n%s", strings.Join(problems, "\n"), strings.Join(want, "\n"))
				}
				compared++
			case strings.HasPrefix(g.problems[0], "yaml: ") || g.problems[0] == ": must be object":
				got = emptyDefinition(nil)
				empty++
			default:
				if err != nil {
					t.Fatal(err)
				}
				got = emptyDefinition(parsed)
				empty++
			}
			b, err := got.JSON()
			if err != nil {
				t.Fatal(err)
			}
			b = append(b, '\n')
			if !bytes.Equal(b, g.definition) {
				t.Errorf("definition differs\n--- got\n%s\n--- want\n%s", b, g.definition)
			}
		})
	}
	if compared != 27 || empty != 5 {
		t.Errorf("compared %d normalised and %d empty definitions, want 27 and 5", compared, empty)
	}
}

// sameProblems compares problems with golden ones. The text after "yaml: "
// comes from the YAML parser and the text after "invalid pattern: " from the
// regular expression engine, so only what comes before it is compared.
func sameProblems(got, want []string) bool {
	return slices.EqualFunc(got, want, func(g, w string) bool {
		const parser = "yaml: "
		if strings.HasPrefix(w, parser) {
			return strings.HasPrefix(g, parser)
		}
		const engine = "invalid pattern: "
		if i := strings.Index(w, engine); i >= 0 {
			return strings.HasPrefix(g, w[:i+len(engine)])
		}
		return g == w
	})
}

const reviewLoop = "../testdata/fixtures/defs/review-loop/pipeline.yaml"

// loadText decodes and normalises a pipeline given as text, with every
// schema accepted.
func loadText(t *testing.T, text string) (*Definition, []string) {
	t.Helper()
	parsed, err := DecodeYAML([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	doc, ext := splitExtensions(parsed.(*Object))
	return normalize(doc, ext, noCheck)
}

// reviewLoopWith is the review-loop fixture with each old text replaced by
// the new one that follows it.
func reviewLoopWith(t *testing.T, edits ...string) string {
	t.Helper()
	b, err := os.ReadFile(reviewLoop)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for i := 0; i+1 < len(edits); i += 2 {
		if !strings.Contains(text, edits[i]) {
			t.Fatalf("the fixture has no %q", edits[i])
		}
		text = strings.Replace(text, edits[i], edits[i+1], 1)
	}
	return text
}

func mustLoad(t *testing.T, text string) *Definition {
	t.Helper()
	d, problems := loadText(t, text)
	if len(problems) != 0 {
		t.Fatalf("problems: %q", problems)
	}
	return d
}

func stageJSON(t *testing.T, d *Definition, id string) string {
	t.Helper()
	s, ok := d.Stages.Get(id)
	if !ok {
		t.Fatalf("no stage %s", id)
	}
	b, err := s.appendJSON(nil)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func valueJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := appendValue(nil, v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const removeDefaultRetry = "  retry: { max: 1, on: [no_result, lost] }\n"

func TestNormalizeReviewLoop(t *testing.T) {
	d := mustLoad(t, reviewLoopWith(t))
	if got := d.Stages.Keys(); !slices.Equal(got, []string{"draft", "check", "publish", "done", "failed"}) {
		t.Errorf("stage order %v", got)
	}
	draft, _ := d.Stages.Get("draft")
	a, ok := draft.(*AgentStage)
	if !ok {
		t.Fatalf("draft is %T", draft)
	}
	if a.Deadline == nil || *a.Deadline != 30*time.Minute {
		t.Errorf("draft deadline %v, want the default 30m", a.Deadline)
	}
	if a.Session != "run" || a.Turns.Max != 1 || a.Turns.Cap != nil {
		t.Errorf("draft session %q, turns %+v", a.Session, a.Turns)
	}
	want := map[string]string{
		"draft": `{"type":"agent","agent":"drafter","session":"run","brief":"briefs/draft.md","turns":{"max":1},` +
			`"retry":{"max":1,"on":["no_result","lost"]},"outcomes":{` +
			`"drafted":{"next":"check","fields":{"type":"object","properties":{"pr_url":{"type":"string"},"summary":{"type":"string"}},"required":["pr_url"],"additionalProperties":false}},` +
			`"blocked":{"next":"failed","fields":{"type":"object","properties":{"reason":{"type":"string"}},"required":["reason"],"additionalProperties":false}}},` +
			`"deadline":1800000}`,
		"check": `{"type":"agent","agent":"checker","session":"run","brief":"briefs/check.md","turns":{"max":2,"capMs":600000},` +
			`"retry":{"max":1,"on":["no_result","lost"]},"outcomes":{"pass":{"next":"publish"},` +
			`"fail":{"next":[{"if":"count(check.fail) < 3","to":"draft"},{"to":"failed"}],"fields":{"type":"object","properties":{"findings":{"type":"string"}},"required":["findings"],"additionalProperties":false}}},` +
			`"deadline":900000}`,
		"publish": `{"type":"gate","timeout":86400000,"onTimeout":{"remind":86400000},` +
			`"outcomes":{"approve":{"next":"done"},"reject":{"next":"failed"}},"who":"operator","prompt":"Publish the draft for {{inputs.topic}}?"}`,
	}
	for id, w := range want {
		if got := stageJSON(t, d, id); got != w {
			t.Errorf("stage %s\n got %s\nwant %s", id, got, w)
		}
	}
	if d.Providers.Policy != PolicyFleet {
		t.Errorf("providers %+v", d.Providers)
	}
	if d.Defaults == nil || d.Defaults.Deadline == nil || *d.Defaults.Deadline != 30*time.Minute {
		t.Errorf("defaults %+v", d.Defaults)
	}
}

func TestNormalizeExtensions(t *testing.T) {
	d := mustLoad(t, reviewLoopWith(t)+"x-owner: demo\nx-meta: { a: 1 }\n")
	if got := valueJSON(t, d.Extensions); got != `{"x-owner":"demo","x-meta":{"a":1}}` {
		t.Errorf("extensions %s", got)
	}
	if d.Extensions.Len() != 2 {
		t.Errorf("%d extensions", d.Extensions.Len())
	}
}

func TestNormalizeRetry(t *testing.T) {
	retry := func(d *Definition, id string) string {
		s, _ := d.Stages.Get(id)
		var r RetryPolicy
		switch s := s.(type) {
		case *AgentStage:
			r = s.Retry
		case *ActionStage:
			r = s.Retry
		default:
			t.Fatalf("stage %s is %T", id, s)
		}
		return fmt.Sprintf("%d %v", r.Max, r.On)
	}
	notify := "  notify: { type: action, action: demo.notify, next: done%s }\n  done: { type: end, status: completed }"
	const done = "  done: { type: end, status: completed }"

	t.Run("without any retry an agent retries a lost turn once", func(t *testing.T) {
		d := mustLoad(t, reviewLoopWith(t, removeDefaultRetry, ""))
		if got := retry(d, "draft"); got != "1 [lost]" {
			t.Errorf("draft retry %s", got)
		}
	})
	t.Run("a stage retry without on takes the type's on", func(t *testing.T) {
		d := mustLoad(t, reviewLoopWith(t,
			removeDefaultRetry, "",
			"    session: run\n    brief: briefs/draft.md\n", "    session: run\n    brief: briefs/draft.md\n    retry: { max: 2 }\n",
			done, fmt.Sprintf(notify, ", retry: { max: 2 }")))
		if got := retry(d, "draft"); got != "2 [lost]" {
			t.Errorf("draft retry %s", got)
		}
		if got := retry(d, "notify"); got != "2 [turn_error timeout]" {
			t.Errorf("notify retry %s", got)
		}
	})
	t.Run("a default retry without on is filled per stage type", func(t *testing.T) {
		d := mustLoad(t, reviewLoopWith(t,
			removeDefaultRetry, "  retry: { max: 3 }\n",
			done, fmt.Sprintf(notify, "")))
		if got := retry(d, "draft"); got != "3 [lost]" {
			t.Errorf("draft retry %s", got)
		}
		if got := retry(d, "notify"); got != "3 [turn_error timeout]" {
			t.Errorf("notify retry %s", got)
		}
		if r := d.Defaults.Retry; r == nil || r.Max != 3 || r.On != nil {
			t.Errorf("defaults retry %+v, want max 3 and no on", r)
		}
		b, err := d.JSON()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "\"retry\": {\n      \"max\": 3\n    }") {
			t.Errorf("defaults retry written with on:\n%s", b)
		}
	})
	t.Run("action and wait stages get the non-agent default", func(t *testing.T) {
		d := mustLoad(t, reviewLoopWith(t,
			removeDefaultRetry, "",
			done, "  notify: { type: action, action: demo.notify, next: done }\n  pause: { type: wait, for: 90s, next: done }\n"+done))
		if got := stageJSON(t, d, "notify"); got != `{"type":"action","action":"demo.notify","next":"done","retry":{"max":0,"on":[]}}` {
			t.Errorf("notify %s", got)
		}
		if got := stageJSON(t, d, "pause"); got != `{"type":"wait","next":"done","for":90000}` {
			t.Errorf("pause %s", got)
		}
	})
	t.Run("retry lists are not shared", func(t *testing.T) {
		d := mustLoad(t, reviewLoopWith(t))
		draft, _ := d.Stages.Get("draft")
		check, _ := d.Stages.Get("check")
		draft.(*AgentStage).Retry.On[0] = RetryTimeout
		if got := retry(d, "check"); got != "1 [no_result lost]" {
			t.Errorf("check retry %s after changing draft's", got)
		}
		if got := d.Defaults.Retry.On; !slices.Equal(got, []RetryEnding{RetryNoResult, RetryLost}) {
			t.Errorf("defaults retry on %v after changing draft's", got)
		}
		_ = check
	})
}

func TestNormalizeRenamedKeys(t *testing.T) {
	d := mustLoad(t, reviewLoopWith(t,
		"    on_timeout: { remind: 24h }", "    on_timeout: { next: failed }",
		"start: draft", "start: draft\non_cancel: failed"))
	if d.OnCancel == nil || *d.OnCancel != "failed" {
		t.Errorf("onCancel %v", d.OnCancel)
	}
	if got := stageJSON(t, d, "publish"); !strings.Contains(got, `"onTimeout":{"next":"failed"}`) {
		t.Errorf("publish %s", got)
	}
}

func TestNormalizeFields(t *testing.T) {
	blocked := func(t *testing.T, fields string) (string, []string) {
		t.Helper()
		d, problems := loadText(t, reviewLoopWith(t, "fields: { reason: string }", "fields: "+fields))
		s, _ := d.Stages.Get("draft")
		oc, _ := s.(*AgentStage).Outcomes.Get("blocked")
		if oc.Fields == nil {
			return "", problems
		}
		return valueJSON(t, oc.Fields), problems
	}
	t.Run("a full schema is kept as written", func(t *testing.T) {
		got, problems := blocked(t, "{ type: object, properties: { reason: { type: string } }, required: [reason] }")
		if len(problems) != 0 || got != `{"type":"object","properties":{"reason":{"type":"string"}},"required":["reason"]}` {
			t.Errorf("fields %s, problems %q", got, problems)
		}
	})
	t.Run("a field named type stays shorthand", func(t *testing.T) {
		got, problems := blocked(t, "{ type: object }")
		if len(problems) != 0 || got != `{"type":"object","properties":{"type":{"type":"object"}},"required":["type"],"additionalProperties":false}` {
			t.Errorf("fields %s, problems %q", got, problems)
		}
	})
	t.Run("no fields at all is the empty shorthand", func(t *testing.T) {
		got, problems := blocked(t, "{}")
		if len(problems) != 0 || got != `{"type":"object","properties":{},"required":[],"additionalProperties":false}` {
			t.Errorf("fields %s, problems %q", got, problems)
		}
	})
	t.Run("a full schema must describe an object", func(t *testing.T) {
		for _, bad := range []string{`{ type: [string, "null"] }`, "{ properties: { a: { type: string } } }", "{ oneOf: [{ type: object }] }", "{ type: [object] }"} {
			got, problems := blocked(t, bad)
			if got != "" || !slices.Equal(problems, []string{"outcome blocked: fields schema must be an object schema"}) {
				t.Errorf("%s: fields %s, problems %q", bad, got, problems)
			}
		}
	})
	t.Run("an unknown shorthand type is a problem and the fields are dropped", func(t *testing.T) {
		got, problems := blocked(t, "{ reason: widget }")
		want := []string{`/stages/draft/outcomes/blocked/fields: unsupported field type "widget" for field reason`}
		if got != "" || !slices.Equal(problems, want) {
			t.Errorf("fields %s, problems %q", got, problems)
		}
	})
	t.Run("fields that are not an object are a problem", func(t *testing.T) {
		_, problems := blocked(t, "[reason]")
		if !slices.Equal(problems, []string{"/stages/draft/outcomes/blocked/fields: fields must be an object"}) {
			t.Errorf("problems %q", problems)
		}
	})
	t.Run("a field named __proto__ is a property like any other", func(t *testing.T) {
		got, _ := blocked(t, "{ __proto__: string }")
		if got != `{"type":"object","properties":{"__proto__":{"type":"string"}},"required":["__proto__"],"additionalProperties":false}` {
			t.Errorf("fields %s", got)
		}
	})
}

func TestFieldsShorthandToSchema(t *testing.T) {
	fields := NewObject()
	for _, kv := range [][2]string{{"s", "string"}, {"i", "integer"}, {"n", "number"}, {"b", "boolean"}, {"o", "object"}, {"a", "array"}, {"l", "string[]"}, {"m", "string[]?"}, {"note", "string?"}} {
		fields.Set(kv[0], kv[1])
	}
	s, err := fieldsShorthandToSchema(fields)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"object","properties":{"s":{"type":"string"},"i":{"type":"integer"},"n":{"type":"number"},"b":{"type":"boolean"},` +
		`"o":{"type":"object"},"a":{"type":"array"},"l":{"type":"array","items":{"type":"string"}},"m":{"type":"array","items":{"type":"string"}},"note":{"type":"string"}},` +
		`"required":["s","i","n","b","o","a","l"],"additionalProperties":false}`
	if got := valueJSON(t, s); got != want {
		t.Errorf("schema\n got %s\nwant %s", got, want)
	}
	bad := NewObject()
	bad.Set("x", `da"te?`)
	if _, err := fieldsShorthandToSchema(bad); err == nil || err.Error() != `unsupported field type "da"te?" for field x` {
		t.Errorf("error %v", err)
	}
}

func TestNormalizeSchemaCheck(t *testing.T) {
	text := reviewLoopWith(t, "fields: { reason: string }", "fields: { type: object, format: 5 }")
	parsed, err := DecodeYAML([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	doc, ext := splitExtensions(parsed.(*Object))
	var checked []string
	refuse := func(s *Schema) error {
		checked = append(checked, valueJSON(t, s))
		return errors.New(": unsupported JSON Schema keyword: format")
	}
	d, problems := normalize(doc, ext, refuse)
	want := []string{
		"/inputs: : unsupported JSON Schema keyword: format",
		"/stages/draft/outcomes/blocked/fields: : unsupported JSON Schema keyword: format",
	}
	if !slices.Equal(problems, want) {
		t.Errorf("problems %q", problems)
	}
	if len(checked) != 2 {
		t.Errorf("checked %q, want the inputs and one fields schema (shorthands are not checked)", checked)
	}
	// The refused inputs schema stays; the refused fields schema goes.
	if d.Inputs == nil {
		t.Error("inputs dropped")
	}
	s, _ := d.Stages.Get("draft")
	if oc, _ := s.(*AgentStage).Outcomes.Get("blocked"); oc.Fields != nil {
		t.Error("refused fields kept")
	}
}

func TestNormalizeOptional(t *testing.T) {
	t.Run("without a deadline anywhere the stage has none", func(t *testing.T) {
		d := mustLoad(t, reviewLoopWith(t, "  deadline: 30m\n", ""))
		if strings.Contains(stageJSON(t, d, "draft"), "deadline") {
			t.Error("draft has a deadline")
		}
	})
	t.Run("an empty on_timeout reminds after the timeout", func(t *testing.T) {
		d := mustLoad(t, reviewLoopWith(t, "on_timeout: { remind: 24h }", "on_timeout: {}"))
		if got := stageJSON(t, d, "publish"); !strings.Contains(got, `"onTimeout":{"remind":86400000}`) {
			t.Errorf("publish %s", got)
		}
	})
	t.Run("an on_timeout remind is its own span", func(t *testing.T) {
		d := mustLoad(t, reviewLoopWith(t, "on_timeout: { remind: 24h }", "on_timeout: { remind: 2h }"))
		if got := stageJSON(t, d, "publish"); !strings.Contains(got, `"onTimeout":{"remind":7200000}`) {
			t.Errorf("publish %s", got)
		}
	})
	t.Run("allow list, poll gate and wait until", func(t *testing.T) {
		d := mustLoad(t, reviewLoopWith(t,
			"start: draft", "providers: { allow: [demo.a, demo.b] }\nstart: draft",
			"    who: operator\n", "    poll: { fact: demo.ready, every: 5m }\n",
			"      reject: { next: failed }\n", "",
			"  done: { type: end, status: completed }", "  hold: { type: wait, until: demo.later, next: done }\n  done: { type: end, status: completed }"))
		if d.Providers.Policy != PolicyAllow || !slices.Equal(d.Providers.Allow, []string{"demo.a", "demo.b"}) {
			t.Errorf("providers %+v", d.Providers)
		}
		got := stageJSON(t, d, "publish")
		if !strings.HasSuffix(got, `"poll":{"fact":"demo.ready","every":300000},"prompt":"Publish the draft for {{inputs.topic}}?"}`) || strings.Contains(got, "who") {
			t.Errorf("publish %s", got)
		}
		if got := stageJSON(t, d, "hold"); got != `{"type":"wait","next":"done","until":"demo.later"}` {
			t.Errorf("hold %s", got)
		}
		b, err := d.JSON()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "\"providers\": {\n    \"allow\": [\n      \"demo.a\",\n      \"demo.b\"\n    ]\n  },") {
			t.Errorf("providers written as\n%s", b)
		}
	})
	t.Run("values written as zero are kept", func(t *testing.T) {
		d := mustLoad(t, reviewLoopWith(t,
			"title: Draft, check and publish", `title: ""`,
			"  deadline: 30m\n", "  deadline: 0s\n  priority: 0\n",
			"    session: run\n    brief: briefs/draft.md\n", "    session: project\n    brief: briefs/draft.md\n    deploys: false\n    on_exhausted: \"\"\n    requires: { tools: [] }\n",
			"    prompt: \"Publish the draft for {{inputs.topic}}?\"\n", "    prompt: \"\"\n",
			"start: draft", "start: draft\non_cancel: \"\"\nproviders: subscription"))
		b, err := d.JSON()
		if err != nil {
			t.Fatal(err)
		}
		got := string(b)
		for _, want := range []string{
			`"title": ""`, `"onCancel": ""`, `"providers": "subscription"`, `"prompt": ""`,
			"\"defaults\": {\n    \"deadline\": 0,\n    \"retry\": {\n      \"max\": 1,\n      \"on\": [\n        \"no_result\",\n        \"lost\"\n      ]\n    },\n    \"priority\": 0\n  }",
			"\"deadline\": 0,\n      \"requires\": {\n        \"tools\": []\n      },\n      \"deploys\": false,\n      \"onExhausted\": \"\"\n    }",
			`"session": "project"`,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("definition lacks %s\n%s", want, got)
			}
		}
	})
}

func TestParseDuration(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"90s": 90 * time.Second, "30m": 30 * time.Minute, "24h": 24 * time.Hour, "2d": 48 * time.Hour, "0s": 0,
		"9223372036s":    9223372036 * time.Second,
		"106751d":        106751 * 24 * time.Hour,
		"0000000000001s": time.Second,
	} {
		got, err := ParseDuration(text)
		if err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", text, got, err, want)
		}
	}
	for _, bad := range []string{"", "30", "m", "1.5h", "-1m", "30 m", "1w", "30M", "9223372037s", "106752d", "99999999999999999999s"} {
		_, err := ParseDuration(bad)
		if err == nil || err.Error() != "invalid duration: "+string(appendString(nil, bad)) {
			t.Errorf("ParseDuration(%q) error %v", bad, err)
		}
	}
}

// TestDurationOverflow pins what the reference does not: a duration longer
// than a time.Duration holds is a problem with the message of an unreadable
// duration, and the stage has no such value.
func TestDurationOverflow(t *testing.T) {
	b, err := os.ReadFile("../testdata/ts-golden-src/duration-overflow/pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	d, problems := loadText(t, string(b))
	if len(problems) != 1 || !strings.HasPrefix(problems[0], `invalid duration: "99999`) || !strings.HasSuffix(problems[0], `9s"`) {
		t.Errorf("problems %q", problems)
	}
	if got := stageJSON(t, d, "long"); !strings.Contains(got, `"turns":{"max":1}`) {
		t.Errorf("long %s", got)
	}
}

func TestNormalizeIntegerOutOfRange(t *testing.T) {
	_, problems := loadText(t, reviewLoopWith(t,
		"version: 1", "version: 1e20",
		"turns: { max: 2, cap: 10m }", "turns: { max: 99999999999999999999, cap: 10m }"))
	want := []string{
		"/version: number 100000000000000000000 is out of range",
		"/stages/check/turns/max: number 99999999999999999999 is out of range",
	}
	// The second literal is read as a double first, as the reference does.
	want[1] = "/stages/check/turns/max: number 100000000000000000000 is out of range"
	if !slices.Equal(problems, want) {
		t.Errorf("problems %q", problems)
	}
}

func TestEmptyDefinition(t *testing.T) {
	doc := NewObject()
	doc.Set("id", "demo")
	for _, tc := range []struct {
		parsed any
		id     string
	}{{nil, ""}, {"text", ""}, {doc, "demo"}, {NewObject(), ""}} {
		d := emptyDefinition(tc.parsed)
		b, err := d.JSON()
		if err != nil {
			t.Fatal(err)
		}
		want := "{\n  \"format\": 1,\n  \"id\": " + string(appendString(nil, tc.id)) +
			",\n  \"version\": 0,\n  \"providers\": \"fleet\",\n  \"start\": \"\",\n  \"stages\": {},\n  \"extensions\": {}\n}"
		if string(b) != want {
			t.Errorf("%v: %s", tc.parsed, b)
		}
	}
}

func TestDefinitionJSONEscaping(t *testing.T) {
	d := mustLoad(t, reviewLoopWith(t, `if: "count(check.fail) < 3"`, `if: "count(check.fail) < 3 and inputs.a != \"<&> \""`))
	b, err := d.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if want := "\"if\": \"count(check.fail) < 3 and inputs.a != \\\"<&> \\\"\""; !strings.Contains(string(b), want) {
		t.Errorf("definition lacks %s\n%s", want, b)
	}
	m, err := d.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(m, &back); err != nil {
		t.Fatalf("MarshalJSON is not JSON: %v", err)
	}
}

// TestNormalizeGoldensUnchanged holds the goldens to a definition without a
// supervisor: none of them declares one, so each loads with a nil
// Supervisor and writes no supervisor key, and TestNormalizeGoldens and
// TestLoadGoldens compare them byte for byte as before. A supervisor, once
// declared, adds one member right after start and changes nothing else.
func TestNormalizeGoldensUnchanged(t *testing.T) {
	for _, g := range readGoldens(t) {
		t.Run(g.source+"/"+g.name, func(t *testing.T) {
			if bytes.Contains(g.definition, []byte(`"supervisor"`)) {
				t.Fatal("a golden definition names a supervisor")
			}
			l, err := Load(g.file)
			if err != nil {
				t.Fatal(err)
			}
			if l.Def.Supervisor != nil {
				t.Fatalf("supervisor %+v", l.Def.Supervisor)
			}
		})
	}

	without := mustLoad(t, reviewLoopWith(t))
	with := mustLoad(t, reviewLoopWith(t, "start: draft", "supervisor: { stage: check, max: 3 }\nstart: draft"))
	a, err := without.JSON()
	if err != nil {
		t.Fatal(err)
	}
	b, err := with.JSON()
	if err != nil {
		t.Fatal(err)
	}
	const member = "\n  \"supervisor\": {\n    \"stage\": \"check\",\n    \"max\": 3\n  },"
	const after = "\"start\": \"draft\","
	if want := strings.Replace(string(a), after, after+member, 1); string(b) != want {
		t.Errorf("with a supervisor:\n%s\nwant:\n%s", b, want)
	}
}
