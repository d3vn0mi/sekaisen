package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
)

// maxReplyBytes is the most of a reply the client reads.
const maxReplyBytes = 16 << 20

// Client calls the control API on a Unix socket. An error the server
// answered with is a *ControlError; any other error is the connection's
// or a reply that could not be read.
type Client struct {
	socket string
	http   *http.Client
}

// NewClient is a client of the control socket at socket.
func NewClient(socket string) *Client {
	var d net.Dialer
	return &Client{
		socket: socket,
		http: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return d.DialContext(ctx, "unix", socket)
			},
		}},
	}
}

// StartRequest is a run to start.
type StartRequest struct {
	Pipeline string
	// Inputs is a json.RawMessage, a decoded JSON value (see
	// format.DecodeJSON) or an ordinary Go value; nil is none.
	Inputs   any
	Priority *int
	Actor    string
}

// AnswerRequest is a person's answer to a run's turn waiting on one.
type AnswerRequest struct {
	Text string
	// Question is the question answered, as the run's view shows it; the
	// answer is refused when the turn now asks another.
	Question string
	Actor    string
}

// RunsQuery selects runs; an empty field does not filter, and a Limit of 0
// is the server's default.
type RunsQuery struct {
	Status   []string
	Pipeline string
	Limit    int
}

// Pipelines lists the pipelines of the folder.
func (c *Client) Pipelines(ctx context.Context) ([]Pipeline, error) {
	var out pipelinesReply
	err := c.call(ctx, http.MethodGet, "/v1/pipelines", nil, &out)
	return out.Pipelines, err
}

// Start starts a run and returns its id.
func (c *Client) Start(ctx context.Context, req StartRequest) (string, error) {
	body := startBody{Pipeline: req.Pipeline, Priority: req.Priority, Actor: req.Actor}
	switch v := req.Inputs.(type) {
	case nil:
	case json.RawMessage:
		body.Inputs = v
	default:
		raw, err := format.EncodeJSON(v)
		if err != nil {
			return "", fmt.Errorf("serve: the inputs: %w", err)
		}
		body.Inputs = raw
	}
	var out startReply
	err := c.call(ctx, http.MethodPost, "/v1/runs", body, &out)
	return out.RunID, err
}

// Runs lists runs, newest first.
func (c *Client) Runs(ctx context.Context, q RunsQuery) ([]RunInfo, error) {
	v := url.Values{}
	if len(q.Status) > 0 {
		v.Set("status", strings.Join(q.Status, ","))
	}
	if q.Pipeline != "" {
		v.Set("pipeline", q.Pipeline)
	}
	if q.Limit != 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	path := "/v1/runs"
	if len(v) > 0 {
		path += "?" + v.Encode()
	}
	var out runsReply
	err := c.call(ctx, http.MethodGet, path, nil, &out)
	return out.Runs, err
}

// Run reads one run: the run, its live stage, its open gate and its last
// 20 transitions.
func (c *Client) Run(ctx context.Context, runID string) (RunView, error) {
	var out RunView
	err := c.call(ctx, http.MethodGet, "/v1/runs/"+url.PathEscape(runID), nil, &out)
	return out, err
}

// Cancel cancels a run; reason may be empty.
func (c *Client) Cancel(ctx context.Context, runID, actor, reason string) error {
	return c.call(ctx, http.MethodPost, "/v1/runs/"+url.PathEscape(runID)+"/cancel",
		cancelBody{Actor: actor, Reason: reason}, nil)
}

// Gate answers the run's open operator gate with outcome; note may be nil.
func (c *Client) Gate(ctx context.Context, runID, outcome, actor string, note *string) error {
	return c.call(ctx, http.MethodPost, "/v1/runs/"+url.PathEscape(runID)+"/gate",
		gateBody{Outcome: outcome, Actor: actor, Note: note}, nil)
}

// Answer gives the run's turn waiting on a person the answer a.
func (c *Client) Answer(ctx context.Context, runID string, a AnswerRequest) error {
	return c.call(ctx, http.MethodPost, "/v1/runs/"+url.PathEscape(runID)+"/answer",
		answerBody{Text: a.Text, Question: &a.Question, Actor: a.Actor}, nil)
}

// Reload reads the pipelines folder again and returns the pipelines.
func (c *Client) Reload(ctx context.Context, actor string) ([]Pipeline, error) {
	var out pipelinesReply
	err := c.call(ctx, http.MethodPost, "/v1/reload", reloadBody{Actor: actor}, &out)
	return out.Pipelines, err
}

// Complete records a stage's outcome through the socket, as the engine's
// Complete does: a refusal is a Result with OK false, an error is the
// socket's or the store's.
func (c *Client) Complete(ctx context.Context, p engine.CompleteParams) (engine.Result, error) {
	var out stageReply
	err := c.call(ctx, http.MethodPost, "/v1/stages/complete", stageCompleteBody{
		Token: p.Token, Agent: p.CallerAgent, Outcome: p.Outcome, Fields: p.Fields, Artifacts: p.Artifacts,
	}, &out)
	return resultOf(out), err
}

// Progress records a progress note through the socket, as the engine's
// Progress does.
func (c *Client) Progress(ctx context.Context, p engine.ProgressParams) (engine.Result, error) {
	var out stageReply
	err := c.call(ctx, http.MethodPost, "/v1/stages/progress", stageProgressBody{Token: p.Token, Agent: p.CallerAgent, Note: p.Note}, &out)
	return resultOf(out), err
}

func resultOf(r stageReply) engine.Result {
	return engine.Result{OK: r.OK, Next: r.Next, Applied: r.Applied, Error: r.Error, Retry: r.Retry}
}

// Health reads what serve reports of itself.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var out Health
	err := c.call(ctx, http.MethodGet, "/v1/health", nil, &out)
	return out, err
}

// call sends body, when not nil, as JSON and reads the reply into out,
// when not nil.
func (c *Client) call(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		// Without HTML escaping, a completion's fields take the bytes the
		// engine counts, not six for each <, > or &.
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(body); err != nil {
			return fmt.Errorf("serve: the request: %w", err)
		}
		rd = &b
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://sekaisen"+path, rd)
	if err != nil {
		return fmt.Errorf("serve: the request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("serve: the control socket %s: %w", c.socket, err)
	}
	defer func() { _ = resp.Body.Close() }() // a read reply; nothing to report
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	if err != nil {
		return fmt.Errorf("serve: read the reply: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var e errorReply
		if err := json.Unmarshal(data, &e); err != nil || e.Error.Kind == "" {
			return fmt.Errorf("serve: %s %s: HTTP %d", method, path, resp.StatusCode)
		}
		return &e.Error
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("serve: read the reply: %w", err)
	}
	return nil
}
