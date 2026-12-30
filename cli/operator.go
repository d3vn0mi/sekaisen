package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/user"
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/serve"
)

const (
	pipelinesUsage = "sekaisen pipelines --control <socket> [--json]"
	startUsage     = "sekaisen start <pipeline> --control <socket> [--input key=value]... [--inputs-file <json>|-] [--actor <name>]"
	cancelUsage    = "sekaisen cancel <run_id> --control <socket> [--reason <text>] [--actor <name>]"
	resolveUsage   = "sekaisen resolve <run_id> <outcome> --control <socket> [--note <text>] [--actor <name>]"
	reloadUsage    = "sekaisen reload --control <socket> [--actor <name>]"
	answerUsage    = "sekaisen answer <run_id> --text <text> --question <text> --control <socket> [--actor <name>]"
)

// operatorCall is what a command that talks to a running serve shares.
type operatorCall struct {
	command
	p      parsedArgs
	client *serve.Client
	actor  string
}

// operatorSetup parses args against opts, checks the positionals count and
// that --control is given, and builds the client. done is true when the
// command is already finished with code.
func operatorSetup(usage string, args []string, opts optionSet, positionals int, std IO) (op operatorCall, code int, done bool) {
	opts["control"] = stringOption
	opts["help"] = boolOption
	op.command = command{usage: usage, std: std}
	p, code, done := op.parse(args, opts)
	if done {
		return op, code, true
	}
	socket, ok := p.lookup("control")
	if !ok || len(p.positionals) != positionals {
		return op, op.usageError(""), true
	}
	op.p = p
	op.client = serve.NewClient(socket)
	op.actor = actorName(p)
	return op, 0, false
}

// actorName is --actor, or the OS user's name.
func actorName(p parsedArgs) string {
	if a, ok := p.lookup("actor"); ok {
		return a
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	if n := os.Getenv("USER"); n != "" {
		return n
	}
	return "unknown"
}

// controlFailure prints what a call to the control socket returned: a
// ControlError as "<kind>: <message>", any other error as it reads. Exit 1.
func controlFailure(std IO, err error) int {
	var ce *serve.ControlError
	if errors.As(err, &ce) {
		return emit(std.Err, Printable(ce.Error())+"\n", 1)
	}
	return emit(std.Err, "sekaisen: "+Printable(err.Error())+"\n", 1)
}

// pipelineLines is the text view of the pipelines: one line each, then the
// findings of a refused one.
func pipelineLines(ps []serve.Pipeline) string {
	var b strings.Builder
	for _, p := range ps {
		b.WriteString(Printable(p.ID) + " v" + strconv.Itoa(p.Version) + " " + Printable(p.State))
		if p.Hash != "" {
			b.WriteString(" " + Printable(p.Hash[:min(len(p.Hash), hashShort)]))
		}
		b.WriteString("\n")
		for _, f := range p.Findings {
			b.WriteString("  " + Printable(string(f.Severity)) + " " + Printable(f.Check) + " " + Printable(f.Message) + "\n")
		}
	}
	return b.String()
}

// Pipelines lists the pipelines of the running serve, one line each, or with
// --json as a JSON array. Exit 1 when the call fails, 2 on a usage error.
func Pipelines(ctx context.Context, args []string, std IO, _ Options) int {
	op, code, done := operatorSetup(pipelinesUsage, args, optionSet{"json": boolOption}, 0, std)
	if done {
		return code
	}
	ps, err := op.client.Pipelines(ctx)
	if err != nil {
		return controlFailure(std, err)
	}
	return printPipelines(std, ps, op.p.flag("json"))
}

func printPipelines(std IO, ps []serve.Pipeline, asJSON bool) int {
	if !asJSON {
		return emit(std.Out, pipelineLines(ps), 0)
	}
	if ps == nil {
		ps = []serve.Pipeline{}
	}
	raw, err := json.MarshalIndent(ps, "", "  ")
	if err != nil {
		return emit(std.Err, "sekaisen: "+err.Error()+"\n", 1)
	}
	return emit(std.Out, string(raw)+"\n", 0)
}

// Start starts a run of a pipeline and prints its id. The inputs come from
// --input key=value pairs (string values) or from --inputs-file (a JSON
// file, or "-" for standard input); both together are a usage error. Exit 1 when the call or the file
// fails, 2 on a usage error.
func Start(ctx context.Context, args []string, std IO, _ Options) int {
	op, code, done := operatorSetup(startUsage, args, optionSet{
		"input": listOption, "inputs-file": stringOption, "actor": stringOption,
	}, 1, std)
	if done {
		return code
	}
	pairs := op.p.list("input")
	file, haveFile := op.p.lookup("inputs-file")
	if haveFile && len(pairs) > 0 {
		return op.usageError("--input and --inputs-file exclude each other")
	}
	var inputs any
	switch {
	case haveFile:
		data, name, code, done := readInputs(file, std)
		if done {
			return code
		}
		if _, err := format.DecodeJSON(data); err != nil {
			return emit(std.Err, "sekaisen: "+name+": not JSON: "+Printable(err.Error())+"\n", 1)
		}
		inputs = json.RawMessage(data)
	case len(pairs) > 0:
		obj := format.NewObject()
		for _, pair := range pairs {
			k, v, ok := strings.Cut(pair, "=")
			if !ok || k == "" {
				return op.usageError("--input takes key=value, got " + jsonString(pair))
			}
			obj.Set(k, v)
		}
		inputs = obj
	}
	id, err := op.client.Start(ctx, serve.StartRequest{Pipeline: op.p.positionals[0], Inputs: inputs, Actor: op.actor})
	if err != nil {
		return controlFailure(std, err)
	}
	return emit(std.Out, Printable(id)+"\n", 0)
}

// Cancel cancels a run of the running serve. Exit 1 when the call fails, 2
// on a usage error.
func Cancel(ctx context.Context, args []string, std IO, _ Options) int {
	op, code, done := operatorSetup(cancelUsage, args, optionSet{"reason": stringOption, "actor": stringOption}, 1, std)
	if done {
		return code
	}
	if err := op.client.Cancel(ctx, op.p.positionals[0], op.actor, op.p.value("reason")); err != nil {
		return controlFailure(std, err)
	}
	return 0
}

// Resolve answers a run's open operator gate with an outcome. Exit 1 when the
// call fails, 2 on a usage error.
func Resolve(ctx context.Context, args []string, std IO, _ Options) int {
	op, code, done := operatorSetup(resolveUsage, args, optionSet{"note": stringOption, "actor": stringOption}, 2, std)
	if done {
		return code
	}
	var note *string
	if v, ok := op.p.lookup("note"); ok {
		note = &v
	}
	if err := op.client.Gate(ctx, op.p.positionals[0], op.p.positionals[1], op.actor, note); err != nil {
		return controlFailure(std, err)
	}
	return 0
}

// Answer gives the question a run's turn waits on its answer. --question
// is that question as status shows it: the answer goes only to it. Exit 1
// when the call fails, 2 on a usage error (no --text or --question).
func Answer(ctx context.Context, args []string, std IO, _ Options) int {
	op, code, done := operatorSetup(answerUsage, args, optionSet{
		"text": stringOption, "question": stringOption, "actor": stringOption,
	}, 1, std)
	if done {
		return code
	}
	text, haveText := op.p.lookup("text")
	question, haveQuestion := op.p.lookup("question")
	if !haveText || !haveQuestion {
		return op.usageError("")
	}
	a := serve.AnswerRequest{Text: text, Question: question, Actor: op.actor}
	if err := op.client.Answer(ctx, op.p.positionals[0], a); err != nil {
		return controlFailure(std, err)
	}
	return 0
}

// Reload has the running serve read its pipelines folder again and prints
// the pipelines. Exit 1 when the call fails, 2 on a usage error.
func Reload(ctx context.Context, args []string, std IO, _ Options) int {
	op, code, done := operatorSetup(reloadUsage, args, optionSet{"actor": stringOption}, 0, std)
	if done {
		return code
	}
	ps, err := op.client.Reload(ctx, op.actor)
	if err != nil {
		return controlFailure(std, err)
	}
	return printPipelines(std, ps, false)
}

// readInputs reads --inputs-file: the file it names, or standard input for
// "-". name is how an error names it; done is true when the read failed
// and was reported with code.
func readInputs(file string, std IO) (data []byte, name string, code int, done bool) {
	if file != "-" {
		data, err := os.ReadFile(file) //nolint:gosec // the operator names the file
		if err != nil {
			return nil, "", emit(std.Err, "sekaisen: "+readError(file, err)+"\n", 1), true
		}
		return data, Printable(file), 0, false
	}
	if std.In == nil {
		return nil, "", emit(std.Err, "sekaisen: --inputs-file -: no standard input\n", 1), true
	}
	data, err := io.ReadAll(std.In)
	if err != nil {
		return nil, "", emit(std.Err, "sekaisen: standard input: "+Printable(err.Error())+"\n", 1), true
	}
	return data, "standard input", 0, false
}
