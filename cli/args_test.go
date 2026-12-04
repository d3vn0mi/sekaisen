package cli

import (
	"slices"
	"testing"
)

// simulateOptions and statusOptions have the shapes of the simulate and
// status commands' options.
var (
	simulateOptions = optionSet{
		"script": stringOption, "explore": boolOption, "json": boolOption, "help": boolOption,
		"max-depth": stringOption, "max-paths": stringOption, "max-steps": stringOption,
	}
	runsOptions = optionSet{
		"store": stringOption, "schema": stringOption, "owner": stringOption,
		"status": listOption, "limit": stringOption, "json": boolOption, "help": boolOption,
	}
)

func mustParse(t *testing.T, opts optionSet, args ...string) parsedArgs {
	t.Helper()
	p, err := parseArgs(args, opts)
	if err != nil {
		t.Fatalf("parseArgs(%q): %v", args, err)
	}
	return p
}

func TestParseOptionsAmongPositionals(t *testing.T) {
	// A flag before the positional, and a string option after it.
	p := mustParse(t, simulateOptions, "--json", "FILE", "--script", "S")
	if !p.flag("json") || p.value("script") != "S" || !slices.Equal(p.positionals, []string{"FILE"}) {
		t.Errorf("got %+v", p)
	}
	p = mustParse(t, runsOptions, "x", "--store", "s", "y")
	if v, ok := p.lookup("store"); !ok || v != "s" || !slices.Equal(p.positionals, []string{"x", "y"}) {
		t.Errorf("got %+v", p)
	}
	if _, ok := p.lookup("schema"); ok {
		t.Error("an absent option reads as given")
	}
	if p.flag("json") {
		t.Error("an absent flag reads as set")
	}
}

func TestParseDoubleDashEndsOptions(t *testing.T) {
	p := mustParse(t, simulateOptions, "a", "--", "--json", "-x", "--")
	if p.flag("json") || !slices.Equal(p.positionals, []string{"a", "--json", "-x", "--"}) {
		t.Errorf("got %+v", p)
	}
}

func TestParseInlineValues(t *testing.T) {
	p := mustParse(t, simulateOptions, "--script=a=b", "--max-depth=", "--max-paths=-1")
	if p.value("script") != "a=b" {
		t.Errorf("script = %q", p.value("script"))
	}
	if v, ok := p.lookup("max-depth"); !ok || v != "" {
		t.Errorf("max-depth = %q, %v", v, ok)
	}
	// An inline value is never taken for an option.
	if p.value("max-paths") != "-1" {
		t.Errorf("max-paths = %q", p.value("max-paths"))
	}
}

func TestParseBareDash(t *testing.T) {
	p := mustParse(t, simulateOptions, "-", "--script", "-")
	if p.value("script") != "-" || !slices.Equal(p.positionals, []string{"-"}) {
		t.Errorf("got %+v", p)
	}
}

func TestParseRepeats(t *testing.T) {
	p := mustParse(t, runsOptions, "--json", "--json", "--limit", "1", "--limit=2", "--status", "a,b", "--status=c")
	if !p.flag("json") || p.value("limit") != "2" {
		t.Errorf("got %+v", p)
	}
	if !slices.Equal(p.list("status"), []string{"a,b", "c"}) {
		t.Errorf("status = %q", p.list("status"))
	}
	if p.list("store") != nil {
		t.Errorf("an absent list = %q", p.list("store"))
	}
}

func TestParseErrors(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--nope"}, "unknown option --nope"},
		{[]string{"FILE", "--nope=1"}, "unknown option --nope"},
		{[]string{"--=x"}, "unknown option --=x"},
		{[]string{"-x", "FILE"}, "unknown option -x"},
		{[]string{"-h"}, "unknown option -h"},
		{[]string{"-ab"}, "unknown option -a"},
		{[]string{"-5"}, "unknown option -5"},
		{[]string{"--json=1"}, "option --json takes no value"},
		{[]string{"--json="}, "option --json takes no value"},
		{[]string{"FILE", "--script"}, "option --script needs a value"},
		{[]string{"--script", "--json"}, "option --script needs a value; to give one that starts with a dash, write --script=-x"},
		// The next argument is the value unless it looks like an option,
		// "--" included.
		{[]string{"--script", "--"}, "option --script needs a value; to give one that starts with a dash, write --script=-x"},
		{[]string{"--max-depth", "-1"}, "option --max-depth needs a value; to give one that starts with a dash, write --max-depth=-x"},
		// The first bad argument is the one reported.
		{[]string{"--json=1", "--nope"}, "option --json takes no value"},
		{[]string{"--help", "--nope"}, "unknown option --nope"},
	} {
		_, err := parseArgs(c.args, simulateOptions)
		if err == nil || err.Error() != c.want {
			t.Errorf("parseArgs(%q) = %v, want %q", c.args, err, c.want)
		}
	}
}

func TestParseEmpty(t *testing.T) {
	p := mustParse(t, simulateOptions)
	if len(p.positionals) != 0 || p.flag("help") {
		t.Errorf("got %+v", p)
	}
}
