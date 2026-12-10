package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	mcpclient "github.com/local/new-agent/internal/mcp"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := mcpclient.RunFixtureServer(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "mcp-fixture server error: %v\n", err)
		os.Exit(1)
	}
}
