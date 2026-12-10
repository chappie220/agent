package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

func setupTestRuntime(t *testing.T, baseURL string) (*Runtime, *store.Store, string) {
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
		AppName:         "new-agent-test",
		DataDir:         dir,
		WorkspaceDir:    wsDir,
		MaxAgentTurns:   2,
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

func waitForTaskTerminal(t *testing.T, st *store.Store, taskID string, timeout time.Duration) domain.Task {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		task, err := st.GetTask(context.Background(), taskID)
		if err == nil {
			switch task.Status {
			case domain.TaskCompleted, domain.TaskFailed, domain.TaskCancelled, domain.TaskReconcilePending:
				return task
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	task, _ := st.GetTask(context.Background(), taskID)
	t.Fatalf("timed out waiting for task %s terminal status (last=%s err=%s)", taskID, task.Status, task.ErrorReason)
	return domain.Task{}
}

func TestM1GoalToVerifiedArtifactE2E(t *testing.T) {
	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := turn.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		writeChunk := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			if flusher != nil {
				flusher.Flush()
			}
		}

		switch n {
		case 1:
			writeChunk(map[string]any{
				"choices": []map[string]any{{
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": 0,
							"id":    "call_write_1",
							"function": map[string]any{
								"name":      "file_write",
								"arguments": `{"path":"report.md","content":"M1 vertical slice verified\n"}`,
							},
						}},
					},
				}},
			})
			writeChunk(map[string]any{
				"choices": []map[string]any{{"finish_reason": "tool_calls", "delta": map[string]any{}}},
				"usage":   map[string]any{"prompt_tokens": 20, "completion_tokens": 10, "total_tokens": 30},
			})
		case 2:
			writeChunk(map[string]any{
				"choices": []map[string]any{{
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": 0,
							"id":    "call_verify_1",
							"function": map[string]any{
								"name":      "verify_file",
								"arguments": `{"path":"report.md","contains":"M1 vertical slice verified"}`,
							},
						}},
					},
				}},
			})
			writeChunk(map[string]any{
				"choices": []map[string]any{{"finish_reason": "tool_calls", "delta": map[string]any{}}},
				"usage":   map[string]any{"prompt_tokens": 30, "completion_tokens": 12, "total_tokens": 42},
			})
		default:
			writeChunk(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{"content": "Created and verified report.md."}}},
			})
			writeChunk(map[string]any{
				"choices": []map[string]any{{"finish_reason": "stop", "delta": map[string]any{}}},
				"usage":   map[string]any{"prompt_tokens": 35, "completion_tokens": 8, "total_tokens": 43},
			})
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	rt, st, wsDir := setupTestRuntime(t, srv.URL)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}

	task, dup, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
		SessionID:          "default",
		Goal:               "Create report.md with verification line and verify it",
		AcceptanceCriteria: "report.md exists and contains verification text",
		IdempotencyKey:     "m1-e2e-1",
	})
	if err != nil || dup {
		t.Fatalf("submit goal: dup=%v err=%v", dup, err)
	}

	final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
	if final.Status != domain.TaskCompleted {
		t.Fatalf("expected completed, got %s (err=%s)", final.Status, final.ErrorReason)
	}

	content, err := os.ReadFile(filepath.Join(wsDir, "report.md"))
	if err != nil || string(content) != "M1 vertical slice verified\n" {
		t.Fatalf("unexpected workspace file: content=%q err=%v", string(content), err)
	}

	arts, err := st.ListArtifacts(context.Background(), task.ID)
	if err != nil || len(arts) < 2 {
		t.Fatalf("expected >= 2 artifacts (write + verification), got %d err=%v", len(arts), err)
	}
	verifiedFound := false
	for _, a := range arts {
		if a.Verified && len(a.SHA256) == 64 {
			verifiedFound = true
		}
	}
	if !verifiedFound {
		t.Fatalf("expected verified artifact with sha256, got %+v", arts)
	}

	steps, err := st.ListSteps(context.Background(), task.ID)
	if err != nil || len(steps) < 4 {
		t.Fatalf("expected >= 4 recorded steps, got %d err=%v", len(steps), err)
	}
}

func TestCompletionGateBlocksUnverifiedClaim(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"content": "All done!"},
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer srv.Close()

	rt, st, _ := setupTestRuntime(t, srv.URL)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}

	task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
		SessionID:          "default",
		Goal:               "Produce verified output",
		AcceptanceCriteria: "output file must be verified",
	})
	if err != nil {
		t.Fatalf("submit goal: %v", err)
	}

	final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
	if final.Status != domain.TaskFailed {
		t.Fatalf("expected task to fail without verified artifact, got %s", final.Status)
	}
}
