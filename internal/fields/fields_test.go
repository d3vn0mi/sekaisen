package fields

import (
	"strconv"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
)

// Characters written as bytes, so the file holds only ASCII.
const (
	lineSeparator = "\xe2\x80\xa8"     // U+2028: three bytes, written raw by JSON.stringify
	emoji         = "\xf0\x9f\x98\x80" // U+1F600: two UTF-16 units
	loneSurrogate = "\xed\xa0\x80"     // U+D800 alone: one unit, written as \ud800
)

func value(t *testing.T, text string) any {
	t.Helper()
	v, err := format.DecodeJSON([]byte(text))
	if err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	return v
}

func schema(t *testing.T, text string) *format.Schema {
	t.Helper()
	o, ok := value(t, text).(*format.Object)
	if !ok {
		t.Fatalf("%s is not an object", text)
	}
	return o
}

// drafted is the shorthand {pr_url: string, summary: string?} as the
// loader turns it into a schema.
const drafted = `{"type":"object","properties":{"pr_url":{"type":"string"},"summary":{"type":"string"}},"required":["pr_url"],"additionalProperties":false}`

// prURL is the fields {"pr_url": s}.
func prURL(s string) any {
	o := format.NewObject()
	o.Set("pr_url", s)
	return o
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

func TestCheckFields(t *testing.T) {
	d := schema(t, drafted)
	var many strings.Builder
	many.WriteString(`{"type":"object","properties":{`)
	for i := range 12 {
		if i > 0 {
			many.WriteString(",")
		}
		many.WriteString(`"f` + strconv.Itoa(i) + `":{"type":"integer"}`)
	}
	many.WriteString(`},"required":["f0","f1","f2","f3","f4","f5","f6","f7","f8","f9","f10","f11"],"additionalProperties":false}`)
	form := schema(t, many.String())

	const (
		takes    = "fields must be an object; outcome drafted takes fields: pr_url: string, summary: string?"
		large    = "fields are larger than 64 KiB; put large content in an artifact and pass its location. Outcome drafted takes fields: pr_url: string, summary: string?"
		together = "fields and artifacts together are larger than 64 KiB as JSON; keep large content out of the completion and pass its location. Outcome drafted takes fields: pr_url: string, summary: string?"
	)
	cases := []struct {
		name      string
		outcome   string
		schema    *format.Schema
		fields    any
		artifacts []string
		want      string
	}{
		{"a list", "drafted", d, value(t, `["u"]`), nil, takes},
		{"a string", "drafted", d, "u", nil, takes},
		{"null", "drafted", d, nil, nil, takes},
		{"a number", "drafted", d, 3.0, nil, takes},
		{"a nil object", "drafted", d, (*format.Object)(nil), nil, takes},
		{"not an object, no fields declared", "pass", nil, nil, nil, "fields must be an object; outcome pass takes no fields"},
		{"over 64 KiB", "drafted", d, prURL(strings.Repeat("x", 64*1024)), nil, large},
		// {"pr_url":""} is 13 bytes, so 65,523 bytes of string reach the limit.
		{"64 KiB of < exactly", "drafted", d, prURL(strings.Repeat("<", 65523)), nil, ""},
		{"one < past 64 KiB", "drafted", d, prURL(strings.Repeat("<", 65524)), nil, large},
		{"64 KiB of U+2028 exactly", "drafted", d, prURL(strings.Repeat(lineSeparator, 21841)), nil, ""},
		{"one byte past", "drafted", d, prURL(strings.Repeat(lineSeparator, 21841) + "x"), nil, large},
		{"a lone surrogate is six bytes", "drafted", d, prURL(loneSurrogate + strings.Repeat("x", 65517)), nil, ""},
		{"a lone surrogate, one byte past", "drafted", d, prURL(loneSurrogate + strings.Repeat("x", 65518)), nil, large},
		{"empty artifacts count as []", "drafted", d, prURL(strings.Repeat("x", 65521)), []string{}, ""},
		{"empty artifacts, one byte past", "drafted", d, prURL(strings.Repeat("x", 65522)), []string{}, together},
		{"nil artifacts are not counted", "drafted", d, prURL(strings.Repeat("x", 65523)), nil, ""},
		{"fields and artifacts over 64 KiB", "drafted", d, prURL("u"), repeat(strings.Repeat("z", 1024), 64), together},
		{"fields and artifacts within 64 KiB", "drafted", d, prURL("u"), repeat(strings.Repeat("z", 1000), 64), ""},
		{"no fields declared, some given", "pass", nil, value(t, `{"note":"n"}`), nil, "outcome pass declares no fields; pass {} or leave fields out"},
		{"no fields declared, none given", "pass", nil, value(t, `{}`), nil, ""},
		{"valid", "drafted", d, value(t, `{"pr_url":"u","summary":"s"}`), nil, ""},
		{"missing", "drafted", d, value(t, `{}`), nil,
			"fields for outcome drafted are invalid: /pr_url: is required. Declared fields: pr_url: string, summary: string?"},
		{"extra", "drafted", d, value(t, `{"pr_url":"u","colour":"red"}`), nil,
			"fields for outcome drafted are invalid: /colour: unexpected property. Declared fields: pr_url: string, summary: string?"},
		{"wrong types", "drafted", d, value(t, `{"pr_url":3,"summary":null}`), nil,
			"fields for outcome drafted are invalid: /pr_url: must be string; /summary: must be string. Declared fields: pr_url: string, summary: string?"},
		{"the first ten problems", "form", form, value(t, `{}`), nil,
			"fields for outcome form are invalid: /f0: is required; /f1: is required; /f2: is required; /f3: is required; /f4: is required; /f5: is required; /f6: is required; /f7: is required; /f8: is required; /f9: is required. " +
				"Declared fields: f0: integer, f1: integer, f2: integer, f3: integer, f4: integer, f5: integer, f6: integer, f7: integer, f8: integer, f9: integer, f10: integer, f11: integer"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := CheckFields(c.outcome, c.schema, c.fields, c.artifacts)
			if err != nil {
				t.Fatalf("error: %v", err)
			}
			if got != c.want {
				t.Errorf("got %q\nwant %q", got, c.want)
			}
		})
	}
}

func TestCheckFieldsErrors(t *testing.T) {
	deep := `{}`
	for range 70 {
		deep = `{"a":` + deep + `}`
	}
	cases := []struct {
		name, schema string
		fields       any
		artifacts    []string
		want         string
	}{
		{"evaluation too deep", `{"type":"object","$defs":{"n":{"type":"object","properties":{"a":{"$ref":"#/$defs/n"}}}},"$ref":"#/$defs/n"}`,
			value(t, deep), nil, "/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a/a: schema nesting deeper than 64"},
		{"a schema the validator refuses", `{"type":"object","bogus":1}`, value(t, `{}`), nil, ": unsupported JSON Schema keyword: bogus"},
		{"fields JSON cannot write", drafted, objectWith("x", map[int]string{1: "a"}), nil, "/x: unsupported value of Go type map[int]string"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := CheckFields("drafted", schema(t, c.schema), c.fields, c.artifacts)
			if err == nil || got != "" {
				t.Fatalf("got %q, %v; want an error", got, err)
			}
			if !strings.HasSuffix(err.Error(), c.want) {
				t.Errorf("error %q does not end %q", err, c.want)
			}
		})
	}
}

func objectWith(k string, v any) *format.Object {
	o := format.NewObject()
	o.Set(k, v)
	return o
}

func TestCheckArtifacts(t *testing.T) {
	const tooLong = " characters long; at most 1024 are allowed. An artifact names where a result lives, not the result itself"
	many := make([]string, 65)
	for i := range many {
		many[i] = "a" + strconv.Itoa(i)
	}
	cases := []struct {
		name      string
		artifacts []string
		want      string
	}{
		{"nil", nil, ""},
		{"empty", []string{}, ""},
		{"64 items", many[:64], ""},
		{"65 items", many, "artifacts has 65 items; at most 64 are allowed"},
		{"the count is checked first", repeat(strings.Repeat("y", 2000), 65), "artifacts has 65 items; at most 64 are allowed"},
		{"1024 units", []string{strings.Repeat("y", 1024)}, ""},
		{"the first one too long", []string{"ok", strings.Repeat("y", 1025), strings.Repeat("y", 2000)}, "artifacts[1] is 1025" + tooLong},
		{"512 characters of two units", []string{strings.Repeat(emoji, 512)}, ""},
		{"513 characters of two units", []string{strings.Repeat(emoji, 513)}, "artifacts[0] is 1026" + tooLong},
		{"a lone surrogate is one unit", []string{loneSurrogate + strings.Repeat("a", 1023)}, ""},
		{"a lone surrogate, one unit past", []string{loneSurrogate + strings.Repeat("a", 1024)}, "artifacts[0] is 1025" + tooLong},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CheckArtifacts(c.artifacts); got != c.want {
				t.Errorf("got %q\nwant %q", got, c.want)
			}
		})
	}
	if ArtifactsNotStrings != "artifacts must be a list of strings, each naming where a result lives" {
		t.Errorf("ArtifactsNotStrings = %q", ArtifactsNotStrings)
	}
}
