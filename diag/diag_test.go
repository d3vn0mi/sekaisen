package diag

import (
	"bytes"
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

// A finding is written as JSON.stringify writes it: <, > and & stay as
// they are, and so do U+2028 and U+2029. encoding/json may escape some of
// them again (which ones depends on the call and the Go release), but the
// value stays the same.
func TestFindingJSONBytesMatchJavaScript(t *testing.T) {
	f := Finding{Check: "guard", Severity: Error, Stage: "s",
		Message: "count(a.b) < 3 && x > y \u2028\u2029 \"q\" \\ \n\t\b\f\r\u0001\u001f\u007f é 😀"}
	// Node 25: JSON.stringify({check, severity, stage, message}).
	want := `{"check":"guard","severity":"error","stage":"s","message":"count(a.b) < 3 && x > y ` +
		"\u2028\u2029" + ` \"q\" \\ \n\t\b\f\r\u0001\u001f` + "\u007f é 😀" + `"}`
	got, err := f.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("MarshalJSON\n got %s\nwant %s", got, want)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(f); err != nil {
		t.Fatal(err)
	}
	var back Finding
	if err := json.Unmarshal(b.Bytes(), &back); err != nil || back != f {
		t.Errorf("through an Encoder: %s gives %+v, %v", b.String(), back, err)
	}
}

func TestFindingJSONInvalidUTF8(t *testing.T) {
	got, err := Finding{Check: "c", Severity: Info, Message: "a\xffb"}.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"check":"c","severity":"info","message":"a` + "�" + `b"}`; string(got) != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
