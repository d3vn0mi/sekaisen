package conformance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// line is one transition line of the happy case, in the contract's shape.
const line = `{"seq":3,"run_stage":"draft","from":"working","to":"completed","event":"stage_completed","outcome":"drafted","actor":"agent:drafter"}`

func TestSameLine(t *testing.T) {
	differ := []struct{ name, got, want, says string }{
		{
			"keys in another order",
			`{"seq":3,"run_stage":"draft","from":"working","to":"completed","outcome":"drafted","event":"stage_completed","actor":"agent:drafter"}`,
			line, `at line key 5: got key "outcome", want key "event"`,
		},
		{
			"actor before event",
			`{"seq":1,"run_stage":"run","from":null,"to":"working","actor":"simulator","event":"run_created"}`,
			`{"seq":1,"run_stage":"run","from":null,"to":"working","event":"run_created","actor":"simulator"}`,
			`at line key 5: got key "actor", want key "event"`,
		},
		{
			"outcome present as null",
			`{"seq":1,"run_stage":"run","from":null,"to":"working","event":"run_created","outcome":null,"actor":"simulator"}`,
			`{"seq":1,"run_stage":"run","from":null,"to":"working","event":"run_created","actor":"simulator"}`,
			`at line key 6: got key "outcome", want key "actor"`,
		},
		{
			"an extra key",
			strings.TrimSuffix(line, "}") + `,"at":0}`,
			line, `at line end: got key "at", want "}"`,
		},
		{
			"a missing key",
			`{"seq":3,"run_stage":"draft","from":"working","to":"completed","event":"stage_completed","actor":"agent:drafter"}`,
			line, `at line key 6: got key "actor", want key "outcome"`,
		},
		{
			"a renamed key",
			strings.Replace(line, `"event"`, `"evt"`, 1),
			line, `at line key 5: got key "evt", want key "event"`,
		},
		{
			"a changed string",
			strings.Replace(line, "stage_completed", "stage_done", 1),
			line, `at line.event: got "stage_done", want "stage_completed"`,
		},
		{
			"a changed number",
			strings.Replace(line, `"seq":3`, `"seq":4`, 1),
			line, `at line.seq: got 4, want 3`,
		},
		{
			"a number written as a string",
			strings.Replace(line, `"seq":3`, `"seq":"3"`, 1),
			line, `at line.seq: got "3", want 3`,
		},
		{
			"null for a string",
			`{"status":null,"elapsed_ms":0}`, `{"status":"completed","elapsed_ms":0}`,
			`at line.status: got null, want "completed"`,
		},
		{
			"a value in a nested array",
			`{"a":[1,{"b":true}]}`, `{"a":[1,{"b":false}]}`,
			`at line.a[1].b: got true, want false`,
		},
		{
			"a shorter array",
			`{"a":[1]}`, `{"a":[1,2]}`,
			`at line.a[1]: got "]", want 2`,
		},
		{
			"a second value after the line",
			line + ` {}`, line, "the line is not one JSON value: more than one value",
		},
		{
			"a line that is not JSON",
			`{"seq":3,`, line, "the line is not one JSON value: ",
		},
		{
			"an empty line",
			``, line, "the line is not one JSON value: unexpected EOF",
		},
		{
			"an expected line that is not JSON",
			line, `{"seq"}`, "the expected line is not one JSON value: ",
		},
	}
	for _, c := range differ {
		t.Run(c.name, func(t *testing.T) {
			says := sameLine([]byte(c.got), []byte(c.want))
			if !strings.HasPrefix(says, c.says) {
				t.Errorf("sameLine = %q, want it to start %q", says, c.says)
			}
		})
	}

	agree := []struct{ name, got, want string }{
		{"the same text", line, line},
		{
			"whitespace between tokens",
			" { \"seq\" :3,\t\"run_stage\":\"draft\",\r\n\"from\": \"working\", \"to\":\"completed\" ,\"event\":\"stage_completed\",\"outcome\":\"drafted\",\"actor\":\"agent:drafter\"}\r",
			line,
		},
		{"numbers by value", `{"elapsed_ms":4020000}`, `{"elapsed_ms":4.02e6}`},
		{"escapes by value", `{"actor":"agent:drafter"}`, `{"actor":"agent\u003adrafter"}`},
		{"a scalar line", `"x"`, ` "x" `},
	}
	for _, c := range agree {
		t.Run(c.name, func(t *testing.T) {
			if says := sameLine([]byte(c.got), []byte(c.want)); says != "" {
				t.Errorf("sameLine = %q, want no difference", says)
			}
		})
	}

	// A log compares line by line, so the line counts must match too.
	t.Run("line counts", func(t *testing.T) {
		log := [][]byte{[]byte(line), []byte(line)}
		for _, got := range [][][]byte{log[:1], append(append([][]byte{}, log...), []byte(line))} {
			says := firstDifference("happy", got, log)
			if want := fmt.Sprintf("the log has %d lines, expected.jsonl 2", len(got)); !strings.Contains(says, want) {
				t.Errorf("firstDifference = %q, want it to contain %q", says, want)
			}
		}
	})
}

func TestFirstDifference(t *testing.T) {
	status := []byte(`{"status":"completed","elapsed_ms":4020000}`)
	log := [][]byte{[]byte(line), status}
	t.Run("the same log", func(t *testing.T) {
		if says := firstDifference("happy", log, [][]byte{[]byte(line), []byte(`{"status": "completed", "elapsed_ms": 4020000}`)}); says != "" {
			t.Errorf("firstDifference = %q", says)
		}
	})
	cases := []struct {
		name      string
		got, want [][]byte
		says      string
	}{
		{
			"one line more", append(append([][]byte{}, log...), status), log,
			"case happy, line 3: the log has 3 lines, expected.jsonl 2\n  got:  " + string(status) + "\n  want: (no line)\n",
		},
		{
			"one line fewer", log[:1], log,
			"case happy, line 2: the log has 1 lines, expected.jsonl 2\n  got:  (no line)\n  want: " + string(status) + "\n",
		},
		{
			"no lines at all", nil, log,
			"case happy, line 1: the log has 0 lines, expected.jsonl 2\n",
		},
		{
			"a changed line", [][]byte{[]byte(line), []byte(`{"status":"failed","elapsed_ms":4020000}`)}, log,
			"case happy, line 2: at line.status: got \"failed\", want \"completed\"\n" +
				"  got:  {\"status\":\"failed\",\"elapsed_ms\":4020000}\n  want: " + string(status) + "\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			says := firstDifference("happy", c.got, c.want)
			if !strings.HasPrefix(says, c.says) {
				t.Errorf("firstDifference = %q, want it to start %q", says, c.says)
			}
			if !strings.HasSuffix(says, "\n"+settle) {
				t.Errorf("firstDifference = %q, want it to end with %q", says, settle)
			}
		})
	}
	if settle != "settle the difference in docs/format.md; never edit expected.jsonl to match the engine" {
		t.Errorf("settle = %q", settle)
	}
}

func TestExpectedLines(t *testing.T) {
	got := expectedLines([]byte("\n{\"a\":1}\r\n   \n\t\r\n{\"b\":2}\n\n"))
	if len(got) != 2 || string(got[0]) != "{\"a\":1}\r" || string(got[1]) != `{"b":2}` {
		t.Errorf("expectedLines = %q", got)
	}
	if got := expectedLines(nil); len(got) != 0 {
		t.Errorf("expectedLines(nil) = %q", got)
	}
}

// hang is a pipeline whose one agent stage has no deadline, so a turn that
// never answers holds the run for ever.
const hang = "format: 1\nid: hang\nversion: 1\nstart: a\nstages:\n  a:\n    type: agent\n    agent: drafter\n" +
	"    session: run\n    brief: a.md\n    outcomes: { done: { next: done } }\n" +
	"  done: { type: end, status: completed }\n  failed: { type: end, status: failed }\n"

// caseDir writes a case folder with the given files, by name, and returns
// its path.
func caseDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRunCaseErrors(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	cases := []struct {
		name  string
		ctx   context.Context
		files map[string]string
		says  string
	}{
		{"no pipeline", t.Context(), nil, "no such file"},
		{
			"a pipeline with problems", t.Context(),
			map[string]string{"pipeline.yaml": "format: 1\n"},
			"pipeline.yaml has problems:\n",
		},
		{
			"no script", t.Context(),
			map[string]string{"pipeline.yaml": hang, "a.md": "Do it.\n"},
			"script.yaml",
		},
		{
			"a script with problems", t.Context(),
			map[string]string{"pipeline.yaml": hang, "a.md": "Do it.\n", "script.yaml": "stages:\n  nope: []\n"},
			"script.yaml: ",
		},
		{
			"a simulation with problems", t.Context(),
			map[string]string{"pipeline.yaml": hang, "a.md": "Do it.\n", "script.yaml": "stages:\n  a: [ { ending: timeout } ]\n"},
			"the simulation has problems:\nstalled: ",
		},
		{
			"a simulation that fails", canceled,
			map[string]string{"pipeline.yaml": hang, "a.md": "Do it.\n", "script.yaml": "{}\n"},
			"context canceled",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lines, err := runCase(c.ctx, caseDir(t, c.files))
			if err == nil {
				t.Fatalf("runCase = %q, want an error", lines)
			}
			if !strings.Contains(err.Error(), c.says) {
				t.Errorf("runCase error = %q, want it to contain %q", err, c.says)
			}
		})
	}
	t.Run("a case that runs", func(t *testing.T) {
		lines, err := runCase(t.Context(), caseDir(t, map[string]string{
			"pipeline.yaml": hang, "a.md": "Do it.\n", "script.yaml": "stages:\n  a: [ { outcome: done } ]\n",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if n := len(lines); n == 0 || string(lines[n-1]) != `{"status":"completed","elapsed_ms":0}` {
			t.Errorf("runCase = %q, want it to end with the status line", lines)
		}
	})
}
