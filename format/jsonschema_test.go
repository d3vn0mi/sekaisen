package format

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/schema"
)

// val decodes a value written as YAML or JSON.
func val(t *testing.T, text string) any {
	t.Helper()
	v, err := DecodeYAML([]byte(text))
	if err != nil {
		t.Fatalf("decode %q: %v", text, err)
	}
	return v
}

// sch decodes a schema written as YAML or JSON.
func sch(t *testing.T, text string) *Schema {
	t.Helper()
	o, ok := val(t, text).(*Object)
	if !ok {
		t.Fatalf("%q is not an object", text)
	}
	return o
}

// validate is ValidateJSON with an empty path that fails the test on an
// error.
func validate(t *testing.T, schemaText string, v any) []string {
	t.Helper()
	problems, err := ValidateJSON(sch(t, schemaText), v, "")
	if err != nil {
		t.Fatalf("validate against %s: %v", schemaText, err)
	}
	return problems
}

func wantProblems(t *testing.T, got []string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(got, want) {
		t.Errorf("problems %q, want %q", got, want)
	}
}

func wantError(t *testing.T, err error, re string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want %s", re)
	}
	if !regexp.MustCompile(re).MatchString(err.Error()) {
		t.Errorf("error %q, want %s", err, re)
	}
}

func TestValidateSchemaPointers(t *testing.T) {
	wantProblems(t, validate(t, `{type: object, properties: {a: {type: integer}}}`, val(t, `{a: x}`)), "/a: must be integer")
	wantProblems(t, validate(t, `{type: object}`, 3.0), ": must be object")
	wantProblems(t, validate(t, `{properties: {"a/b~c": {type: string}}}`, val(t, `{"a/b~c": 1}`)), "/a~1b~0c: must be string")
	problems, err := ValidateJSON(sch(t, `{type: string}`), 1.0, "/x")
	if err != nil {
		t.Fatal(err)
	}
	wantProblems(t, problems, "/x: must be string")
}

func TestValidateSchemaObjects(t *testing.T) {
	closed := `{type: object, properties: {a: {type: string}}, required: [a], additionalProperties: false}`
	wantProblems(t, validate(t, closed, val(t, `{a: x}`)))
	wantProblems(t, validate(t, closed, val(t, `{}`)), "/a: is required")
	wantProblems(t, validate(t, closed, val(t, `{a: x, b: 1}`)), "/b: unexpected property")
	wantProblems(t, validate(t, `{additionalProperties: {type: number}}`, val(t, `{a: 1, b: x}`)), "/b: must be number")
}

func TestValidateSchemaComposition(t *testing.T) {
	oneOf := `{oneOf: [{type: string}, {type: integer}]}`
	wantProblems(t, validate(t, oneOf, "x"))
	wantProblems(t, validate(t, oneOf, 2.0))
	wantProblems(t, validate(t, oneOf, true), ": must match exactly one of oneOf (matched 0)")
	wantProblems(t, validate(t, `{oneOf: [{type: integer}, {type: number}]}`, 2.0), ": must match exactly one of oneOf (matched 2)")
	anyOf := `{anyOf: [{type: string}, {type: integer}]}`
	wantProblems(t, validate(t, anyOf, 2.0))
	wantProblems(t, validate(t, anyOf, nil), ": must match at least one of anyOf")
}

func TestValidateSchemaRefs(t *testing.T) {
	s := `{$defs: {name: {type: string, minLength: 1}}, type: object, properties: {n: {$ref: "#/$defs/name"}}}`
	wantProblems(t, validate(t, s, val(t, `{n: ok}`)))
	wantProblems(t, validate(t, s, val(t, `{n: ""}`)), "/n: must have at least 1 characters")
	_, err := ValidateJSON(sch(t, `{$ref: "#/$defs/missing"}`), 1.0, "")
	wantError(t, err, `^/\$ref: unresolved \$ref: #/\$defs/missing$`)
	_, err = ValidateJSON(sch(t, `{$ref: "http://x/y"}`), 1.0, "")
	wantError(t, err, `^/\$ref: unsupported \$ref: http://x/y \(only #/\$defs/<name>\)$`)
}

func TestValidateSchemaUnknownKeyword(t *testing.T) {
	_, err := ValidateJSON(sch(t, `{format: email}`), "a", "")
	wantError(t, err, `^: unsupported JSON Schema keyword: format$`)
	_, err = ValidateJSON(sch(t, `{properties: {a: {exclusiveMinimum: 1}}}`), val(t, `{a: 1}`), "")
	wantError(t, err, `^/properties/a: unsupported JSON Schema keyword: exclusiveMinimum$`)
}

func TestValidateSchemaEnumConst(t *testing.T) {
	wantProblems(t, validate(t, `{enum: [a, {x: 1}]}`, val(t, `{x: 1}`)))
	wantProblems(t, validate(t, `{enum: [a, b]}`, "c"), `: must be one of ["a","b"]`)
	wantProblems(t, validate(t, `{const: [1, 2]}`, val(t, `[1, 2]`)))
	wantProblems(t, validate(t, `{const: [1, 2]}`, val(t, `[1, 3]`)), ": must equal [1,2]")
	// Objects compare by keys in any order; a null const still counts.
	wantProblems(t, validate(t, `{const: {a: 1, b: [x]}}`, val(t, `{b: [x], a: 1}`)))
	wantProblems(t, validate(t, `{const: {a: 1}}`, val(t, `{a: 1, b: 2}`)), `: must equal {"a":1}`)
	wantProblems(t, validate(t, `{const: null}`, 0.0), ": must equal null")
	wantProblems(t, validate(t, `{const: null}`, nil))
	wantProblems(t, validate(t, `{enum: [.nan]}`, val(t, `.nan`)), ": must be one of [null]")
}

func TestValidateSchemaBounds(t *testing.T) {
	wantProblems(t, validate(t, `{minimum: 2}`, 1.0), ": must be >= 2")
	wantProblems(t, validate(t, `{maximum: 2}`, 3.0), ": must be <= 2")
	wantProblems(t, validate(t, `{maximum: 0.000001}`, 1.0), ": must be <= 0.000001")
	wantProblems(t, validate(t, `{minimum: 1e21}`, 1.0), ": must be >= 1e+21")
	wantProblems(t, validate(t, `{maxLength: 2}`, "abc"), ": must have at most 2 characters")
	wantProblems(t, validate(t, `{pattern: "^a+$"}`, "b"), ": must match pattern ^a+$")
	wantProblems(t, validate(t, `{minItems: 2}`, val(t, `[1]`)), ": must have at least 2 items")
	wantProblems(t, validate(t, `{maxItems: 1}`, val(t, `[1, 2]`)), ": must have at most 1 items")
	wantProblems(t, validate(t, `{items: {type: integer}}`, val(t, `[1, x]`)), "/1: must be integer")
	// Bounds of one kind leave values of another alone.
	wantProblems(t, validate(t, `{minimum: 2, minLength: 9, minItems: 9}`, val(t, `{}`)))
}

// Lengths count code points, as the reference's [...value].length does,
// not bytes and not UTF-16 code units.
func TestValidateSchemaLengthInCodePoints(t *testing.T) {
	wantProblems(t, validate(t, `{maxLength: 1}`, "😀"))
	wantProblems(t, validate(t, `{maxLength: 1}`, "é"))
	wantProblems(t, validate(t, `{minLength: 2}`, "😀"), ": must have at least 2 characters")
	wantProblems(t, validate(t, `{maxLength: 3}`, "a😀b"))
	wantProblems(t, validate(t, `{maxLength: 2}`, "a😀b"), ": must have at most 2 characters")
}

func TestValidateSchemaTypes(t *testing.T) {
	cases := []struct {
		schema string
		value  any
		ok     bool
	}{
		{`{type: integer}`, 1.5, false},
		{`{type: integer}`, 2.0, true},
		{`{type: integer}`, val(t, `.inf`), false},
		{`{type: number}`, 1.5, true},
		{`{type: number}`, val(t, `.inf`), false},
		{`{type: number}`, val(t, `.nan`), false},
		{`{type: object}`, val(t, `[]`), false},
		{`{type: array}`, val(t, `[]`), true},
		{`{type: "null"}`, nil, true},
		{`{type: object}`, nil, false},
		{`{type: boolean}`, false, true},
		{`{type: [string, "null"]}`, nil, true},
	}
	for _, c := range cases {
		got := validate(t, c.schema, c.value)
		if (len(got) == 0) != c.ok {
			t.Errorf("%s on %v: %q", c.schema, c.value, got)
		}
	}
	wantProblems(t, validate(t, `{type: [string, "null"]}`, 1.0), ": must be string or null")
	// A type mismatch stops the node's other keywords.
	wantProblems(t, validate(t, `{type: string, enum: [a]}`, 1.0), ": must be string")
}

func TestValidateSchemaPropertyNames(t *testing.T) {
	s := `{type: object, propertyNames: {pattern: "^[a-z]+$", maxLength: 5}}`
	wantProblems(t, validate(t, s, val(t, `{ok: 1, fine: 2}`)))
	wantProblems(t, validate(t, s, val(t, `{ok: 1, Bad: 2, toolong: 3}`)),
		"/Bad: property name must match pattern ^[a-z]+$",
		"/toolong: property name must have at most 5 characters")
	wantProblems(t, validate(t, s, "not an object"), ": must be object")
	wantError(t, checkSchema(sch(t, `{propertyNames: {pattern: "(a+)+"}}`)), `^/propertyNames/pattern: pattern has nested quantifiers`)
	wantError(t, checkSchema(sch(t, `{propertyNames: 3}`)), `^/propertyNames: must be a schema`)
}

func TestValidateSchemaAnnotations(t *testing.T) {
	wantProblems(t, validate(t, `{title: t, description: d, default: 1}`, 5.0))
}

func TestSupportedKeywords(t *testing.T) {
	want := []string{
		"type", "properties", "required", "additionalProperties", "propertyNames", "items",
		"enum", "const", "oneOf", "anyOf", "minimum", "maximum", "minLength", "maxLength",
		"pattern", "minItems", "maxItems", "$ref", "$defs", "description", "title", "default",
	}
	if !slices.Equal(supportedKeywords, want) {
		t.Errorf("supportedKeywords = %q", supportedKeywords)
	}
}

func TestFieldsShorthandValidates(t *testing.T) {
	s, err := fieldsShorthandToSchema(sch(t, `{issue: integer, note: "string?"}`))
	if err != nil {
		t.Fatal(err)
	}
	check := func(v string, want ...string) {
		t.Helper()
		got, err := ValidateJSON(s, val(t, v), "")
		if err != nil {
			t.Fatal(err)
		}
		wantProblems(t, got, want...)
	}
	check(`{issue: 3}`)
	check(`{issue: 3, note: n}`)
	check(`{issue: 3, extra: 1}`, "/extra: unexpected property")
	check(`{}`, "/issue: is required")

	every, err := fieldsShorthandToSchema(sch(t, `{s: string, i: integer, n: number, b: boolean, o: object, a: array, l: "string[]", m: "string[]?"}`))
	if err != nil {
		t.Fatal(err)
	}
	ok := `{s: "", i: 1, n: 1.5, b: false, o: {}, a: [], l: [x]}`
	if got, _ := ValidateJSON(every, val(t, ok), ""); len(got) != 0 {
		t.Errorf("valid fields: %q", got)
	}
	got, _ := ValidateJSON(every, val(t, `{s: "", i: 1, n: 1.5, b: false, o: {}, a: [], l: [1]}`), "")
	wantProblems(t, got, "/l/0: must be string")
}

// A field named __proto__ is a field like any other. The reference drops it
// from properties, so it never validates there; that bug is not ported.
func TestProtoFieldValidates(t *testing.T) {
	s, err := fieldsShorthandToSchema(sch(t, `{__proto__: integer, note: "string?"}`))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		value string
		want  []string
	}{
		{`{__proto__: 3}`, nil},
		{`{__proto__: x}`, []string{"/__proto__: must be integer"}},
		{`{note: n}`, []string{"/__proto__: is required"}},
		{`{__proto__: 3, other: 1}`, []string{"/other: unexpected property"}},
	}
	for _, c := range cases {
		got, err := ValidateJSON(s, val(t, c.value), "")
		if err != nil {
			t.Fatal(err)
		}
		wantProblems(t, got, c.want...)
	}
	explicit := sch(t, `{type: object, properties: {__proto__: {type: string}}, required: [__proto__]}`)
	got, err := ValidateJSON(explicit, val(t, `{__proto__: 1}`), "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblems(t, got, "/__proto__: must be string")
}

func TestCheckSchemaWholeSchema(t *testing.T) {
	_, err := ValidateJSON(sch(t, `{properties: {opt: {format: x}}}`), val(t, `{}`), "")
	wantError(t, err, `^/properties/opt: unsupported JSON Schema keyword: format`)
	_, err = ValidateJSON(sch(t, `{$defs: {u: {format: x}}}`), 1.0, "")
	wantError(t, err, `^/\$defs/u: unsupported JSON Schema keyword: format`)
	_, err = ValidateJSON(sch(t, `{anyOf: [{type: string}, {format: x}]}`), "s", "")
	wantError(t, err, `^/anyOf/1: unsupported JSON Schema keyword: format`)
	_, err = ValidateJSON(sch(t, `{type: [string, bogus]}`), "s", "")
	wantError(t, err, `^/type: unsupported JSON Schema type: bogus`)
}

func TestCheckSchemaMalformed(t *testing.T) {
	wantError(t, checkSchema(nil), `^: must be a schema object`)
	cases := []struct{ schema, re string }{
		{`{properties: {a: null}}`, `^/properties/a: must be a schema object`},
		{`{required: 3}`, `^/required: must be an array of strings`},
		{`{required: ab}`, `^/required: must be an array of strings`},
		{`{required: [a, 1]}`, `^/required: must be an array of strings`},
		{`{enum: x}`, `^/enum: must be an array`},
		{`{minLength: "3"}`, `^/minLength: must be a non-negative integer`},
		{`{maxItems: -1}`, `^/maxItems: must be a non-negative integer`},
		{`{maxLength: 1.5}`, `^/maxLength: must be a non-negative integer`},
		{`{minimum: "1"}`, `^/minimum: must be a number`},
		{`{maximum: .inf}`, `^/maximum: must be a number`},
		{`{properties: []}`, `^/properties: must be an object of schemas`},
		{`{$defs: 1}`, `^/\$defs: must be an object of schemas`},
		{`{items: [{type: string}]}`, `^/items: must be a schema`},
		{`{oneOf: {}}`, `^/oneOf: must be an array of schemas`},
		{`{anyOf: 1}`, `^/anyOf: must be an array of schemas`},
		{`{$ref: "#/$defs/nope"}`, `^/\$ref: unresolved \$ref`},
		{`{$ref: 5}`, `^/\$ref: must be a string`},
		{`{pattern: 5}`, `^/pattern: must be a string`},
		{`{type: []}`, `^/type: must be a type name or a non-empty array`},
		{`{type: [5]}`, `^/type: must be a type name or an array of them`},
		{`{additionalProperties: null}`, `^/additionalProperties: must be a schema object`},
		// The first problem in keyword order is the one reported.
		{`{format: 1, type: 5}`, `^: unsupported JSON Schema keyword: format`},
		{`{type: 5, required: 3}`, `^/type: must be a type name or an array of them`},
		// An array $defs has its index, so the $ref resolves and the $defs is refused.
		{`{$ref: "#/$defs/0", $defs: [{}]}`, `^/\$defs: must be an object of schemas`},
		{`{$ref: "#/$defs/1", $defs: [{}]}`, `^/\$ref: unresolved \$ref`},
		// $defs is looked up as JavaScript's Object.hasOwn does.
		{`{$ref: "#/$defs/length", $defs: []}`, `^/\$defs: must be an object of schemas`},
		{`{$ref: "#/$defs/0", $defs: abc}`, `^/\$defs: must be an object of schemas`},
		{`{$ref: "#/$defs/length", $defs: ab}`, `^/\$defs: must be an object of schemas`},
		{`{$ref: "#/$defs/2", $defs: ab}`, `^/\$ref: unresolved \$ref: #/\$defs/2`},
		{`{$ref: "#/$defs/0", $defs: ""}`, `^/\$ref: unresolved \$ref: #/\$defs/0`},
		{`{$ref: "#/$defs/x", $defs: 5}`, `^/\$ref: unresolved \$ref: #/\$defs/x`},
		{`{$ref: "#/$defs/x", $defs: 0}`, `^/\$ref: unresolved \$ref: #/\$defs/x`},
		{`{$ref: "#/$defs/x", $defs: true}`, `^/\$ref: unresolved \$ref: #/\$defs/x`},
		{`{$ref: "#/$defs/x", $defs: null}`, `^/\$ref: unresolved \$ref: #/\$defs/x`},
	}
	for _, c := range cases {
		wantError(t, checkSchema(sch(t, c.schema)), c.re)
	}
	if err := checkSchema(sch(t, `{minLength: 0, maxItems: 1e300, minimum: -1.5, additionalProperties: true}`)); err != nil {
		t.Errorf("valid schema refused: %v", err)
	}
}

func TestPatternECMASemantics(t *testing.T) {
	wantProblems(t, validate(t, `{pattern: "a{"}`, "a{"))
	wantProblems(t, validate(t, `{pattern: '\_'}`, "_"))
	wantError(t, checkSchema(sch(t, `{pattern: "("}`)), `^/pattern: invalid pattern: `)
	// `$` is the end of the text only, `.` excludes line terminators.
	wantProblems(t, validate(t, `{pattern: "^[a-z]+$"}`, "abc\n"), ": must match pattern ^[a-z]+$")
	wantProblems(t, validate(t, `{pattern: "^.$"}`, "\r"), ": must match pattern ^.$")
	// Matching runs over UTF-16 code units, as JavaScript's does.
	wantProblems(t, validate(t, `{pattern: "^..$"}`, "😀"))
	wantProblems(t, validate(t, `{pattern: "^.$"}`, "😀"), ": must match pattern ^.$")
	// The engine's text is the schema's pattern, not the rewritten one.
	err := checkSchema(sch(t, `{pattern: "(é"}`))
	wantError(t, err, "^/pattern: invalid pattern: .*`\\(é`$")
	err = checkSchema(sch(t, `{pattern: "(?i)a"}`))
	wantError(t, err, "^/pattern: invalid pattern: invalid group in `\\(\\?i\\)a`$")
}

func TestPatternBackreference(t *testing.T) {
	s := `{pattern: '^(a|b)\1$'}`
	if err := checkSchema(sch(t, s)); err != nil {
		t.Fatal(err)
	}
	wantProblems(t, validate(t, s, "aa"))
	wantProblems(t, validate(t, s, "bb"))
	wantProblems(t, validate(t, s, "ab"), `: must match pattern ^(a|b)\1$`)
	// A reference to a group that has not matched matches the empty text.
	wantProblems(t, validate(t, `{pattern: '^\1(a)$'}`, "a"))
	wantProblems(t, validate(t, `{pattern: '^(?<q>["'']).*\k<q>$'}`, `"x"`))
	wantProblems(t, validate(t, `{pattern: '^(?<q>["'']).*\k<q>$'}`, `"x'`), `: must match pattern ^(?<q>["']).*\k<q>$`)
}

func TestPatternNestedQuantifiers(t *testing.T) {
	for _, p := range []string{"^(a+)+$", "(a*)*", "(a|b+)*", "(?:x+){2,}", "(a|b*){2,}", "((a+))+"} {
		wantError(t, checkSchema(sch(t, fmt.Sprintf("{pattern: %q}", p))), `^/pattern: pattern has nested quantifiers$`)
	}
	for _, p := range []string{"^(ab)+$", "^[a+]+$", "a+b*", "^(a|b)*c+$", `\(a+\)+`, "(a+)", "(a+)?", "(a{2})", "(a+){", `[\]+]+`} {
		if err := checkSchema(sch(t, fmt.Sprintf("{pattern: %q}", p))); err != nil {
			t.Errorf("%s refused: %v", p, err)
		}
	}
	// Refused when the schema is compiled, before anything is matched.
	_, err := ValidateJSON(sch(t, `{pattern: "^(a+)+$"}`), strings.Repeat("a", 40)+"!", "")
	if err == nil {
		t.Error("nested quantifier validated")
	}
}

// A pattern that passes the nested-quantifier scan and still backtracks
// exponentially stops at the match timeout and fails the validation.
func TestPatternTimeout(t *testing.T) {
	s := sch(t, `{type: object, properties: {a: {pattern: "^(a|aa)*$"}, b: {type: string}}}`)
	value := NewObject()
	value.Set("a", strings.Repeat("a", 60)+"!")
	value.Set("b", 1.0)
	// About 2^40 steps: the match cannot finish, however fast the machine,
	// so the timeout always fires.
	got, err := ValidateJSON(s, value, "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblems(t, got,
		"/a: could not be matched against pattern ^(a|aa)*$ within 100ms",
		"/b: must be string")
}

// The matches of one validation share a budget: once they have taken
// ValidationBudget in all, the validation stops with one problem instead of
// running a match per string. The clock is a fake that advances 150ms at
// every read, so each match costs 150ms; the test depends on no real time.
func TestPatternBudget(t *testing.T) {
	c, err := CompileSchema(sch(t, `{type: array, items: {pattern: "^a$"}}`))
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	base := time.Unix(0, 0)
	c.now = func() time.Time {
		reads++
		return base.Add(time.Duration(reads) * 150 * time.Millisecond)
	}
	many := make([]any, 50)
	for i := range many {
		many[i] = "a"
	}
	got, err := c.Validate(many, "/fields")
	if err != nil {
		t.Fatal(err)
	}
	wantProblems(t, got, "/fields: could not be validated within 1s: pattern matching took too long")
	// Seven matches take 1050ms; the eighth is not run. The clock is read
	// around each match only, so walking the value costs nothing.
	if reads != 14 {
		t.Errorf("the clock was read %d times, want 14 (7 matches)", reads)
	}
	// The budget belongs to one validation: the next one starts afresh.
	reads = 0
	got, err = c.Validate(many[:7], "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblems(t, got)
	if reads != 14 {
		t.Errorf("the clock was read %d times, want 14", reads)
	}
	// Without a fake clock the budget reads the real one.
	c.now = nil
	got, err = c.Validate([]any{"a", "b"}, "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblems(t, got, "/1: must match pattern ^a$")
}

func TestValidateSchemaRefCycle(t *testing.T) {
	s := sch(t, `{$defs: {a: {$ref: "#/$defs/b"}, b: {$ref: "#/$defs/a"}}, $ref: "#/$defs/a"}`)
	_, err := ValidateJSON(s, 1.0, "")
	wantError(t, err, `^: \$ref cycle at #/\$defs/a$`)
}

func TestValidateSchemaRecursive(t *testing.T) {
	s := sch(t, `{$defs: {node: {type: object, properties: {kids: {type: array, items: {$ref: "#/$defs/node"}}}, additionalProperties: false}}, $ref: "#/$defs/node"}`)
	got, err := ValidateJSON(s, val(t, `{kids: [{kids: [{}]}, {kids: [{x: 1}]}]}`), "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblems(t, got, "/kids/1/kids/0/x: unexpected property")
}

func TestValidateSchemaDepth(t *testing.T) {
	s := sch(t, `{$defs: {n: {type: object, properties: {c: {$ref: "#/$defs/n"}}}}, $ref: "#/$defs/n"}`)
	v := NewObject()
	for range 100 {
		outer := NewObject()
		outer.Set("c", v)
		v = outer
	}
	_, err := ValidateJSON(s, v, "")
	wantError(t, err, `schema nesting deeper than 64$`)

	deep := sch(t, `{type: string}`)
	for range 70 {
		outer := NewObject()
		outer.Set("items", deep)
		deep = outer
	}
	wantError(t, checkSchema(deep), `^(/items){65}: schema nesting deeper than 64$`)
	// 64 levels are fine.
	deep = sch(t, `{type: string}`)
	for range 64 {
		outer := NewObject()
		outer.Set("items", deep)
		deep = outer
	}
	if err := checkSchema(deep); err != nil {
		t.Error(err)
	}
}

func TestValidateSchemaStepBudget(t *testing.T) {
	defs := NewObject()
	for i := range 22 {
		d := NewObject()
		if i == 21 {
			d.Set("type", "string")
		} else {
			ref := NewObject()
			ref.Set("$ref", fmt.Sprintf("#/$defs/d%d", i+1))
			d.Set("oneOf", []any{ref, ref})
		}
		defs.Set(fmt.Sprintf("d%d", i), d)
	}
	s := NewObject()
	s.Set("$defs", defs)
	s.Set("$ref", "#/$defs/d0")
	_, err := ValidateJSON(s, "x", "")
	wantError(t, err, `^: schema evaluation too large \(over 100000 steps\)$`)

	items := sch(t, `{type: array, items: {type: object, properties: {id: {type: integer}, name: {type: string}}, required: [id]}}`)
	value := make([]any, 1000)
	for i := range value {
		o := NewObject()
		o.Set("id", float64(i))
		o.Set("name", "n")
		value[i] = o
	}
	got, err := ValidateJSON(items, value, "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblems(t, got)
}

// anyOf stops at its first match, as the reference's Array.some does, so
// the step budget counts only the branches it tried.
func TestValidateAnyOfStopsAtFirstMatch(t *testing.T) {
	value := make([]any, MaxValidationSteps-1)
	for i := range value {
		value[i] = 0.0
	}
	got, err := ValidateJSON(sch(t, `{anyOf: [{}, {items: {}}]}`), value, "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblems(t, got)
	_, err = ValidateJSON(sch(t, `{anyOf: [{items: {}}, {}]}`), value, "")
	wantError(t, err, `^/99998: schema evaluation too large \(over 100000 steps\)$`)
}

// formatSchema is the format 1 schema as a decoded value.
func formatSchema(t *testing.T) *Schema {
	t.Helper()
	v, err := DecodeYAML(schema.Format1())
	if err != nil {
		t.Fatal(err)
	}
	return v.(*Object)
}

// The 100,000-step limit stops at the very value where the reference stops:
// the schema-steps golden validates its one stage on its own, as the loader
// does, and gives up at tools/99992.
func TestValidateSchemaStepsGolden(t *testing.T) {
	b, err := os.ReadFile("../testdata/ts-golden-src/schema-steps/pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc := val(t, string(b)).(*Object)
	stage := doc.at("stages").(*Object).at("a")
	wrapper := NewObject()
	wrapper.Set("$ref", "#/$defs/"+stageKinds["agent"].def)
	wrapper.Set("$defs", formatSchema(t).at("$defs"))
	_, err = ValidateJSON(wrapper, stage, "/stages/a")
	golden := readJSONStrings(t, "../testdata/ts-golden/negative/schema-steps/problems.json")
	if err == nil || len(golden) != 1 || "schema: "+err.Error() != golden[0] {
		t.Errorf("error %v, golden %q", err, golden)
	}
}

func TestFormatSchemaIsSupported(t *testing.T) {
	if err := checkSchema(formatSchema(t)); err != nil {
		t.Fatal(err)
	}
}

func TestFormatSchemaValidatesFixture(t *testing.T) {
	b, err := os.ReadFile(reviewLoop)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ValidateJSON(formatSchema(t), val(t, string(b)), "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblems(t, got)
}

func TestFormatSchemaRejectsBrokenDocuments(t *testing.T) {
	b, err := os.ReadFile(reviewLoop)
	if err != nil {
		t.Fatal(err)
	}
	good := func() *Object { return val(t, string(b)).(*Object) }
	stages := func(d *Object) *Object { return d.at("stages").(*Object) }
	broken := map[string]func(d *Object){
		"format 2":        func(d *Object) { d.Set("format", 2.0) },
		"extra key":       func(d *Object) { d.Set("extra", true) },
		"agent, no brief": func(d *Object) { d.Set("stages", sch(t, `{s: {type: agent, agent: a}}`)) },
		"end paused":      func(d *Object) { d.Set("stages", sch(t, `{s: {type: end, status: paused}}`)) },
		"deadline soon":   func(d *Object) { d.Set("defaults", sch(t, `{deadline: soon}`)) },
		"id Review":       func(d *Object) { d.Set("id", "Review") },
		"stage Not-an-id": func(d *Object) { stages(d).Set("Not-an-id", stages(d).at("done")) },
		"outcome OK": func(d *Object) {
			stages(d).Set("probe", sch(t, `{type: check, check: demo.probe, outcomes: {OK: done}}`))
		},
		"agent drafter.bt": func(d *Object) { stages(d).at("draft").(*Object).Set("agent", "drafter.bot") },
	}
	fs := formatSchema(t)
	for name, change := range broken {
		d := good()
		change(d)
		got, err := ValidateJSON(fs, d, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 {
			t.Errorf("%s: validated", name)
		}
	}
}

// One compiled schema serves many validations at once.
func TestCompiledSchemaConcurrent(t *testing.T) {
	c, err := CompileSchema(sch(t, `{type: object, properties: {a: {pattern: "^x+$"}}, additionalProperties: false}`))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			v := NewObject()
			v.Set("a", strings.Repeat("x", i+1))
			if i%2 == 1 {
				v.Set("b", 1.0)
			}
			got, err := c.Validate(v, "")
			if err != nil || len(got) != i%2 {
				t.Errorf("%d: %q %v", i, got, err)
			}
		})
	}
	wg.Wait()
}

func readJSONStrings(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // a golden file of this repository
	if err != nil {
		t.Fatal(err)
	}
	v := val(t, string(b))
	list, _ := v.([]any)
	out := make([]string, len(list))
	for i, s := range list {
		out[i], _ = s.(string)
	}
	return out
}

// Problems count as validation steps, so a value with many problems stops
// at MaxValidationSteps instead of growing the list without bound: 5000
// objects each missing 5000 required names would be 25 M problems. Object
// i takes steps 2+5001i to 1+5001(i+1), so the limit falls inside object 19.
func TestValidatorProblemBound(t *testing.T) {
	names := make([]any, 5000)
	for i := range names {
		names[i] = "a"
	}
	required := NewObject()
	required.Set("required", names)
	s := NewObject()
	s.Set("items", required)
	values := make([]any, 5000)
	for i := range values {
		values[i] = NewObject()
	}
	start := time.Now()
	_, err := ValidateJSON(s, values, "")
	wantError(t, err, `^/19: schema evaluation too large \(over 100000 steps\)$`)
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %s", took)
	}

	// Just under the limit the problems are all there: 19 objects take
	// 1 + 19*5001 = 95020 steps.
	problems, err := ValidateJSON(s, values[:19], "")
	if err != nil || len(problems) != 19*5000 {
		t.Errorf("%d problems, %v", len(problems), err)
	}
}

// A failing enum quotes the whole enum, written once per schema node rather
// than once per problem: 2000 values against a 103 KB enum allocate the
// problems' own text and little more. The problems alone are about 2000
// times the enum (220 MB), so the bound is on what the validation allocates
// beyond them; the allocator rounds each large string up to whole pages,
// about 4% here. Writing the enum out for every problem would double it.
func TestValidatorEnumTextOnce(t *testing.T) {
	enum := make([]any, 10_000)
	for i := range enum {
		enum[i] = fmt.Sprintf("v%07d", i)
	}
	node := NewObject()
	node.Set("enum", enum)
	s := NewObject()
	s.Set("items", node)
	c, err := CompileSchema(s)
	if err != nil {
		t.Fatal(err)
	}
	text := c.enumText[node]
	if len(text) < 100_000 {
		t.Fatalf("enum text is %d bytes", len(text))
	}
	values := make([]any, 2000)
	for i := range values {
		values[i] = "z"
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	problems, err := c.Validate(values, "")
	runtime.ReadMemStats(&after)
	if err != nil || len(problems) != 2000 {
		t.Fatalf("%d problems, %v", len(problems), err)
	}
	if problems[7] != "/7: must be one of "+text {
		t.Errorf("problem %.80q", problems[7])
	}
	var size uint64
	for _, p := range problems {
		size += uint64(len(p))
	}
	if total := after.TotalAlloc - before.TotalAlloc; total > size+size/5 {
		t.Errorf("allocated %d bytes for %d of problems", total, size)
	}

	// A const is written once too.
	want := NewObject()
	want.Set("const", enum)
	c, err = CompileSchema(want)
	if err != nil {
		t.Fatal(err)
	}
	if problems, _ := c.Validate("z", ""); len(problems) != 1 || problems[0] != ": must equal "+c.constText[want] {
		t.Errorf("problems %.80q", problems)
	}
}

// Each problem the validation finds is a step, wherever it is found:
// unexpected properties, a failed anyOf's branches and the numeric bounds.
func TestValidatorProblemsAreSteps(t *testing.T) {
	big := NewObject()
	for i := range MaxValidationSteps {
		big.Set(fmt.Sprintf("k%d", i), nil)
	}
	_, err := ValidateJSON(sch(t, `{additionalProperties: false}`), big, "")
	wantError(t, err, `^/k99999: schema evaluation too large \(over 100000 steps\)$`)

	many := make([]any, MaxValidationSteps/2+1)
	for i := range many {
		many[i] = 5.0
	}
	for _, schemaText := range []string{
		`{items: {minimum: 6, maximum: 4}}`,
		`{items: {anyOf: [{minimum: 6}]}}`,
		`{items: {oneOf: [{minimum: 6}]}}`,
		`{items: {enum: [1]}}`,
		`{items: {const: 1}}`,
		`{items: {type: string}}`,
	} {
		_, err := ValidateJSON(sch(t, schemaText), many, "")
		wantError(t, err, `schema evaluation too large \(over 100000 steps\)$`)
	}
	strs := make([]any, MaxValidationSteps/2+1)
	for i := range strs {
		strs[i] = "ab"
	}
	for _, schemaText := range []string{`{items: {minLength: 3}}`, `{items: {maxLength: 1}}`, `{items: {pattern: "^x"}}`, `{items: {minLength: 3, maxLength: 1}}`} {
		_, err := ValidateJSON(sch(t, schemaText), strs, "")
		wantError(t, err, `schema evaluation too large \(over 100000 steps\)$`)
	}
	lists := make([]any, MaxValidationSteps/2+1)
	for i := range lists {
		lists[i] = []any{}
	}
	for _, schemaText := range []string{`{items: {minItems: 1}}`, `{items: {minItems: 1, maxItems: -0}}`} {
		_, err := ValidateJSON(sch(t, schemaText), lists, "")
		wantError(t, err, `schema evaluation too large \(over 100000 steps\)$`)
	}
	objs := make([]any, MaxValidationSteps/2+1)
	for i := range objs {
		o := NewObject()
		o.Set("x", nil)
		objs[i] = o
	}
	_, err = ValidateJSON(sch(t, `{items: {propertyNames: {minLength: 2}}}`), objs, "")
	wantError(t, err, `schema evaluation too large \(over 100000 steps\)$`)
}
