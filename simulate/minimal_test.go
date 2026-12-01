package simulate

import (
	"context"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
)

func schema(t *testing.T, text string) *format.Schema {
	t.Helper()
	v, err := format.DecodeJSON([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return v.(*format.Object)
}

// minimalJSON is the minimal value of the schema, written as JSON.
func minimalJSON(t *testing.T, text string) string {
	t.Helper()
	v, err := minimalFields(context.Background(), schema(t, text))
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return jsonText(v)
}

func TestMinimalFields(t *testing.T) {
	for _, c := range []struct{ name, schema, want string }{
		// Scalars take their smallest value.
		{"string", `{"type":"string"}`, `"x"`},
		{"minLength", `{"type":"string","minLength":3}`, `"xxx"`},
		{"maxLength 0", `{"type":"string","maxLength":0}`, `""`},
		{"integer", `{"type":"integer"}`, `0`},
		{"integer minimum rounds up", `{"type":"integer","minimum":2.5}`, `3`},
		{"number minimum below 0", `{"type":"number","minimum":-4}`, `0`},
		{"number maximum below 0", `{"type":"number","maximum":-1}`, `-1`},
		{"integer maximum rounds down", `{"type":"integer","maximum":-1.5}`, `-2`},
		{"boolean", `{"type":"boolean"}`, `false`},
		{"type list", `{"type":["null","string"]}`, `null`},
		{"implied number", `{"minimum":2}`, `2`},
		{"implied array", `{"minItems":1}`, `["x"]`},
		{"no keywords", `{}`, `"x"`},
		// enum and const win.
		{"enum", `{"type":"string","enum":["b","a"]}`, `"b"`},
		{"const", `{"const":7}`, `7`},
		// Objects fill every required property, recursively.
		{"object", `{"type":"object","properties":{"pr_url":{"type":"string"},"summary":{"type":"string"},
			"meta":{"type":"object","properties":{"n":{"type":"integer","minimum":1}},"required":["n"]}},
			"required":["pr_url","meta"]}`, `{"pr_url":"x","meta":{"n":1}}`},
		// Arrays take minItems minimal items.
		{"array", `{"type":"array","items":{"type":"string"}}`, `[]`},
		{"minItems", `{"type":"array","items":{"type":"boolean"},"minItems":2}`, `[false,false]`},
		// Refs and the first branch of anyOf are followed.
		{"ref and anyOf", `{"type":"object","properties":{"a":{"$ref":"#/$defs/n"}},"required":["a"],
			"$defs":{"n":{"anyOf":[{"type":"integer"},{"type":"string"}]}}}`, `{"a":0}`},
		{"a pattern x matches", `{"type":"string","pattern":"^x$"}`, `"x"`},
		{"siblings hold inside the branch", `{"type":"object","properties":{"a":{"type":"integer"}},"required":["a"],
			"anyOf":[{"required":["a"]},{"required":["b"]}]}`, `{"a":0}`},
		{"branches in order", `{"type":"string","oneOf":[{"pattern":"^y$"},{"minLength":2}]}`, `"xx"`},
		{"enum beside minLength", `{"enum":["a","bb"],"minLength":2}`, `"bb"`},
		{"siblings beside a ref", `{"type":"object","properties":{"s":{"$ref":"#/$defs/text","minLength":3}},"required":["s"],
			"$defs":{"text":{"type":"string"}}}`, `{"s":"xxx"}`},
		{"additionalProperties", `{"type":"object","required":["n"],"additionalProperties":{"type":"integer","minimum":4}}`, `{"n":4}`},
		{"additionalProperties false", `{"type":"object","properties":{"n":{"type":"boolean"}},"required":["n"],"additionalProperties":false}`, `{"n":false}`},
		// A stricter bound beside a branch or a ref holds.
		{"stricter lower bound", `{"type":"string","minLength":3,"anyOf":[{"minLength":1}]}`, `"xxx"`},
		{"stricter target", `{"type":"object","properties":{"s":{"$ref":"#/$defs/text","minLength":1}},"required":["s"],
			"$defs":{"text":{"type":"string","minLength":3}}}`, `{"s":"xxx"}`},
		{"items conjoined", `{"type":"array","minItems":1,"items":{"type":"integer","minimum":3},"anyOf":[{"items":{"maximum":5}}]}`, `[3]`},
		{"upper bounds take the smaller", `{"type":"string","maxLength":4,"minLength":3,"anyOf":[{"maxLength":3}]}`, `"xxx"`},
		// required joins, enum intersects, a clashing keyword is tried both ways.
		{"required joins", `{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"integer"}},"required":["a"],
			"oneOf":[{"required":["b"]}]}`, `{"a":"x","b":0}`},
		{"enum intersects", `{"enum":["p","q"],"anyOf":[{"enum":["q","r"]}]}`, `"q"`},
		{"clash tried both ways", `{"type":"integer","anyOf":[{"type":["string","integer"]}]}`, `0`},
		{"same keyword joins once", `{"type":"integer","anyOf":[{"type":"integer","minimum":1}]}`, `1`},
		{"properties conjoined", `{"type":"object","required":["a"],"properties":{"a":{"type":"integer"}},
			"anyOf":[{"properties":{"a":{"minimum":2},"b":{"type":"string"}}}]}`, `{"a":2}`},
		// Each type of a type list is tried in order.
		{"type list with pattern", `{"type":["string","null"],"pattern":"^a"}`, `null`},
		{"type list order", `{"type":["integer","string"]}`, `0`},
	} {
		if got := minimalJSON(t, c.schema); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestMinimalFieldsErrors(t *testing.T) {
	for _, c := range []struct{ name, schema, want string }{
		{"a pattern the minimal string misses names the field",
			`{"type":"object","properties":{"url":{"type":"string","pattern":"^https://"}},"required":["url"]}`,
			"field url: no minimal string matches pattern ^https://"},
		{"at the top", `{"type":"string","pattern":"^y"}`, "the value: no minimal string matches pattern ^y"},
		{"any other constraint the value misses", `{"type":"integer","minimum":5,"maximum":4}`,
			"no minimal value satisfies the schema: : must be >= 5"},
		{"an unresolved ref", `{"type":"object","properties":{"a":{"$ref":"#/$defs/missing"}},"required":["a"]}`,
			"field a: unresolved $ref: #/$defs/missing"},
		{"every branch failing gives the first error", `{"anyOf":[{"type":"string","pattern":"^a"},{"type":"string","pattern":"^b"}]}`,
			"the value: no minimal string matches pattern ^a"},
	} {
		_, err := minimalFields(context.Background(), schema(t, c.schema))
		if err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	// Nesting past 64 levels is refused before the validator sees it.
	deep := strings.Repeat(`{"type":"array","minItems":1,"items":`, 70) + `{}` + strings.Repeat(`}`, 70)
	if _, err := minimalFields(context.Background(), schema(t, deep)); err == nil || !strings.Contains(err.Error(), "schema nesting deeper than 64") {
		t.Errorf("deep: err = %v", err)
	}
}
