package format

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/schema"
)

// TestStageKindsExhaustive holds the schema's stage union, the stage table
// and the Go stage types together: every branch of $defs/stage.oneOf names a
// stage definition whose type constant has exactly one entry in stageKinds,
// every entry is one branch, and every Go type that implements Stage has
// exactly one entry.
func TestStageKindsExhaustive(t *testing.T) {
	var doc struct {
		Defs map[string]struct {
			OneOf []struct {
				Ref string `json:"$ref"`
			} `json:"oneOf"`
			Properties map[string]struct {
				Const any `json:"const"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(schema.Format1(), &doc); err != nil {
		t.Fatal(err)
	}
	union := doc.Defs["stage"].OneOf
	if len(union) == 0 {
		t.Fatal("the schema has no $defs/stage oneOf")
	}

	seen := map[string]bool{}
	for _, branch := range union {
		def, ok := strings.CutPrefix(branch.Ref, "#/$defs/")
		if !ok {
			t.Errorf("branch %q is not a local $defs reference", branch.Ref)
			continue
		}
		typ, ok := doc.Defs[def].Properties["type"].Const.(string)
		if !ok {
			t.Errorf("$defs/%s has no string type constant", def)
			continue
		}
		if seen[typ] {
			t.Errorf("type %q has two branches", typ)
		}
		seen[typ] = true
		kind, ok := stageKinds[typ]
		switch {
		case !ok:
			t.Errorf("schema stage type %q ($defs/%s) has no entry in stageKinds", typ, def)
		case kind.def != def:
			t.Errorf("stageKinds[%q] names $defs/%s, the schema $defs/%s", typ, kind.def, def)
		case kind.zero.Type() != typ:
			t.Errorf("stageKinds[%q] builds %T, whose Type is %q", typ, kind.zero, kind.zero.Type())
		}
	}
	for typ := range stageKinds {
		if !seen[typ] {
			t.Errorf("stageKinds[%q] is not a branch of $defs/stage", typ)
		}
	}

	// Every Go stage type has one entry, and the entries' Go types differ.
	var inTable []string
	for _, kind := range stageKinds {
		inTable = append(inTable, reflect.TypeOf(kind.zero).Elem().Name())
	}
	slices.Sort(inTable)
	if got := slices.Compact(slices.Clone(inTable)); len(got) != len(inTable) {
		t.Errorf("stageKinds maps two types to one Go type: %v", inTable)
	}
	if declared := stageTypesDeclared(t); !slices.Equal(declared, inTable) {
		t.Errorf("Go stage types %v, stageKinds holds %v", declared, inTable)
	}
}

// stageTypesDeclared lists the types of this package with an isStage
// method, the sealed marker of Stage.
func stageTypesDeclared(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name.Name != "isStage" {
				continue
			}
			recv := fn.Recv.List[0].Type
			if star, ok := recv.(*ast.StarExpr); ok {
				recv = star.X
			}
			if id, ok := recv.(*ast.Ident); ok {
				out = append(out, id.Name)
			}
		}
	}
	slices.Sort(out)
	return out
}
