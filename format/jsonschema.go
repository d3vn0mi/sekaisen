package format

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/internal/jstext"
)

// The validator implements the subset of JSON Schema the format documents
// under "What the validator supports" and refuses a schema that uses
// anything else, so a schema never silently means less than it says.
// Problems and errors are `<json-pointer>: <message>`.

// supportedKeywords are the keywords a schema may use, in the order the
// format lists them.
var supportedKeywords = []string{
	"type",
	"properties",
	"required",
	"additionalProperties",
	"propertyNames",
	"items",
	"enum",
	"const",
	"oneOf",
	"anyOf",
	"minimum",
	"maximum",
	"minLength",
	"maxLength",
	"pattern",
	"minItems",
	"maxItems",
	"$ref",
	"$defs",
	"description",
	"title",
	"default",
}

// MaxValidationSteps bounds the steps of one validation: its visits to
// schema nodes and the problems it finds. A schema that needs more, such
// as a chain of oneOf that doubles at every level, fails the validation
// instead of running for ever, and so does a value with more problems,
// such as many objects each missing many required names.
const MaxValidationSteps = 100_000

// maxSchemaDepth bounds how deeply schemas nest, both when a schema is
// checked and when a value is evaluated.
const maxSchemaDepth = 64

const refPrefix = "#/$defs/"

var typeNames = []string{"string", "integer", "number", "boolean", "null", "object", "array"}

var nonNegativeIntegerKeywords = []string{"minLength", "maxLength", "minItems", "maxItems"}

// CompiledSchema is a JSON Schema that passed CompileSchema's checks, with
// its patterns compiled. It is safe for concurrent use. The schema it was
// compiled from must not change afterwards.
type CompiledSchema struct {
	root     *Schema
	patterns map[*Object]*pattern
	// enumText and constText hold each enum and const value as JSON, the
	// text a problem quotes, written once instead of once per problem.
	enumText  map[*Object]string
	constText map[*Object]string
	// now is the clock the pattern budget reads; nil means time.Now.
	// Tests set it before the first validation.
	now func() time.Time
}

// CompileSchema walks the whole schema once and returns an error
// "<pointer>: <message>" for the first thing the validator cannot honour:
// an unknown keyword or type, a malformed keyword value, a $ref that does
// not resolve or is not local, and a pattern that is invalid or has nested
// quantifiers. The pointer locates the node inside the schema.
func CompileSchema(s *Schema) (*CompiledSchema, error) {
	c := &CompiledSchema{root: s, patterns: map[*Object]*pattern{}, enumText: map[*Object]string{}, constText: map[*Object]string{}}
	if err := c.walk(s, "", 0); err != nil {
		return nil, err
	}
	return c, nil
}

// checkSchema reports why the validator cannot use schema s, or returns
// nil. See CompileSchema.
func checkSchema(s *Schema) error {
	_, err := CompileSchema(s)
	return err
}

// ValidateJSON compiles schema s and validates value v against it; see
// CompiledSchema.Validate for the values it accepts. It returns the
// CompileSchema error when the schema is unusable.
func ValidateJSON(s *Schema, v any, path string) ([]string, error) {
	c, err := CompileSchema(s)
	if err != nil {
		return nil, err
	}
	return c.Validate(v, path)
}

// Validate checks value v and returns one problem per violation, each
// "<path><pointer>: <message>"; none when v is valid. Path prefixes every
// pointer. The error is set, and the problems are nil, when the evaluation
// cannot finish: it nests deeper than 64 levels, takes more than
// MaxValidationSteps steps, or follows a $ref cycle that consumes nothing.
// A step is a visit to a schema node or a problem found, so the problems
// one validation can return are bounded too.
//
// V is a decoded value (nil, bool, float64, string, []any or *Object), or
// an ordinary Go value that stands for JSON, which is read as that JSON:
// every integer and float kind as a number (a float32 as the shortest
// form encoding/json writes for it), a json.Number as the number its text
// is (text that is not a JSON number is an error), a bool or
// string kind as itself, a slice or array as an array (a nil slice is an
// empty one), and a map with string keys as an object (a nil map is an
// empty one). A map has no order, so its keys are read in sorted order and
// then arranged as a JavaScript object arranges them, array indices first;
// decode into *Object where the order of the source matters. Any other
// value, a []byte among them, or a value that holds itself, is an error
// "<path><pointer>: unsupported value of Go type <type>" or "... value
// holds itself".
//
// Pattern matching has a budget for the whole validation as well as for
// each match: once the matches of one validation have taken
// ValidationBudget in all, the next match is not run, and the validation
// stops with the single problem "<path>: could not be validated within
// <budget>: pattern matching took too long". Only time spent matching
// counts, so a large value that is slow to walk does not run out. A match
// already running may finish its own timeout first.
func (c *CompiledSchema) Validate(v any, path string) ([]string, error) {
	e := &evaluation{c: c, now: c.now}
	if e.now == nil {
		e.now = time.Now
	}
	v, err := plainValue(v, path)
	if err != nil {
		return nil, err
	}
	problems := []string{}
	if err := e.check(c.root, v, path, &problems, 0, nil); err != nil {
		if errors.Is(err, errOutOfTime) {
			return []string{fmt.Sprintf("%s: could not be validated within %s: pattern matching took too long", path, ValidationBudget)}, nil
		}
		return nil, err
	}
	return problems, nil
}

// ValidationBudget bounds the time one validation spends matching
// patterns. Each match is bounded too, but a value with many strings could
// otherwise take one match timeout per string.
const ValidationBudget = time.Second

// errOutOfTime stops an evaluation whose budget has run out.
var errOutOfTime = errors.New("validation budget exhausted")

func escapeSegment(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

func isObject(v any) bool {
	o, ok := v.(*Object)
	return ok && o != nil
}

// hasOwn is JavaScript's Object.hasOwn(v, name) for a truthy decoded value:
// an object's key, an array's or a string's index, or their length.
func hasOwn(v any, name string) bool {
	switch v := v.(type) {
	case *Object:
		return v.Has(name)
	case []any:
		n, ok := arrayIndex(name)
		return name == "length" || (ok && n < uint64(len(v)))
	case string:
		n, ok := arrayIndex(name)
		return name == "length" || (ok && n < uint64(len(jstext.Units(v))))
	}
	return false
}

// truthy is JavaScript's truthiness for a decoded value.
func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case float64:
		return v != 0 && !math.IsNaN(v)
	case string:
		return v != ""
	}
	return true
}

// resolveRef finds the target of ref in the root's $defs.
func (c *CompiledSchema) resolveRef(ref, path string) (any, error) {
	name, ok := strings.CutPrefix(ref, refPrefix)
	if !ok {
		return nil, fmt.Errorf("%s: unsupported $ref: %s (only #/$defs/<name>)", path, ref)
	}
	defs, _ := c.root.Get("$defs")
	if !truthy(defs) || !hasOwn(defs, name) {
		return nil, fmt.Errorf("%s: unresolved $ref: %s", path, ref)
	}
	switch d := defs.(type) {
	case *Object:
		return d.at(name), nil
	case []any:
		if n, ok := arrayIndex(name); ok {
			return d[n], nil
		}
		return float64(len(d)), nil
	}
	// A string's index or length: the walk refuses such a $defs anyway.
	return nil, nil
}

func isInteger(f float64) bool {
	return !math.IsInf(f, 0) && !math.IsNaN(f) && math.Trunc(f) == f
}

func isFinite(f float64) bool {
	return !math.IsInf(f, 0) && !math.IsNaN(f)
}

// jsNumber is a finite number as JavaScript's String(n) writes it. The
// schema check lets only finite numbers into the keywords it is used for.
func jsNumber(f float64) string {
	return string(appendNumber(nil, f))
}

// jsonText is a decoded value as JSON.stringify writes it.
func jsonText(v any) string {
	b, err := appendValue(nil, v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func (c *CompiledSchema) walk(schema any, path string, depth int) error {
	if depth > maxSchemaDepth {
		return fmt.Errorf("%s: schema nesting deeper than %d", path, maxSchemaDepth)
	}
	s, ok := schema.(*Object)
	if !ok || s == nil {
		return fmt.Errorf("%s: must be a schema object", path)
	}
	for _, key := range s.keys {
		if !slices.Contains(supportedKeywords, key) {
			return fmt.Errorf("%s: unsupported JSON Schema keyword: %s", path, key)
		}
	}
	bad := func(key, what string) error {
		return fmt.Errorf("%s/%s: must be %s", path, key, what)
	}
	subschemaMap := func(key string) error {
		m, ok := s.Get(key)
		if !ok {
			return nil
		}
		o, ok := m.(*Object)
		if !ok || o == nil {
			return bad(key, "an object of schemas")
		}
		for name, sub := range o.All() {
			if err := c.walk(sub, path+"/"+key+"/"+escapeSegment(name), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	subschemaList := func(key string) error {
		l, ok := s.Get(key)
		if !ok {
			return nil
		}
		list, ok := l.([]any)
		if !ok {
			return bad(key, "an array of schemas")
		}
		for i, sub := range list {
			if err := c.walk(sub, fmt.Sprintf("%s/%s/%d", path, key, i), depth+1); err != nil {
				return err
			}
		}
		return nil
	}

	if t, ok := s.Get("type"); ok {
		types, isList := t.([]any)
		if !isList {
			types = []any{t}
		}
		if len(types) == 0 {
			return bad("type", "a type name or a non-empty array")
		}
		for _, t := range types {
			name, ok := t.(string)
			if !ok {
				return bad("type", "a type name or an array of them")
			}
			if !slices.Contains(typeNames, name) {
				return fmt.Errorf("%s/type: unsupported JSON Schema type: %s", path, name)
			}
		}
	}
	if r, ok := s.Get("required"); ok {
		list, isList := r.([]any)
		allStrings := isList
		for _, name := range list {
			if _, ok := name.(string); !ok {
				allStrings = false
			}
		}
		if !allStrings {
			return bad("required", "an array of strings")
		}
	}
	if e, ok := s.Get("enum"); ok {
		if _, isList := e.([]any); !isList {
			return bad("enum", "an array")
		}
		c.enumText[s] = jsonText(e)
	}
	if v, ok := s.Get("const"); ok {
		c.constText[s] = jsonText(v)
	}
	for _, key := range []string{"minimum", "maximum"} {
		if v, ok := s.Get(key); ok {
			if f, isNumber := v.(float64); !isNumber || !isFinite(f) {
				return bad(key, "a number")
			}
		}
	}
	for _, key := range nonNegativeIntegerKeywords {
		if v, ok := s.Get(key); ok {
			if f, isNumber := v.(float64); !isNumber || !isInteger(f) || f < 0 {
				return bad(key, "a non-negative integer")
			}
		}
	}
	if p, ok := s.Get("pattern"); ok {
		source, isString := p.(string)
		if !isString {
			return bad("pattern", "a string")
		}
		if hasNestedQuantifiers(source) {
			return fmt.Errorf("%s/pattern: pattern has nested quantifiers", path)
		}
		compiled, err := compilePattern(source)
		if err != nil {
			return fmt.Errorf("%s/pattern: invalid pattern: %w", path, err)
		}
		c.patterns[s] = compiled
	}
	if r, ok := s.Get("$ref"); ok {
		ref, isString := r.(string)
		if !isString {
			return bad("$ref", "a string")
		}
		if _, err := c.resolveRef(ref, path+"/$ref"); err != nil {
			return err
		}
	}
	if items, ok := s.Get("items"); ok {
		if !isObject(items) {
			return bad("items", "a schema")
		}
		if err := c.walk(items, path+"/items", depth+1); err != nil {
			return err
		}
	}
	if names, ok := s.Get("propertyNames"); ok {
		if !isObject(names) {
			return bad("propertyNames", "a schema")
		}
		if err := c.walk(names, path+"/propertyNames", depth+1); err != nil {
			return err
		}
	}
	if ap, ok := s.Get("additionalProperties"); ok {
		if _, isBool := ap.(bool); !isBool {
			if err := c.walk(ap, path+"/additionalProperties", depth+1); err != nil {
				return err
			}
		}
	}
	for _, key := range []string{"properties", "$defs"} {
		if err := subschemaMap(key); err != nil {
			return err
		}
	}
	for _, key := range []string{"oneOf", "anyOf"} {
		if err := subschemaList(key); err != nil {
			return err
		}
	}
	return nil
}

// evaluation is the state of one validation.
type evaluation struct {
	c     *CompiledSchema
	steps int
	now   func() time.Time
	// matching is the time the matches so far have taken.
	matching time.Duration
}

func matchesType(t string, v any) bool {
	switch t {
	case "string":
		_, ok := v.(string)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && isInteger(f)
	case "number":
		f, ok := v.(float64)
		return ok && isFinite(f)
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	case "object":
		return isObject(v)
	case "array":
		_, ok := v.([]any)
		return ok
	}
	return false
}

// checkNumber applies the numeric keywords of s to v.
func checkNumber(s *Object, v float64, fail func(string) error) error {
	if m, ok := s.Get("minimum"); ok && v < m.(float64) {
		if err := fail("must be >= " + jsNumber(m.(float64))); err != nil {
			return err
		}
	}
	if m, ok := s.Get("maximum"); ok && v > m.(float64) {
		return fail("must be <= " + jsNumber(m.(float64)))
	}
	return nil
}

// deepEqual compares two decoded values as the reference does: numbers by
// value (so NaN equals nothing), arrays item by item, objects by their keys
// in any order.
func deepEqual(a, b any) bool {
	switch a := a.(type) {
	case nil:
		return b == nil
	case bool:
		b, ok := b.(bool)
		return ok && a == b
	case float64:
		b, ok := b.(float64)
		return ok && a == b
	case string:
		b, ok := b.(string)
		return ok && a == b
	case []any:
		b, ok := b.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !deepEqual(a[i], b[i]) {
				return false
			}
		}
		return true
	case *Object:
		b, ok := b.(*Object)
		if !ok || a == nil || b == nil {
			return a == b
		}
		if a == b {
			return true
		}
		if a.Len() != b.Len() {
			return false
		}
		for k, v := range a.All() {
			w, ok := b.Get(k)
			if !ok || !deepEqual(v, w) {
				return false
			}
		}
		return true
	}
	return false
}

// step counts one step of the evaluation at path.
func (e *evaluation) step(path string) error {
	e.steps++
	if e.steps > MaxValidationSteps {
		return fmt.Errorf("%s: schema evaluation too large (over %d steps)", path, MaxValidationSteps)
	}
	return nil
}

// add appends problem p, found at path, to errs; each problem is a step.
func (e *evaluation) add(errs *[]string, path, p string) error {
	if err := e.step(path); err != nil {
		return err
	}
	*errs = append(*errs, p)
	return nil
}

// check validates v at path against schema node s. Problems go to errs; the
// error stops the whole evaluation. Every call is one step, and so is every
// problem. active holds the $refs followed so far at the same value and
// schema position; following one of them again would make no progress.
func (e *evaluation) check(s *Object, v any, path string, errs *[]string, depth int, active []string) error {
	if depth > maxSchemaDepth {
		return fmt.Errorf("%s: schema nesting deeper than %d", path, maxSchemaDepth)
	}
	if err := e.step(path); err != nil {
		return err
	}
	fail := func(msg string) error { return e.add(errs, path, path+": "+msg) }
	// Same value, same schema position: the refs followed so far stay active.
	matches := func(sub any) (bool, error) {
		var subErrs []string
		if err := e.check(sub.(*Object), v, path, &subErrs, depth+1, active); err != nil {
			return false, err
		}
		return len(subErrs) == 0, nil
	}

	if r, ok := s.Get("$ref"); ok {
		ref := r.(string)
		if slices.Contains(active, ref) {
			return fmt.Errorf("%s: $ref cycle at %s", path, ref)
		}
		target, err := e.c.resolveRef(ref, path)
		if err != nil {
			return err
		}
		next := append(slices.Clip(active), ref)
		if err := e.check(target.(*Object), v, path, errs, depth+1, next); err != nil {
			return err
		}
	}

	if t, ok := s.Get("type"); ok {
		types, isList := t.([]any)
		if !isList {
			types = []any{t}
		}
		names := make([]string, len(types))
		hit := false
		for i, t := range types {
			names[i] = t.(string)
			if matchesType(names[i], v) {
				hit = true
			}
		}
		if !hit {
			return fail("must be " + strings.Join(names, " or "))
		}
	}
	if enum, ok := s.Get("enum"); ok {
		if !slices.ContainsFunc(enum.([]any), func(x any) bool { return deepEqual(x, v) }) {
			// One concatenation: the enum's text can be large.
			if err := e.add(errs, path, path+": must be one of "+e.c.enumText[s]); err != nil {
				return err
			}
		}
	}
	if want, ok := s.Get("const"); ok && !deepEqual(want, v) {
		if err := e.add(errs, path, path+": must equal "+e.c.constText[s]); err != nil {
			return err
		}
	}

	if anyOf, ok := s.Get("anyOf"); ok {
		hit := false
		for _, sub := range anyOf.([]any) {
			m, err := matches(sub)
			if err != nil {
				return err
			}
			if m {
				hit = true
				break
			}
		}
		if !hit {
			if err := fail("must match at least one of anyOf"); err != nil {
				return err
			}
		}
	}
	if oneOf, ok := s.Get("oneOf"); ok {
		n := 0
		for _, sub := range oneOf.([]any) {
			m, err := matches(sub)
			if err != nil {
				return err
			}
			if m {
				n++
			}
		}
		if n != 1 {
			if err := fail(fmt.Sprintf("must match exactly one of oneOf (matched %d)", n)); err != nil {
				return err
			}
		}
	}

	switch v := v.(type) {
	case float64:
		return checkNumber(s, v, fail)
	case string:
		n := float64(jstext.CodePointLen(v))
		if m, ok := s.Get("minLength"); ok && n < m.(float64) {
			if err := fail("must have at least " + jsNumber(m.(float64)) + " characters"); err != nil {
				return err
			}
		}
		if m, ok := s.Get("maxLength"); ok && n > m.(float64) {
			if err := fail("must have at most " + jsNumber(m.(float64)) + " characters"); err != nil {
				return err
			}
		}
		if p, ok := s.Get("pattern"); ok {
			source := p.(string)
			if e.matching >= ValidationBudget {
				return errOutOfTime
			}
			start := e.now()
			matched, err := e.c.patterns[s].match(v)
			e.matching += e.now().Sub(start)
			switch {
			case err != nil:
				return fail(fmt.Sprintf("could not be matched against pattern %s within %s", source, patternTimeout))
			case !matched:
				return fail("must match pattern " + source)
			}
		}
	case []any:
		n := float64(len(v))
		if m, ok := s.Get("minItems"); ok && n < m.(float64) {
			if err := fail("must have at least " + jsNumber(m.(float64)) + " items"); err != nil {
				return err
			}
		}
		if m, ok := s.Get("maxItems"); ok && n > m.(float64) {
			if err := fail("must have at most " + jsNumber(m.(float64)) + " items"); err != nil {
				return err
			}
		}
		if items, ok := s.Get("items"); ok {
			for i, item := range v {
				if err := e.check(items.(*Object), item, fmt.Sprintf("%s/%d", path, i), errs, depth+1, nil); err != nil {
					return err
				}
			}
		}
	case *Object:
		if v == nil {
			return nil
		}
		props, _ := s.at("properties").(*Object)
		if required, ok := s.Get("required"); ok {
			for _, name := range required.([]any) {
				if !v.Has(name.(string)) {
					if err := e.add(errs, path, path+"/"+escapeSegment(name.(string))+": is required"); err != nil {
						return err
					}
				}
			}
		}
		names, hasNames := s.Get("propertyNames")
		additional, _ := s.Get("additionalProperties")
		for name, item := range v.All() {
			at := path + "/" + escapeSegment(name)
			if hasNames {
				var sub []string
				if err := e.check(names.(*Object), name, at, &sub, depth+1, nil); err != nil {
					return err
				}
				// Each was a step when the name's check found it.
				for _, p := range sub {
					*errs = append(*errs, at+": property name "+p[len(at)+2:])
				}
			}
			switch {
			case props.Has(name):
				if err := e.check(props.at(name).(*Object), item, at, errs, depth+1, nil); err != nil {
					return err
				}
			case additional == false:
				if err := e.add(errs, at, at+": unexpected property"); err != nil {
					return err
				}
			case isObject(additional):
				if err := e.check(additional.(*Object), item, at, errs, depth+1, nil); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
