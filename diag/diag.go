// Package diag holds the diagnostic type that checks, host checks and
// reports share. It imports nothing from the module, so any package can use
// it without creating a cycle.
package diag

import (
	"encoding/json"
	"unicode/utf8"
)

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
// order and leaves stage out when it is empty. Strings are written as
// JSON.stringify writes them, so <, >, &, U+2028 and U+2029 are not
// escaped. encoding/json escapes them again in what MarshalJSON returns
// (an Encoder with SetEscapeHTML(false) still escapes U+2028 and U+2029),
// so output that must match the reference byte for byte writes these bytes
// itself.
func (f Finding) MarshalJSON() ([]byte, error) {
	b := []byte(`{"check":`)
	b = appendString(b, f.Check)
	b = append(b, `,"severity":`...)
	b = appendString(b, string(f.Severity))
	if f.Stage != "" {
		b = append(b, `,"stage":`...)
		b = appendString(b, f.Stage)
	}
	b = append(b, `,"message":`...)
	b = appendString(b, f.Message)
	return append(b, '}'), nil
}

// appendString appends s as a JSON string the way JSON.stringify writes
// it: only the quote, the backslash and control characters are escaped.
// Bytes that are not UTF-8 become U+FFFD, as encoding/json makes them.
func appendString(b []byte, s string) []byte {
	const hex = "0123456789abcdef"
	b = append(b, '"')
	for _, r := range s {
		switch r {
		case '"':
			b = append(b, '\\', '"')
		case '\\':
			b = append(b, '\\', '\\')
		case '\b':
			b = append(b, '\\', 'b')
		case '\f':
			b = append(b, '\\', 'f')
		case '\n':
			b = append(b, '\\', 'n')
		case '\r':
			b = append(b, '\\', 'r')
		case '\t':
			b = append(b, '\\', 't')
		default:
			if r < 0x20 {
				b = append(b, '\\', 'u', '0', '0', hex[r>>4], hex[r&0xf])
			} else {
				b = utf8.AppendRune(b, r)
			}
		}
	}
	return append(b, '"')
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
