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
