package cli

import (
	"strings"
	"testing"
)

const renderUsageLine = "usage: sekaisen render <file> [--current <stage>]\n"

func TestRenderDiagram(t *testing.T) {
	good := fixture(t, "review-loop")
	r := cli(t, "render", good)
	if r.code != 0 || !strings.HasPrefix(r.out, "stateDiagram-v2\n") || strings.Contains(r.out, "class s_check current") || r.err != "" {
		t.Errorf("got %+v", r)
	}
	r = cli(t, "render", "--current", "check", good)
	if r.code != 0 || !strings.HasSuffix(r.out, "  class s_check current\n") {
		t.Errorf("got %+v", r)
	}
}

// Only the definition's own stage ids are stages: the reference's
// JavaScript `in` also finds Object.prototype names, Go does not.
func TestRenderUnknownStage(t *testing.T) {
	good := fixture(t, "review-loop")
	for _, stage := range []string{"nowhere", "constructor", "__proto__", "toString", "hasOwnProperty", ""} {
		r := cli(t, "render", good, "--current", stage)
		if r.code != 1 || r.out != "" || r.err != good+": error no stage named "+stage+"\n" {
			t.Errorf("--current %q: got %+v", stage, r)
		}
	}
}

// A file that loads with problems gets them, each as a load error, and no
// diagram; the reference draws the empty definition and exits 0.
func TestRenderLoadProblems(t *testing.T) {
	const file = "../testdata/ts-golden-src/schema-top/pipeline.yaml"
	want := ""
	for _, p := range []string{
		"/stages: is required",
		"/format: must equal 1",
		"/id: must match pattern ^[a-z][a-z0-9_-]{0,63}$",
		"/title: must be string",
		"/version: must be >= 0",
		"/providers: must match exactly one of oneOf (matched 0)",
		"/start: must have at least 1 characters",
		"/owner: unexpected property",
	} {
		want += file + ": error load " + p + "\n"
	}
	for _, argv := range [][]string{{"render", file}, {"render", file, "--current", "nowhere"}} {
		r := cli(t, argv...)
		if r.code != 1 || r.out != "" || r.err != want {
			t.Errorf("%q: got %+v", argv, r)
		}
	}
}

func TestRenderMissingFile(t *testing.T) {
	r := cli(t, "render", "nope.yaml")
	if r.code != 1 || r.out != "" || r.err != "nope.yaml: error load open nope.yaml: no such file or directory\n" {
		t.Errorf("got %+v", r)
	}
}

func TestRenderUsage(t *testing.T) {
	good := fixture(t, "review-loop")
	for _, c := range []struct {
		argv []string
		what string
	}{
		{[]string{"render"}, ""},
		{[]string{"render", good, "extra"}, ""},
		{[]string{"render", good, "--current"}, "option --current needs a value\n"},
		{[]string{"render", good, "--current", "--json"}, "option --current needs a value; to give one that starts with a dash, write --current=-x\n"},
		{[]string{"render", "--json=1", good}, "unknown option --json\n"},
		{[]string{"render", "-h"}, "unknown option -h\n"},
		{[]string{"render", "-x", good}, "unknown option -x\n"},
	} {
		r := cli(t, c.argv...)
		if r.code != 2 || r.out != "" || r.err != c.what+renderUsageLine {
			t.Errorf("%q: got %+v", c.argv, r)
		}
	}
	r := cli(t, "render", "--help", "a", "b")
	if r.code != 0 || r.out != renderUsageLine || r.err != "" {
		t.Errorf("--help: got %+v", r)
	}
}
