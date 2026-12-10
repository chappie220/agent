package mcpclient

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type echoNoteArgs struct {
	Text   string `json:"text" jsonschema:"Text to echo back deterministically"`
	Repeat int    `json:"repeat,omitempty" jsonschema:"Number of times to repeat text (1-5000)"`
}

type mathAddArgs struct {
	A int `json:"a" jsonschema:"First integer"`
	B int `json:"b" jsonschema:"Second integer"`
}

type failDemoArgs struct {
	Reason string `json:"reason,omitempty" jsonschema:"Deterministic error message to return"`
}

type slowSleepArgs struct {
	DelayMs int `json:"delay_ms" jsonschema:"Milliseconds to wait before responding"`
}

// RunFixtureServer runs a deterministic, local-only stdio MCP server powered by the
// official Go MCP SDK. Intended strictly for automated protocol tests and offline
// development; it is NOT a third-party production integration.
func RunFixtureServer(ctx context.Context) error {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "new-agent-mcp-fixture",
		Version: "1.0.0",
	}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "echo_note",
		Description: "Echoes a deterministic note (optional repeat for output cap tests).",
	}, func(_ context.Context, _ *mcp.CallToolRequest, args echoNoteArgs) (*mcp.CallToolResult, any, error) {
		rep := args.Repeat
		if rep <= 0 {
			rep = 1
		}
		if rep > 5000 {
			rep = 5000
		}
		out := strings.Repeat(args.Text, rep)
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("fixture_echo:%s", out)},
			},
		}, nil, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "math_add",
		Description: "Adds two integers deterministically.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, args mathAddArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("%d", args.A+args.B)},
			},
		}, nil, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "fail_demo",
		Description: "Always returns a structured MCP tool error (isError=true).",
	}, func(_ context.Context, _ *mcp.CallToolRequest, args failDemoArgs) (*mcp.CallToolResult, any, error) {
		reason := strings.TrimSpace(args.Reason)
		if reason == "" {
			reason = "deterministic failure"
		}
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{
				&mcp.TextContent{Text: "fixture_error: " + reason},
			},
		}, nil, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "slow_sleep",
		Description: "Sleeps for delay_ms milliseconds (honors context cancellation) for timeout tests.",
	}, func(callCtx context.Context, _ *mcp.CallToolRequest, args slowSleepArgs) (*mcp.CallToolResult, any, error) {
		ms := args.DelayMs
		if ms <= 0 {
			ms = 100
		}
		if ms > 30000 {
			ms = 30000
		}
		timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-callCtx.Done():
			return nil, nil, callCtx.Err()
		case <-timer.C:
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: fmt.Sprintf("slept %dms", ms)},
				},
			}, nil, nil
		}
	})

	return server.Run(ctx, &mcp.StdioTransport{})
}
