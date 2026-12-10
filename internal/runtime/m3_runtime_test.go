package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	mcpclient "github.com/local/new-agent/internal/mcp"
	"github.com/local/new-agent/internal/provider"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

func TestMain(m *testing.M) {
	if os.Getenv("NEW_AGENT_MCP_FIXTURE") == "1" {
		if err := mcpclient.RunFixtureServer(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type scriptedM3Provider struct {
	mu           sync.Mutex
	turn         int
	seenRequests []provider.CompletionRequest
	handler      func(turn int, req provider.CompletionRequest) provider.CompletionResponse
}

func (p *scriptedM3Provider) Name() string { return "scripted-m3" }

func (p *scriptedM3Provider) Complete(_ context.Context, req provider.CompletionRequest, _ func(string)) (provider.CompletionResponse, error) {
	p.mu.Lock()
	p.turn++
	n := p.turn
	p.seenRequests = append(p.seenRequests, req)
	p.mu.Unlock()
	return p.handler(n, req), nil
}

func TestMCPAndProgressiveSkillRuntimeToolLoop(t *testing.T) {
	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	artDir := filepath.Join(dir, "artifacts")
	st, err := store.Open(filepath.Join(dir, "agent.db"), artDir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	tr, err := tools.NewRunner(st, wsDir, 2)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	cfg := config.Config{
		AppName:       "new-agent",
		DataDir:       dir,
		WorkspaceDir:  wsDir,
		ArtifactsDir:  artDir,
		MaxAgentTurns: 2,
		MaxHeavyTools: 2,
		MaxMCPServers: 2,
	}
	rt := New(cfg, st, tr)

	ctx := context.Background()
	// Seed a skill whose body must only be loaded via load_skill, not preloaded.
	if _, err := st.CreateSkill(ctx, store.CreateSkillInput{
		Name:         "mcp-echo-guide",
		Description:  "Use fixture MCP echo_note when requested",
		BodyMarkdown: "SKILL_BODY_STEP_1: call mcp__fixture__echo_note with text=hello-m3",
	}); err != nil {
		t.Fatalf("create skill: %v", err)
	}

	// Attach deterministic stdio MCP fixture server.
	toolNames, err := rt.ConnectMCPServer(ctx, domain.MCPServerConfig{
		Name:           "fixture",
		Command:        os.Args[0],
		Env:            map[string]string{"NEW_AGENT_MCP_FIXTURE": "1"},
		Enabled:        true,
		TimeoutSec:     10,
		MaxOutputBytes: 4096,
	})
	if err != nil || len(toolNames) < 4 {
		t.Fatalf("connect fixture mcp server: names=%v err=%v", toolNames, err)
	}

	prov := &scriptedM3Provider{
		handler: func(turn int, req provider.CompletionRequest) provider.CompletionResponse {
			switch turn {
			case 1:
				// Verify skill body is NOT in initial system prompt.
				if strings.Contains(req.Messages[0].Content, "SKILL_BODY_STEP_1") {
					t.Errorf("skill body leaked into initial system prompt")
				}
				return provider.CompletionResponse{
					FinishReason: "tool_calls",
					ToolCalls: []provider.ToolCall{{
						ID:        "c1",
						Name:      "load_skill",
						Arguments: `{"name":"mcp-echo-guide"}`,
					}},
				}
			case 2:
				return provider.CompletionResponse{
					FinishReason: "tool_calls",
					ToolCalls: []provider.ToolCall{{
						ID:        "c2",
						Name:      "mcp__fixture__echo_note",
						Arguments: `{"text":"hello-m3","repeat":1}`,
					}},
				}
			default:
				return provider.CompletionResponse{
					FinishReason: "stop",
					Content:      "Loaded skill and completed MCP echo_note tool call.",
				}
			}
		},
	}
	rt.SetProviderFactory(func(_ domain.ProviderConfig) provider.Provider { return prov })

	if err := rt.Start(ctx); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	defer rt.Stop()

	task, _, err := rt.SubmitGoal(ctx, SubmitGoalInput{
		SessionID: "m3-rt",
		Mode:      domain.TaskModeConversation,
		Goal:      "Follow mcp-echo-guide skill and call fixture echo tool",
	})
	if err != nil {
		t.Fatalf("submit goal: %v", err)
	}

	deadline := time.Now().Add(8 * time.Second)
	var finalTask domain.Task
	for time.Now().Before(deadline) {
		finalTask, err = st.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		if finalTask.Status == domain.TaskCompleted || finalTask.Status == domain.TaskFailed {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalTask.Status != domain.TaskCompleted {
		t.Fatalf("expected task completed, got %s (err=%s)", finalTask.Status, finalTask.ErrorReason)
	}

	invs, err := st.ListInvocations(ctx, task.ID)
	if err != nil || len(invs) != 2 {
		t.Fatalf("expected 2 tool invocations (load_skill + mcp), got %d err=%v", len(invs), err)
	}
	if invs[0].ToolName != "load_skill" || invs[1].ToolName != "mcp__fixture__echo_note" {
		t.Fatalf("unexpected invocation order: %+v", invs)
	}
	var mcpRes tools.ToolResult
	_ = json.Unmarshal([]byte(invs[1].ResultJSON), &mcpRes)
	if !strings.Contains(mcpRes.Output, "fixture_echo:hello-m3") {
		t.Fatalf("expected fixture echo output, got %q", mcpRes.Output)
	}
	if len(mcpRes.ArtifactIDs) == 0 {
		t.Fatalf("expected MCP tool output artifact recorded")
	}
}
