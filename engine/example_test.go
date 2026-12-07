// A host in brief: one pipeline, the in-memory store, and a harness that
// stands in for the agent. The engine starts the agent's turn on a tick;
// the agent completes its stage with the token its brief carries, and the
// run ends. docs/embedding.md walks through a whole host.
package engine_test

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

const greetPipeline = `format: 1
id: greet
version: 1
start: greet
stages:
  greet:
    type: agent
    agent: greeter
    brief: briefs/greet.md
    outcomes:
      greeted: { fields: { text: string }, next: done }
  done: { type: end, status: completed }
`

// oneAgent keeps the last turn the engine started and reports every turn
// as still running; the example plays the agent.
type oneAgent struct{ last adapter.StartTurn }

func (h *oneAgent) Capabilities(context.Context) (adapter.Capabilities, error) {
	return adapter.Capabilities{TurnCap: 10 * time.Minute, MaxConcurrent: 1}, nil
}

func (h *oneAgent) OpenSession(context.Context, string, string) error { return nil }

func (h *oneAgent) StartTurn(_ context.Context, p adapter.StartTurn) (string, error) {
	h.last = p
	return "turn-" + p.IdempotencyKey, nil
}

func (h *oneAgent) ReadRunOutcome(context.Context, string) (adapter.RunOutcome, error) {
	return adapter.RunOutcome{State: adapter.StateRunning}, nil
}

func (h *oneAgent) Deliver(context.Context, string, string) error { return nil }

// onePipeline is the definition source: the version new runs start on.
type onePipeline struct{ loaded *format.Loaded }

func (s onePipeline) Current(id string) (*format.Loaded, bool) {
	return s.loaded, id == s.loaded.Def.ID
}

func Example() {
	ctx := context.Background()
	loaded, err := format.LoadBytes("pipelines/greet/pipeline.yaml", []byte(greetPipeline),
		func(string) ([]byte, error) { return []byte("Greet the reader.\n"), nil })
	if err != nil {
		log.Fatal(err)
	}
	if len(loaded.Problems) > 0 {
		log.Fatal(loaded.Problems)
	}
	agent := &oneAgent{}
	eng, err := engine.New(engine.Options{
		Store:       memstore.New(), // pgstore.Open for runs that outlive the process
		Harness:     agent,
		Definitions: onePipeline{loaded},
	})
	if err != nil {
		log.Fatal(err)
	}
	runID, err := eng.StartRun(ctx, "greet", nil, engine.StartOptions{})
	if err != nil {
		log.Fatal(err)
	}
	if err := eng.Tick(ctx); err != nil { // a host calls Run, which ticks for it
		log.Fatal(err)
	}

	// The agent reads its token from the brief and calls stage_complete.
	_, rest, _ := strings.Cut(agent.last.Message, "Your completion token is: ")
	token, _, _ := strings.Cut(rest, "\n")
	res, err := eng.Complete(ctx, engine.CompleteParams{
		Token: token, Outcome: "greeted", Fields: []byte(`{"text":"hello"}`),
	})
	if err != nil {
		log.Fatal(err)
	}
	view, err := eng.Status(ctx, runID)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(agent.last.Agent, res.OK, res.Next, view.Run.Status)
	// Output: greeter true done completed
}
