package schema_test

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/d3vn0mi/sekaisen/schema"
)

// The TypeScript reference keeps its own copy of the schema until it is removed; the two
// must stay byte for byte the same.
func TestFormat1MatchesTypeScriptCopy(t *testing.T) {
	want, err := os.ReadFile("../src/format/schema.json")
	if err != nil {
		t.Skipf("TypeScript reference not present: %v", err)
	}
	if !bytes.Equal(schema.Format1(), want) {
		t.Fatal("schema/format-1.json differs from src/format/schema.json")
	}
}

func TestFormat1IsValidJSON(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(schema.Format1(), &doc); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
}

func TestFormat1ReturnsACopy(t *testing.T) {
	a := schema.Format1()
	a[0] = 'X'
	if schema.Format1()[0] == 'X' {
		t.Fatal("mutating the result changed the embedded schema")
	}
}
