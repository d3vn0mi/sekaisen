package diag

import (
	"encoding/json"
	"testing"
)

func TestFindingJSONWithStage(t *testing.T) {
	got, err := json.Marshal(Finding{Check: "graph", Severity: Error, Stage: "build", Message: "m"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"check":"graph","severity":"error","stage":"build","message":"m"}`
	if string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFindingJSONWithoutStage(t *testing.T) {
	got, err := json.Marshal(Finding{Check: "schema", Severity: Warning, Message: "m"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"check":"schema","severity":"warning","message":"m"}`
	if string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFindingJSONInSlice(t *testing.T) {
	got, err := json.Marshal([]Finding{{Check: "a", Severity: Info, Message: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"check":"a","severity":"info","message":"x"}]`; string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFindingRoundTripAnyKeyOrder(t *testing.T) {
	for _, in := range []string{
		`{"check":"c","severity":"error","message":"m","stage":"s"}`,
		`{"check":"c","severity":"error","stage":"s","message":"m"}`,
	} {
		var f Finding
		if err := json.Unmarshal([]byte(in), &f); err != nil {
			t.Fatal(err)
		}
		want := Finding{Check: "c", Severity: Error, Stage: "s", Message: "m"}
		if f != want {
			t.Fatalf("got %+v, want %+v", f, want)
		}
	}
	var f Finding
	if err := json.Unmarshal([]byte(`[1]`), &f); err == nil {
		t.Fatal("expected an error for a non-object")
	}
}

func TestHasErrors(t *testing.T) {
	if HasErrors(nil) {
		t.Fatal("nil has no errors")
	}
	if HasErrors([]Finding{{Severity: Warning}, {Severity: Info}}) {
		t.Fatal("warnings and info are not errors")
	}
	if !HasErrors([]Finding{{Severity: Info}, {Severity: Error}}) {
		t.Fatal("an error must be reported")
	}
}
