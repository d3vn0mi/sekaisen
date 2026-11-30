package engine

import (
	"math"

	"github.com/d3vn0mi/sekaisen/format"
)

// sessionKey is the session an agent stage's turns run under:
// run:<run>:<agent> for session run, and project:<project>:<agent> for
// session project, where project is the run's project input when it is a
// string or a number, else the run id. inputs are the run's decoded inputs.
func sessionKey(runID string, inputs any, st *format.AgentStage) string {
	if st.Session != format.SessionProject {
		return "run:" + runID + ":" + st.Agent
	}
	scope := runID
	if v, ok := descend(inputs, "project"); ok {
		switch p := v.(type) {
		case string:
			scope = p
		case float64:
			scope = numberText(p)
		}
	}
	return "project:" + scope + ":" + st.Agent
}

// numberText is a number as JavaScript's String writes it.
func numberText(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	b, _ := format.EncodeJSON(f) // a finite number always writes, as String writes it
	return string(b)
}
