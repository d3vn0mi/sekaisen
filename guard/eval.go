package guard

import "encoding/json"

// Context is the run a guard is evaluated against.
type Context interface {
	// Count is how many times stage completed with outcome in the run.
	Count(stage, outcome string) int
	// Attempts is how many attempts of stage the run has made.
	Attempts(stage string) int
	// Field is field path of the latest completed attempt of stage; ok is
	// false when there is no such attempt or field. A nil value with ok
	// true is JSON null.
	Field(stage, path string) (v any, ok bool)
	// Input is the run's input at path; ok is false when it is absent.
	Input(path string) (v any, ok bool)
}

// EvalError is a guard that cannot be evaluated; the engine records it as
// guard_error.
type EvalError struct {
	Message string
	// Expression is the text of the node that could not be evaluated.
	Expression string
}

func (e *EvalError) Error() string {
	return e.Message + ` in guard "` + e.Expression + `"`
}

// valueKind is a value's JavaScript type, as the error messages name it.
type valueKind string

const (
	vUndefined valueKind = "undefined"
	vNull      valueKind = "null"
	vBoolean   valueKind = "boolean"
	vNumber    valueKind = "number"
	vString    valueKind = "string"
	vObject    valueKind = "object"
)

type value struct {
	kind valueKind
	b    bool
	n    float64
	s    string
}

// of classifies a Go value from a context. Every numeric type, and a
// json.Number, is a number compared as float64, as in JavaScript; maps,
// slices and anything else not listed are objects.
func of(v any, ok bool) value {
	if !ok {
		return value{kind: vUndefined}
	}
	switch x := v.(type) {
	case nil:
		return value{kind: vNull}
	case bool:
		return value{kind: vBoolean, b: x}
	case string:
		return value{kind: vString, s: x}
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return value{kind: vString, s: string(x)}
		}
		return num(f)
	case float64:
		return num(x)
	case float32:
		return num(float64(x))
	case int:
		return num(float64(x))
	case int8:
		return num(float64(x))
	case int16:
		return num(float64(x))
	case int32:
		return num(float64(x))
	case int64:
		return num(float64(x))
	case uint:
		return num(float64(x))
	case uint8:
		return num(float64(x))
	case uint16:
		return num(float64(x))
	case uint32:
		return num(float64(x))
	case uint64:
		return num(float64(x))
	}
	return value{kind: vObject}
}

func num(f float64) value { return value{kind: vNumber, n: f} }

// strictEqual is JavaScript's ===, except that an object or array is never
// equal to anything, as the format defines.
func strictEqual(l, r value) bool {
	if l.kind != r.kind {
		return false
	}
	switch l.kind {
	case vBoolean:
		return l.b == r.b
	case vNumber:
		return l.n == r.n
	case vString:
		return l.s == r.s
	case vObject:
		return false
	}
	return true // undefined, null
}

func evaluate(n *Node, c Context) (value, error) {
	switch n.Kind {
	case KindInt:
		return num(float64(n.Int)), nil
	case KindStr:
		return value{kind: vString, s: n.Str}, nil
	case KindBool:
		return value{kind: vBoolean, b: n.Bool}, nil
	case KindCount:
		return num(float64(c.Count(n.Stage, n.Outcome))), nil
	case KindAttempts:
		return num(float64(c.Attempts(n.Stage))), nil
	case KindInput:
		return of(c.Input(n.Path)), nil
	case KindField:
		return of(c.Field(n.Stage, n.Name)), nil
	case KindNot:
		b, err := boolean(n.Operand, c)
		return value{kind: vBoolean, b: !b}, err
	case KindAnd:
		for _, t := range n.Terms {
			b, err := boolean(t, c)
			if err != nil || !b {
				return value{kind: vBoolean}, err
			}
		}
		return value{kind: vBoolean, b: true}, nil
	case KindOr:
		for _, t := range n.Terms {
			b, err := boolean(t, c)
			if err != nil || b {
				return value{kind: vBoolean, b: b}, err
			}
		}
		return value{kind: vBoolean}, nil
	case KindCmp:
		return compare(n, c)
	}
	return value{}, &EvalError{Message: "unknown node kind " + string(n.Kind), Expression: n.Text}
}

func compare(n *Node, c Context) (value, error) {
	l, err := evaluate(n.Left, c)
	if err != nil {
		return value{}, err
	}
	r, err := evaluate(n.Right, c)
	if err != nil {
		return value{}, err
	}
	res := func(b bool) (value, error) { return value{kind: vBoolean, b: b}, nil }
	switch n.Op {
	case OpEq:
		return res(strictEqual(l, r))
	case OpNe:
		return res(!strictEqual(l, r))
	}
	if l.kind != vNumber || r.kind != vNumber {
		return value{}, &EvalError{
			Message:    `"` + string(n.Op) + `" needs two numbers, got ` + string(l.kind) + " and " + string(r.kind),
			Expression: n.Text,
		}
	}
	switch n.Op {
	case OpLt:
		return res(l.n < r.n)
	case OpLe:
		return res(l.n <= r.n)
	case OpGt:
		return res(l.n > r.n)
	}
	return res(l.n >= r.n)
}

func boolean(n *Node, c Context) (bool, error) {
	v, err := evaluate(n, c)
	if err != nil {
		return false, err
	}
	if v.kind != vBoolean {
		return false, &EvalError{Message: "expected a boolean, got " + string(v.kind), Expression: n.Text}
	}
	return v.b, nil
}

// Eval evaluates a parsed guard. It returns an *EvalError where the guard
// cannot be evaluated: an ordering of anything but two numbers, or an
// operand of and, or, not, or the whole guard, that is not a boolean.
func Eval(n Node, c Context) (bool, error) {
	return boolean(&n, c)
}
