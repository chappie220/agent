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

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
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
			switch childTurns.Add(1) {
			case 1:
				writeToolCallJSON(w, "c_w", "file_write", `{"path":"child_ok.txt","content":"ok"}`)
			case 2:
				writeToolCallJSON(w, "c_v", "verify_file", `{"path":"child_ok.txt","criterion":"child_ok.txt exists"}`)
			default:
				writeFinalJSON(w, "Child finished within bounded budget.")
			}
			return
		}
		if !strings.Contains(allText, "[Subtask results]") {
			// Request max_steps=16 even though parent only allows MaxSteps=6, MaxToolCalls=4, MaxTokens=4000, MaxCostUSD=0.10.
			writeToolCallJSON(w, "spawn_tight", "spawn_subtask", `{"title":"Bounded child","goal":"Create child_ok.txt","acceptance_criteria":"child_ok.txt exists","max_steps":16}`)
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
		Budget:    domain.TaskBudget{MaxSteps: 6, MaxToolCalls: 4, MaxTokens: 4000, MaxCostUSD: 0.10},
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
	if child.Budget.MaxSteps >= parent.Budget.MaxSteps {
		t.Fatalf("child MaxSteps=%d must be strictly less than parent MaxSteps=%d after parent turn 1", child.Budget.MaxSteps, parent.Budget.MaxSteps)
	}
	if child.Budget.MaxToolCalls > parent.Budget.MaxToolCalls-1 {
		t.Fatalf("child MaxToolCalls=%d exceeded parent remaining tool budget %d", child.Budget.MaxToolCalls, parent.Budget.MaxToolCalls-1)
	}
	if child.Budget.MaxTokens >= parent.Budget.MaxTokens {
		t.Fatalf("child MaxTokens=%d must reflect parent turn 1 actual token deduction (< %d)", child.Budget.MaxTokens, parent.Budget.MaxTokens)
	}
	if child.Budget.MaxCostUSD > parent.Budget.MaxCostUSD+1e-9 {
		t.Fatalf("child MaxCostUSD=%f exceeded parent MaxCostUSD=%f", child.Budget.MaxCostUSD, parent.Budget.MaxCostUSD)
	}
	ledger, err := st.GetTaskBudgetLedger(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("get ledger: %v", err)
	}
	if ledger.ReservedSteps != 0 || ledger.ReservedToolCalls != 0 || ledger.ReservedTokens != 0 {
		t.Fatalf("expected settled child reservation=0 after completion, got %+v", ledger)
	}
	if ledger.UsedSteps > ledger.MaxSteps || ledger.UsedToolCalls > ledger.MaxToolCalls {
		t.Fatalf("shared tree usage exceeded root max: %+v", ledger)
	}
}

// TestP0SpawnSubtaskOverBudgetAndRestartNeverRunsUnauthorizedChild is the required P0 regression:
// max_tool_calls=2; same model turn requests [spawn_subtask, file_write, file_write];
// parent fails over-budget, then the agent restarts on the same SQLite database.
// The spawned child MUST NOT auto-run or perform any unauthorized file write after restart.
func TestP0SpawnSubtaskOverBudgetAndRestartNeverRunsUnauthorizedChild(t *testing.T) {
	var childProviderCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sysPrompt, _ := decodeMockRequest(r)
		if strings.Contains(sysPrompt, "Parent Task ID:") {
			childProviderCalls.Add(1)
			writeToolCallJSON(w, "child_unauth_write", "file_write", `{"path":"child_unauthorized.txt","content":"UNAUTHORIZED"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role":    "assistant",
					"content": nil,
					"tool_calls": []any{
						map[string]any{"id": "call_spawn", "type": "function", "function": map[string]any{"name": "spawn_subtask", "arguments": `{"title":"Child","goal":"Write child_unauthorized.txt","max_steps":2,"max_tool_calls":1}`}},
						map[string]any{"id": "call_fw_1", "type": "function", "function": map[string]any{"name": "file_write", "arguments": `{"path":"first.txt","content":"one"}`}},
						map[string]any{"id": "call_fw_2", "type": "function", "function": map[string]any{"name": "file_write", "arguments": `{"path":"second.txt","content":"two"}`}},
					},
				},
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20},
		})
	}))
	defer server.Close()

	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	dbPath := filepath.Join(dir, "agent.db")
	artDir := filepath.Join(dir, "artifacts")
	st, err := store.Open(dbPath, artDir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	tr, err := tools.NewRunner(st, wsDir, 1)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	cfg := config.Config{
		AppName:         "p0-tree-restart-test",
		DataDir:         dir,
		WorkspaceDir:    wsDir,
		MaxAgentTurns:   2,
		MaxHeavyTools:   1,
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  server.URL,
		DefaultModel:    "fixture-model",
	}

	rt1 := New(cfg, st, tr)
	if err := rt1.Start(context.Background()); err != nil {
		t.Fatalf("start rt1: %v", err)
	}
	parent, _, err := rt1.SubmitGoal(context.Background(), SubmitGoalInput{
		SessionID: "p0-overbudget-tree",
		Mode:      domain.TaskModeExecution,
		Goal:      "Attempt spawn_subtask + two file_write calls with max_tool_calls=2",
		Budget:    domain.TaskBudget{MaxSteps: 4, MaxToolCalls: 2, MaxTokens: 5000, MaxCostUSD: 1},
	})
	if err != nil {
		t.Fatalf("submit parent: %v", err)
	}

	finalParent := waitForTaskTerminal(t, st, parent.ID, 5*time.Second)
	if finalParent.Status != domain.TaskFailed {
		t.Fatalf("expected parent failed over-budget, got %s (%s)", finalParent.Status, finalParent.ErrorReason)
	}
	rt1.Stop()

	children, err := st.ListChildTasks(context.Background(), parent.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("expected 1 spawned child row, got %d err=%v", len(children), err)
	}
	if children[0].Status != domain.TaskCancelled {
		t.Fatalf("expected queued child to be cancelled atomically with failed parent, got %s", children[0].Status)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "second.txt")); !os.IsNotExist(err) {
		t.Fatalf("over-budget second.txt must not exist: %v", err)
	}

	// Simulate an orphaned queued child left in SQLite under the failed parent before restart
	// (defense-in-depth proof that ReconcileOnStartup + StartRun validate ancestors and never auto-run).
	orphanChild, _, err := st.CreateTask(context.Background(), store.CreateTaskInput{
		SessionID:    parent.SessionID,
		ParentTaskID: parent.ID,
		Mode:         domain.TaskModeExecution,
		Title:        "Orphan queued child",
		Goal:         "Write child_unauthorized.txt",
		Budget:       domain.TaskBudget{MaxSteps: 2, MaxToolCalls: 1, MaxTokens: 1000, MaxCostUSD: 0.5},
	})
	if err != nil {
		t.Fatalf("seed orphan child: %v", err)
	}

	// Restart a fresh Runtime on the same SQLite DB.
	rt2 := New(cfg, st, tr)
	if err := rt2.Start(context.Background()); err != nil {
		t.Fatalf("start rt2: %v", err)
	}
	defer rt2.Stop()

	time.Sleep(250 * time.Millisecond)

	if childProviderCalls.Load() != 0 {
		t.Fatalf("expected 0 provider calls for children of failed parent after restart, got %d", childProviderCalls.Load())
	}
	if _, err := os.Stat(filepath.Join(wsDir, "child_unauthorized.txt")); !os.IsNotExist(err) {
		t.Fatalf("child wrote unauthorized file after restart! stat err=%v", err)
	}
	gotOrphan, err := st.GetTask(context.Background(), orphanChild.ID)
	if err != nil || gotOrphan.Status != domain.TaskCancelled {
		t.Fatalf("expected orphan child to be cancelled on startup recovery, got %s err=%v", gotOrphan.Status, err)
	}
	// Attempting StartRun directly on any child of a failed parent must fail closed.
	if _, _, serr := st.StartRun(context.Background(), children[0].ID, 0); serr == nil {
		t.Fatalf("expected StartRun to refuse child of failed parent")
	}
	ledger, err := st.GetTaskBudgetLedger(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("get ledger: %v", err)
	}
	if ledger.ReservedToolCalls != 0 || ledger.ReservedSteps != 0 {
		t.Fatalf("expected 0 leaked reservations after parent failure + restart, got %+v", ledger)
	}
}

func TestTaskTreeAmbiguousSideEffectDistinctionAndSharedBudgetLedger(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// 1. Create root with tight shared tree budget.
	root, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "tree-ledger",
		Mode:      domain.TaskModeExecution,
		Goal:      "Root coordinator",
		Budget:    domain.TaskBudget{MaxSteps: 10, MaxToolCalls: 6, MaxTokens: 1000, MaxCostUSD: 0.50},
	})
	if err != nil {
		t.Fatalf("create root: %v", err)
	}
	runRoot, rootRunning, err := st.StartRun(ctx, root.ID, root.Revision)
	if err != nil {
		t.Fatalf("start root run: %v", err)
	}

	// Idempotent deduction: recording the same model turn twice deducts only once.
	l1, dedup1, err := st.RecordBudgetUsage(ctx, root.ID, "model:root:s1", "model_usage", 1, 0, 200, 0.10)
	if err != nil || dedup1 {
		t.Fatalf("first RecordBudgetUsage failed: dedup=%v err=%v", dedup1, err)
	}
	l2, dedup2, err := st.RecordBudgetUsage(ctx, root.ID, "model:root:s1", "model_usage", 1, 0, 200, 0.10)
	if err != nil || !dedup2 || l2.UsedTokens != l1.UsedTokens || l2.UsedSteps != 1 {
		t.Fatalf("expected idempotent dedup on replay, got dedup=%v l1=%+v l2=%+v err=%v", dedup2, l1, l2, err)
	}

	// Spawn two concurrent children reserving non-overlapping slices; third child must fail closed (no double-spend).
	childA, _, err := st.CreateSubtaskAtomic(ctx, store.CreateSubtaskAtomicInput{
		ParentTaskID:    root.ID,
		SessionID:       root.SessionID,
		Goal:            "Child A",
		RequestedBudget: domain.TaskBudget{MaxSteps: 4, MaxToolCalls: 3, MaxTokens: 400, MaxCostUSD: 0.20},
	})
	if err != nil {
		t.Fatalf("spawn childA: %v", err)
	}
	childB, _, err := st.CreateSubtaskAtomic(ctx, store.CreateSubtaskAtomicInput{
		ParentTaskID:    root.ID,
		SessionID:       root.SessionID,
		Goal:            "Child B",
		RequestedBudget: domain.TaskBudget{MaxSteps: 5, MaxToolCalls: 3, MaxTokens: 400, MaxCostUSD: 0.20},
	})
	if err != nil {
		t.Fatalf("spawn childB: %v", err)
	}
	if _, _, err := st.CreateSubtaskAtomic(ctx, store.CreateSubtaskAtomicInput{
		ParentTaskID:    root.ID,
		SessionID:       root.SessionID,
		Goal:            "Child C over-reserved",
		RequestedBudget: domain.TaskBudget{MaxSteps: 1, MaxToolCalls: 1, MaxTokens: 100, MaxCostUSD: 0.05},
	}); err == nil {
		t.Fatalf("expected third concurrent child to fail when available tree budget is 0")
	}

	// Multi-depth grandchild carved strictly out of childA's reservation without increasing root.Reserved.
	runA, _, err := st.StartRun(ctx, childA.ID, childA.Revision)
	if err != nil {
		t.Fatalf("start childA: %v", err)
	}
	beforeGrand, _ := st.GetTaskBudgetLedger(ctx, root.ID)
	grandchild, _, err := st.CreateSubtaskAtomic(ctx, store.CreateSubtaskAtomicInput{
		ParentTaskID:    childA.ID,
		SessionID:       root.SessionID,
		Goal:            "Grandchild under A",
		RequestedBudget: domain.TaskBudget{MaxSteps: 2, MaxToolCalls: 1, MaxTokens: 150, MaxCostUSD: 0.05},
	})
	if err != nil {
		t.Fatalf("spawn grandchild: %v", err)
	}
	afterGrand, _ := st.GetTaskBudgetLedger(ctx, root.ID)
	if afterGrand.ReservedToolCalls != beforeGrand.ReservedToolCalls || afterGrand.ReservedTokens != beforeGrand.ReservedTokens {
		t.Fatalf("grandchild reservation double-counted root reserved: before=%+v after=%+v", beforeGrand, afterGrand)
	}

	// Simulate an in-flight (side-effect-ambiguous) tool invocation on childA, while childB & grandchild remain cleanly queued.
	if _, _, err := st.RecordInvocationIntent(ctx, domain.ToolInvocation{
		ActionID: "ambiguous-ext-call",
		TaskID:   childA.ID,
		RunID:    runA.ID,
		ToolName: "exec_cmd",
		ArgsJSON: `{"command":"echo"}`,
	}); err != nil {
		t.Fatalf("record in-flight intent on childA: %v", err)
	}

	// Fail root -> childA (in-flight tool) MUST become reconcile_pending, while queued childB and grandchild MUST become cancelled,
	// and ALL reservations must settle to 0.
	upd, err := st.UpdateTaskFromRunDetailed(ctx, root.ID, runRoot.ID, rootRunning.Revision, domain.TaskFailed, "Failed", "budget overrun", domain.TaskUsage{Steps: 1}, nil)
	if err != nil {
		t.Fatalf("fail root: %v", err)
	}
	if len(upd.StoppedChildIDs) != 3 {
		t.Fatalf("expected 3 stopped descendants (childA, childB, grandchild), got %v", upd.StoppedChildIDs)
	}
	gotA, _ := st.GetTask(ctx, childA.ID)
	gotB, _ := st.GetTask(ctx, childB.ID)
	gotG, _ := st.GetTask(ctx, grandchild.ID)
	if gotA.Status != domain.TaskReconcilePending {
		t.Fatalf("expected side-effect-ambiguous childA to be reconcile_pending, got %s", gotA.Status)
	}
	if gotB.Status != domain.TaskCancelled {
		t.Fatalf("expected queued childB to be cancelled, got %s", gotB.Status)
	}
	if gotG.Status != domain.TaskCancelled {
		t.Fatalf("expected queued grandchild to be cancelled, got %s", gotG.Status)
	}

	// Restart recovery must NOT resume any of them, and ledger reservations must remain 0.
	resumed, reconciled, err := st.ReconcileOnStartup(ctx)
	if err != nil {
		t.Fatalf("reconcile startup: %v", err)
	}
	if len(resumed) != 0 {
		t.Fatalf("expected 0 resumed tasks after root failure, got %v", resumed)
	}
	if len(reconciled) != 1 || reconciled[0] != childA.ID {
		t.Fatalf("expected childA in reconcile_pending after restart, got %v", reconciled)
	}
	finalLedger, err := st.GetTaskBudgetLedger(ctx, root.ID)
	if err != nil {
		t.Fatalf("get final ledger: %v", err)
	}
	if finalLedger.ReservedSteps != 0 || finalLedger.ReservedToolCalls != 0 || finalLedger.ReservedTokens != 0 || finalLedger.ReservedCostUSD != 0 {
		t.Fatalf("expected all reservations settled to 0, got %+v", finalLedger)
	}

	// Post-response token overrun on a fresh root stops all further turns/tools immediately.
	overRoot, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "tree-overrun",
		Mode:      domain.TaskModeExecution,
		Goal:      "Overrun check",
		Budget:    domain.TaskBudget{MaxSteps: 5, MaxToolCalls: 5, MaxTokens: 100, MaxCostUSD: 0.05},
	})
	if err != nil {
		t.Fatalf("create overRoot: %v", err)
	}
	if _, _, err := st.RecordBudgetUsage(ctx, overRoot.ID, "model:over:s1", "model_usage", 1, 0, 250, 0.08); err != nil {
		t.Fatalf("record overrun: %v", err)
	}
	exhausted, reason, overLedger, err := st.CheckTaskTreeBudget(ctx, overRoot.ID, true)
	if err != nil || !exhausted || overLedger.UsedTokens != 250 || overLedger.AvailableTokens >= 0 {
		t.Fatalf("expected post-response overrun to halt further work, got exhausted=%v reason=%q ledger=%+v err=%v", exhausted, reason, overLedger, err)
	}

	// Adversarial check 1: steering a subtask under a failed ancestor MUST fail closed.
	if _, err := st.ApplyUserControl(ctx, childA.ID, "steer", "try to bypass failed root"); err == nil {
		t.Fatalf("expected steer on child of failed root to fail closed")
	}

	// Adversarial check 2: a reconcile_pending task with 0 pending invocations MUST NOT be flipped
	// back to queued on ReconcileOnStartup, and a waiting subtask under a failed grandparent MUST be
	// cancelled (never woken) on startup recovery.
	if _, err := st.DB().ExecContext(ctx, `UPDATE tool_invocations SET status = 'failed' WHERE task_id = ?`, childA.ID); err != nil {
		t.Fatalf("clear childA pending inv: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE tasks SET status = 'waiting', wakeup_json = '{"kind":"subtask","ref_id":"' || ? || '"}' WHERE id = ?`, grandchild.ID, childB.ID); err != nil {
		t.Fatalf("set childB waiting under failed root: %v", err)
	}
	resumed2, reconciled2, err := st.ReconcileOnStartup(ctx)
	if err != nil {
		t.Fatalf("second reconcile startup: %v", err)
	}
	for _, id := range resumed2 {
		if id == childA.ID || id == childB.ID || id == grandchild.ID {
			t.Fatalf("unauthorized descendant %s was resumed on second recovery: resumed=%v", id, resumed2)
		}
	}
	foundA := false
	for _, id := range reconciled2 {
		if id == childA.ID {
			foundA = true
		}
	}
	if !foundA {
		t.Fatalf("expected reconcile_pending childA to remain in reconcileIDs even with 0 pending invocations, got %v", reconciled2)
	}
	gotB2, _ := st.GetTask(ctx, childB.ID)
	if gotB2.Status != domain.TaskCancelled {
		t.Fatalf("expected waiting childB under failed root to be cancelled on startup recovery, got %s", gotB2.Status)
	}
}
