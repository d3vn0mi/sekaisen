package cli

import (
	"context"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/render"
)

const renderUsage = "sekaisen render <file> [--current <stage>]"

// Render prints a Mermaid state diagram of one definition, with --current
// highlighting a stage. A file that cannot be read, that loads with
// problems, or that has no stage named by --current is reported on Err with
// exit code 1; a diagram of a broken definition would be wrong output with a
// success code. The problems are reported before --current is looked at,
// since a definition that does not load has no stages to name.
func Render(_ context.Context, args []string, std IO) int {
	c := command{usage: renderUsage, std: std}
	p, code, done := c.parse(args, optionSet{"current": stringOption, "help": boolOption})
	if done {
		return code
	}
	if len(p.positionals) != 1 {
		return c.usageError("")
	}
	file := p.positionals[0]
	l, err := format.Load(file)
	if err != nil {
		return emit(std.Err, file+": error load "+readError(file, err)+"\n", 1)
	}
	if len(l.Problems) > 0 {
		var b strings.Builder
		for _, problem := range l.Problems {
			b.WriteString(file + ": error load " + problem + "\n")
		}
		return emit(std.Err, b.String(), 1)
	}
	current, given := p.lookup("current")
	if given {
		// Only the definition's own stage ids: JavaScript's `in`, which the
		// reference implementation uses, also lets "constructor" and the
		// other Object.prototype names through.
		if _, ok := l.Def.Stages.Get(current); !ok {
			return emit(std.Err, file+": error no stage named "+current+"\n", 1)
		}
	}
	return emit(std.Out, render.Mermaid(l.Def, render.Options{Current: current}), 0)
}
