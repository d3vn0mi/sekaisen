package format

import (
	"regexp"

	"github.com/d3vn0mi/sekaisen/internal/jstext"
)

// Rules of the format that the checks and the engine both apply, kept in
// one place so the two can never disagree.

// FailedEnd is the id of the definition's first end stage with status
// failed, where an exhausted stage goes when it names no on_exhausted, and
// whether there is one.
func FailedEnd(d *Definition) (string, bool) {
	for id, stage := range d.Stages.All() {
		if e, ok := stage.(*EndStage); ok && e.Status == EndFailed {
			return id, true
		}
	}
	return "", false
}

// CanFail reports whether an attempt of the stage can end without one of its
// outcomes: an agent (an engine-classified ending), a check (an error or an
// undeclared outcome), an action (an error), and a wait until a rendered
// instant (one that does not parse). Once its retries are used up such a
// stage takes its on_exhausted, else the definition's supervisor, else its
// first failed end.
func CanFail(stage Stage) bool {
	switch s := stage.(type) {
	case *AgentStage, *CheckStage, *ActionStage:
		return true
	case *WaitStage:
		return s.Until != ""
	}
	return false
}

// OnExhausted is the stage's own on_exhausted, nil for a stage type that has
// none.
func OnExhausted(stage Stage) *string {
	switch s := stage.(type) {
	case *AgentStage:
		return s.OnExhausted
	case *ActionStage:
		return s.OnExhausted
	}
	return nil
}

// DefaultsToSupervisor reports whether the stage id of d goes to d's
// supervisor once it is exhausted: d has a supervisor, the stage is not it,
// it can fail, and it names no on_exhausted. An empty on_exhausted is one it
// names.
func DefaultsToSupervisor(d *Definition, id string) bool {
	if d.Supervisor == nil || id == d.Supervisor.Stage {
		return false
	}
	stage, ok := d.Stages.Get(id)
	return ok && CanFail(stage) && OnExhausted(stage) == nil
}

// Placeholder is one `{{ name }}` placeholder in a brief, a gate prompt or
// a wait's until.
type Placeholder struct {
	// Name is what the braces hold, trimmed of white space as JavaScript's
	// trim does.
	Name string
	// Start and End are the byte offsets of the whole placeholder, braces
	// included, so text[Start:End] is what a renderer replaces.
	Start, End int
}

// placeholder matches a placeholder; the braces hold no brace.
var placeholder = regexp.MustCompile(`\{\{([^{}]*)\}\}`)

// Placeholders lists the placeholders of text in order, repeats included;
// nil when there are none.
func Placeholders(text string) []Placeholder {
	var out []Placeholder
	for _, m := range placeholder.FindAllStringSubmatchIndex(text, -1) {
		out = append(out, Placeholder{Name: jstext.Trim(text[m[2]:m[3]]), Start: m[0], End: m[1]})
	}
	return out
}
