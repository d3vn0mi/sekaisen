// Package diag holds the diagnostic type that checks, host checks and
// reports share. It imports nothing from the module, so any package can use
// it without creating a cycle.
package diag

import "encoding/json"

// Severity ranks a finding.
type Severity string

// The severities a finding carries.
const (
	Error   Severity = "error"
	Warning Severity = "warning"
	Info    Severity = "info"
)

// Finding is one problem or remark about a definition.
type Finding struct {
	// Check names the check that found it: "schema", "references", "graph",
	// "termination", "policy", "timing", "failure", or a host check's name.
	Check    string
	Severity Severity
	// Stage is empty when the finding is about the whole definition.
	Stage   string
	Message string
}

// MarshalJSON writes {"check","severity","stage"?,"message"} in that key
// order and leaves stage out when it is empty.
func (f Finding) MarshalJSON() ([]byte, error) {
	type withStage struct {
		Check    string   `json:"check"`
		Severity Severity `json:"severity"`
		Stage    string   `json:"stage"`
		Message  string   `json:"message"`
	}
	type withoutStage struct {
		Check    string   `json:"check"`
		Severity Severity `json:"severity"`
		Message  string   `json:"message"`
	}
	if f.Stage == "" {
		return json.Marshal(withoutStage{f.Check, f.Severity, f.Message})
	}
	return json.Marshal(withStage(f))
}

// UnmarshalJSON reads the form MarshalJSON writes; key order does not matter.
func (f *Finding) UnmarshalJSON(data []byte) error {
	var raw struct {
		Check    string   `json:"check"`
		Severity Severity `json:"severity"`
		Stage    string   `json:"stage"`
		Message  string   `json:"message"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*f = Finding{Check: raw.Check, Severity: raw.Severity, Stage: raw.Stage, Message: raw.Message}
	return nil
}

// HasErrors reports whether any finding is an error.
func HasErrors(findings []Finding) bool {
	for _, f := range findings {
		if f.Severity == Error {
			return true
		}
	}
	return false
}
