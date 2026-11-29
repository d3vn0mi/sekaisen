package format

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/d3vn0mi/sekaisen/schema"
)

// The typed constants name exactly the values the schema allows.
func TestEnumConstantsMatchTheSchema(t *testing.T) {
	var doc struct {
		Defs map[string]struct {
			Properties map[string]struct {
				Enum  []string `json:"enum"`
				Const string   `json:"const"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(schema.Format1(), &doc); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		def, prop string
		want      []string
	}{
		{"endStage", "status", []string{string(EndCompleted), string(EndFailed), string(EndCanceled)}},
		{"agentStage", "session", []string{string(SessionRun), string(SessionProject)}},
		{"gateStage", "who", []string{string(WhoOperator)}},
	} {
		p, ok := doc.Defs[c.def].Properties[c.prop]
		if !ok {
			t.Fatalf("schema has no %s.%s", c.def, c.prop)
		}
		got := p.Enum
		if p.Const != "" {
			got = []string{p.Const}
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s.%s: schema %q, constants %q", c.def, c.prop, got, c.want)
		}
	}

	l, err := LoadBytes("/demo/pipeline.yaml", []byte("format: 1\nid: p\nversion: 1\nstart: g\nstages:\n"+
		"  g: {type: gate, who: operator, timeout: 1h, on_timeout: {next: a}, outcomes: {ok: {next: a}}}\n"+
		"  a: {type: agent, agent: drafter, brief: b.md, outcomes: {ok: {next: z}}}\n"+
		"  z: {type: end, status: canceled}\n"), func(string) ([]byte, error) { return []byte("x"), nil })
	if err != nil || len(l.Problems) > 0 {
		t.Fatalf("%v %q", err, l.Problems)
	}
	g, _ := l.Def.Stages.Get("g")
	a, _ := l.Def.Stages.Get("a")
	z, _ := l.Def.Stages.Get("z")
	if g.(*GateStage).Who != WhoOperator || a.(*AgentStage).Session != SessionRun || z.(*EndStage).Status != EndCanceled {
		t.Errorf("who %q, session %q, status %q", g.(*GateStage).Who, a.(*AgentStage).Session, z.(*EndStage).Status)
	}
}
