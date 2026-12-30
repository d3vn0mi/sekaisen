// Package completion is the two tools an agent finishes a stage with,
// stage_complete and stage_progress, as handlers over the engine. A tool is
// described without reference to any harness: a server that speaks a
// harness's protocol wraps it.
package completion

import (
	"context"
	"encoding/json"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
)

// Tool is one tool an agent can call.
type Tool struct {
	Name        string
	Description string
	// InputSchema is the JSON Schema of the arguments in its compact form
	// (as JSON.stringify writes it), keys in the order the reference lists
	// them.
	InputSchema json.RawMessage
	// Handle runs one call. Whatever goes wrong is in the Result; a call
	// never fails any other way.
	Handle func(ctx context.Context, args json.RawMessage, caller Caller) Result
}

// Caller is who is calling a tool, as the harness reports it.
type Caller struct {
	// Agent is the calling agent; empty when the harness does not say.
	Agent string
}

// Result is a tool's answer: the text to show the agent, and whether the
// call failed.
type Result struct {
	Text    string
	IsError bool
}

const (
	completeSchema = `{"type":"object","properties":{"token":{"type":"string"},"outcome":{"type":"string"},` +
		`"fields":{"type":"object"},"artifacts":{"type":"array","items":{"type":"string"}}},` +
		`"required":["token","outcome"],"additionalProperties":false}`
	progressSchema = `{"type":"object","properties":{"token":{"type":"string"},"note":{"type":"string"}},` +
		`"required":["token","note"],"additionalProperties":false}`
)

// Calls is the part of the engine the tools use: the engine itself, or a
// client that makes the same two calls through serve's socket.
type Calls interface {
	Complete(ctx context.Context, p engine.CompleteParams) (engine.Result, error)
	Progress(ctx context.Context, p engine.ProgressParams) (engine.Result, error)
}

// Tools returns stage_complete and stage_progress over e, a dispatching or a
// completion-only engine.
func Tools(e *engine.Engine) []Tool { return ToolsOver(e) }

// ToolsOver returns stage_complete and stage_progress over any Calls. An
// error from a call is the tool's error, after "the pipeline engine
// failed: ".
func ToolsOver(e Calls) []Tool {
	return []Tool{
		{
			Name: "stage_complete",
			Description: "Report the result of your pipeline stage: the completion token from your brief, " +
				"one of the outcomes it lists, and that outcome's fields.",
			InputSchema: json.RawMessage(completeSchema),
			Handle:      func(ctx context.Context, args json.RawMessage, c Caller) Result { return complete(ctx, e, args, c) },
		},
		{
			Name: "stage_progress",
			Description: "Save a checkpoint for your pipeline stage when you cannot finish in this turn: " +
				"what is done, what is next, and where the work lives.",
			InputSchema: json.RawMessage(progressSchema),
			Handle:      func(ctx context.Context, args json.RawMessage, c Caller) Result { return progress(ctx, e, args, c) },
		},
	}
}

func failure(text string) Result { return Result{Text: text, IsError: true} }

// engineFailed is the answer to a call the engine could not carry out.
func engineFailed(err error) Result {
	return failure("the pipeline engine failed: " + err.Error())
}

// asObject reads args as a JSON object, keys in order; nil when it is
// anything else.
func asObject(args json.RawMessage) *format.Object {
	v, err := format.DecodeJSON(args)
	if err != nil {
		return nil
	}
	o, _ := v.(*format.Object)
	return o
}

// text is the value under key when it is a string.
func text(o *format.Object, key string) (string, bool) {
	v, _ := o.Get(key)
	s, ok := v.(string)
	return s, ok
}

func complete(ctx context.Context, e Calls, args json.RawMessage, caller Caller) Result {
	a := asObject(args)
	if a == nil {
		return failure("arguments must be an object")
	}
	tok, ok := text(a, "token")
	if !ok {
		return failure("token must be a string")
	}
	outcome, ok := text(a, "outcome")
	if !ok {
		return failure("outcome must be a string naming a declared outcome")
	}
	p := engine.CompleteParams{Token: tok, Outcome: outcome, CallerAgent: caller.Agent}
	if v, given := a.Get("artifacts"); given {
		list, ok := v.([]any)
		if !ok {
			return failure("artifacts must be a list of strings")
		}
		p.Artifacts = make([]string, len(list))
		for i, item := range list {
			if p.Artifacts[i], ok = item.(string); !ok {
				return failure("artifacts must be a list of strings")
			}
		}
	}
	if v, given := a.Get("fields"); given {
		b, err := format.EncodeJSON(v)
		if err != nil {
			return engineFailed(err)
		}
		p.Fields = b
	}
	res, err := e.Complete(ctx, p)
	if err != nil {
		return engineFailed(err)
	}
	if !res.OK {
		return failure(res.Error)
	}
	lead := "Recorded outcome " + outcome + "."
	if res.Applied == "already" {
		lead = "Already recorded: outcome " + outcome + "."
	}
	return Result{Text: lead + " Your part of this stage is done; you can end your turn."}
}

func progress(ctx context.Context, e Calls, args json.RawMessage, caller Caller) Result {
	a := asObject(args)
	if a == nil {
		return failure("arguments must be an object")
	}
	tok, ok := text(a, "token")
	if !ok {
		return failure("token must be a string")
	}
	note, ok := text(a, "note")
	if !ok {
		return failure("note must be a string")
	}
	res, err := e.Progress(ctx, engine.ProgressParams{Token: tok, Note: note, CallerAgent: caller.Agent})
	if err != nil {
		return engineFailed(err)
	}
	if !res.OK {
		return failure(res.Error)
	}
	return Result{Text: "Checkpoint saved. A later turn starts from this note."}
}
