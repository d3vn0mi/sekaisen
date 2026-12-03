// Command liveprobe looks at a live OpenClaw gateway without changing it:
// it pairs as a device, reads the session list, one session's task ledger
// and its description, and prints PASS or FAIL for each step. It never
// prints a secret or a message, and it sends only read methods.
//
// Usage:
//
//	go run ./adapter/openclaw/internal/liveprobe --token-file PATH --state-dir DIR [--url URL] [--session KEY] [--timeout 30s]
//
// Author: d3vn0mi
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter/openclaw/internal/liveprobe/probe"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run parses args and runs the probe; the exit code is 0 when every step
// passed, 1 when one failed, 2 for a usage error.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("liveprobe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cfg probe.Config
	fs.StringVar(&cfg.URL, "url", "ws://127.0.0.1:18789", "the gateway's WebSocket address")
	fs.StringVar(&cfg.TokenFile, "token-file", "", "path of the gateway bootstrap token file")
	fs.StringVar(&cfg.StateDir, "state-dir", "", "folder for the probe's own identity and device token (created 0700)")
	fs.StringVar(&cfg.Session, "session", "", "session key to read; the first listed when empty")
	fs.DurationVar(&cfg.Timeout, "timeout", 30*time.Second, "how long to wait for the connect and for each read")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || cfg.StateDir == "" || cfg.Timeout <= 0 {
		// A usage line that cannot be written has nowhere to say so.
		_, _ = fmt.Fprintln(stderr, "usage: liveprobe --state-dir DIR [--token-file PATH] [--url URL] [--session KEY] [--timeout 30s]")
		return 2
	}
	if !probe.Run(ctx, cfg, stdout) {
		return 1
	}
	return 0
}
