// Package mcpserver serves the completion tools to an agent over MCP on a
// pair of streams: newline-delimited JSON-RPC 2.0, as a harness speaks it to
// a server it starts on stdio.
//
// The protocol is the MCP Go SDK's. This package owns the framing in front
// of it, so that a line too long, a line that is not JSON and a request the
// server does not serve are each answered and the connection goes on, and it
// hands the SDK one request at a time, in the order they arrive.
package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/d3vn0mi/sekaisen/completion"
)

// MaxLineBytes is the longest line, newline excluded, the server reads as a
// request. A longer one is refused before any of it is decoded: the tools'
// arguments are bounded far below it, and the margin covers the framing.
const MaxLineBytes = 1 << 20

// CallTimeout bounds each tool call. A completion is one short transaction,
// so a harness's own watchdog never sees a call hang.
const CallTimeout = 30 * time.Second

// callTimeout is CallTimeout, shortened by tests.
var callTimeout = CallTimeout

// logf writes a diagnostic line to stderr; stdout carries only protocol
// messages.
var logf = func(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "sekaisen-mcp: "+format+"\n", args...)
}

// protocolVersions are the protocol versions served, newest first: the
// first is the answer to a client that asks for one not listed.
var protocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// The methods the server answers; any other call is refused before it
// reaches the SDK.
const (
	methodInitialize  = "initialize"
	methodInitialized = "notifications/initialized"
	methodPing        = "ping"
	methodToolsList   = "tools/list"
	methodToolsCall   = "tools/call"
)

// Serve serves the tools over the given streams until in closes or ctx
// ends. Requests are answered in arrival order, one call at a time, each
// tool call under CallTimeout. It returns nil when in ends and when out
// fails (the failure is logged to stderr, and no request read after it is
// served), ctx's error when ctx ends, and the error reading in otherwise.
//
// When it returns on ctx or on a failed output, the goroutine reading in
// stays blocked in in's Read until in yields or closes: a host that serves
// its own streams closes in after Serve returns. A process that exits
// needs nothing.
func Serve(ctx context.Context, tools []completion.Tool, caller completion.Caller, in io.Reader, out io.Writer) error {
	srv := mcp.NewServer(&mcp.Implementation{Name: "sekaisen", Version: version()}, &mcp.ServerOptions{
		Capabilities:              &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		SupportedProtocolVersions: protocolVersions,
	})
	names := make(map[string]bool, len(tools))
	for _, t := range tools {
		names[t.Name] = true
		srv.AddTool(&mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema}, handler(t, caller))
	}
	c := newConn(in, out, names)
	err := srv.Run(ctx, transport{c})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if inErr := c.inputError(); inErr != nil {
		return inErr
	}
	if c.outputFailed() || err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// handler runs one call of t under its deadline. The arguments are always
// an object or absent here: the connection refuses any other value.
func handler(t completion.Tool, caller completion.Caller) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.Params.Arguments
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		}
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		r := t.Handle(ctx, args, caller)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: r.Text}}, IsError: r.IsError}, nil
	}
}

// transport hands the SDK the one connection.
type transport struct{ c *conn }

func (t transport) Connect(context.Context) (mcp.Connection, error) { return t.c, nil }

// item is what the reading goroutine found: a line, a line too long, or the
// end of the input.
type item struct {
	line    []byte
	tooLong bool
	err     error
}

// conn is the SDK's connection: it reads requests a line at a time, answers
// those the server does not serve itself, and passes the next request on
// only once the one before it has been answered.
type conn struct {
	out   io.Writer
	tools map[string]bool
	items chan item

	writeMu sync.Mutex // one message per write, ours and the SDK's alike

	mu       sync.Mutex
	waiting  chan struct{} // closed once the request handed on is answered
	waitID   jsonrpc.ID
	waitCall bool // the request handed on is a tools/call
	inErr    error
	failed   bool

	closeOnce sync.Once
	closed    chan struct{}
	failOnce  sync.Once
	failedCh  chan struct{}
}

func newConn(in io.Reader, out io.Writer, tools map[string]bool) *conn {
	c := &conn{
		out:      out,
		tools:    tools,
		items:    make(chan item),
		closed:   make(chan struct{}),
		failedCh: make(chan struct{}),
	}
	go c.readLines(in)
	return c
}

// readLines splits in into lines and sends them on c.items, a line too long
// as soon as it passes MaxLineBytes, its rest skipped up to the newline. A
// last line without its newline is a line at the end of the input; at a
// read error it is dropped, as the error ends the session. It stops at the
// end of the input, at a read error, or once the connection is closed.
func (c *conn) readLines(in io.Reader) {
	r := bufio.NewReaderSize(in, 64<<10)
	var line []byte
	skipping := false
	send := func(it item) bool {
		select {
		case c.items <- it:
			return true
		case <-c.closed:
			return false
		}
	}
	for {
		chunk, err := r.ReadSlice('\n')
		end := len(chunk) > 0 && chunk[len(chunk)-1] == '\n'
		if end {
			chunk = chunk[:len(chunk)-1]
		}
		switch {
		case skipping:
		case len(line)+len(chunk) > MaxLineBytes:
			line, skipping = nil, true
			if !send(item{tooLong: true}) {
				return
			}
		default:
			line = append(line, chunk...)
		}
		if end || (err != nil && !errors.Is(err, bufio.ErrBufferFull)) {
			if !skipping && (end || (len(line) > 0 && errors.Is(err, io.EOF))) {
				if !send(item{line: line}) {
					return
				}
			}
			line, skipping = nil, false
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			send(item{err: err})
			return
		}
	}
}

// Read returns the next request to serve, once the one before it has been
// answered.
func (c *conn) Read(ctx context.Context) (jsonrpc.Message, error) {
	c.mu.Lock()
	waiting := c.waiting
	c.mu.Unlock()
	if waiting != nil {
		select {
		case <-waiting:
		case <-c.failedCh:
		case <-c.closed:
			return nil, io.EOF
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for {
		select {
		case <-c.failedCh:
			return nil, errOutputFailed
		default:
		}
		var it item
		select {
		case it = <-c.items:
		case <-c.failedCh:
			return nil, errOutputFailed
		case <-c.closed:
			return nil, io.EOF
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if it.err != nil {
			if !errors.Is(it.err, io.EOF) {
				c.mu.Lock()
				c.inErr = it.err
				c.mu.Unlock()
			}
			return nil, it.err
		}
		if it.tooLong {
			c.refuse(nil, jsonrpc.CodeInvalidRequest, "line too long")
			continue
		}
		if msg := c.take(it.line); msg != nil {
			return msg, nil
		}
	}
}

// errOutputFailed ends the session once a write has failed.
var errOutputFailed = errors.New("the output failed")

// take decides what to do with one line: it returns the message to hand to
// the SDK, or nil when the line is answered here or needs no answer.
func (c *conn) take(line []byte) jsonrpc.Message {
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(bytes.TrimSpace(line)) == 0 {
		return nil
	}
	if !json.Valid(line) {
		c.refuse(nil, jsonrpc.CodeParseError, "parse error")
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(line, &fields) != nil {
		c.refuse(nil, jsonrpc.CodeInvalidRequest, "invalid request")
		return nil
	}
	rawMethod, hasMethod := fields["method"]
	rawID, hasID := fields["id"]
	var method string
	if !hasMethod || json.Unmarshal(rawMethod, &method) != nil {
		// A response to a request this server never made is ignored.
		if !hasMethod && hasID {
			return nil
		}
		c.refuse(nil, jsonrpc.CodeInvalidRequest, "invalid request")
		return nil
	}
	if !hasID {
		// A notification gets no answer; only the one the SDK keeps state
		// for reaches it.
		if method != methodInitialized {
			return nil
		}
		msg, err := jsonrpc.DecodeMessage(line)
		if err != nil {
			return nil
		}
		return msg
	}
	if !validID(rawID) {
		c.refuse(nil, jsonrpc.CodeInvalidRequest, "id must be a string or number")
		return nil
	}
	msg, err := jsonrpc.DecodeMessage(line)
	req, ok := msg.(*jsonrpc.Request)
	if err != nil || !ok || !req.IsCall() {
		c.refuse(nil, jsonrpc.CodeInvalidRequest, "invalid request")
		return nil
	}
	switch method {
	case methodInitialize, methodPing, methodToolsList:
	case methodToolsCall:
		if problem := c.callProblem(req.Params); problem != "" {
			c.refuse(req.ID, jsonrpc.CodeInvalidParams, problem)
			return nil
		}
	default:
		c.refuse(req.ID, jsonrpc.CodeMethodNotFound, "method not found: "+method)
		return nil
	}
	c.mu.Lock()
	c.waiting, c.waitID, c.waitCall = make(chan struct{}), req.ID, method == methodToolsCall
	c.mu.Unlock()
	return req
}

// validID reports whether an id is a string or an integral number in
// int64's range, however it is written (1, 1.0, 1e3) in at most 32
// characters: the SDK answers under an int64, so 1.5 would be answered as
// 1 and is refused.
func validID(raw json.RawMessage) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return false
	}
	switch v := v.(type) {
	case string:
		return true
	case json.Number:
		return integralInt64(string(v))
	}
	return false
}

// maxIDExponent bounds the exponent of a number id before it is expanded,
// so one like 1e-999999 costs nothing; int64 has under 20 digits.
const maxIDExponent = 400

// maxIDText bounds the text of a number id before it is expanded: an
// int64 needs at most 20 characters, and a longer text would only cost
// the serve loop time.
const maxIDText = 32

// integralInt64 reports whether the JSON number text n is a whole number
// that fits an int64.
func integralInt64(n string) bool {
	if len(n) > maxIDText {
		return false
	}
	if _, err := strconv.ParseInt(n, 10, 64); err == nil {
		return true
	}
	if i := strings.IndexAny(n, "eE"); i >= 0 {
		e, err := strconv.Atoi(n[i+1:])
		if err != nil || e > maxIDExponent || e < -maxIDExponent {
			return false
		}
	}
	r, ok := new(big.Rat).SetString(n)
	if !ok || !r.IsInt() {
		return false
	}
	return r.Num().IsInt64()
}

// callProblem is why tools/call params cannot be served, or "".
func (c *conn) callProblem(params json.RawMessage) string {
	var p map[string]json.RawMessage
	if json.Unmarshal(params, &p) != nil || p == nil {
		return "params.name must be a tool name"
	}
	var name string
	if raw, ok := p["name"]; !ok || json.Unmarshal(raw, &name) != nil {
		return "params.name must be a tool name"
	}
	if raw, ok := p["arguments"]; ok {
		if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '{' {
			return "params.arguments must be an object"
		}
	}
	if !c.tools[name] {
		return "unknown tool " + name
	}
	return ""
}

// refuse answers a request with a JSON-RPC error; id is nil when the
// request has none to answer under.
func (c *conn) refuse(id any, code int64, message string) {
	type wireError struct {
		Code    int64  `json:"code"`
		Message string `json:"message"`
	}
	if rid, ok := id.(jsonrpc.ID); ok {
		id = rid.Raw()
	}
	b, err := json.Marshal(struct {
		JSONRPC string    `json:"jsonrpc"`
		ID      any       `json:"id"`
		Error   wireError `json:"error"`
	}{"2.0", id, wireError{code, message}})
	if err != nil {
		logf("%v", err)
		return
	}
	_ = c.write(b) // a failed write is recorded and ends the session
}

// Write sends one message the SDK wrote: in practice the answer to the
// request handed on, which lets the next one through.
func (c *conn) Write(_ context.Context, msg jsonrpc.Message) error {
	resp, isResp := msg.(*jsonrpc.Response)
	c.mu.Lock()
	answers := isResp && c.waiting != nil && resp.ID == c.waitID
	toolCall := answers && c.waitCall
	c.mu.Unlock()
	if toolCall && resp.Error == nil {
		resp.Result = withIsError(resp.Result)
	}
	b, err := jsonrpc.EncodeMessage(msg)
	if err == nil {
		err = c.write(b)
	}
	if answers {
		c.mu.Lock()
		close(c.waiting)
		c.waiting = nil
		c.mu.Unlock()
	}
	return err
}

// withIsError spells out "isError": false, which the SDK leaves out, so a
// tool result reads as the reference's does.
func withIsError(result json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(result, &fields) != nil || len(fields) == 0 {
		return result
	}
	if _, ok := fields["isError"]; ok {
		return result
	}
	t := bytes.TrimSpace(result)
	return append(append(t[:len(t)-1:len(t)-1], `,"isError":false`...), '}')
}

// write sends one message and its newline. The first failure is logged,
// and from then on nothing is read or served.
func (c *conn) write(b []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	// After a failure Read serves nothing more, so only a write the SDK
	// makes on its own (none today) could get here; it is not attempted.
	if c.outputFailed() {
		return errOutputFailed
	}
	if _, err := c.out.Write(append(b, '\n')); err != nil {
		c.failOnce.Do(func() {
			c.mu.Lock()
			c.failed = true
			c.mu.Unlock()
			logf("%v", err)
			close(c.failedCh)
		})
		return err
	}
	return nil
}

func (c *conn) outputFailed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed
}

func (c *conn) inputError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inErr
}

// Close stops the reading; a line read ahead is never served.
func (c *conn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *conn) SessionID() string { return "" }

// version is the sekaisen module version this binary was built with, or
// "devel" when the build carries none.
func version() string {
	info, _ := debug.ReadBuildInfo()
	return versionFrom(info)
}

// versionFrom finds the sekaisen module in a binary's build information,
// whether it is the main module or a dependency of the host's.
func versionFrom(info *debug.BuildInfo) string {
	const mod = "github.com/d3vn0mi/sekaisen"
	if info == nil {
		return "devel"
	}
	if info.Main.Path == mod && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	for _, d := range info.Deps {
		if d.Path == mod && d.Version != "" {
			return d.Version
		}
	}
	return "devel"
}
