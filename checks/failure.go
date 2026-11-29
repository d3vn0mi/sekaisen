package checks

import "github.com/d3vn0mi/sekaisen/format"

// canFail reports whether an attempt of the stage can end without one of its
// outcomes: an agent (an engine-classified ending), a check (an error or an
// undeclared outcome), an action (an error), and a wait until a rendered
// instant (one that does not parse). Once its retries are used up such a
// stage takes its on_exhausted, else the definition's first failed end.
func canFail(stage format.Stage) bool {
	switch s := stage.(type) {
	case *format.AgentStage, *format.CheckStage, *format.ActionStage:
		return true
	case *format.WaitStage:
		return s.Until != ""
	}
	return false
}

// onExhausted is the stage's own on_exhausted, nil for a stage type that has
// none.
func onExhausted(stage format.Stage) *string {
	switch s := stage.(type) {
	case *format.AgentStage:
		return s.OnExhausted
	case *format.ActionStage:
		return s.OnExhausted
	}
	return nil
}

// failedEnd is the id of the definition's first end stage with status
// failed, and whether there is one.
func failedEnd(d *format.Definition) (string, bool) {
	for id, stage := range d.Stages.All() {
		if e, ok := stage.(*format.EndStage); ok && e.Status == "failed" {
			return id, true
		}
	}
	return "", false
}
