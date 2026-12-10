package checks

import (
	"slices"
	"strings"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
)

// stageEndings are the endings an agent or action attempt can have that a
// retry may name, in the order messages list them.
var stageEndings = map[string][]format.RetryEnding{
	"agent":  {format.RetryNoResult, format.RetryLost, format.RetryTimeout, format.RetryTurnError},
	"action": {format.RetryTurnError, format.RetryTimeout},
}

func joinEndings(es []format.RetryEnding, sep string) string {
	parts := make([]string, len(es))
	for i, e := range es {
		parts[i] = string(e)
	}
	return strings.Join(parts, sep)
}

// failureFindings checks that a stage which can fail has somewhere to go once
// it is exhausted: its on_exhausted, the pipeline's supervisor (for every
// stage but the supervisor) or a failed end. A pipeline with a supervisor
// needs a failed end anyway, for the hand-off past its budget; that finding
// comes first. It also warns about a retry that never applies, one that
// names no ending or only endings its stage type never has (an action
// inheriting an agent's [no_result, lost] from defaults).
func failureFindings(l *format.Loaded) []diag.Finding {
	d := l.Def
	var out []diag.Finding
	report := func(sev diag.Severity, stage, message string) {
		out = append(out, diag.Finding{Check: "failure", Severity: sev, Stage: stage, Message: message})
	}
	_, hasFailedEnd := format.FailedEnd(d)
	if d.Supervisor != nil && !hasFailedEnd {
		report(diag.Error, "", "the pipeline has a supervisor but no failed end")
	}
	for id, stage := range d.Stages.All() {
		var retry *format.RetryPolicy
		switch s := stage.(type) {
		case *format.AgentStage:
			retry = &s.Retry
		case *format.ActionStage:
			retry = &s.Retry
		}
		if retry != nil && retry.Max > 0 {
			endings := stageEndings[stage.Type()]
			if len(retry.On) == 0 {
				report(diag.Warning, id, "stage "+id+": retry.max > 0 but retry.on is empty")
			} else if !slices.ContainsFunc(retry.On, func(e format.RetryEnding) bool { return slices.Contains(endings, e) }) {
				kind := stage.Type()
				report(diag.Warning, id, "stage "+id+": retry.on lists only "+joinEndings(retry.On, ", ")+
					", which an "+kind+" stage never ends with; an "+kind+" ends "+joinEndings(endings, " or "))
			}
		}
		if format.CanFail(stage) && format.OnExhausted(stage) == nil && !hasFailedEnd && !format.DefaultsToSupervisor(d, id) {
			report(diag.Error, id, "stage "+id+" can fail but the pipeline has no failed end")
		}
	}
	return out
}
