package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/simulate"
)

const simulateUsage = "sekaisen simulate <file> (--script <yaml> | --explore [--max-depth N] [--max-paths N] [--max-steps N]) [--json]"

// The search's bounds when the command line gives none.
const (
	defaultMaxDepth = 40
	defaultMaxPaths = 2000
)

// simulateOptions are the options of simulate.
var simulateOptions = optionSet{
	"script": stringOption, "explore": boolOption, "json": boolOption, "help": boolOption,
	"max-depth": stringOption, "max-paths": stringOption, "max-steps": stringOption,
}

// Simulate runs a scripted simulation of one definition and prints its
// transition log, final status and edge coverage; exit 0 when the run reached
// an end stage, 1 when it did not. With --explore it simulates the
// definition's paths instead (each at most --max-steps ticks, 200 by
// default) and prints its problems, grouped by kind and stage with the
// shortest path of each, and the coverage merged over every path; exit 0
// when there is no problem (a search cut short by --max-paths only warns), 1
// otherwise. Exit 1 when the file or the script cannot be used, 2 on a usage
// error.
func Simulate(ctx context.Context, args []string, std IO) int {
	c := command{usage: simulateUsage, std: std}
	p, code, done := c.parse(args, simulateOptions)
	if done {
		return code
	}
	maxDepth, okDepth := count(p, "max-depth", defaultMaxDepth, true)
	maxPaths, okPaths := count(p, "max-paths", defaultMaxPaths, false)
	maxSteps, okSteps := count(p, "max-steps", simulate.ExploreMaxSteps, false)
	if !okDepth || !okPaths || !okSteps {
		return c.usageError("--max-depth takes a whole number, --max-paths and --max-steps positive ones")
	}
	_, depthGiven := p.lookup("max-depth")
	_, pathsGiven := p.lookup("max-paths")
	_, stepsGiven := p.lookup("max-steps")
	scriptFile, scripted := p.lookup("script")
	exploring := p.flag("explore")
	// Either a script, or exploring with its bounds; never both.
	modeOK := exploring && !scripted ||
		!exploring && scripted && !depthGiven && !pathsGiven && !stepsGiven
	if len(p.positionals) != 1 || !modeOK {
		return c.usageError("")
	}

	file := p.positionals[0]
	l, err := format.Load(file)
	if err != nil {
		return emit(std.Err, file+": error load "+readError(file, err)+"\n", 1)
	}
	if len(l.Problems) > 0 {
		return emit(std.Err, prefixLines(file+": error load ", l.Problems), 1)
	}
	if exploring {
		r, err := simulate.Explore(ctx, l, simulate.ExploreOptions{MaxDepth: maxDepth, MaxPaths: maxPaths, MaxSteps: maxSteps})
		if err != nil {
			return emit(std.Err, file+": error explore "+exploreErrorMessage(err)+"\n", 1)
		}
		code := 0
		if len(r.Problems) > 0 {
			code = 1
		}
		if p.flag("json") {
			return emitJSON(std, r.JSON, code)
		}
		return emit(std.Out, exploreReport(r), code)
	}

	text, err := os.ReadFile(scriptFile) //nolint:gosec // the script the user named
	if err != nil {
		return emit(std.Err, scriptFile+": error load "+readError(scriptFile, err)+"\n", 1)
	}
	script, err := simulate.ParseScript(text, l.Def)
	if err != nil {
		problems := []string{err.Error()}
		var se *simulate.ScriptError
		if errors.As(err, &se) {
			problems = se.Problems
		}
		return emit(std.Err, prefixLines(scriptFile+": error script ", problems), 1)
	}
	r, err := simulate.Simulate(ctx, l, script, simulate.Options{})
	if err != nil {
		return emit(std.Err, file+": error simulate "+err.Error()+"\n", 1)
	}
	code = 0
	if !r.ReachedEnd {
		code = 1
	}
	if p.flag("json") {
		return emitJSON(std, r.JSON, code)
	}
	return emit(std.Out, simulateReport(r), code)
}

// count reads the count option name: its fallback when absent, and false when
// it is not ASCII digits, or is zero and zero is not allowed. A value past
// the range of int reads as math.MaxInt, a bound no search reaches.
func count(p parsedArgs, name string, fallback int, zero bool) (int, bool) {
	raw, given := p.lookup(name)
	if !given {
		return fallback, true
	}
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		// Only digits, so the one error is a value out of range.
		n = math.MaxInt
	}
	return n, n != 0 || zero
}

// prefixLines writes each line after prefix, each ended by a newline.
func prefixLines(prefix string, lines []string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(prefix + l + "\n")
	}
	return b.String()
}

// emitJSON writes what encode returns as JSON.stringify(v, null, 2) writes
// it, and a newline, to Out, and returns code.
func emitJSON(std IO, encode func() ([]byte, error), code int) int {
	raw, err := encode()
	if err != nil {
		return emit(std.Err, "simulate: "+err.Error()+"\n", 1)
	}
	var b bytes.Buffer
	if err := json.Indent(&b, raw, "", "  "); err != nil {
		return emit(std.Err, "simulate: "+err.Error()+"\n", 1)
	}
	b.WriteByte('\n')
	return emit(std.Out, b.String(), code)
}

// simulateReport is the text report of a scripted simulation.
func simulateReport(r *simulate.Result) string {
	var b strings.Builder
	for _, l := range r.Log {
		outcome := ""
		if l.Outcome != "" {
			outcome = " " + l.Outcome
		}
		from := l.From
		if from == "" {
			from = "-"
		}
		b.WriteString(strconv.Itoa(l.Seq) + " [" + l.RunStage + "] " + l.Event + outcome + ": " + from + " -> " + l.To + " by " + l.Actor + "\n")
	}
	for _, n := range r.Notes {
		b.WriteString("note: " + n + "\n")
	}
	for _, p := range r.Problems {
		b.WriteString("problem: " + p + "\n")
	}
	b.WriteString("status: " + string(r.Status))
	if !r.ReachedEnd {
		b.WriteString(" (did not reach an end)")
	}
	b.WriteString("\n")
	b.WriteString(coverageLines(r.Coverage))
	return b.String()
}

// problemGroup is the problems of one kind at one stage: how many paths
// showed it and the shortest of them.
type problemGroup struct {
	key      string
	shortest []string
	paths    int
}

// exploreReport is the text report of a search: one line per kind and
// stage, in the order first seen, with the shortest path that shows it (the
// first of the shortest on a tie).
func exploreReport(r *simulate.ExploreResult) string {
	var b strings.Builder
	b.WriteString("explore: " + strconv.Itoa(r.Paths) + " paths, " + strconv.Itoa(len(r.Problems)) + " problems\n")
	if r.Truncated {
		b.WriteString("explore: truncated at " + strconv.Itoa(r.Paths) + " paths\n")
	}
	var groups []*problemGroup
	byKey := map[string]*problemGroup{}
	for _, p := range r.Problems {
		key := p.Problem + " at " + p.Stage
		g, ok := byKey[key]
		if !ok {
			g = &problemGroup{key: key, shortest: p.Path}
			byKey[key] = g
			groups = append(groups, g)
		} else if len(p.Path) < len(g.shortest) {
			g.shortest = p.Path
		}
		g.paths++
	}
	for _, g := range groups {
		way := strings.Join(g.shortest, " → ")
		if way == "" {
			way = "(no decisions)"
		}
		n := strconv.Itoa(g.paths) + " paths"
		if g.paths == 1 {
			n = "1 path"
		}
		b.WriteString("problem: " + g.key + " (" + n + "): " + way + "\n")
	}
	b.WriteString(coverageLines(r.Coverage))
	return b.String()
}

// coverageLines are the edges taken out of all, and the untaken ones when
// there are any.
func coverageLines(c simulate.Coverage) string {
	s := "edges: " + strconv.Itoa(len(c.Taken)) + "/" + strconv.Itoa(len(c.Taken)+len(c.Untaken)) + "\n"
	if len(c.Untaken) > 0 {
		s += "untaken: " + strings.Join(c.Untaken, ", ") + "\n"
	}
	return s
}

// exploreErrorMessage is the text of an error from simulate.Explore without
// the library's own leading "explore: ", which the command's "error explore"
// already says. Any other message is returned as it is.
func exploreErrorMessage(err error) string {
	return strings.TrimPrefix(err.Error(), "explore: ")
}
