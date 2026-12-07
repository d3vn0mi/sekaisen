package docs

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestGoBlocksMatchSource(t *testing.T) {
	root, tracked := repository(t)
	docs := goBlockScope(tracked)
	if err := checkScope(docs, []string{"README.md", "docs/adapter.md", "docs/format.md"}, goBlockFloor); err != nil {
		t.Fatal(err)
	}
	problems, blocks := checkGoBlocks(root, docs)
	for _, p := range problems {
		t.Error(p)
	}
	t.Logf("%d go blocks checked in %d files", blocks, len(docs))
	if blocks < goBlockMinimum {
		t.Errorf("%d go blocks checked, fewer than the %d the docs held: a block was dropped or is no "+
			"longer read as Go", blocks, goBlockMinimum)
	}
}

// goBlockFloor is fewer Markdown files than the README and docs/ hold today: a scope that
// reads less has lost files, and its pass would mean nothing.
const goBlockFloor = 4

// goBlockMinimum is how many go blocks the README and docs/ held when it was last set. A docs
// change that adds blocks raises it; only a change that removes a block on purpose lowers it,
// and says why.
const goBlockMinimum = 12

// goBlockScope is the Markdown whose Go blocks are checked: the README and every tracked .md
// file under docs/.
func goBlockScope(tracked []string) []string {
	var docs []string
	for _, f := range tracked {
		if f == "README.md" || (strings.HasPrefix(f, "docs/") && strings.HasSuffix(f, ".md")) {
			docs = append(docs, f)
		}
	}
	return docs
}

var blockMarker = regexp.MustCompile(`^<!--[ \t]*(example|declaration):[ \t]*(\S+)[ \t]*-->$`)

// checkGoBlocks checks every fenced go block in docs, files named from root, and returns its
// problems and how many go blocks it read. The line above each block says what it is:
// <!-- example: <file> --> for a copy of that whole file, byte for byte, or
// <!-- declaration: <package directory> --> for a listing of declarations that must match the
// package's own, by name, as syntax with comments and layout ignored. Paths are from root. A
// go block with neither marker is a problem, and so is a go fence the parser does not read as
// one (in a blockquote, a list item or indented four spaces or more), so that no go block
// goes unchecked.
func checkGoBlocks(root string, docs []string) (problems []problem, blocks int) {
	for _, doc := range docs {
		src, ok, err := readDoc(root, doc)
		if err != nil {
			problems = append(problems, problem{doc, 0, err.Error()})
			continue
		}
		if !ok {
			continue
		}
		text, fenced := parseMarkdown(src)
		for _, l := range text {
			if nestedGoFence(l.text) {
				problems = append(problems, problem{doc, l.n, "a go block in a blockquote, a list item or " +
					"indented four spaces or more cannot be checked; put it at the start of a line"})
			}
		}
		for _, b := range fenced {
			if !goInfo(b.info) {
				continue
			}
			blocks++
			m := blockMarker.FindStringSubmatch(strings.TrimSpace(b.above))
			var found []problem
			switch {
			case m == nil:
				found = []problem{{doc, b.line, "a go block needs <!-- example: <file> --> or " +
					"<!-- declaration: <package directory> --> on the line above it"}}
			case m[1] == "example":
				found = checkExample(root, doc, b, m[2])
			default:
				found = checkDeclarations(root, doc, b, m[2])
			}
			problems = append(problems, found...)
		}
	}
	return problems, blocks
}

// nestedFence is a fence behind a blockquote or list marker or deep indentation, on a line
// the parser keeps as text, with its info word.
var nestedFence = regexp.MustCompile("^[ \t>*+\\-0-9.)]*(?:`{3,}|~{3,})[ \t]*(\\S*)")

// nestedGoFence reports whether a text line holds a nested fence whose info word goInfo reads
// as Go.
func nestedGoFence(line string) bool {
	m := nestedFence.FindStringSubmatch(line)
	return m != nil && goInfo(m[1])
}

// goInfo reports whether a fence's info word names Go: go or golang in any case, before any
// attributes written after a comma or brace.
func goInfo(word string) bool {
	lang, _, _ := strings.Cut(strings.ToLower(word), ",")
	lang, _, _ = strings.Cut(lang, "{")
	return lang == "go" || lang == "golang"
}

// inRoot returns rel as a clean path from the root, and false when it is absolute or leads
// out of the root.
func inRoot(rel string) (string, bool) {
	p := path.Clean(rel)
	return p, !path.IsAbs(p) && p != ".." && !strings.HasPrefix(p, "../")
}

// checkExample checks that block b of doc is a byte copy of the file rel.
func checkExample(root, doc string, b fencedBlock, rel string) []problem {
	p, ok := inRoot(rel)
	if !ok {
		return []problem{{doc, b.line, fmt.Sprintf("example %s is outside the repository", rel)}}
	}
	want, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p))) //nolint:gosec // a file under the root the test names, named by the doc
	if err != nil {
		return []problem{{doc, b.line, fmt.Sprintf("example %s: %v", p, err)}}
	}
	if b.body == string(want) {
		return nil
	}
	got, lines := strings.SplitAfter(b.body, "\n"), strings.SplitAfter(string(want), "\n")
	n := 0
	for n < len(got) && n < len(lines) && got[n] == lines[n] {
		n++
	}
	return []problem{{doc, b.line + 1 + n, fmt.Sprintf("the block is not a copy of %s: they differ from its line %d", p, n+1)}}
}

// checkDeclarations checks that every declaration block b of doc lists matches the one of the
// same name in the package at dir, outside its tests.
func checkDeclarations(root, doc string, b fencedBlock, dir string) []problem {
	at := func(line int, format string, a ...any) []problem {
		return []problem{{doc, line, fmt.Sprintf(format, a...)}}
	}
	d, ok := inRoot(dir)
	if !ok {
		return at(b.line, "package directory %s is outside the repository", dir)
	}
	source, err := packageDeclarations(filepath.Join(root, filepath.FromSlash(d)))
	if err != nil {
		return at(b.line, "declaration: %v", err)
	}
	// The block is parsed after a package clause of its own, one line long, so a position's
	// line in it is the doc's line b.line + line - 1.
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", "package p\n"+b.body, parser.SkipObjectResolution)
	if err != nil {
		line := b.line
		if list := (scanner.ErrorList{}); errors.As(err, &list) && len(list) > 0 {
			line = b.line + list[0].Pos.Line - 1
		}
		return at(line, "the block does not parse as Go declarations: %v", err)
	}
	listed := declarations(f)
	if len(listed) == 0 {
		return at(b.line, "the block declares nothing")
	}
	var problems []problem
	for _, decl := range f.Decls {
		if g, ok := decl.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
			problems = append(problems, at(b.line+fset.Position(g.Pos()).Line-1, "an import is not a declaration")...)
		}
	}
	for _, l := range listed {
		line := b.line + fset.Position(l.node.Pos()).Line - 1
		s, ok := source[l.name]
		switch {
		case !ok:
			problems = append(problems, at(line, "%s is not declared in %s", l.name, d)...)
		case !sameDeclaration(l.node, s.node):
			problems = append(problems, at(line, "%s differs from its declaration in %s", l.name, d)...)
		}
	}
	return problems
}

// declared is one declaration by the name it is found by: a type's, a function's, a method's
// as Receiver.Name, or a constant's or variable's first name.
type declared struct {
	name string
	node ast.Node // *ast.FuncDecl, *ast.TypeSpec or *ast.ValueSpec
}

// declarations lists f's declarations in order.
func declarations(f *ast.File) []declared {
	var out []declared
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			out = append(out, declared{funcName(d), d})
		case *ast.GenDecl:
			for _, sp := range d.Specs {
				switch s := sp.(type) {
				case *ast.TypeSpec:
					out = append(out, declared{s.Name.Name, s})
				case *ast.ValueSpec:
					out = append(out, declared{s.Names[0].Name, s})
				}
			}
		}
	}
	return out
}

// funcName is a function's name, or a method's as Receiver.Name.
func funcName(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	t := d.Recv.List[0].Type
	for {
		switch x := t.(type) {
		case *ast.StarExpr:
			t = x.X
		case *ast.IndexExpr:
			t = x.X
		case *ast.IndexListExpr:
			t = x.X
		case *ast.Ident:
			return x.Name + "." + d.Name.Name
		default:
			return d.Name.Name
		}
	}
}

// packageDeclarations reads the declarations of the package in dir, outside its tests.
func packageDeclarations(dir string) (map[string]declared, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	out := map[string]declared{}
	n := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		n++
		for _, d := range declarations(f) {
			out[d.name] = d
		}
	}
	if n == 0 {
		return nil, fmt.Errorf("%s holds no Go source", dir)
	}
	return out, nil
}

// sameDeclaration compares two declarations as syntax trees, ignoring comments, positions
// and a function's body. A type alias and a defined type differ.
func sameDeclaration(a, b ast.Node) bool {
	switch x := a.(type) {
	case *ast.FuncDecl:
		y, ok := b.(*ast.FuncDecl)
		return ok && sameSyntax(x.Recv, y.Recv) && sameSyntax(x.Name, y.Name) && sameSyntax(x.Type, y.Type)
	case *ast.TypeSpec:
		y, ok := b.(*ast.TypeSpec)
		return ok && x.Assign.IsValid() == y.Assign.IsValid() && sameSyntax(x, y)
	default:
		return reflect.TypeOf(a) == reflect.TypeOf(b) && sameSyntax(a, b)
	}
}

var (
	posType     = reflect.TypeFor[token.Pos]()
	commentType = reflect.TypeFor[*ast.CommentGroup]()
)

// sameSyntax compares two syntax trees field by field, skipping positions and comments. Both
// are parsed without object resolution, so an identifier's object is nil on either side.
func sameSyntax(a, b any) bool {
	return sameValue(reflect.ValueOf(a), reflect.ValueOf(b))
}

func sameValue(a, b reflect.Value) bool {
	if a.IsValid() != b.IsValid() {
		return false
	}
	if !a.IsValid() {
		return true
	}
	if a.Type() != b.Type() {
		return false
	}
	switch a.Kind() {
	case reflect.Interface, reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		return sameValue(a.Elem(), b.Elem())
	case reflect.Struct:
		for i := range a.NumField() {
			switch a.Type().Field(i).Type {
			case posType, commentType:
				continue
			}
			if !sameValue(a.Field(i), b.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Slice:
		if a.Len() != b.Len() {
			return false
		}
		for i := range a.Len() {
			if !sameValue(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	default:
		return a.Equal(b)
	}
}

const sourceFile = `package p

import "context"

// Options configure a thing.
type Options struct {
	// Name names it.
	Name string
	Size int
}

// Harness is driven.
type Harness interface {
	Start(ctx context.Context, key string) (string, error)
	Stop() error
}

type Thing struct{}

// New makes a thing.
func New(o Options) (*Thing, error) { return &Thing{}, nil }

func (t *Thing) Run(n int) error { return nil }

const A, B = 1, 2

type Alias = Options
`

const exampleFile = "package p_test\n\nfunc Example() {}\n"

func TestGoBlockFailures(t *testing.T) {
	doc := strings.Join([]string{
		"# Doc",                                 // 1
		"<!-- example: ex/example_test.go -->",  // 2
		"```go",                                 // 3
		"package p_test",                        // 4
		"",                                      // 5
		"func Example() {}",                     // 6
		"```",                                   // 7
		"<!-- example: ex/example_test.go -->",  // 8: a stale copy
		"```go",                                 // 9
		"package p_test",                        // 10
		"",                                      // 11
		"func Example() { println() }",          // 12
		"```",                                   // 13
		"<!-- declaration: p -->",               // 14: the docs' own comments and layout
		"```go",                                 // 15
		"// Options, as the docs explain them.", // 16
		"type Options struct {",                 // 17
		"\tName string // what it is called",    // 18
		"",                                      // 19
		"\tSize int",                            // 20
		"}",                                     // 21
		"",                                      // 22
		"type Harness interface {",              // 23
		"\tStart(ctx context.Context, key string) (string, error)", // 24
		"\tStop() error",                      // 25
		"}",                                   // 26
		"",                                    // 27
		"func New(o Options) (*Thing, error)", // 28
		"func (t *Thing) Run(n int) error",    // 29
		"const A, B = 1, 2",                   // 30
		"type Alias = Options",                // 31
		"```",                                 // 32
		"<!-- declaration: p -->",             // 33: a renamed field
		"```go",                               // 34
		"type Options struct {",               // 35
		"\tTitle string",                      // 36
		"\tSize  int",                         // 37
		"}",                                   // 38
		"```",                                 // 39
		"<!-- declaration: p -->",             // 40: a missing method
		"```go",                               // 41
		"type Harness interface {",            // 42
		"\tStart(ctx context.Context, key string) (string, error)", // 43
		"}",                                    // 44
		"```",                                  // 45
		"<!-- declaration: p -->",              // 46: changed signatures
		"```go",                                // 47
		"func (t *Thing) Run(n int64) error",   // 48
		"func New(o *Options) (*Thing, error)", // 49
		"type Alias Options",                   // 50
		"```",                                  // 51
		"",                                     // 52: an unclassified block
		"```go",                                // 53
		"x := 1",                               // 54
		"```",                                  // 55
		"<!-- example: ex/gone_test.go -->",    // 56: a missing file
		"```go",                                // 57
		"```",                                  // 58
		"<!-- declaration: p -->",              // 59: a missing declaration
		"```go",                                // 60
		"func Gone()",                          // 61
		"```",                                  // 62
		"<!-- declaration: q -->",              // 63: a missing package
		"```go",                                // 64
		"type T int",                           // 65
		"```",                                  // 66
		"<!-- declaration: p -->",              // 67: not declarations
		"```go",                                // 68
		"type T int",                           // 69
		"x := 1",                               // 70
		"```",                                  // 71
		"<!-- declaration: p -->",              // 72: an import
		"```go",                                // 73
		"import \"context\"",                   // 74
		"type Thing struct{}",                  // 75
		"```",                                  // 76
		"<!-- example: ../outside.go -->",      // 77
		"```go",                                // 78
		"```",                                  // 79
		"```ts",                                // 80: not a go block
		"let x = 1;",                           // 81
		"```",                                  // 82
	}, "\n") + "\n"
	root, _ := writeTree(t, map[string]string{
		"README.md":          doc,
		"p/p.go":             sourceFile,
		"p/p_test.go":        "package p\n\ntype Gone struct{}\n",
		"ex/example_test.go": exampleFile,
	})
	problems, _ := checkGoBlocks(root, []string{"README.md"})
	got := problemStrings(problems)
	want := []string{
		"README.md:12: the block is not a copy of ex/example_test.go: they differ from its line 3",
		"README.md:35: Options differs from its declaration in p",
		"README.md:42: Harness differs from its declaration in p",
		"README.md:48: Thing.Run differs from its declaration in p",
		"README.md:49: New differs from its declaration in p",
		"README.md:50: Alias differs from its declaration in p",
		"README.md:53: a go block needs <!-- example: <file> --> or <!-- declaration: <package directory> --> on the line above it",
		"README.md:57: example ex/gone_test.go: open " + filepath.Join(root, "ex", "gone_test.go") + ": no such file or directory",
		"README.md:61: Gone is not declared in p",
		"README.md:64: declaration: open " + filepath.Join(root, "q") + ": no such file or directory",
		"README.md:70: the block does not parse as Go declarations: 3:1: expected declaration, found x",
		"README.md:74: an import is not a declaration",
		"README.md:78: example ../outside.go is outside the repository",
	}
	if !slices.Equal(got, want) {
		t.Errorf("problems:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestGoBlockInfoStrings(t *testing.T) {
	doc := strings.Join([]string{
		"```Go",             // 1
		"```",               // 2
		"```golang",         // 3
		"```",               // 4
		"```GOLANG title=x", // 5
		"```",               // 6
		"```go,linenos",     // 7
		"```",               // 8
		"```go{1,3}",        // 9
		"```",               // 10
		"```gomod",          // 11
		"```",               // 12
		"```gotemplate",     // 13
		"```",               // 14
		"```text go",        // 15
		"```",               // 16
	}, "\n") + "\n"
	root, _ := writeTree(t, map[string]string{"README.md": doc})
	problems, blocks := checkGoBlocks(root, []string{"README.md"})
	var lines []int
	for _, p := range problems {
		lines = append(lines, p.line)
	}
	if want := []int{1, 3, 5, 7, 9}; !slices.Equal(lines, want) || blocks != 5 {
		t.Errorf("unmarked go blocks at lines %v of %d read, want %v of 5:\n%s", lines, blocks, want,
			strings.Join(problemStrings(problems), "\n"))
	}
}

func TestGoBlockNestedFences(t *testing.T) {
	doc := strings.Join([]string{
		"> ```go",               // 1
		"> x := 1",              // 2
		"> ```",                 // 3
		"- item",                // 4
		"",                      // 5
		"    ```go",             // 6
		"    x := 1",            // 7
		"    ```",               // 8
		"> ~~~go title=x",       // 9
		"> ~~~",                 // 10
		"> ```gomod",            // 11
		"> ```",                 // 12
		"text ```go inline",     // 13
		"> ```go-template",      // 14
		"> ```",                 // 15
		"    ```go.mod",         // 16
		"    ```",               // 17
		"- ```gomod",            // 18
		"  ```",                 // 19: an indented closer is read as an opener, closed below
		"```",                   // 20
		"> ```Go",               // 21
		"> ```",                 // 22
		"    ~~~golang title=x", // 23
		"    ~~~",               // 24
		"1. ```Golang",          // 25: its indented closer opens a fence the parser runs to the end
		"   ```",                // 26
		"```go",                 // 27
	}, "\n") + "\n"
	root, _ := writeTree(t, map[string]string{"README.md": doc})
	problems, blocks := checkGoBlocks(root, []string{"README.md"})
	var lines []int
	for _, p := range problems {
		if !strings.Contains(p.msg, "cannot be checked") {
			t.Errorf("unexpected problem %s", p)
		}
		lines = append(lines, p.line)
	}
	if want := []int{1, 6, 9, 21, 23, 25}; !slices.Equal(lines, want) || blocks != 0 {
		t.Errorf("nested go fences at lines %v (%d blocks read), want %v (0)", lines, blocks, want)
	}
}
