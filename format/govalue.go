package format

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// plainValue converts v, at pointer path, to the decoded set the validator
// reads (nil, bool, float64, string, []any, *Object):
//   - every integer and float kind becomes float64, a float32 through its
//     shortest 32-bit form, and so does a json.Number whose text is a JSON
//     number;
//   - a bool or string kind becomes bool or string;
//   - a slice or array becomes []any, a nil slice an empty one;
//   - a map with string keys becomes an *Object, a nil map an empty one. A
//     map has no order, so its keys are added in sorted order, which an
//     Object then arranges as a JavaScript object does.
//
// Any other value, a []byte among them (encoding/json writes it as base64
// text), is an error, as is a value that holds itself. A value already in
// the decoded set is returned as it is.
func plainValue(v any, path string) (any, error) {
	p := plainer{root: path}
	return p.value(v)
}

// plainer converts one value. done holds each container already converted,
// so a value that holds another one many times converts it once; nil while
// converting marks a container in progress. The pointer to the value being
// converted is root followed by segs, joined only for an error, so a deeply
// nested value does not build a path at every level.
type plainer struct {
	done map[container]any
	root string
	segs []string
}

// path is the pointer to the value being converted.
func (p *plainer) path() string {
	var b strings.Builder
	b.WriteString(p.root)
	for _, s := range p.segs {
		b.WriteByte('/')
		b.WriteString(s)
	}
	return b.String()
}

// item converts v, the member seg of the value being converted.
func (p *plainer) item(v any, seg string) (any, error) {
	p.segs = append(p.segs, seg)
	res, err := p.value(v)
	p.segs = p.segs[:len(p.segs)-1]
	return res, err
}

// container identifies a slice, map or Object by its type, its first
// element or its map, and its length.
type container struct {
	t   reflect.Type
	ptr uintptr
	n   int
}

var errHoldsItself = errors.New("value holds itself")

// jsonNumber is the grammar of a JSON number.
var jsonNumber = regexp.MustCompile(`^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)

func (p *plainer) value(v any) (any, error) {
	switch x := v.(type) {
	case nil, bool, float64, string:
		return v, nil
	case json.Number:
		// ParseFloat alone is looser than JSON: it takes "+1", "NaN",
		// "Inf" and hex floats, which encoding/json refuses to write.
		if !jsonNumber.MatchString(string(x)) {
			return nil, fmt.Errorf("%s: json.Number %q is not a number", p.path(), string(x))
		}
		// The grammar admits only finite text; past the float64 range it
		// rounds to an infinity, as JavaScript's Number does.
		f, _ := strconv.ParseFloat(string(x), 64)
		return f, nil
	case *Object:
		if x == nil {
			return v, nil
		}
		return p.once(v, x.Len(), func() (any, error) { return p.object(x) })
	case []byte:
		return nil, fmt.Errorf("%s: unsupported value of Go type %T", p.path(), v)
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(rv.Int()), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return float64(rv.Uint()), nil
	case reflect.Float32:
		// The number a float32 stands for is the one encoding/json writes:
		// its shortest form at 32-bit precision. Widened bit for bit,
		// float32(0.1) would be 0.10000000149011612.
		f, _ := strconv.ParseFloat(strconv.FormatFloat(rv.Float(), 'g', -1, 32), 64)
		return f, nil
	case reflect.Float64:
		return rv.Float(), nil
	case reflect.Bool:
		return rv.Bool(), nil
	case reflect.String:
		return rv.String(), nil
	case reflect.Slice:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			break
		}
		return p.once(v, rv.Len(), func() (any, error) { return p.list(rv) })
	case reflect.Array:
		return p.list(rv)
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			break
		}
		return p.once(v, rv.Len(), func() (any, error) { return p.mapping(rv) })
	}
	return nil, fmt.Errorf("%s: unsupported value of Go type %T", p.path(), v)
}

// once converts the container v with convert, or returns what an earlier
// conversion of it gave.
func (p *plainer) once(v any, n int, convert func() (any, error)) (any, error) {
	rv := reflect.ValueOf(v)
	if n == 0 || rv.IsNil() {
		return convert()
	}
	key := container{t: rv.Type(), ptr: rv.Pointer(), n: n}
	if res, seen := p.done[key]; seen {
		if res == nil {
			return nil, fmt.Errorf("%s: %w", p.path(), errHoldsItself)
		}
		return res, nil
	}
	if p.done == nil {
		p.done = map[container]any{}
	}
	p.done[key] = nil
	res, err := convert()
	if err != nil {
		return nil, err
	}
	p.done[key] = res
	return res, nil
}

// list converts a slice or array. A []any whose items need no change is
// returned as it is.
func (p *plainer) list(rv reflect.Value) (any, error) {
	same, isAny := rv.Interface().([]any)
	if isAny && same == nil {
		return same, nil
	}
	out := make([]any, rv.Len())
	changed := !isAny
	for i := range out {
		item := rv.Index(i).Interface()
		v, err := p.item(item, strconv.Itoa(i))
		if err != nil {
			return nil, err
		}
		out[i] = v
		changed = changed || !sameValue(v, item)
	}
	if !changed {
		return same, nil
	}
	return out, nil
}

func (p *plainer) object(o *Object) (any, error) {
	var out *Object
	for i, k := range o.keys {
		item := o.vals[k]
		v, err := p.item(item, escapeSegment(k))
		if err != nil {
			return nil, err
		}
		if out == nil && !sameValue(v, item) {
			out = NewObject()
			for _, before := range o.keys[:i] {
				out.Set(before, o.vals[before])
			}
		}
		if out != nil {
			out.Set(k, v)
		}
	}
	if out == nil {
		return o, nil
	}
	return out, nil
}

func (p *plainer) mapping(rv reflect.Value) (any, error) {
	keys := make([]string, 0, rv.Len())
	byName := make(map[string]reflect.Value, rv.Len())
	for it := rv.MapRange(); it.Next(); {
		k := it.Key().String()
		keys = append(keys, k)
		byName[k] = it.Value()
	}
	slices.Sort(keys)
	out := NewObject()
	for _, k := range keys {
		v, err := p.item(byName[k].Interface(), escapeSegment(k))
		if err != nil {
			return nil, err
		}
		out.Set(k, v)
	}
	return out, nil
}

// sameValue reports whether a conversion left a value as it was. Only
// containers can be replaced by a new value of the same type, and they
// are compared by identity.
func sameValue(after, before any) bool {
	switch a := after.(type) {
	case []any:
		b, ok := before.([]any)
		return ok && len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
	case *Object:
		b, ok := before.(*Object)
		return ok && a == b
	case float64:
		b, ok := before.(float64)
		return ok && (a == b || math.IsNaN(a))
	}
	// nil, a bool or a string: the same unless it had a named type.
	return reflect.TypeOf(after) == reflect.TypeOf(before)
}
