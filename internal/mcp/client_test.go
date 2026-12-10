package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

func TestMain(m *testing.M) {
	if os.Getenv("NEW_AGENT_MCP_FIXTURE") == "1" {
		if err := RunFixtureServer(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fixtureServerConfig(name string, timeoutSec, maxOut int) domain.MCPServerConfig {
	return domain.MCPServerConfig{
		Name:           name,
		Command:        os.Args[0],
		Env:            map[string]string{"NEW_AGENT_MCP_FIXTURE": "1"},
		Enabled:        true,
		TimeoutSec:     timeoutSec,
		MaxOutputBytes: maxOut,
	}
}

func TestMCPClientStdioLifecycleListAndCall(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	task, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "mcp-sess", Goal: "MCP fixture test"})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	run, _, err := st.StartRun(ctx, task.ID, task.Revision)
	if err != nil {
		t.Fatalf("start run: %v", err)
	}

	mgr := NewManager(st, 1)
	defer mgr.Close()

	adapted, err := mgr.ConnectServer(ctx, fixtureServerConfig("fixture", 2, 128))
	if err != nil {
		t.Fatalf("connect fixture MCP server: %v", err)
	}
	if len(adapted) < 4 {
		t.Fatalf("expected >=4 fixture tools, got %d", len(adapted))
	}

	// Process limit enforcement (maxServers = 1).
	_, limitErr := mgr.ConnectServer(ctx, fixtureServerConfig("second", 2, 128))
	var mcpErr *MCPError
	if !errors.As(limitErr, &mcpErr) || mcpErr.Code != "process_limit" {
		t.Fatalf("expected structured process_limit error, got %v", limitErr)
	}

	tr, err := tools.NewRunner(st, filepath.Join(dir, "ws"), 2)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	for _, tl := range adapted {
		tr.Register(tl)
	}

	tc := tools.ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}

	// 1. Normal call (math_add).
	_, resAdd, err := tr.Run(ctx, tc, "act-mcp-add", "mcp__fixture__math_add", `{"a":19,"b":23}`)
	if err != nil || strings.TrimSpace(resAdd.Output) != "42" {
		t.Fatalf("math_add failed: out=%q err=%v", resAdd.Output, err)
	}
	if len(resAdd.ArtifactIDs) == 0 {
		t.Fatalf("expected MCP call output artifact to be recorded")
	}

	// 2. Output byte cap truncation (echo_note with large repeat).
	_, resCap, err := tr.Run(ctx, tc, "act-mcp-cap", "mcp__fixture__echo_note", `{"text":"0123456789","repeat":40}`)
	if err != nil {
		t.Fatalf("echo_note cap failed: %v", err)
	}
	if !strings.Contains(resCap.Output, "...[truncated]") || len(resCap.Output) > 160 {
		t.Fatalf("expected truncated output <=160 bytes, got len=%d out=%q", len(resCap.Output), resCap.Output)
	}

	// 3. Structured MCP tool error (isError=true).
	_, _, failErr := tr.Run(ctx, tc, "act-mcp-fail", "mcp__fixture__fail_demo", `{"reason":"bad input"}`)
	mcpErr = nil
	if !errors.As(failErr, &mcpErr) || mcpErr.Code != "tool_error" || !strings.Contains(mcpErr.Message, "bad input") {
		t.Fatalf("expected structured tool_error, got %v", failErr)
	}

	// 4. Context cancellation / timeout on slow_sleep.
	shortCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_, _, slowErr := tr.Run(shortCtx, tc, "act-mcp-slow", "mcp__fixture__slow_sleep", `{"delay_ms":3000}`)
	if slowErr == nil {
		t.Fatalf("expected timeout/cancellation error for slow_sleep")
	}

	// 5. Verify mcp.tool_called events were persisted.
	evs, err := st.ListEventsSince(ctx, 0, 100)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	mcpEvents := 0
	for _, ev := range evs {
		if ev.Type == "mcp.tool_called" {
			mcpEvents++
		}
	}
	if mcpEvents < 3 {
		t.Fatalf("expected >=3 mcp.tool_called events, got %d", mcpEvents)
	}
}
