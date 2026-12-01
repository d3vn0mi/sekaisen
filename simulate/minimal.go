package simulate

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
)

const (
	minimalMaxDepth  = 64
	minimalRefPrefix = "#/$defs/"
	// maxVariants is the most schemas one conjunction of two yields.
	maxVariants = 16
	// maxMinimalSteps bounds one search for a minimal value, as
	// format.MaxValidationSteps bounds a validation: every schema built
	// and every value checked against one is a step, and so is each
	// character of a string and each item of an array it builds.
	maxMinimalSteps = format.MaxValidationSteps
)

var (
	lowerBounds = []string{"minimum", "minLength", "minItems"}
	upperBounds = []string{"maximum", "maxLength", "maxItems"}
)

// minimalFields is the smallest plain value schema accepts: a string is
// "x" (repeated up to minLength), a number the larger of 0 and minimum, a
// boolean false, an array minItems minimal items, an object every
// required property filled the same way (from additionalProperties when
// properties does not name it). const wins; enum values, then anyOf and
// oneOf branches (each joined with the keywords beside it, as a $ref
// target is), then the types of a type list are tried in order until one
// gives a value the whole schema accepts. It is an error, naming the
// field, when none does (a pattern that "x" does not match, say), when the
// search takes more than maxMinimalSteps steps or would build a string or
// an array longer than that, and ctx's when it ends.
func minimalFields(ctx context.Context, schema *format.Schema) (any, error) {
	m := &search{ctx: ctx, root: schema}
	value, err := m.build(schema, "", 0)
	if err != nil {
		return nil, err
	}
	problems, err := format.ValidateJSON(schema, value, "")
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, errors.New("no minimal value satisfies the schema: " + strings.Join(problems[:min(len(problems), 5)], "; "))
	}
	return value, nil
}

type deeperFunc func(sub any, at string) (any, error)

// search is one search for a minimal value: its context, the schema whose
// refs it resolves, the steps it took, and the error that stopped it.
type search struct {
	ctx     context.Context
	root    *format.Object
	steps   int
	stopped error
}

// step counts one step of the search at path; past maxMinimalSteps, or
// once ctx ends, it is the error that stops the whole search.
func (m *search) step(path string) error {
	if m.stopped != nil {
		return m.stopped
	}
	if err := m.ctx.Err(); err != nil {
		m.stopped = err
	} else if m.steps++; m.steps > maxMinimalSteps {
		return m.tooLarge(path)
	}
	return m.stopped
}

// tooLarge stops the whole search at path as past maxMinimalSteps.
func (m *search) tooLarge(path string) error {
	m.stopped = errors.New(field(path) + ": minimal value search too large (over " + strconv.Itoa(maxMinimalSteps) + " steps)")
	return m.stopped
}

// sized is the lower bound key of s as a size, at least least, counted
// against the search's steps before anything that size is built: one step
// for each character of a string or item of an array, so sizes within the
// bound one by one cannot multiply past it.
func (m *search) sized(s *format.Object, key string, least int, path string) (int, error) {
	n := least
	if v, ok := number(s, key); ok {
		if v > maxMinimalSteps {
			return 0, m.tooLarge(path)
		}
		n = max(least, int(v))
	}
	if m.steps += n; m.steps > maxMinimalSteps {
		return 0, m.tooLarge(path)
	}
	return n, nil
}

func (m *search) build(s *format.Object, path string, depth int) (any, error) {
	root := m.root
	if err := m.step(path); err != nil {
		return nil, err
	}
	if depth > minimalMaxDepth {
		return nil, errors.New(field(path) + ": schema nesting deeper than " + strconv.Itoa(minimalMaxDepth))
	}
	deeper := func(sub any, at string) (any, error) {
		return m.build(schemaOf(sub), at, depth+1)
	}
	if c, ok := s.Get("const"); ok {
		return c, nil
	}
	alternatives, err := alternativesOf(s, root, path)
	if err != nil {
		return nil, err
	}
	if len(alternatives) == 0 {
		return m.scalarOrObject(s, path, deeper)
	}
	// The first alternative whose value the whole schema accepts.
	var first struct {
		set   bool
		value any
		err   error
	}
	for _, try := range alternatives {
		value, err := try(deeper, path)
		if m.stopped != nil {
			return nil, m.stopped
		}
		if err != nil {
			if !first.set {
				first.set, first.err = true, err
			}
			continue
		}
		if err := m.step(path); err != nil {
			return nil, err
		}
		ok, err := accepts(s, root, value)
		if err != nil {
			return nil, err
		}
		if ok {
			return value, nil
		}
		if !first.set {
			first.set, first.value = true, value
		}
	}
	return first.value, first.err
}

type alternative func(deeper deeperFunc, path string) (any, error)

// alternativesOf are the ways to build a value, in the order they are
// tried: a $ref target joined with the keywords beside it, the enum values,
// the anyOf and oneOf branches joined with theirs, the types of a type
// list. Empty when the schema has one plain shape.
func alternativesOf(s, root *format.Object, path string) ([]alternative, error) {
	joined := func(schemas []*format.Object) []alternative {
		out := make([]alternative, 0, len(schemas))
		for _, one := range schemas {
			out = append(out, func(deeper deeperFunc, path string) (any, error) { return deeper(one, path) })
		}
		return out
	}
	if ref, ok := s.Get("$ref"); ok {
		target, err := resolveRef(ref, root, path)
		if err != nil {
			return nil, err
		}
		return joined(conjoin(target, without(s, "$ref"))), nil
	}
	if enum, ok := s.Get("enum"); ok {
		if values, _ := enum.([]any); len(values) > 0 {
			out := make([]alternative, 0, len(values))
			for _, v := range values {
				out = append(out, func(deeperFunc, string) (any, error) { return v, nil })
			}
			return out, nil
		}
	}
	var branches []any
	for _, k := range []string{"anyOf", "oneOf"} {
		if list, ok := s.Get(k); ok {
			l, _ := list.([]any)
			branches = append(branches, l...)
		}
	}
	if len(branches) > 0 {
		beside := without(s, "anyOf", "oneOf")
		var schemas []*format.Object
		for _, branch := range branches {
			schemas = append(schemas, conjoin(beside, schemaOf(branch))...)
		}
		return joined(schemas), nil
	}
	if types, ok := s.Get("type"); ok {
		if list, _ := types.([]any); len(list) > 1 {
			schemas := make([]*format.Object, 0, len(list))
			for _, t := range list {
				one := clone(s)
				one.Set("type", t)
				schemas = append(schemas, one)
			}
			return joined(schemas), nil
		}
	}
	return nil, nil
}

func (m *search) scalarOrObject(s *format.Object, path string, deeper deeperFunc) (any, error) {
	switch typ := typeOf(s); typ {
	case "string":
		n, err := m.sized(s, "minLength", 1, path)
		if err != nil {
			return nil, err
		}
		text := strings.Repeat("x", n)
		if v, ok := number(s, "maxLength"); ok && float64(len(text)) > v {
			text = text[:int(v)]
		}
		if p, ok := s.Get("pattern"); ok {
			matches, err := matchesPattern(p, text)
			if err != nil {
				return nil, err
			}
			if !matches {
				return nil, errors.New(field(path) + ": no minimal string matches pattern " + jsText(p))
			}
		}
		return text, nil
	case "integer", "number":
		n := 0.0
		if v, ok := number(s, "minimum"); ok {
			n = math.Max(0, v)
		}
		if typ == "integer" {
			n = math.Ceil(n)
		}
		if v, ok := number(s, "maximum"); ok && n > v {
			n = v
			if typ == "integer" {
				n = math.Floor(v)
			}
		}
		return n, nil
	case "boolean":
		return false, nil
	case "null":
		return nil, nil
	case "array":
		count, err := m.sized(s, "minItems", 0, path)
		if err != nil {
			return nil, err
		}
		items, _ := s.Get("items")
		out := make([]any, 0, count)
		for i := range count {
			v, err := deeper(items, path+"/"+strconv.Itoa(i))
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	default:
		extra, _ := s.Get("additionalProperties")
		if _, isSchema := extra.(*format.Object); !isSchema {
			extra = nil
		}
		props, _ := s.Get("properties")
		properties, _ := props.(*format.Object)
		required, _ := s.Get("required")
		names, _ := required.([]any)
		out := format.NewObject()
		for _, n := range names {
			name, _ := n.(string)
			sub := extra
			if v, ok := properties.Get(name); ok {
				sub = v
			}
			v, err := deeper(sub, path+"/"+name)
			if err != nil {
				return nil, err
			}
			out.Set(name, v)
		}
		return out, nil
	}
}

// accepts reports whether value satisfies s, a part of root whose refs
// point into root.
func accepts(s, root *format.Object, value any) (bool, error) {
	whole := s
	if defs, ok := root.Get("$defs"); ok {
		whole = clone(s)
		whole.Set("$defs", defs)
	}
	problems, err := format.ValidateJSON(whole, value, "")
	return len(problems) == 0, err
}

// matchesPattern tests text against pattern with the validator's own
// regular expressions.
func matchesPattern(pattern any, text string) (bool, error) {
	s := format.NewObject()
	s.Set("pattern", pattern)
	problems, err := format.ValidateJSON(s, text, "")
	return len(problems) == 0, err
}

// typeOf is the schema's type, or the one its keywords imply; a string
// when nothing does.
func typeOf(s *format.Object) string {
	// A list of several types was tried type by type before getting here.
	if t, ok := s.Get("type"); ok {
		if list, isList := t.([]any); isList {
			if len(list) == 0 {
				return "string"
			}
			t = list[0]
		}
		name, _ := t.(string)
		return name
	}
	switch {
	case s.Has("properties") || s.Has("required") || s.Has("additionalProperties"):
		return "object"
	case s.Has("items") || s.Has("minItems") || s.Has("maxItems"):
		return "array"
	case s.Has("minimum") || s.Has("maximum"):
		return "number"
	}
	return "string"
}

func resolveRef(ref any, root *format.Object, path string) (*format.Object, error) {
	text, _ := ref.(string)
	if name, ok := strings.CutPrefix(text, minimalRefPrefix); ok {
		defs, _ := root.Get("$defs")
		if d, isObject := defs.(*format.Object); isObject {
			if target, ok := d.Get(name); ok {
				return schemaOf(target), nil
			}
		}
	}
	return nil, errors.New(field(path) + ": unresolved $ref: " + jsText(ref))
}

func field(path string) string {
	if path == "" {
		return "the value"
	}
	return "field " + path[1:]
}

// number is a numeric keyword's value.
func number(s *format.Object, key string) (float64, bool) {
	v, ok := s.Get(key)
	n, isNumber := v.(float64)
	return n, ok && isNumber
}

// schemaOf is v as a schema object; anything else reads as {}.
func schemaOf(v any) *format.Object {
	if o, ok := v.(*format.Object); ok && o != nil {
		return o
	}
	return format.NewObject()
}

// clone is a shallow copy of o, keys in order.
func clone(o *format.Object) *format.Object {
	out := format.NewObject()
	for k, v := range o.All() {
		out.Set(k, v)
	}
	return out
}

// without is a shallow copy of o without keys.
func without(o *format.Object, keys ...string) *format.Object {
	out := format.NewObject()
	for k, v := range o.All() {
		if !slices.Contains(keys, k) {
			out.Set(k, v)
		}
	}
	return out
}

func asValues(schemas []*format.Object) []any {
	out := make([]any, len(schemas))
	for i, s := range schemas {
		out[i] = s
	}
	return out
}

// jsText is v as a template literal writes it: a string as itself.
func jsText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return jsonText(v)
}
