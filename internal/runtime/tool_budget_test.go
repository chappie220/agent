package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
)

func TestMaxToolCallsStopsSecondCallInSameProviderTurn(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role":    "assistant",
					"content": nil,
					"tool_calls": []any{
						map[string]any{"id": "call_first", "type": "function", "function": map[string]any{"name": "file_write", "arguments": `{"path":"first.txt","content":"first"}`}},
						map[string]any{"id": "call_second", "type": "function", "function": map[string]any{"name": "file_write", "arguments": `{"path":"second.txt","content":"second"}`}},
					},
				},
			}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
	defer server.Close()

	rt, st, wsDir := setupTestRuntime(t, server.URL)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
		SessionID: "tool-budget-same-turn",
		Mode:      domain.TaskModeExecution,
		Goal:      "Write two files but permit only one tool call",
		Budget:    domain.TaskBudget{MaxSteps: 3, MaxToolCalls: 1, MaxTokens: 1000, MaxCostUSD: 1},
	})
	if err != nil {
		t.Fatalf("submit goal: %v", err)
	}

	final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
	if final.Status != domain.TaskFailed {
		t.Fatalf("task status=%s, want failed budget limit (reason=%q)", final.Status, final.ErrorReason)
	}
	if final.Usage.ToolCalls != 1 {
		t.Fatalf("tool calls=%d, want exactly 1", final.Usage.ToolCalls)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "first.txt")); err != nil {
		t.Fatalf("first authorized write did not occur: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "second.txt")); !os.IsNotExist(err) {
		t.Fatalf("second over-budget write occurred (stat err=%v)", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("provider turns=%d, want 1 (must stop before requesting another turn)", requests.Load())
	}
}

func TestFinalStepExecutesAuthorizedToolBeforeBudgetStops(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role":    "assistant",
					"content": nil,
					"tool_calls": []any{
						map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "file_write", "arguments": `{"path":"allowed.txt","content":"ok"}`}},
						map[string]any{"id": "call_2", "type": "function", "function": map[string]any{"name": "file_write", "arguments": `{"path":"blocked.txt","content":"no"}`}},
					},
				},
			}},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 5, "total_tokens": 10},
		})
	}))
	defer server.Close()

	rt, st, wsDir := setupTestRuntime(t, server.URL)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
		SessionID: "final-step-budget",
		Mode:      domain.TaskModeExecution,
		Goal:      "Run one authorized tool on the single allowed step",
		Budget:    domain.TaskBudget{MaxSteps: 1, MaxToolCalls: 1, MaxTokens: 1000, MaxCostUSD: 1},
	})
	if err != nil {
		t.Fatalf("submit goal: %v", err)
	}

	final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
	if final.Status != domain.TaskFailed {
		t.Fatalf("expected failed budget exhaustion, got %s (%s)", final.Status, final.ErrorReason)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "allowed.txt")); err != nil {
		t.Fatalf("expected first authorized tool on final step to run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "blocked.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected second over-budget tool to be blocked: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("expected exactly 1 provider request, got %d", requests.Load())
	}
}

func TestRecoveryPreservesDurableToolCallBudgetFloor(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		writeToolCallJSON(w, "call_extra", "file_write", `{"path":"should_not_exist.txt","content":"leak"}`)
	}))
	defer server.Close()

	rt, st, wsDir := setupTestRuntime(t, server.URL)
	ctx := context.Background()

	// Create a task with MaxToolCalls=1 and simulate a prior crashed run that executed 1 tool
	// invocation before task.Usage could be flushed to SQLite.
	task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "recovery-budget",
		Mode:      domain.TaskModeExecution,
		Goal:      "Must not exceed tool budget after crash recovery",
		Budget:    domain.TaskBudget{MaxSteps: 4, MaxToolCalls: 1, MaxTokens: 5000, MaxCostUSD: 1},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	run1, _, err := st.StartRun(ctx, task.ID, task.Revision)
	if err != nil {
		t.Fatalf("start run1: %v", err)
	}
	inv, _, err := st.RecordInvocationIntent(ctx, domain.ToolInvocation{
		ActionID: "prior-crashed-tool-1",
		TaskID:   task.ID,
		RunID:    run1.ID,
		ToolName: "file_write",
		ArgsJSON: `{"path":"prior.txt","content":"ok"}`,
	})
	if err != nil {
		t.Fatalf("record intent: %v", err)
	}
	if err := st.CompleteInvocation(ctx, inv.ID, domain.InvocationSucceeded, `{"output":"ok"}`, "", nil); err != nil {
		t.Fatalf("complete invocation: %v", err)
	}

	// Start runtime -> ReconcileOnStartup recovers the running task and enqueues it.
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("start runtime: %v", err)
	}

	final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
	if final.Status != domain.TaskFailed {
		t.Fatalf("expected recovered task to fail on exhausted tool budget, got %s (%s)", final.Status, final.ErrorReason)
	}
	if !strings.Contains(final.ErrorReason, "budget exhausted") {
		t.Fatalf("expected budget exhausted reason, got %q", final.ErrorReason)
	}
	if requests.Load() != 0 {
		t.Fatalf("expected 0 provider requests after durable tool budget was already exhausted, got %d", requests.Load())
	}
	if _, err := os.Stat(filepath.Join(wsDir, "should_not_exist.txt")); !os.IsNotExist(err) {
		t.Fatalf("unexpected file created after budget exhaustion: %v", err)
	}
}

func TestSubtaskBudgetBoundedByParentRemainingBudget(t *testing.T) {
	var childTurns atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sysPrompt, allText := decodeMockRequest(r)
		if strings.Contains(sysPrompt, "Parent Task ID:") {
			childTurns.Add(1)
			writeFinalJSON(w, "Child finished within bounded budget.")
			return
		}
		if !strings.Contains(allText, "[Subtask results]") {
			// Request max_steps=16 even though parent only allows MaxSteps=4, MaxToolCalls=3, MaxTokens=4000, MaxCostUSD=0.10.
			writeToolCallJSON(w, "spawn_tight", "spawn_subtask", `{"title":"Bounded child","goal":"Do bounded work","max_steps":16}`)
			return
		}
		writeFinalJSON(w, "Parent finished after bounded child.")
	}))
	defer server.Close()

	rt, st, _ := setupSingleSlotRuntime(t, server.URL, 1)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	parent, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
		SessionID: "subtask-budget-cap",
		Mode:      domain.TaskModeConversation,
		Goal:      "Spawn a child without exceeding parent budget",
		Budget:    domain.TaskBudget{MaxSteps: 4, MaxToolCalls: 3, MaxTokens: 4000, MaxCostUSD: 0.10},
	})
	if err != nil {
		t.Fatalf("submit parent: %v", err)
	}

	finalParent := waitForTaskTerminal(t, st, parent.ID, 6*time.Second)
	if finalParent.Status != domain.TaskCompleted {
		t.Fatalf("expected parent completed, got %s (%s)", finalParent.Status, finalParent.ErrorReason)
	}
	children, err := st.ListChildTasks(context.Background(), parent.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("expected 1 child task, got %d err=%v", len(children), err)
	}
	child := children[0]
	if child.Budget.MaxSteps > parent.Budget.MaxSteps {
		t.Fatalf("child MaxSteps=%d exceeded parent MaxSteps=%d", child.Budget.MaxSteps, parent.Budget.MaxSteps)
	}
	if child.Budget.MaxToolCalls > parent.Budget.MaxToolCalls-1 {
		t.Fatalf("child MaxToolCalls=%d exceeded parent remaining tool budget %d", child.Budget.MaxToolCalls, parent.Budget.MaxToolCalls-1)
	}
	if child.Budget.MaxTokens > parent.Budget.MaxTokens {
		t.Fatalf("child MaxTokens=%d exceeded parent MaxTokens=%d", child.Budget.MaxTokens, parent.Budget.MaxTokens)
	}
	if child.Budget.MaxCostUSD > parent.Budget.MaxCostUSD+1e-9 {
		t.Fatalf("child MaxCostUSD=%f exceeded parent MaxCostUSD=%f", child.Budget.MaxCostUSD, parent.Budget.MaxCostUSD)
	}
}
