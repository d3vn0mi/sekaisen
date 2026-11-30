package format

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/d3vn0mi/sekaisen/internal/jstext"
)

// A decoded YAML value is one of: nil, bool, float64, string, []any or
// *Object. Numbers are float64 because the format reads them as JavaScript
// does, and objects keep their key order.

// Object is a JSON object decoded from YAML. Its keys keep the order a
// JavaScript object gives them: keys that are array indices ("0", "17") come
// first, in ascending numeric order, then every other key in insertion order.
// The reference implementation is written in JavaScript, so this is the order
// its output follows.
type Object struct {
	keys   []string
	vals   map[string]any
	nIndex int // the first nIndex keys are array indices
}

// NewObject returns an empty object.
func NewObject() *Object {
	return &Object{vals: map[string]any{}}
}

// Len is the number of keys.
func (o *Object) Len() int {
	if o == nil {
		return 0
	}
	return len(o.keys)
}

// Keys returns the keys in order.
func (o *Object) Keys() []string {
	if o == nil {
		return nil
	}
	return slices.Clone(o.keys)
}

// Get returns the value of key k and whether it is present.
func (o *Object) Get(k string) (any, bool) {
	if o == nil {
		return nil, false
	}
	v, ok := o.vals[k]
	return v, ok
}

// at is the value of key k, nil when absent.
func (o *Object) at(k string) any {
	v, _ := o.Get(k)
	return v
}

// Has reports whether key k is present.
func (o *Object) Has(k string) bool {
	_, ok := o.Get(k)
	return ok
}

// All yields the members in order.
func (o *Object) All() iter.Seq2[string, any] {
	return func(yield func(string, any) bool) {
		if o == nil {
			return
		}
		for _, k := range o.keys {
			if !yield(k, o.vals[k]) {
				return
			}
		}
	}
}

// Set sets key k to v. A new key takes its place in the key order; an
// existing key keeps its place and gets the new value, as in JavaScript.
func (o *Object) Set(k string, v any) {
	if o.vals == nil {
		o.vals = map[string]any{}
	}
	if _, ok := o.vals[k]; ok {
		o.vals[k] = v
		return
	}
	o.vals[k] = v
	n, ok := arrayIndex(k)
	if !ok {
		o.keys = append(o.keys, k)
		return
	}
	at, _ := slices.BinarySearchFunc(o.keys[:o.nIndex], n, func(key string, n uint64) int {
		m, _ := arrayIndex(key)
		switch {
		case m < n:
			return -1
		case m > n:
			return 1
		}
		return 0
	})
	o.keys = slices.Insert(o.keys, at, k)
	o.nIndex++
}

// arrayIndex reports whether k is a JavaScript array index: the canonical
// decimal form of an integer from 0 to 2^32-2.
func arrayIndex(k string) (uint64, bool) {
	if k == "" || len(k) > 10 || (len(k) > 1 && k[0] == '0') {
		return 0, false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < '0' || k[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(k, 10, 64)
	if err != nil || n >= math.MaxUint32 {
		return 0, false
	}
	return n, true
}

// MarshalJSON writes the object as JSON, keys in order.
func (o *Object) MarshalJSON() ([]byte, error) {
	return appendValue(nil, o)
}

// errMultipleDocuments is returned for a YAML stream with more than one
// document; a pipeline file holds one.
var errMultipleDocuments = errors.New("source contains multiple documents")

// maxAliasCount bounds alias expansion the way the reference YAML parser
// does, so a small file cannot expand into a huge value.
const maxAliasCount = 100

// DecodeYAML parses one YAML document into a decoded value (nil, bool,
// float64, string, []any or *Object), as the loader reads a pipeline file
// and as the reference's YAML parser reads one with its default options:
// plain scalars resolve by the YAML 1.2 core schema, numbers are float64,
// mapping keys keep their order (array indices first, as in JavaScript) and
// must be unique, and alias expansion is bounded. An empty document is nil.
// Errors from the YAML parser are returned as they are, without a prefix;
// the other errors describe what the document does that a decoded value
// cannot hold, such as a second document or a key that is not a scalar.
func DecodeYAML(data []byte) (any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	var next yaml.Node
	if err := dec.Decode(&next); err == nil {
		return nil, errMultipleDocuments
	} else if !errors.Is(err, io.EOF) {
		return nil, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, nil
	}
	c := newConverter()
	c.tags = newTagSource(data)
	return c.value(doc.Content[0])
}

func newConverter() *converter {
	return &converter{anchors: map[*yaml.Node]*anchorData{}, active: map[*yaml.Node]bool{}}
}

type anchorData struct {
	res        any
	count      int
	aliasCount int
}

type converter struct {
	anchors map[*yaml.Node]*anchorData
	active  map[*yaml.Node]bool
	// keyComparisons counts the work of building mappings: one per
	// duplicate check of a key and one per comparison while ordering the
	// index keys. A test holds it to n log n, so a per-key scan would show.
	keyComparisons int
	// tags reads the non-specific tag from the source; nil when the
	// source has none.
	tags *tagSource
}

func (c *converter) value(n *yaml.Node) (any, error) {
	if n.Kind == yaml.AliasNode {
		return c.alias(n)
	}
	if c.active[n] {
		return nil, errors.New("an alias refers to the node that holds it")
	}
	c.active[n] = true
	defer delete(c.active, n)
	var v any
	var err error
	switch n.Kind {
	case yaml.ScalarNode:
		v = scalar(n)
		if n.Style&scalarStyles == 0 && c.tags != nil && c.tags.nonSpecific(n.Line, n.Column) {
			v = n.Value
		}
	case yaml.SequenceNode:
		v, err = c.sequence(n)
	case yaml.MappingNode:
		v, err = c.mapping(n)
	default:
		err = fmt.Errorf("unexpected YAML node kind %d", n.Kind)
	}
	if err != nil {
		return nil, err
	}
	if n.Anchor != "" {
		// The anchored node counts as one use, as in the reference parser.
		c.anchors[n] = &anchorData{res: v, count: 1}
	}
	return v, nil
}

func (c *converter) alias(n *yaml.Node) (any, error) {
	target := n.Alias
	if target == nil {
		return nil, fmt.Errorf("unknown anchor %q", n.Value)
	}
	if c.active[target] {
		return nil, errors.New("an alias refers to the node that holds it")
	}
	data := c.anchors[target]
	if data == nil {
		return nil, fmt.Errorf("alias %q used before its anchor", n.Value)
	}
	data.count++
	if data.aliasCount == 0 {
		data.aliasCount = c.aliasCount(target)
	}
	if data.count*data.aliasCount > maxAliasCount {
		return nil, errors.New("excessive alias count indicates a resource exhaustion attack")
	}
	return data.res, nil
}

// aliasCount weighs a node by the aliases nested in it, as the reference
// parser does: a plain scalar weighs 1, a collection its heaviest item.
func (c *converter) aliasCount(n *yaml.Node) int {
	switch n.Kind {
	case yaml.AliasNode:
		if d := c.anchors[n.Alias]; d != nil {
			return d.count * d.aliasCount
		}
		return 0
	case yaml.SequenceNode, yaml.MappingNode:
		most := 0
		for _, item := range n.Content {
			most = max(most, c.aliasCount(item))
		}
		return most
	}
	return 1
}

func (c *converter) sequence(n *yaml.Node) (any, error) {
	out := make([]any, 0, len(n.Content))
	for _, item := range n.Content {
		v, err := c.value(item)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (c *converter) mapping(n *yaml.Node) (any, error) {
	if len(n.Content)%2 != 0 {
		return nil, errors.New("a mapping has a key without a value")
	}
	out := NewObject()
	// Keys are unique by value: 1 and 1.0 collide (both are float64), as
	// do 0 and -0, while NaN never does; 1 and "1" do not (the second then
	// replaces the first, as in a JavaScript object). keyString lets only
	// scalars through, so every key can go in the map.
	seen := make(map[any]struct{}, len(n.Content)/2)
	// Array-index keys are ordered once at the end; Set would insert each
	// in place.
	var indices []string
	for i := 0; i < len(n.Content); i += 2 {
		k, err := c.value(n.Content[i])
		if err != nil {
			return nil, err
		}
		key, ok := keyString(k)
		if !ok {
			return nil, errors.New("a mapping key must be a scalar")
		}
		c.keyComparisons++
		if _, dup := seen[k]; dup {
			return nil, errors.New("map keys must be unique")
		}
		seen[k] = struct{}{}
		v, err := c.value(n.Content[i+1])
		if err != nil {
			return nil, err
		}
		if _, exists := out.vals[key]; !exists {
			if _, isIndex := arrayIndex(key); isIndex {
				indices = append(indices, key)
			} else {
				out.keys = append(out.keys, key)
			}
		}
		out.vals[key] = v
	}
	slices.SortFunc(indices, func(a, b string) int {
		c.keyComparisons++
		m, _ := arrayIndex(a)
		n, _ := arrayIndex(b)
		return cmp.Compare(m, n)
	})
	out.keys = append(indices, out.keys...)
	out.nIndex = len(indices)
	return out, nil
}

// keyString is the property name JavaScript gives a scalar key.
func keyString(k any) (string, bool) {
	switch k := k.(type) {
	case nil:
		return "", true
	case bool:
		return strconv.FormatBool(k), true
	case float64:
		switch {
		case math.IsNaN(k):
			return "NaN", true
		case math.IsInf(k, 1):
			return "Infinity", true
		case math.IsInf(k, -1):
			return "-Infinity", true
		}
		return string(appendNumber(nil, k)), true
	case string:
		return k, true
	}
	return "", false
}

// The YAML 1.2 core schema, with the expressions of the reference parser.
var (
	reNull     = regexp.MustCompile(`^(?:~|[Nn]ull|NULL)?$`)
	reBool     = regexp.MustCompile(`^(?:[Tt]rue|TRUE|false|False|FALSE)$`)
	reIntOct   = regexp.MustCompile(`^0o[0-7]+$`)
	reInt      = regexp.MustCompile(`^[-+]?[0-9]+$`)
	reIntHex   = regexp.MustCompile(`^0x[0-9a-fA-F]+$`)
	reFloatNaN = regexp.MustCompile(`^(?:[-+]?\.(?:inf|Inf|INF)|\.nan|\.NaN|\.NAN)$`)
	reFloatExp = regexp.MustCompile(`^[-+]?(?:\.[0-9]+|[0-9]+(?:\.[0-9]*)?)[eE][-+]?[0-9]+$`)
	reFloat    = regexp.MustCompile(`^[-+]?(?:\.[0-9]+|[0-9]+\.[0-9]*)$`)
)

type scalarKind int

const (
	kindNull scalarKind = iota
	kindBool
	kindInt
	kindFloat
	kindString
)

// resolvePlain resolves a plain scalar by the core schema's tests, in the
// reference parser's order: every test when every is set, else only the
// tests of kind only. It reports false when no test matches.
func resolvePlain(s string, only scalarKind, every bool) (any, bool) {
	try := func(k scalarKind) bool { return every || only == k }
	switch {
	case try(kindNull) && reNull.MatchString(s):
		return nil, true
	case try(kindBool) && reBool.MatchString(s):
		return s[0] == 't' || s[0] == 'T', true
	case try(kindInt) && reIntOct.MatchString(s):
		return parseRadix(s[2:], 8), true
	case try(kindInt) && reInt.MatchString(s):
		return parseDecimal(s), true
	case try(kindInt) && reIntHex.MatchString(s):
		return parseRadix(s[2:], 16), true
	case try(kindFloat) && reFloatNaN.MatchString(s):
		switch {
		case strings.EqualFold(s[len(s)-3:], "nan"):
			return math.NaN(), true
		case s[0] == '-':
			return math.Inf(-1), true
		}
		return math.Inf(1), true
	case try(kindFloat) && (reFloatExp.MatchString(s) || reFloat.MatchString(s)):
		return parseDecimal(s), true
	}
	return nil, false
}

// parseDecimal reads a decimal number the way JavaScript's parseInt and
// parseFloat do for the strings the core schema accepts: rounded to the
// nearest double, overflowing to an infinity.
func parseDecimal(s string) float64 {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return math.NaN()
	}
	return f
}

func parseRadix(digits string, base int) float64 {
	n, ok := new(big.Int).SetString(digits, base)
	if !ok {
		return math.NaN()
	}
	f, _ := new(big.Float).SetInt(n).Float64()
	return f
}

var tagKinds = map[string]scalarKind{
	"!!null":  kindNull,
	"!!bool":  kindBool,
	"!!int":   kindInt,
	"!!float": kindFloat,
	"!!str":   kindString,
}

// scalarStyles are the styles that make a scalar something other than
// plain and untagged.
const scalarStyles = yaml.TaggedStyle | yaml.DoubleQuotedStyle | yaml.SingleQuotedStyle | yaml.LiteralStyle | yaml.FoldedStyle

func scalar(n *yaml.Node) any {
	if n.Style&yaml.TaggedStyle != 0 {
		// An explicit core tag resolves by that tag's tests only. Any other
		// tag, or a value the tag's tests refuse, reads as a string, as in
		// the reference parser (which warns).
		kind, known := tagKinds[n.ShortTag()]
		if !known || kind == kindString {
			return n.Value
		}
		if v, ok := resolvePlain(n.Value, kind, false); ok {
			return v
		}
		return n.Value
	}
	if n.Style&(scalarStyles&^yaml.TaggedStyle) != 0 {
		return n.Value
	}
	if v, ok := resolvePlain(n.Value, 0, true); ok {
		return v
	}
	return n.Value
}

// appendValue writes a decoded value as JSON, as JavaScript's JSON.stringify
// does without indentation.
func appendValue(b []byte, v any) ([]byte, error) {
	switch v := v.(type) {
	case nil:
		return append(b, "null"...), nil
	case bool:
		return strconv.AppendBool(b, v), nil
	case float64:
		return appendNumber(b, v), nil
	case string:
		return appendString(b, v), nil
	case []any:
		b = append(b, '[')
		for i, item := range v {
			if i > 0 {
				b = append(b, ',')
			}
			var err error
			if b, err = appendValue(b, item); err != nil {
				return nil, err
			}
		}
		return append(b, ']'), nil
	case *Object:
		if v == nil {
			return append(b, "null"...), nil
		}
		b = append(b, '{')
		for i, k := range v.keys {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendString(b, k)
			b = append(b, ':')
			var err error
			if b, err = appendValue(b, v.vals[k]); err != nil {
				return nil, err
			}
		}
		return append(b, '}'), nil
	}
	return nil, fmt.Errorf("format: cannot write %T as JSON", v)
}

// appendNumber writes a number as JavaScript does: the shortest form that
// reads back the same, exponent form from 1e21 and below 1e-6, -0 as 0, and
// NaN and the infinities as null (JSON has no such numbers).
func appendNumber(b []byte, f float64) []byte {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return append(b, "null"...)
	}
	if f == 0 {
		return append(b, '0')
	}
	format := byte('f')
	if abs := math.Abs(f); abs < 1e-6 || abs >= 1e21 {
		format = 'e'
	}
	b = strconv.AppendFloat(b, f, format, -1, 64)
	if format == 'e' {
		// 1e-07 to 1e-7, as JavaScript writes it.
		n := len(b)
		if n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
			b[n-2] = b[n-1]
			b = b[:n-1]
		}
	}
	return b
}

// appendString writes s as a JSON string the way JSON.stringify does: only
// the quote, the backslash, control characters and lone surrogates are
// escaped. A lone surrogate is read from its three-byte form (see
// jstext.DecodeRune); other bytes that are not UTF-8 are written as U+FFFD.
func appendString(b []byte, s string) []byte {
	const hex = "0123456789abcdef"
	b = append(b, '"')
	for len(s) > 0 {
		r, n := jstext.DecodeRune(s)
		s = s[n:]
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
			switch {
			case r < 0x20:
				b = append(b, '\\', 'u', '0', '0', hex[r>>4], hex[r&0xf])
			case r >= 0xD800 && r <= 0xDFFF:
				b = append(b, '\\', 'u', hex[r>>12], hex[r>>8&0xf], hex[r>>4&0xf], hex[r&0xf])
			default:
				b = utf8.AppendRune(b, r)
			}
		}
	}
	return append(b, '"')
}
