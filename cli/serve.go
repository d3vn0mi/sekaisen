package cli

import (
	"context"
	"os"

	"github.com/d3vn0mi/sekaisen/serve"
)

const serveUsage = "sekaisen serve --config <file>"

// Serve runs the engine as a service on the configuration file --config
// names, until ctx ends: it stops dispatching, lets the store calls in
// flight end and returns 0. It logs one line per event to Err. Exit 1 when
// the configuration, the store, the token secret or the gateway credentials
// are unusable, 2 on a usage error.
//
// While it runs it hands Options.OnServe the function that reads the
// pipelines folder again, which the binary calls on SIGHUP.
func Serve(ctx context.Context, args []string, std IO, o Options) int {
	c := command{usage: serveUsage, std: std}
	p, code, done := c.parse(args, optionSet{"config": stringOption, "help": boolOption})
	if done {
		return code
	}
	path, ok := p.lookup("config")
	if !ok || len(p.positionals) > 0 {
		return c.usageError("")
	}
	cfg, err := serve.LoadConfig(path, os.Getenv)
	if err != nil {
		return emit(std.Err, "sekaisen: "+err.Error()+"\n", 1)
	}
	s := serve.New(cfg, std.Err)
	if o.OnServe != nil {
		defer o.OnServe(s.Reload)()
	}
	if err := s.Run(ctx); err != nil {
		return emit(std.Err, "sekaisen: "+err.Error()+"\n", 1)
	}
	return 0
}
