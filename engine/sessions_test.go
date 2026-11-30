package engine

import (
	"math"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
)

func TestSessionKey(t *testing.T) {
	run := &format.AgentStage{Agent: "drafter", Session: format.SessionRun}
	project := &format.AgentStage{Agent: "drafter", Session: format.SessionProject}
	in := func(v any) any { return object("project", v) }
	for _, tc := range []struct {
		st     *format.AgentStage
		inputs any
		want   string
	}{
		{run, in("acme"), "run:r_1:drafter"},
		{project, in("acme"), "project:acme:drafter"},
		{project, in(1.5), "project:1.5:drafter"},
		{project, in(1e21), "project:1e+21:drafter"},
		{project, in(math.Copysign(0, -1)), "project:0:drafter"},
		{project, in(true), "project:r_1:drafter"},
		{project, in(nil), "project:r_1:drafter"},
		{project, format.NewObject(), "project:r_1:drafter"},
		{project, nil, "project:r_1:drafter"},
	} {
		if got := sessionKey("r_1", tc.inputs, tc.st); got != tc.want {
			t.Errorf("session key %q, want %q", got, tc.want)
		}
	}
	for _, tc := range []struct {
		f    float64
		want string
	}{{math.Inf(1), "Infinity"}, {math.Inf(-1), "-Infinity"}, {math.NaN(), "NaN"}, {1e-7, "1e-7"}, {100, "100"}} {
		if got := numberText(tc.f); got != tc.want {
			t.Errorf("numberText(%v) = %q, want %q", tc.f, got, tc.want)
		}
	}
}
