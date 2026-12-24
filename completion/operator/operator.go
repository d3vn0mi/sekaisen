// Package operator serves the operator's tools over a running serve's
// control socket, as MCP tools in the shape package completion defines.
// It is apart from completion so that a host that embeds the stage tools
// does not link serve and what serve links.
package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/d3vn0mi/sekaisen/completion"
	"github.com/d3vn0mi/sekaisen/serve"
)

const (
	pipelineListSchema   = `{"type":"object","properties":{},"additionalProperties":false}`
	pipelineStatusSchema = `{"type":"object","properties":{"run_id":{"type":"string"}},"additionalProperties":false}`
	pipelineStartSchema  = `{"type":"object","properties":{"pipeline":{"type":"string"},"inputs":{"type":"object"}},` +
		`"required":["pipeline","inputs"],"additionalProperties":false}`
	pipelineCancelSchema = `{"type":"object","properties":{"run_id":{"type":"string"},"reason":{"type":"string"}},` +
		`"required":["run_id","reason"],"additionalProperties":false}`
	gateResolveSchema = `{"type":"object","properties":{"run_id":{"type":"string"},"outcome":{"type":"string"},` +
		`"note":{"type":"string"}},"required":["run_id","outcome"],"additionalProperties":false}`
	turnAnswerSchema = `{"type":"object","properties":{"run_id":{"type":"string"},"text":{"type":"string"},` +
		`"question":{"type":"string"}},"required":["run_id","text","question"],"additionalProperties":false}`
	pipelineReloadSchema = `{"type":"object","properties":{},"additionalProperties":false}`
)

// liveRunsLimit is the most runs pipeline_status lists.
const liveRunsLimit = 200

// unreachable is the answer when the control socket cannot be called or its
// reply cannot be read. The transport's own text can carry the socket's
// path, so it is never passed on.
const unreachable = "the control socket did not give a usable answer; read the run's status before repeating a call that changes it"

// controlCalls is the part of the control client the tools use.
type controlCalls interface {
	Pipelines(ctx context.Context) ([]serve.Pipeline, error)
	Start(ctx context.Context, req serve.StartRequest) (string, error)
	Runs(ctx context.Context, q serve.RunsQuery) ([]serve.RunInfo, error)
	Run(ctx context.Context, runID string) (serve.RunView, error)
	Cancel(ctx context.Context, runID, actor, reason string) error
	Gate(ctx context.Context, runID, outcome, actor string, note *string) error
	Answer(ctx context.Context, runID string, a serve.AnswerRequest) error
	Reload(ctx context.Context, actor string) ([]serve.Pipeline, error)
}

// Tools returns the operator's tools over a running serve's control
// socket: pipeline_list, pipeline_status, pipeline_start, pipeline_cancel,
// gate_resolve, turn_answer and pipeline_reload; with readOnly, only the
// first two. Every change is made as actor; no tool takes an actor from
// its caller. turn_answer answers an agent's question as the operator, so
// these tools are never a stage's: an agent holding them could answer its
// own question.
func Tools(c *serve.Client, actor string, readOnly bool) []completion.Tool {
	return toolsOver(c, actor, readOnly)
}

func failure(text string) completion.Result { return completion.Result{Text: text, IsError: true} }

func toolsOver(c controlCalls, actor string, readOnly bool) []completion.Tool {
	tools := []completion.Tool{
		{
			Name:        "pipeline_list",
			Description: "List the pipelines of the pipelines folder: each one's id, version and whether it is ready or refused, with the findings of a refused one.",
			InputSchema: json.RawMessage(pipelineListSchema),
			Handle: func(ctx context.Context, args json.RawMessage, _ completion.Caller) completion.Result {
				if bad := noArguments(args); bad != nil {
					return *bad
				}
				ps, err := c.Pipelines(ctx)
				return answer(map[string]any{"pipelines": nonNil(ps)}, err)
			},
		},
		{
			Name: "pipeline_status",
			Description: "Show one run (its stage, live stage run, open gate and last transitions) when given a run_id; " +
				"without one, list the live runs.",
			InputSchema: json.RawMessage(pipelineStatusSchema),
			Handle: func(ctx context.Context, args json.RawMessage, _ completion.Caller) completion.Result {
				var a struct {
					RunID *string `json:"run_id"`
				}
				if bad := decode(args, &a); bad != nil {
					return *bad
				}
				if a.RunID == nil {
					runs, err := c.Runs(ctx, serve.RunsQuery{Status: []string{"working", "input_required"}, Limit: liveRunsLimit})
					return answer(map[string]any{"runs": nonNil(runs)}, err)
				}
				if strings.TrimSpace(*a.RunID) == "" {
					return failure("run_id must not be empty; leave it out to list the live runs")
				}
				v, err := c.Run(ctx, *a.RunID)
				return answer(v, err)
			},
		},
	}
	if readOnly {
		return tools
	}
	return append(tools,
		completion.Tool{
			Name: "pipeline_start",
			Description: "Start a run of a ready pipeline with the given inputs, an object. " +
				"The run is recorded as started by the operator this server serves.",
			InputSchema: json.RawMessage(pipelineStartSchema),
			Handle: func(ctx context.Context, args json.RawMessage, _ completion.Caller) completion.Result {
				var a struct {
					Pipeline *string         `json:"pipeline"`
					Inputs   json.RawMessage `json:"inputs"`
				}
				if bad := decode(args, &a); bad != nil {
					return *bad
				}
				if a.Pipeline == nil {
					return failure("pipeline must be a string naming a pipeline")
				}
				if len(a.Inputs) == 0 || a.Inputs[0] != '{' {
					return failure("inputs must be an object")
				}
				id, err := c.Start(ctx, serve.StartRequest{Pipeline: *a.Pipeline, Inputs: a.Inputs, Actor: actor})
				return answer(map[string]any{"run_id": id}, err)
			},
		},
		completion.Tool{
			Name:        "pipeline_cancel",
			Description: "Cancel a run that has not ended, with the reason, which is kept in the run's log.",
			InputSchema: json.RawMessage(pipelineCancelSchema),
			Handle: func(ctx context.Context, args json.RawMessage, _ completion.Caller) completion.Result {
				var a struct {
					RunID  *string `json:"run_id"`
					Reason *string `json:"reason"`
				}
				if bad := decode(args, &a); bad != nil {
					return *bad
				}
				if a.RunID == nil || strings.TrimSpace(*a.RunID) == "" {
					return failure("run_id must be a string naming a run")
				}
				if a.Reason == nil || strings.TrimSpace(*a.Reason) == "" {
					return failure("reason must be a string saying why the run is canceled")
				}
				err := c.Cancel(ctx, *a.RunID, actor, *a.Reason)
				return answer(map[string]any{"canceled": *a.RunID}, err)
			},
		},
		completion.Tool{
			Name:        "gate_resolve",
			Description: "Answer the run's open operator gate with one of its outcomes, and an optional note.",
			InputSchema: json.RawMessage(gateResolveSchema),
			Handle: func(ctx context.Context, args json.RawMessage, _ completion.Caller) completion.Result {
				var a struct {
					RunID   *string `json:"run_id"`
					Outcome *string `json:"outcome"`
					Note    *string `json:"note"`
				}
				if bad := decode(args, &a); bad != nil {
					return *bad
				}
				if a.RunID == nil || strings.TrimSpace(*a.RunID) == "" {
					return failure("run_id must be a string naming a run")
				}
				if a.Outcome == nil || strings.TrimSpace(*a.Outcome) == "" {
					return failure("outcome must be a string naming one of the gate's outcomes")
				}
				err := c.Gate(ctx, *a.RunID, *a.Outcome, actor, a.Note)
				return answer(map[string]any{"resolved": *a.RunID, "outcome": *a.Outcome}, err)
			},
		},
		completion.Tool{
			Name: "turn_answer",
			Description: "Answer the question the run's agent turn waits on a person with. Give the question as pipeline_status " +
				"shows it: the answer is refused if the turn has asked something else since.",
			InputSchema: json.RawMessage(turnAnswerSchema),
			Handle: func(ctx context.Context, args json.RawMessage, _ completion.Caller) completion.Result {
				var a struct {
					RunID    *string `json:"run_id"`
					Text     *string `json:"text"`
					Question *string `json:"question"`
				}
				if bad := decode(args, &a); bad != nil {
					return *bad
				}
				if a.RunID == nil || strings.TrimSpace(*a.RunID) == "" {
					return failure("run_id must be a string naming a run")
				}
				if a.Text == nil || strings.TrimSpace(*a.Text) == "" {
					return failure("text must be a string, the answer")
				}
				if a.Question == nil {
					return failure("question must be a string, the question answered as pipeline_status shows it")
				}
				err := c.Answer(ctx, *a.RunID, serve.AnswerRequest{Text: *a.Text, Question: *a.Question, Actor: actor})
				return answer(map[string]any{"answered": *a.RunID}, err)
			},
		},
		completion.Tool{
			Name:        "pipeline_reload",
			Description: "Read the pipelines folder again and list the pipelines; a pipeline that fails its checks keeps its last good version.",
			InputSchema: json.RawMessage(pipelineReloadSchema),
			Handle: func(ctx context.Context, args json.RawMessage, _ completion.Caller) completion.Result {
				if bad := noArguments(args); bad != nil {
					return *bad
				}
				ps, err := c.Reload(ctx, actor)
				return answer(map[string]any{"pipelines": nonNil(ps)}, err)
			},
		},
	)
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// decode reads args as an object with only the fields v names; a problem is
// the Result to give back.
func decode(args json.RawMessage, v any) *completion.Result {
	d := json.NewDecoder(bytes.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		var ute *json.UnmarshalTypeError
		switch {
		case errors.As(err, &ute) && ute.Field != "":
			return &completion.Result{Text: ute.Field + " has the wrong type", IsError: true}
		case strings.HasPrefix(err.Error(), "json: unknown field"):
			return &completion.Result{Text: "an argument is not one this tool takes; its arguments are in its schema (no actor: the actor is fixed by the server)", IsError: true}
		}
		return &completion.Result{Text: "arguments must be an object", IsError: true}
	}
	if d.More() {
		return &completion.Result{Text: "arguments must be one object", IsError: true}
	}
	return nil
}

// noArguments checks args is an object with no member.
func noArguments(args json.RawMessage) *completion.Result {
	var none struct{}
	return decode(args, &none)
}

// answer is the Result of a control call: err's own text when the control
// API gave one, a fixed text for any other failure, else v as JSON.
func answer(v any, err error) completion.Result {
	if err != nil {
		var ce *serve.ControlError
		if errors.As(err, &ce) {
			return failure(ce.Error())
		}
		return failure(unreachable)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return failure(unreachable)
	}
	return completion.Result{Text: strings.TrimSuffix(b.String(), "\n")}
}
