package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/provider"
	"github.com/local/new-agent/internal/tools"
)

func TestTreeRetryFencesStaleParentAndDuplicateResume(t *testing.T) {
	for _, protocol := range []string{"chat_completions", "responses"} {
		for _, scenario := range []struct {
			name, staleTool string
			childFirst      bool
			priorEffect     bool
		}{
			{"child_before_old_text", "", true, false},
			{"old_write_before_child", "file_write", false, false},
			{"child_before_old_spawn", "spawn_subtask", true, false},
			{"reuse_confirmed_effect", "", true, true},
		} {
			t.Run(protocol+"/"+scenario.name, func(t *testing.T) {
				testTreeRetry(t, protocol, scenario.staleTool, scenario.childFirst, scenario.priorEffect)
			})
		}
	}
}

func testTreeRetry(t *testing.T, protocol, staleTool string, childFirst, priorEffect bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	oldStarted, childStarted := make(chan struct{}), make(chan struct{})
	oldRelease, childRelease := make(chan struct{}), make(chan struct{})
	var oldOnce, childOnce sync.Once
	releaseOld := func() { oldOnce.Do(func() { close(oldRelease) }) }
	releaseChild := func() { childOnce.Do(func() { close(childRelease) }) }
	defer releaseOld()
	defer releaseChild()
	var parentCalls, childCalls atomic.Int32
	var latest, oldRequest atomic.Value
	var continuedSummary atomic.Value
	const writeArgs = `{"path":"confirmed.txt","content":"original verified write"}`
	oldTurn, expectedParentSteps := int32(2), int32(3)
	if priorEffect {
		oldTurn, expectedParentSteps = 3, 5
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var wire map[string]any
		if err := json.NewDecoder(req.Body).Decode(&wire); err != nil {
			t.Errorf("decode model request: %v", err)
			return
		}
		raw, _ := json.Marshal(wire)
		write := func(id, content, tool, args string) {
			writeTreeRetryResponse(w, protocol, id, content, tool, args)
		}
		if strings.Contains(string(raw), "Parent Task ID:") {
			switch childCalls.Add(1) {
			case 1:
				http.Error(w, "fixture rejected first attempt", http.StatusBadRequest)
			case 2:
				close(childStarted)
				select {
				case <-childRelease:
				case <-ctx.Done():
				}
				write("child-verify", "", "verify_file", `{"path":"result.txt"}`)
			default:
				write("child-final", "fresh-child-evidence", "", "")
			}
			return
		}
		turn := parentCalls.Add(1)
		switch {
		case turn == 1:
			write("parent-spawn", "", "spawn_subtask", `{"goal":"Verify the result"}`)
		case priorEffect && (turn == 2 || turn == 4):
			if turn == 4 {
				latest.Store(string(raw))
				continuedSummary.Store(lastResultStatus(wire))
			}
			write(fmt.Sprintf("confirmed-write-%d", turn), "", "file_write", writeArgs)
		case turn == oldTurn:
			oldRequest.Store(string(raw))
			close(oldStarted)
			select {
			case <-oldRelease:
			case <-ctx.Done():
			}
			args := map[string]string{
				"file_write":    `{"path":"stale.txt","content":"stale side effect"}`,
				"spawn_subtask": `{"goal":"stale delegated operation"}`,
			}
			write("parent-stale", "summary:"+lastResultStatus(wire), staleTool, args[staleTool])
		default:
			status := lastResultStatus(wire)
			if priorEffect && protocol == "responses" {
				if wire["previous_response_id"] != "confirmed-write-4" ||
					!strings.Contains(string(raw), "This operation already ran") {
					t.Errorf("unexpected Responses continuation after reusing receipt: %s", raw)
				} else if saved, ok := continuedSummary.Load().(string); ok {
					status = saved
				}
			} else {
				latest.Store(string(raw))
			}
			write("parent-current", "summary:"+status, "", "")
		}
	}))
	t.Cleanup(server.Close)
	rt, st, workspace := setupSingleSlotRuntime(t, server.URL, 3)
	rt.cfg.DefaultProtocol = protocol
	factory := rt.providerFactory
	rt.SetProviderFactory(func(pc domain.ProviderConfig) provider.Provider {
		return uncancellableProvider{factory(pc)}
	})
	if err := os.WriteFile(filepath.Join(workspace, "result.txt"), []byte("verified result"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	parent, _, err := rt.SubmitGoal(ctx, SubmitGoalInput{SessionID: "tree-retry", Mode: domain.TaskModeConversation, Goal: "Summarize the latest subordinate result"})
	if err != nil {
		t.Fatal(err)
	}
	wait := func(ch <-chan struct{}, name string) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatalf("missing %s (parent calls=%d, child calls=%d)", name, parentCalls.Load(), childCalls.Load())
		}
	}
	wait(oldStarted, "initial failure summary request")
	if priorEffect {
		path := filepath.Join(workspace, "confirmed.txt")
		if data, err := os.ReadFile(path); err != nil || string(data) != "original verified write" {
			t.Fatalf("first side effect was missing: %q err=%v", data, err)
		}
		if err := os.WriteFile(path, []byte("newer external edit"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(oldRequest.Load().(string), "status=failed") {
		t.Fatal("the first parent summary did not contain the child's failed outcome")
	}
	children, err := st.ListChildTasks(ctx, parent.ID)
	if err != nil || len(children) != 1 || children[0].Status != domain.TaskFailed {
		t.Fatalf("first child attempt: %+v err=%v", children, err)
	}
	child := children[0]
	if _, err := rt.ControlTask(ctx, child.ID, "resume", ""); err != nil {
		t.Fatal(err)
	}
	wait(childStarted, "retried child model request")
	active, err := st.GetTask(ctx, child.ID)
	if err != nil || active.Status != domain.TaskRunning || active.ActiveRunID == "" {
		t.Fatalf("retried child: %+v err=%v", active, err)
	}

	var callers sync.WaitGroup
	for range 20 {
		callers.Go(func() {
			got, err := rt.ControlTask(ctx, child.ID, "resume", "")
			if err != nil || got.Revision != active.Revision || got.ActiveRunID != active.ActiveRunID {
				t.Errorf("duplicate resume changed the active run: %+v err=%v", got, err)
			}
		})
	}
	callers.Wait()
	parentWaiting, err := st.GetTask(ctx, parent.ID)
	if err != nil || parentWaiting.Status != domain.TaskWaiting || parentWaiting.ActiveRunID != "" ||
		parentWaiting.Wakeup == nil || parentWaiting.Wakeup.RefID != child.ID {
		t.Errorf("parent did not return to its child dependency: %+v err=%v", parentWaiting, err)
	}
	if childFirst {
		releaseChild()
		if done := waitForTaskTerminal(t, st, child.ID, 4*time.Second); done.Status != domain.TaskCompleted {
			t.Fatalf("child retry failed: %+v", done)
		}
		releaseOld()
	} else {
		releaseOld()
		lane := rt.sessionLock("session:" + parent.SessionID)
		lane.Lock()
		lane.Unlock()
		if got, err := st.GetTask(ctx, parent.ID); err != nil || got.Status != domain.TaskWaiting {
			t.Errorf("old response changed waiting parent: %+v err=%v", got, err)
		}
		releaseChild()
	}

	parent = waitForTaskTerminal(t, st, parent.ID, 5*time.Second)
	child = waitForTaskTerminal(t, st, child.ID, 5*time.Second)
	if parent.Status != domain.TaskCompleted || child.Status != domain.TaskCompleted ||
		parentCalls.Load() != expectedParentSteps || childCalls.Load() != 3 {
		t.Fatalf("parent=%+v child=%+v requests=%d/%d", parent, child, parentCalls.Load(), childCalls.Load())
	}
	if got, _ := latest.Load().(string); !strings.Contains(got, "fresh-child-evidence") ||
		!strings.Contains(got, "verified_artifacts") || strings.Contains(got, "status=failed") {
		t.Errorf("latest request carries an invalid result: %s", got)
	}
	messages, err := st.ListMessagesByTask(ctx, parent.ID, 30)
	if err != nil {
		t.Fatal(err)
	}
	if got := messages[len(messages)-1].Content; got != "summary:completed" {
		t.Errorf("final parent output=%q", got)
	}
	for _, msg := range messages {
		if msg.Role == "assistant" && strings.Contains(msg.Content, "summary:failed") {
			t.Errorf("stale model answer was persisted: %+v", msg)
		}
	}
	if _, err := os.Stat(filepath.Join(workspace, "stale.txt")); !os.IsNotExist(err) {
		t.Errorf("stale file_write changed the workspace: %v", err)
	}
	if children, err := st.ListChildTasks(ctx, parent.ID); err != nil || len(children) != 1 {
		t.Errorf("stale spawn changed the task tree: %+v err=%v", children, err)
	}
	if priorEffect {
		data, err := os.ReadFile(filepath.Join(workspace, "confirmed.txt"))
		if err != nil || string(data) != "newer external edit" {
			t.Errorf("confirmed side effect was replayed: %q err=%v", data, err)
		}
	}

	if protocol == "responses" {
		state, ok, err := st.GetTaskProviderState(ctx, parent.ID)
		raw, _ := json.Marshal(state.StateItems)
		if err != nil || !ok || strings.Contains(string(raw), "parent-stale") || !strings.Contains(string(raw), "fresh-child-evidence") {
			t.Errorf("invalid Responses state: %s err=%v", raw, err)
		}
	}
	for _, task := range []domain.Task{parent, child} {
		runs, err := st.ListRuns(ctx, task.ID)
		wantRuns := 2
		if task.ID == parent.ID {
			wantRuns = 3
		}
		if err != nil || len(runs) != wantRuns {
			t.Fatalf("runs for %s: %+v err=%v", task.ID, runs, err)
		}
		for _, run := range runs {
			if run.Status == domain.RunRunning || run.FinishedAt.IsZero() {
				t.Errorf("unfinished run: %+v", run)
			}
		}
	}
	ledger, err := st.GetTaskBudgetLedger(ctx, parent.ID)
	if err != nil || ledger.UsedSteps != int(expectedParentSteps)+2 || math.Abs(ledger.UsedCostUSD-0.03*float64(expectedParentSteps+2)) > 1e-9 || ledger.ReservedSteps != 0 ||
		parent.Usage.Steps != int(expectedParentSteps) || math.Abs(parent.Usage.CostUSD-0.03*float64(expectedParentSteps)) > 1e-9 ||
		child.Usage.Steps != 2 || math.Abs(child.Usage.CostUSD-0.06) > 1e-9 {
		t.Errorf("usage parent=%+v child=%+v ledger=%+v err=%v", parent.Usage, child.Usage, ledger, err)
	}
	events, err := st.ListEventsSince(ctx, 0, 500)
	var reopened, woken, completed int
	for _, ev := range events {
		if ev.TaskID == parent.ID {
			switch ev.Type {
			case "subtask.reopened":
				reopened++
			case "task.woken":
				woken++
			case "task.updated":
				if strings.Contains(string(ev.PayloadJSON), `"status":"completed"`) {
					completed++
				}
			}
		}
	}
	if err != nil || reopened != 1 || woken != 2 || completed != 1 {
		t.Errorf("events reopened=%d woken=%d completed=%d err=%v", reopened, woken, completed, err)
	}
}

func lastResultStatus(wire map[string]any) string {
	var statuses []string
	for _, key := range []string{"messages", "input"} {
		list, _ := wire[key].([]any)
		for _, value := range list {
			item, _ := value.(map[string]any)
			text, _ := item["content"].(string)
			if blocks, ok := item["content"].([]any); ok && len(blocks) > 0 {
				block, _ := blocks[0].(map[string]any)
				text, _ = block["text"].(string)
			}
			if !strings.HasPrefix(text, "[Subtask results]\n") {
				continue
			}
			for _, status := range []string{"failed", "completed"} {
				if strings.Contains(text, "status="+status) {
					statuses = append(statuses, status)
				}
			}
		}
	}
	if len(statuses) == 0 {
		return "missing"
	}
	return statuses[len(statuses)-1]
}

func writeTreeRetryResponse(w http.ResponseWriter, protocol, id, content, tool, args string) {
	w.Header().Set("Content-Type", "application/json")
	if protocol == "responses" {
		item := map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": content}}}
		if tool != "" {
			item = map[string]any{"type": "function_call", "call_id": id, "name": tool, "arguments": args}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "completed", "output": []any{item},
			"usage": map[string]any{"input_tokens": 20, "output_tokens": 10, "cost_usd": 0.03}})
		return
	}
	message := map[string]any{"content": content}
	reason := "stop"
	if tool != "" {
		reason = "tool_calls"
		message["tool_calls"] = []any{map[string]any{"id": id, "type": "function",
			"function": map[string]string{"name": tool, "arguments": args}}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": message, "finish_reason": reason}},
		"usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 10, "cost_usd": 0.03}})
}

type blockingResumeFixture struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (*blockingResumeFixture) IsHeavy() bool { return false }

func (*blockingResumeFixture) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name: "fixture_effect", Description: "Run a controlled side effect",
		Parameters: map[string]any{"type": "object"},
	}
}

func (f *blockingResumeFixture) Execute(ctx context.Context, _ tools.ToolContext, _ string) (tools.ToolResult, error) {
	if f.calls.Add(1) == 1 {
		close(f.started)
	}
	select {
	case <-f.release:
		return tools.ToolResult{Output: "effect finished"}, nil
	case <-ctx.Done():
		return tools.ToolResult{}, ctx.Err()
	}
}

func TestDuplicateResumeDuringToolExecutionDoesNotRepeatEffect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var calls atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			writeTreeRetryResponse(w, "chat_completions", "controlled-effect", "", "fixture_effect", "{}")
		} else {
			writeTreeRetryResponse(w, "chat_completions", "final", "effect integrated", "", "")
		}
	}))
	t.Cleanup(mock.Close)
	rt, st, _ := setupSingleSlotRuntime(t, mock.URL, 2)
	tool := &blockingResumeFixture{started: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(tool.release) }) }
	defer release()
	rt.tools.Register(tool)
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	task, _, err := rt.SubmitGoal(ctx, SubmitGoalInput{Mode: domain.TaskModeConversation, Goal: "run one effect"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-tool.started:
	case <-ctx.Done():
		t.Fatal("tool did not start")
	}
	before, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		state, err := rt.ControlTask(ctx, task.ID, "resume", "")
		if err != nil || state.Revision != before.Revision || state.ActiveRunID != before.ActiveRunID {
			t.Errorf("tool run was interfered with: %+v err=%v", state, err)
		}
	}
	release()
	finished := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
	runs, err := st.ListRuns(ctx, task.ID)
	if err != nil || len(runs) != 1 || runs[0].FinishedAt.IsZero() || finished.Status != domain.TaskCompleted ||
		calls.Load() != 2 || tool.calls.Load() != 1 || finished.Usage.Steps != 2 ||
		finished.Usage.ToolCalls != 1 || math.Abs(finished.Usage.CostUSD-0.06) > 1e-9 {
		t.Fatalf("task=%+v runs=%+v model=%d effects=%d err=%v", finished, runs, calls.Load(), tool.calls.Load(), err)
	}
}
