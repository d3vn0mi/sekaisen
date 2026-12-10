// Package render draws a definition as a Mermaid state diagram.
package render

import (
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/d3vn0mi/sekaisen/checks"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/jstext"
)

// Options say what a run adds to the plain diagram.
type Options struct {
	// Current is the stage to highlight as the one a run is in; empty for
	// none.
	Current string
	// Taken holds the keys (`<stage>.<outcome>[<branch>]`, and for a
	// $resume edge `>` and its stage, see checks.Edge.Key) of the edges a
	// run has followed.
	Taken map[string]bool
}

const guardMax = 60

// flatten turns every run of white space into one space.
func flatten(s string) string {
	var b strings.Builder
	inSpace := false
	for _, r := range s {
		if jstext.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
			}
			inSpace = true
			continue
		}
		inSpace = false
		b.WriteRune(r)
	}
	return b.String()
}

func quote(s string) string {
	s = flatten(s)
	s = strings.ReplaceAll(s, ";", "#59;")
	return strings.ReplaceAll(s, `"`, "#quot;")
}

// guardText flattens a guard and cuts it at 60 UTF-16 code units, the way
// JavaScript's slice does. A cut through a surrogate pair leaves a lone
// surrogate, which becomes U+FFFD, as Node writes it to a file.
func guardText(guard string) string {
	flat := strings.TrimFunc(flatten(guard), jstext.IsSpace)
	units := utf16.Encode([]rune(flat))
	if len(units) <= guardMax {
		return flat
	}
	return string(utf16.Decode(units[:guardMax])) + "…"
}

func stageLabel(id string, s format.Stage) string {
	kind := s.Type()
	if a, ok := s.(*format.AgentStage); ok {
		kind = "agent: " + a.Agent
	}
	return id + " (" + kind + ")"
}

// sanitize replaces every UTF-16 code unit outside [A-Za-z0-9_] with an
// underscore, so a character outside the BMP gives two.
func sanitize(id string) string {
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		case r > 0xFFFF:
			b.WriteString("__")
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// stateIDs gives every stage a Mermaid-safe name; two ids that sanitise
// alike stay distinct.
func stateIDs(ids []string) map[string]string {
	out := make(map[string]string, len(ids))
	used := make(map[string]bool, len(ids))
	for _, id := range ids {
		base := "s_" + sanitize(id)
		name := base
		for n := 2; used[name]; n++ {
			name = base + "_" + strconv.Itoa(n)
		}
		used[name] = true
		out[id] = name
	}
	return out
}

// Mermaid draws d as a stateDiagram-v2: one state per stage, one transition
// per declared edge in definition order, end stages linked to [*]. Mermaid
// cannot style a transition by class, so a followed transition gets a "✓ "
// label prefix and the states it touches get the taken class. The links of
// end stages have no edge id and are never marked.
//
// Nor can a state diagram dash or dot one transition, so in a definition
// with a supervisor the label says what kind of edge it is: a default
// failure edge into the supervisor ends in "(default)", and each edge a
// $resume target leads to in "($resume)".
//
// A start or target that names no stage is drawn as a state named like a
// stage's, "s_" and the id with every character outside [A-Za-z0-9_]
// replaced, so no text in the definition can add lines of its own to the
// diagram. Labels are escaped too. A host that shows diagrams of files it
// did not write in a browser should still render them with Mermaid's
// securityLevel "strict".
func Mermaid(d *format.Definition, o Options) string {
	ids := stateIDs(d.Stages.Keys())
	sid := func(id string) string {
		if n, ok := ids[id]; ok {
			return n
		}
		return "s_" + sanitize(id)
	}
	lines := []string{"stateDiagram-v2"}
	for id, stage := range d.Stages.All() {
		lines = append(lines, `  state "`+quote(stageLabel(id, stage))+`" as `+sid(id))
	}
	// An empty on_cancel names no stage, so there is no cancel path to draw.
	if d.OnCancel != nil && *d.OnCancel != "" {
		lines = append(lines, `  state "cancel" as cancel`)
	}

	var links []string
	var touched []string
	seen := map[string]bool{}
	touch := func(id string) {
		if !seen[id] {
			seen[id] = true
			touched = append(touched, id)
		}
	}
	link := func(from, to, label string, taken bool) {
		text := label
		if taken {
			text = strings.TrimRightFunc("✓ "+label, jstext.IsSpace)
		}
		l := "  " + from + " --> " + to
		if text != "" {
			l += " : " + quote(text)
		}
		links = append(links, l)
	}

	link("[*]", sid(d.Start), "", false)
	for _, e := range checks.Edges(d) {
		taken := o.Taken[e.Key()]
		label := e.Outcome
		if e.Outcome == "next" && e.Synthetic {
			label = ""
		}
		if e.Guard != nil {
			label += " [" + guardText(*e.Guard) + "]"
		}
		switch {
		case e.Default:
			label += " (default)"
		case e.Resume:
			label += " ($resume)"
		}
		from := "cancel"
		if e.From != "*" {
			from = sid(e.From)
		}
		link(from, sid(e.To), label, taken)
		if taken {
			touch(e.From)
			touch(e.To)
		}
	}
	for id, stage := range d.Stages.All() {
		if end, ok := stage.(*format.EndStage); ok {
			link(sid(id), "[*]", string(end.Status), false)
		}
	}
	lines = append(lines, links...)

	lines = append(lines,
		"  classDef current fill:#fde68a,stroke:#b45309,stroke-width:2px",
		"  classDef taken fill:#d1fae5,stroke:#047857")
	var marked []string
	for _, id := range touched {
		if _, known := ids[id]; known && id != o.Current {
			marked = append(marked, sid(id))
		}
	}
	if len(marked) > 0 {
		lines = append(lines, "  class "+strings.Join(marked, ",")+" taken")
	}
	if _, known := ids[o.Current]; o.Current != "" && known {
		lines = append(lines, "  class "+sid(o.Current)+" current")
	}
	return strings.Join(lines, "\n") + "\n"
}
