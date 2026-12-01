// Package fields checks the fields and artifacts an agent passes when it
// completes a stage, with the messages the agent is shown when they are
// refused.
package fields

import (
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/jstext"
)

const (
	// MaxFieldsBytes is the largest a completion's fields and artifacts may
	// be together, written as JSON.
	MaxFieldsBytes = 64 * 1024
	// MaxArtifacts is the most artifacts one completion may name.
	MaxArtifacts = 64
	// MaxArtifactUnits is the longest artifact, in UTF-16 code units (a
	// JavaScript string's length): it names where a result lives.
	MaxArtifactUnits = 1024
	// MaxNoteBytes is the largest progress note.
	MaxNoteBytes = 64 * 1024
	// MaxFieldsTextBytes is the longest fields text a completion may
	// pass, before it is decoded: a bound on what decoding costs. The
	// fields are then held to MaxFieldsBytes as JSON.
	MaxFieldsTextBytes = 1024 * 1024
	// maxProblemsShown is how many validation problems a refusal lists.
	maxProblemsShown = 10
)

// ArtifactsNotStrings is the refusal for artifacts that are not a list of
// strings, for a caller that reads artifacts from untyped input.
const ArtifactsNotStrings = "artifacts must be a list of strings, each naming where a result lives"

// CheckArtifacts is the problem with a completion's artifacts, or "" when
// they are acceptable. Nil means none were given; an artifact's length is
// counted in UTF-16 code units.
func CheckArtifacts(artifacts []string) string {
	if len(artifacts) > MaxArtifacts {
		return "artifacts has " + strconv.Itoa(len(artifacts)) + " items; at most " + strconv.Itoa(MaxArtifacts) + " are allowed"
	}
	for i, a := range artifacts {
		if n := jstext.UnitLen(a); n > MaxArtifactUnits {
			return "artifacts[" + strconv.Itoa(i) + "] is " + strconv.Itoa(n) + " characters long; at most " + strconv.Itoa(MaxArtifactUnits) +
				" are allowed. An artifact names where a result lives, not the result itself"
		}
	}
	return ""
}

// CheckFields is the problem with fields for outcome, whose fields schema
// is schema (nil when the outcome declares none), or "" when they are
// acceptable. Fields is a decoded value (see format.DecodeJSON); only a
// *format.Object is an object. Artifacts, when not nil, count toward the
// 64 KiB budget, written as JSON as the fields are: a nil list is not
// counted, an empty one is.
//
// The error is set when the fields cannot be checked: the schema is one
// the validator refuses, the validation cannot finish (see
// format.CompiledSchema.Validate), or the value is not one JSON can write.
// The reference raises such a case as an exception, not as a refusal.
func CheckFields(outcome string, schema *format.Schema, fields any, artifacts []string) (string, error) {
	declared := brief.FieldsShorthand(schema)
	obj, ok := fields.(*format.Object)
	if !ok || obj == nil {
		return "fields must be an object; outcome " + outcome + " takes " + declared, nil
	}
	text, err := format.EncodeJSON(obj)
	if err != nil {
		return "", err
	}
	size := len(text)
	if artifacts != nil {
		list, err := format.EncodeJSON(artifacts)
		if err != nil {
			return "", err
		}
		size += len(list)
	}
	if size > MaxFieldsBytes {
		if artifacts == nil {
			return "fields are larger than 64 KiB; put large content in an artifact and pass its location. Outcome " + outcome + " takes " + declared, nil
		}
		return "fields and artifacts together are larger than 64 KiB as JSON; keep large content out of the completion and pass its location. Outcome " +
			outcome + " takes " + declared, nil
	}
	if schema == nil {
		if obj.Len() == 0 {
			return "", nil
		}
		return "outcome " + outcome + " declares no fields; pass {} or leave fields out", nil
	}
	problems, err := format.ValidateJSON(schema, obj, "")
	if err != nil {
		return "", err
	}
	if len(problems) == 0 {
		return "", nil
	}
	shown := strings.Join(problems[:min(len(problems), maxProblemsShown)], "; ")
	return "fields for outcome " + outcome + " are invalid: " + shown + ". Declared " + declared, nil
}
