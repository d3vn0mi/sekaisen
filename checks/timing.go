package checks

import (
	"strconv"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
)

const (
	minTurn   = time.Minute
	minRemind = time.Minute
)

// secs writes a duration in seconds as the reference implementation does,
// from whole milliseconds: 90s, 1.5s.
func secs(d time.Duration) string {
	return strconv.FormatFloat(float64(d.Milliseconds())/1000, 'f', -1, 64) + "s"
}

// timingFindings checks agent turn caps against the harness's (when the
// harness is known) and deadlines against turns.max minimum turns, and gate
// reminders against a minute and their timeout.
func timingFindings(l *format.Loaded, caps *adapter.Capabilities) []diag.Finding {
	d := l.Def
	var out []diag.Finding
	report := func(stage, message string) {
		out = append(out, diag.Finding{Check: "timing", Severity: diag.Error, Stage: stage, Message: message})
	}
	for id, stage := range d.Stages.All() {
		switch s := stage.(type) {
		case *format.AgentStage:
			if c := s.Turns.Cap; caps != nil && c != nil && *c > caps.TurnCap {
				report(id, "stage "+id+" turn cap "+secs(*c)+" is above the harness cap "+secs(caps.TurnCap))
			}
			deadline := s.Deadline
			if deadline == nil && d.Defaults != nil {
				deadline = d.Defaults.Deadline
			}
			// deadline < max minutes, without multiplying: max is unbounded.
			if deadline != nil && *deadline/minTurn < time.Duration(s.Turns.Max) {
				report(id, "stage "+id+" deadline "+secs(*deadline)+" is below "+strconv.Itoa(s.Turns.Max)+" turn(s) of "+secs(minTurn))
			}
		case *format.GateStage:
			if s.OnTimeout.Next != "" {
				continue
			}
			remind := s.OnTimeout.Remind
			if remind < minRemind {
				report(id, "stage "+id+" reminder "+secs(remind)+" is below "+secs(minRemind))
			} else if remind > s.Timeout {
				report(id, "stage "+id+" reminder "+secs(remind)+" is later than its timeout "+secs(s.Timeout))
			}
		}
	}
	return out
}
