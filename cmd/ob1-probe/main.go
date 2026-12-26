// Command ob1-probe runs one scripted pass against a sync server and records what
// the server does. See spec/real-server-probe.md.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/wojas/ob1/internal/probe"
)

func main() {
	os.Exit(run())
}

func run() int {
	// The first signal ends the run in an orderly way, with a report. After it,
	// signals have their default effect again.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	if err := probe.NewCommand().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "ob1-probe:", err)
		return 1
	}
	return 0
}
