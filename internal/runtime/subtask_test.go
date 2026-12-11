package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/provider"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

type wireReqPayload struct {
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
}

func decodeMockRequest(r *http.Request) (sysPrompt string, allContent string) {
	var req wireReqPayload
	_ = json.NewDecoder(r.Body).Decode(&req)
	var sb strings.Builder
	for _, m := range req.Messages {
		if m.Role == "system" && sysPrompt == "" {
			sysPrompt = m.Content
		}
		sb.WriteString(m.Role)
		sb.WriteString(":")
		sb.WriteString(m.Content)
		sb.WriteString("\n")
	}
	return sysPrompt, sb.String()
}

func writeToolCallJSON(w http.ResponseWriter, callID, name, args string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{
			"finish_reason": "tool_calls",
			"message": map[string]any{
				"tool_calls": []map[string]any{{
					"id": callID,
					"function": map[string]any{
						"name":      name,
						"arguments": args,
					},
				}},
			},
		}},
		"usage": map[string]any{"prompt_tokens": 15, "completion_tokens": 8, "total_tokens": 23},
	})
}

func writeFinalJSON(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{
			"finish_reason": "stop",
			"message":       map[string]any{"content": content},
		}},
		"usage": map[string]any{"prompt_tokens": 15, "completion_tokens": 8, "total_tokens": 23},
	})
}

func setupSingleSlotRuntime(t *testing.T, baseURL string, maxTurns int) (*Runtime, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	tr, err := tools.NewRunner(st, wsDir, 1)
	if err != nil {
		_ = st.Close()
		t.Fatalf("new tool runner: %v", err)
	}
	cfg := config.Config{
		AppName:         "new-agent-m2-test",
		DataDir:         dir,
		WorkspaceDir:    wsDir,
		MaxAgentTurns:   maxTurns,
		MaxHeavyTools:   1,
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  baseURL,
		DefaultModel:    "fixture-model",
	}
	rt := New(cfg, st, tr)
	t.Cleanup(func() {
		rt.Stop()
		_ = st.Close()
	})
	return rt, st, wsDir
}

// TestSubtaskSlotReleaseWakeupAndVerification proves that with MaxAgentTurns=1 (a single worker slot),
// a parent task delegating to a subtask transitions to waiting, releases the turn slot so the child
// can execute in its own Task/Run context, and wakes via durable events to integrate and verify output.
func TestSubtaskSlotReleaseWakeupAndVerification(t *testing.T) {
	var parentAfterWakeTurn atomic.Int32
	var childTurn atomic.Int32
	var sawSubtaskSection atomic.Bool
	var sawSubtaskResultsMsg atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sysPrompt, allText := decodeMockRequest(r)

		// Child task branch (independent Task/Run context includes Parent Task ID).
		if strings.Contains(sysPrompt, "Parent Task ID:") {
			switch childTurn.Add(1) {
			case 1:
				writeToolCallJSON(w, "child_write_1", "file_write", `{"path":"sub_draft.txt","content":"child verified payload\n"}`)
			case 2:
				writeToolCallJSON(w, "child_verify_1", "verify_file", `{"path":"sub_draft.txt","contains":"child verified payload","criterion":"sub_draft.txt exists and verified"}`)
			default:
				writeFinalJSON(w, "Subtask completed sub_draft.txt.")
			}
			return
		}

		// Parent task branch before subtask results arrive.
		if !strings.Contains(allText, "[Subtask results]") {
			writeToolCallJSON(w, "parent_spawn_1", "spawn_subtask", `{"title":"Draft child output","goal":"Create and verify sub_draft.txt","acceptance_criteria":"sub_draft.txt exists and verified"}`)
			return
		}

		// Parent task resumed after durable wakeup event.
		if strings.Contains(sysPrompt, "## Subtasks") {
			sawSubtaskSection.Store(true)
		}
		if strings.Contains(allText, "status=completed") {
			sawSubtaskResultsMsg.Store(true)
		}
		switch parentAfterWakeTurn.Add(1) {
		case 1:
			writeToolCallJSON(w, "parent_write_final", "file_write", `{"path":"final_report.md","content":"Integrated: child verified payload\n"}`)
		case 2:
			writeToolCallJSON(w, "parent_verify_final", "verify_file", `{"path":"final_report.md","contains":"Integrated: child verified payload","criterion":"final_report.md exists and is verified"}`)
		default:
			writeFinalJSON(w, "Integrated child deliverable and verified final_report.md.")
		}
	}))
	defer srv.Close()

	// Single turn slot: if parent held the slot while waiting, child could never run and test would deadlock.
	rt, st, wsDir := setupSingleSlotRuntime(t, srv.URL, 1)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}

	parent, dup, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
		SessionID:          "default",
		Title:              "Parent coordinator",
		Goal:               "Delegate sub_draft.txt and integrate into final_report.md",
		AcceptanceCriteria: "final_report.md exists and is verified",
		IdempotencyKey:     "m2-subtask-parent-1",
	})
	if err != nil || dup {
		t.Fatalf("submit parent: dup=%v err=%v", dup, err)
	}

	finalParent := waitForTaskTerminal(t, st, parent.ID, 6*time.Second)
	if finalParent.Status != domain.TaskCompleted {
		t.Fatalf("expected parent completed, got %s (err=%s)", finalParent.Status, finalParent.ErrorReason)
	}
	if !sawSubtaskSection.Load() || !sawSubtaskResultsMsg.Load() {
		t.Fatalf("expected resumed parent context to include Subtasks section (%v) and completed results (%v)",
			sawSubtaskSection.Load(), sawSubtaskResultsMsg.Load())
	}

	children, err := st.ListChildTasks(context.Background(), parent.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("expected exactly 1 child task, got %d err=%v", len(children), err)
	}
	if children[0].Status != domain.TaskCompleted {
		t.Fatalf("expected child completed, got %s", children[0].Status)
	}

	parentRuns, err := st.ListRuns(context.Background(), parent.ID)
	if err != nil || len(parentRuns) != 2 {
		t.Fatalf("expected 2 parent runs (park + wakeup), got %d err=%v", len(parentRuns), err)
	}
	if parentRuns[0].Status != domain.RunWaiting || parentRuns[1].Status != domain.RunCompleted {
		t.Fatalf("unexpected parent run statuses: run1=%s run2=%s", parentRuns[0].Status, parentRuns[1].Status)
	}

	childRuns, err := st.ListRuns(context.Background(), children[0].ID)
	if err != nil || len(childRuns) != 1 || childRuns[0].Status != domain.RunCompleted {
		t.Fatalf("expected 1 independent completed child run, got %+v err=%v", childRuns, err)
	}

	finalBytes, err := os.ReadFile(filepath.Join(wsDir, "final_report.md"))
	if err != nil || !strings.Contains(string(finalBytes), "Integrated: child verified payload") {
		t.Fatalf("unexpected final_report.md: content=%q err=%v", string(finalBytes), err)
	}

	events, err := st.ListEventsSince(context.Background(), 0, 200)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	seenTypes := map[string]bool{}
	for _, ev := range events {
		seenTypes[ev.Type] = true
	}
	for _, required := range []string{"subtask.waiting", "subtask.finished", "task.woken"} {
		if !seenTypes[required] {
			t.Fatalf("expected durable event %q in event log, got types=%v", required, seenTypes)
		}
	}
}

// TestSubtaskFailureAndCancelWakeParent verifies that both subtask failure and subtask cancellation
// emit durable events and wake the waiting parent task cleanly.
func TestSubtaskFailureAndCancelWakeParent(t *testing.T) {
	t.Run("child_failure_wakes_parent", func(t *testing.T) {
		var sawFailedChild atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sysPrompt, allText := decodeMockRequest(r)
			if strings.Contains(sysPrompt, "Parent Task ID:") {
				// Child refuses to verify despite acceptance criteria -> triggers verification gate failure.
				writeFinalJSON(w, "Claiming done without verification.")
				return
			}
			if !strings.Contains(allText, "[Subtask results]") {
				writeToolCallJSON(w, "spawn_fail_child", "spawn_subtask", `{"title":"Failing child","goal":"Produce artifact","acceptance_criteria":"must be verified","max_steps":2}`)
				return
			}
			if strings.Contains(allText, "status=failed") {
				sawFailedChild.Store(true)
			}
			writeFinalJSON(w, "Handled child failure gracefully.")
		}))
		defer srv.Close()

		rt, st, _ := setupSingleSlotRuntime(t, srv.URL, 1)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}

		parent, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID: "default",
			Mode:      domain.TaskModeConversation,
			Goal:      "Delegate and handle child failure",
		})
		if err != nil {
			t.Fatalf("submit parent: %v", err)
		}

		finalParent := waitForTaskTerminal(t, st, parent.ID, 6*time.Second)
		if finalParent.Status != domain.TaskCompleted {
			t.Fatalf("expected parent completed after child failure wakeup, got %s (err=%s)", finalParent.Status, finalParent.ErrorReason)
		}
		if !sawFailedChild.Load() {
			t.Fatalf("expected parent to receive child status=failed in wakeup context")
		}
		children, _ := st.ListChildTasks(context.Background(), parent.ID)
		if len(children) != 1 || children[0].Status != domain.TaskFailed {
			t.Fatalf("expected 1 failed child, got %+v", children)
		}
	})

	t.Run("child_cancel_wakes_parent", func(t *testing.T) {
		childStarted := make(chan struct{}, 1)
		var sawCancelledChild atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sysPrompt, allText := decodeMockRequest(r)
			if strings.Contains(sysPrompt, "Parent Task ID:") {
				select {
				case childStarted <- struct{}{}:
				default:
				}
				// Hold request until child run is cancelled by ControlTask.
				<-r.Context().Done()
				return
			}
			if !strings.Contains(allText, "[Subtask results]") {
				writeToolCallJSON(w, "spawn_cancel_child", "spawn_subtask", `{"title":"Cancellable child","goal":"Long running child work"}`)
				return
			}
			if strings.Contains(allText, "status=cancelled") {
				sawCancelledChild.Store(true)
			}
			writeFinalJSON(w, "Observed child cancellation and finished.")
		}))
		defer srv.Close()

		rt, st, _ := setupSingleSlotRuntime(t, srv.URL, 1)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}

		parent, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID: "default",
			Mode:      domain.TaskModeConversation,
			Goal:      "Delegate cancellable child",
		})
		if err != nil {
			t.Fatalf("submit parent: %v", err)
		}

		select {
		case <-childStarted:
		case <-time.After(4 * time.Second):
			t.Fatalf("timed out waiting for child task to start")
		}

		children, err := st.ListChildTasks(context.Background(), parent.ID)
		if err != nil || len(children) != 1 {
			t.Fatalf("expected 1 child task, got %d err=%v", len(children), err)
		}
		if _, err := rt.ControlTask(context.Background(), children[0].ID, "cancel", ""); err != nil {
			t.Fatalf("cancel child: %v", err)
		}

		finalParent := waitForTaskTerminal(t, st, parent.ID, 6*time.Second)
		if finalParent.Status != domain.TaskCompleted {
			t.Fatalf("expected parent completed after child cancellation wakeup, got %s (err=%s)", finalParent.Status, finalParent.ErrorReason)
		}
		if !sawCancelledChild.Load() {
			t.Fatalf("expected parent to receive child status=cancelled in wakeup context")
		}
		gotChild, _ := st.GetTask(context.Background(), children[0].ID)
		if gotChild.Status != domain.TaskCancelled {
			t.Fatalf("expected child cancelled, got %s", gotChild.Status)
		}
	})
}

// TestSubtaskIdempotentReplayAndStaleRunFencing validates that repeated spawn_subtask invocations
// with the same action ID never duplicate subtasks, waiting parents wake on restart when children
// already finished, and late runs with stale revisions cannot overwrite newer task state.
func TestSubtaskIdempotentReplayAndStaleRunFencing(t *testing.T) {
	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	tr, err := tools.NewRunner(st, wsDir, 1)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	_ = New(config.Config{AppName: "test", DataDir: dir, WorkspaceDir: wsDir}, st, tr)
	ctx := context.Background()

	parent, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "s1", Goal: "Parent goal"})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	run1, startedParent, err := st.StartRun(ctx, parent.ID, parent.Revision)
	if err != nil {
		t.Fatalf("start parent run1: %v", err)
	}

	actionID := stableActionID(parent.ID, 1, 0, "spawn_subtask", `{"title":"Child","goal":"Do work"}`)
	inv1, res1, err := tr.Run(ctx, tools.ToolContext{
		SessionID: parent.SessionID,
		TaskID:    parent.ID,
		RunID:     run1.ID,
	}, actionID, "spawn_subtask", `{"title":"Child","goal":"Do work"}`)
	if err != nil || res1.SubtaskID == "" {
		t.Fatalf("first spawn_subtask failed: res=%+v err=%v", res1, err)
	}

	// Replaying with the exact same stable action ID must reuse the persisted invocation and child ID.
	inv2, res2, err := tr.Run(ctx, tools.ToolContext{
		SessionID: parent.SessionID,
		TaskID:    parent.ID,
		RunID:     run1.ID,
	}, actionID, "spawn_subtask", `{"title":"Child","goal":"Do work"}`)
	if err != nil || res2.SubtaskID != res1.SubtaskID || inv2.AttemptID != inv1.AttemptID {
		t.Fatalf("expected idempotent replay returning child %s, got res=%+v inv=%+v err=%v", res1.SubtaskID, res2, inv2, err)
	}

	children, err := st.ListChildTasks(ctx, parent.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("expected exactly 1 child task after replay, got %d err=%v", len(children), err)
	}

	// Park parent waiting on child.
	parkedParent, parked, _, err := st.ParkTaskForSubtasks(ctx, parent.ID, run1.ID, startedParent.Revision, domain.TaskUsage{Steps: 1}, []string{res1.SubtaskID})
	if err != nil || !parked || parkedParent.Status != domain.TaskWaiting {
		t.Fatalf("expected parent waiting, got parked=%v status=%s err=%v", parked, parkedParent.Status, err)
	}

	// Late update from stale revision must fail with ErrRevisionConflict.
	if _, _, err := st.UpdateTaskFromRunWithWakeup(ctx, parent.ID, run1.ID, startedParent.Revision, domain.TaskCompleted, "late", "", domain.TaskUsage{}, nil); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict for stale revision, got %v", err)
	}

	// Simulate child already terminal before restart while parent was still waiting in DB.
	if _, err := st.DB().ExecContext(ctx, `UPDATE tasks SET status = 'completed' WHERE id = ?`, res1.SubtaskID); err != nil {
		t.Fatalf("mark child completed: %v", err)
	}
	resumedIDs, _, err := st.ReconcileOnStartup(ctx)
	if err != nil {
		t.Fatalf("reconcile startup: %v", err)
	}
	foundParent := false
	for _, id := range resumedIDs {
		if id == parent.ID {
			foundParent = true
		}
	}
	if !foundParent {
		t.Fatalf("expected waiting parent %s to be woken and resumed on startup, got %v", parent.ID, resumedIDs)
	}
	wokenParent, _ := st.GetTask(ctx, parent.ID)
	if wokenParent.Status != domain.TaskQueued || wokenParent.Wakeup != nil {
		t.Fatalf("expected parent queued with cleared wakeup after startup recovery, got status=%s wakeup=%+v", wokenParent.Status, wokenParent.Wakeup)
	}
}

// TestPauseAndCancelSurviveRestartWithoutRequeue ensures paused and cancelled tasks
// (including cascade-cancelled subtasks) are never re-queued or re-executed after a runtime restart.
func TestPauseAndCancelSurviveRestartWithoutRequeue(t *testing.T) {
	var postRestartCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postRestartCalls.Add(1)
		writeFinalJSON(w, "ok")
	}))
	defer srv.Close()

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
		AppName:         "new-agent-restart-test",
		DataDir:         dir,
		WorkspaceDir:    wsDir,
		MaxAgentTurns:   2,
		MaxHeavyTools:   1,
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  srv.URL,
		DefaultModel:    "fixture-model",
	}

	ctx := context.Background()
	rt1 := New(cfg, st, tr)

	// Create tasks directly before starting worker loops, then pause / cancel + cascade-cancel child.
	pausedTask, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "default", Goal: "Should stay paused"})
	if err != nil {
		t.Fatalf("create paused task: %v", err)
	}
	if _, err := rt1.ControlTask(ctx, pausedTask.ID, "pause", ""); err != nil {
		t.Fatalf("pause task: %v", err)
	}

	parentTask, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "default", Goal: "Parent to cancel"})
	if err != nil {
		t.Fatalf("create parent task: %v", err)
	}
	childTask, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID:    "default",
		ParentTaskID: parentTask.ID,
		Goal:         "Child should cascade-cancel",
	})
	if err != nil {
		t.Fatalf("create child task: %v", err)
	}
	if _, err := rt1.ControlTask(ctx, parentTask.ID, "cancel", ""); err != nil {
		t.Fatalf("cancel parent task: %v", err)
	}

	gotChild, _ := st.GetTask(ctx, childTask.ID)
	if gotChild.Status != domain.TaskCancelled {
		t.Fatalf("expected child to be cascade-cancelled, got %s", gotChild.Status)
	}

	// Simulate process restart with a fresh Runtime instance on the same SQLite store.
	rt2 := New(cfg, st, tr)
	if err := rt2.Start(ctx); err != nil {
		t.Fatalf("start restarted runtime: %v", err)
	}
	defer rt2.Stop()

	time.Sleep(200 * time.Millisecond)

	if postRestartCalls.Load() != 0 {
		t.Fatalf("expected 0 provider calls for paused/cancelled tasks after restart, got %d", postRestartCalls.Load())
	}
	for _, tc := range []struct {
		id   string
		want domain.TaskStatus
	}{
		{pausedTask.ID, domain.TaskPaused},
		{parentTask.ID, domain.TaskCancelled},
		{childTask.ID, domain.TaskCancelled},
	} {
		got, err := st.GetTask(ctx, tc.id)
		if err != nil || got.Status != tc.want {
			t.Fatalf("task %s: expected %s after restart, got %s (err=%v)", tc.id, tc.want, got.Status, err)
		}
	}
}

func TestParentPauseFencesBlockedChildModelResponse(t *testing.T) {
	childRequested := make(chan struct{})
	returnResponse := make(chan struct{})
	responseSent := make(chan struct{})
	var calls atomic.Int32
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(returnResponse) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch calls.Add(1) {
		case 1:
			writeToolCallJSON(w, "spawn", "spawn_subtask", `{"goal":"Write paused.txt"}`)
		case 2:
			close(childRequested)
			<-returnResponse
			writeToolCallJSON(w, "late_write", "file_write", `{"path":"paused.txt","content":"late side effect"}`)
			close(responseSent)
		default:
			writeFinalJSON(w, "unexpected request after pause")
		}
	}))
	t.Cleanup(server.Close)
	defer release()
	rt, st, workspace := setupSingleSlotRuntime(t, server.URL, 1)
	// Keep the transport alive after pause so the runtime actually receives
	// the late model response as a provider that ignores cancellation would.
	rt.SetProviderFactory(func(pc domain.ProviderConfig) provider.Provider {
		return uncancellableProvider{provider.NewOpenAICompatible(pc.BaseURL, pc.APIKey)}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	parent, _, err := rt.SubmitGoal(ctx, SubmitGoalInput{
		SessionID: "default", Goal: "Delegate and integrate the result",
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-childRequested:
	case <-ctx.Done():
		t.Fatal("child did not reach the model")
	}
	before, err := st.GetTask(ctx, parent.ID)
	if err != nil || before.Status != domain.TaskWaiting || before.Wakeup == nil {
		t.Fatalf("parent before pause = %+v, err = %v", before, err)
	}
	paused, err := rt.ControlTask(ctx, parent.ID, "pause", "")
	if err != nil || paused.Status != domain.TaskPaused || paused.Wakeup == nil || *paused.Wakeup != *before.Wakeup {
		t.Fatalf("parent after pause = %+v, err = %v", paused, err)
	}
	child, err := st.GetTask(ctx, before.Wakeup.RefID)
	if err != nil || child.Status != domain.TaskPaused {
		t.Fatalf("child after pause = %+v, err = %v", child, err)
	}
	release()
	select {
	case <-responseSent:
	case <-ctx.Done():
		t.Fatal("model did not send its delayed response")
	}
	// Acquire the child's worker lane so the late response has been processed.
	lane := rt.sessionLock("subtask:" + child.ID)
	lane.Lock()
	lane.Unlock()
	if _, err := os.Stat(filepath.Join(workspace, "paused.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("late response executed file_write, stat error = %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("model received %d calls, want 2", got)
	}
}

type uncancellableProvider struct{ provider.Provider }

func (p uncancellableProvider) Complete(ctx context.Context, req provider.CompletionRequest, onDelta func(string)) (provider.CompletionResponse, error) {
	return p.Provider.Complete(context.WithoutCancel(ctx), req, onDelta)
}

func TestThreeChildrenShareOneModelTurnBudget(t *testing.T) {
	var childCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		system, messages := decodeMockRequest(req)
		if strings.Contains(system, "Parent Task ID:") {
			childCalls.Add(1)
			if strings.Contains(messages, "VERIFIED") {
				writeFinalJSON(w, "Child result")
			} else {
				writeToolCallJSON(w, "verify_batch", "verify_file", `{"path":"shared-result.txt"}`)
			}
			return
		}
		if strings.Contains(messages, "[Subtask results]") {
			writeFinalJSON(w, "Integrated all three results")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var calls []map[string]any
		for _, goal := range []string{"child A", "child B", "child C"} {
			calls = append(calls, map[string]any{
				"id": goal, "type": "function", "function": map[string]string{
					"name": "spawn_subtask", "arguments": `{"goal":"` + goal + `"}`,
				},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{"tool_calls": calls}, "finish_reason": "tool_calls",
			}},
			"usage": map[string]any{"prompt_tokens": 15, "completion_tokens": 8, "cost": 0.01},
		})
	}))
	defer server.Close()
	ctx := context.Background()
	rt, st, workspace := setupSingleSlotRuntime(t, server.URL, 2)
	if err := os.WriteFile(filepath.Join(workspace, "shared-result.txt"), []byte("fixture output"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	parent, _, err := rt.SubmitGoal(ctx, SubmitGoalInput{SessionID: "batch", Mode: domain.TaskModeConversation, Goal: "Run three children and summarize"})
	if err != nil {
		t.Fatal(err)
	}
	final := waitForTaskTerminal(t, st, parent.ID, 8*time.Second)
	if final.Status != domain.TaskCompleted {
		t.Fatalf("parent status=%s err=%s", final.Status, final.ErrorReason)
	}
	children, err := st.ListChildTasks(ctx, parent.ID)
	if err != nil || len(children) != 3 || childCalls.Load() != 6 {
		t.Fatalf("children=%+v requests=%d err=%v", children, childCalls.Load(), err)
	}
	for _, child := range children {
		if child.Status != domain.TaskCompleted || child.Budget.MaxSteps <= 0 || child.Budget.MaxSteps >= 8 {
			t.Fatalf("child did not use its dynamically allocated share: %+v", child)
		}
	}
}

func TestResumeFailedSubtaskRetriesModelWhileSiblingRuns(t *testing.T) {
	const retryGoal = "retry-provider-child"
	const siblingGoal = "blocked-peer-child"
	siblingStarted := make(chan struct{})
	releaseSibling := make(chan struct{})
	retryStarted := make(chan struct{})
	var retryCalls atomic.Int32
	var startSibling sync.Once

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		system, messages := decodeMockRequest(req)
		switch {
		case strings.Contains(system, "Parent Task ID:") && strings.Contains(system, retryGoal):
			switch retryCalls.Add(1) {
			case 1:
				http.Error(w, "first request rejected by fixture", http.StatusBadRequest)
			case 2:
				close(retryStarted)
				writeToolCallJSON(w, "verify_after_retry", "verify_file", `{"path":"retry-result.txt"}`)
			default:
				writeFinalJSON(w, "The retried child verified its result")
			}
		case strings.Contains(system, "Parent Task ID:"):
			startSibling.Do(func() { close(siblingStarted) })
			select {
			case <-releaseSibling:
				writeFinalJSON(w, "Peer request released")
			case <-req.Context().Done():
			}
		case !strings.Contains(messages, "[Subtask results]"):
			w.Header().Set("Content-Type", "application/json")
			var calls []map[string]any
			for _, goal := range []string{retryGoal, siblingGoal} {
				calls = append(calls, map[string]any{
					"id": goal, "type": "function", "function": map[string]string{
						"name": "spawn_subtask", "arguments": `{"goal":"` + goal + `"}`,
					},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"tool_calls": calls}, "finish_reason": "tool_calls"}},
				"usage":   map[string]any{"prompt_tokens": 50, "completion_tokens": 25, "cost": 0.015},
			})
		default:
			writeFinalJSON(w, "Parent integrated the results")
		}
	}))
	t.Cleanup(server.Close)
	rt, st, workspace := setupSingleSlotRuntime(t, server.URL, 2)
	defer close(releaseSibling)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if err := os.WriteFile(filepath.Join(workspace, "retry-result.txt"), []byte("fixture output"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	parent, _, err := rt.SubmitGoal(ctx, SubmitGoalInput{
		SessionID: "retry-sibling-batch", Mode: domain.TaskModeConversation, Goal: "Run two children",
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-siblingStarted:
	case <-ctx.Done():
		t.Fatal("sibling never reached the model")
	}
	children, err := st.ListChildTasks(ctx, parent.ID)
	if err != nil || len(children) != 2 {
		t.Fatalf("children=%+v err=%v", children, err)
	}
	var retryID, siblingID string
	for _, child := range children {
		if child.Goal == retryGoal {
			retryID = child.ID
		} else if child.Goal == siblingGoal {
			siblingID = child.ID
		}
	}
	if retryID == "" || siblingID == "" {
		t.Fatalf("missing children: %+v", children)
	}
	failed := waitForTaskTerminal(t, st, retryID, 5*time.Second)
	if failed.Status != domain.TaskFailed || failed.Usage != (domain.TaskUsage{}) ||
		!strings.Contains(failed.ErrorReason, "status=400") || retryCalls.Load() != 1 {
		t.Fatalf("first attempt = %+v, requests=%d", failed, retryCalls.Load())
	}
	assertWaitingParent := func() {
		t.Helper()
		waiting, err := st.GetTask(ctx, parent.ID)
		if err != nil || waiting.Status != domain.TaskWaiting {
			t.Fatalf("parent=%+v err=%v", waiting, err)
		}
		sibling, err := st.GetTask(ctx, siblingID)
		if err != nil || sibling.Status != domain.TaskRunning {
			t.Fatalf("sibling=%+v err=%v", sibling, err)
		}
	}
	assertWaitingParent()
	resumed, err := rt.ControlTask(ctx, retryID, "resume", "")
	if err != nil || resumed.Status != domain.TaskQueued {
		t.Fatalf("resume=%+v err=%v", resumed, err)
	}
	select {
	case <-retryStarted:
	case <-ctx.Done():
		retry, _ := st.GetTask(context.Background(), retryID)
		t.Fatalf("resume did not send a second model request: status=%s reason=%q", retry.Status, retry.ErrorReason)
	}
	if done := waitForTaskTerminal(t, st, retryID, 5*time.Second); done.Status != domain.TaskCompleted {
		t.Fatalf("retried task status=%s reason=%q", done.Status, done.ErrorReason)
	}
	assertWaitingParent()
}
