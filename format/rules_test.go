package format

import (
	"slices"
	"testing"
)

func TestFailedEndIsTheFirstFailedEnd(t *testing.T) {
	var d Definition
	if id, ok := FailedEnd(&d); ok || id != "" {
		t.Errorf("no stages: got %q, %v", id, ok)
	}
	d.Stages.Set("a", &AgentStage{})
	d.Stages.Set("done", &EndStage{Status: EndCompleted})
	d.Stages.Set("oops", &EndStage{Status: EndFailed})
	d.Stages.Set("worse", &EndStage{Status: EndFailed})
	if id, ok := FailedEnd(&d); !ok || id != "oops" {
		t.Errorf("got %q, %v, want oops", id, ok)
	}
}

func TestDefaultsToSupervisor(t *testing.T) {
	named := "done"
	var d Definition
	d.Stages.Set("agent", &AgentStage{})
	d.Stages.Set("handled", &AgentStage{OnExhausted: &named})
	d.Stages.Set("action", &ActionStage{})
	d.Stages.Set("check", &CheckStage{})
	d.Stages.Set("until", &WaitStage{Until: "{{inputs.at}}"})
	d.Stages.Set("for", &WaitStage{})
	d.Stages.Set("gate", &GateStage{})
	d.Stages.Set("operate", &AgentStage{})
	d.Stages.Set("done", &EndStage{Status: EndCompleted})
	ids := []string{"agent", "handled", "action", "check", "until", "for", "gate", "operate", "done", "ghost"}
	for _, id := range ids {
		if DefaultsToSupervisor(&d, id) {
			t.Errorf("%s defaults to a supervisor the definition lacks", id)
		}
	}
	d.Supervisor = &Supervisor{Stage: "operate", Max: DefaultSupervisorMax}
	var got []string
	for _, id := range ids {
		if DefaultsToSupervisor(&d, id) {
			got = append(got, id)
		}
	}
	if want := []string{"agent", "action", "check", "until"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestPlaceholdersAreMatchedAsJavaScriptMatchesThem(t *testing.T) {
	text := "{{ a.b }} x {{\u00a0run.id\ufeff}} {{{c}}} {{\u0085d}} {{}} {{ e {{f}} }}"
	got := Placeholders(text)
	var names []string
	for _, p := range got {
		names = append(names, p.Name)
		if raw := text[p.Start:p.End]; raw[:2] != "{{" || raw[len(raw)-2:] != "}}" {
			t.Errorf("%q: offsets cover %q", p.Name, raw)
		}
	}
	// The braces hold no brace, so "{{{c}}}" holds "{{c}}" and "{{ e {{f}}"
	// only "{{f}}"; U+0085 is not white space to JavaScript.
	if want := []string{"a.b", "run.id", "c", "\u0085d", "", "f"}; !slices.Equal(names, want) {
		t.Errorf("names = %q, want %q", names, want)
	}
	if got[0].Start != 0 || got[0].End != len("{{ a.b }}") {
		t.Errorf("first placeholder at %d..%d", got[0].Start, got[0].End)
	}
	if Placeholders("no braces {here}") != nil {
		t.Error("a text without placeholders gave some")
	}
}
