package host

import (
	"context"
	"errors"
	"testing"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
)

func TestRegisterAndLookup(t *testing.T) {
	r := NewRegistry()
	if err := r.RegisterCheck("demo.c", func(context.Context, StageCtx) (string, error) { return "pass", nil }); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterAction("demo.a", func(context.Context, StageCtx, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterFact("demo.f", func(context.Context, StageCtx) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	c, ok := r.Check("demo.c")
	if !ok {
		t.Fatal("check not found")
	}
	if out, err := c(context.Background(), StageCtx{}); out != "pass" || err != nil {
		t.Fatalf("got %q, %v", out, err)
	}
	if _, ok := r.Action("demo.a"); !ok {
		t.Fatal("action not found")
	}
	if _, ok := r.Fact("demo.f"); !ok {
		t.Fatal("fact not found")
	}
	if _, ok := r.Check("demo.a"); ok {
		t.Fatal("kinds must not share names")
	}
	if _, ok := r.Action("missing"); ok {
		t.Fatal("missing action found")
	}
	if _, ok := r.Fact("missing"); ok {
		t.Fatal("missing fact found")
	}
}

func TestDuplicateRefused(t *testing.T) {
	r := NewRegistry()
	check := func(context.Context, StageCtx) (string, error) { return "", nil }
	action := func(context.Context, StageCtx, string) error { return nil }
	fact := func(context.Context, StageCtx) (bool, error) { return false, nil }
	if err := r.RegisterCheck("x", check); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterCheck("x", check); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("check: got %v", err)
	}
	if err := r.RegisterAction("x", action); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterAction("x", action); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("action: got %v", err)
	}
	if err := r.RegisterFact("x", fact); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterFact("x", fact); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("fact: got %v", err)
	}
}

func TestNilRefused(t *testing.T) {
	r := NewRegistry()
	if err := r.RegisterCheck("n", nil); err == nil {
		t.Fatal("nil check accepted")
	}
	if err := r.RegisterAction("n", nil); err == nil {
		t.Fatal("nil action accepted")
	}
	if err := r.RegisterFact("n", nil); err == nil {
		t.Fatal("nil fact accepted")
	}
	if _, ok := r.Check("n"); ok {
		t.Fatal("a refused registration must not be stored")
	}
	// A refused nil does not reserve the name.
	if err := r.RegisterCheck("n", func(context.Context, StageCtx) (string, error) { return "", nil }); err != nil {
		t.Fatal(err)
	}
}

func TestHostChecksKeepOrder(t *testing.T) {
	r := NewRegistry()
	var order []string
	mk := func(name string) HostCheck {
		return func(context.Context, *format.Definition, *format.Loaded) ([]diag.Finding, error) {
			order = append(order, name)
			return []diag.Finding{{Check: name, Severity: diag.Info}}, nil
		}
	}
	r.AddHostCheck(mk("a"))
	r.AddHostCheck(nil)
	r.AddHostCheck(mk("b"))
	got := r.HostChecks()
	if len(got) != 2 {
		t.Fatalf("got %d host checks, want 2", len(got))
	}
	for _, hc := range got {
		if _, err := hc(context.Background(), &format.Definition{}, &format.Loaded{}); err != nil {
			t.Fatal(err)
		}
	}
	if order[0] != "a" || order[1] != "b" {
		t.Fatalf("order %v", order)
	}
	// The returned slice is a copy.
	got[0] = nil
	if r.HostChecks()[0] == nil {
		t.Fatal("HostChecks leaked its backing slice")
	}
}

func TestZeroRegistryIsReady(t *testing.T) {
	var r Registry
	if _, ok := r.Check("demo.c"); ok {
		t.Fatal("empty registry found a check")
	}
	if err := r.RegisterCheck("demo.c", func(context.Context, StageCtx) (string, error) { return "pass", nil }); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterAction("demo.a", func(context.Context, StageCtx, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterFact("demo.f", func(context.Context, StageCtx) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	_, c := r.Check("demo.c")
	_, a := r.Action("demo.a")
	_, f := r.Fact("demo.f")
	if !c || !a || !f {
		t.Fatalf("lookups after registering: check %v, action %v, fact %v", c, a, f)
	}
	if err := r.RegisterCheck("demo.c", func(context.Context, StageCtx) (string, error) { return "", nil }); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate: %v", err)
	}
}
