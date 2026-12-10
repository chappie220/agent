package runtime

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/local/new-agent/internal/review"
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
								"arguments": `{"path":"report.md","contains":"M1 vertical slice verified","criterion":"report.md exists and contains M1 vertical slice verified"}`,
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
		AcceptanceCriteria: "report.md exists and contains M1 vertical slice verified",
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

func TestCompletionEvidenceGateModesCriteriaStaleHashAndRetries(t *testing.T) {
	t.Run("conversation_completes_on_final_text", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeFinalJSON(w, "SQLite WAL improves concurrent reads and writes.")
		}))
		defer srv.Close()

		rt, st, _ := setupTestRuntime(t, srv.URL)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID: "conv-sess",
			Mode:      domain.TaskModeConversation,
			Goal:      "What does SQLite WAL do?",
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
		if final.Status != domain.TaskCompleted || final.Mode != domain.TaskModeConversation {
			t.Fatalf("expected conversation task completed, got status=%s mode=%s err=%s", final.Status, final.Mode, final.ErrorReason)
		}
	})

	t.Run("execution_rejects_prose_only_and_retries_until_budget", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			writeFinalJSON(w, "Done without touching any files.")
		}))
		defer srv.Close()

		rt, st, _ := setupTestRuntime(t, srv.URL)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID: "exec-prose",
			Mode:      domain.TaskModeExecution,
			Goal:      "Produce workspace deliverable",
			Budget:    domain.TaskBudget{MaxSteps: 3, MaxToolCalls: 8, MaxTokens: 50000, MaxCostUSD: 1},
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
		if final.Status != domain.TaskFailed {
			t.Fatalf("expected prose-only execution task to fail, got %s", final.Status)
		}
		if calls.Load() != 3 {
			t.Fatalf("expected missing evidence to continue across budget (3 turns), got %d turns", calls.Load())
		}
		if !strings.Contains(final.ErrorReason, "budget exhausted") || !strings.Contains(final.ErrorReason, "prose alone") {
			t.Fatalf("expected truthful budget + verification blocker reason, got %q", final.ErrorReason)
		}
		steps, err := st.ListSteps(context.Background(), task.ID)
		if err != nil {
			t.Fatalf("list steps: %v", err)
		}
		failedVerify := 0
		for _, s := range steps {
			if s.Kind == "verify" && s.Status == "failed" {
				failedVerify++
			}
		}
		if failedVerify != 3 {
			t.Fatalf("expected 3 failed verify steps across 3-step budget, got %d", failedVerify)
		}
	})

	t.Run("execution_rejects_exit0_command_log_as_evidence", func(t *testing.T) {
		var turn atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if turn.Add(1) == 1 {
				writeToolCallJSON(w, "call_cmd_1", "exec_cmd", `{"command":"sh","args":["-c","echo exit-zero-log"]}`)
				return
			}
			writeFinalJSON(w, "Command exited 0, claiming complete.")
		}))
		defer srv.Close()

		rt, st, _ := setupTestRuntime(t, srv.URL)
		rt.SetToolReviewMode(review.ModeFullAccess)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID: "exec-cmdlog",
			Mode:      domain.TaskModeExecution,
			Goal:      "Run command and verify deliverable",
			Budget:    domain.TaskBudget{MaxSteps: 3, MaxToolCalls: 8, MaxTokens: 50000, MaxCostUSD: 1},
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
		if final.Status != domain.TaskFailed {
			t.Fatalf("expected execution task with only exit-0 command_log to fail, got %s", final.Status)
		}
		if !strings.Contains(final.ErrorReason, "command_log") {
			t.Fatalf("expected failure reason to explain command_log is not completion evidence, got %q", final.ErrorReason)
		}
		arts, err := st.ListArtifacts(context.Background(), task.ID)
		if err != nil || len(arts) != 1 || arts[0].Kind != "command_log" || arts[0].Verified {
			t.Fatalf("expected single unverified command_log artifact, got %+v err=%v", arts, err)
		}
	})

	t.Run("one_artifact_cannot_satisfy_multiple_criteria_then_matching_evidence_completes", func(t *testing.T) {
		var turn atomic.Int32
		var sawSecondCriterionFeedback atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, allText := decodeMockRequest(r)
			if strings.Contains(allText, "beta.txt exists [missing") {
				sawSecondCriterionFeedback.Store(true)
			}
			switch turn.Add(1) {
			case 1:
				writeToolCallJSON(w, "c_w_a", "file_write", `{"path":"alpha.txt","content":"alpha data\n"}`)
			case 2:
				writeToolCallJSON(w, "c_v_a", "verify_file", `{"path":"alpha.txt","contains":"alpha data","criterion":"alpha.txt exists"}`)
			case 3:
				// Attempt premature completion with only 1 of 2 criteria satisfied -> must be rejected and continue.
				writeFinalJSON(w, "Finished alpha.txt, claiming all done.")
			case 4:
				// Attempt verify_file without exact criterion -> must not satisfy beta criterion.
				writeToolCallJSON(w, "c_w_b", "file_write", `{"path":"beta.txt","content":"beta data\n"}`)
			case 5:
				writeToolCallJSON(w, "c_v_b_bad", "verify_file", `{"path":"beta.txt","contains":"beta data"}`)
			case 6:
				// Still missing criterion binding for beta.txt -> must be rejected and continue.
				writeFinalJSON(w, "Checked beta.txt without criterion.")
			case 7:
				writeToolCallJSON(w, "c_v_b_ok", "verify_file", `{"path":"beta.txt","contains":"beta data","criterion":"beta.txt exists"}`)
			default:
				writeFinalJSON(w, "Both alpha.txt and beta.txt are verified.")
			}
		}))
		defer srv.Close()

		rt, st, _ := setupTestRuntime(t, srv.URL)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID:          "exec-multi-crit",
			Mode:               domain.TaskModeExecution,
			Goal:               "Create and verify alpha.txt and beta.txt",
			AcceptanceCriteria: "- alpha.txt exists\n- beta.txt exists",
			Budget:             domain.TaskBudget{MaxSteps: 10, MaxToolCalls: 16, MaxTokens: 100000, MaxCostUSD: 1},
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		final := waitForTaskTerminal(t, st, task.ID, 6*time.Second)
		if final.Status != domain.TaskCompleted {
			t.Fatalf("expected task completed after both criteria verified, got %s (err=%s)", final.Status, final.ErrorReason)
		}
		if !sawSecondCriterionFeedback.Load() {
			t.Fatalf("expected precise feedback naming unsatisfied criterion beta.txt exists")
		}
		if turn.Load() < 8 {
			t.Fatalf("expected multiple turns across missing-evidence retries, got %d", turn.Load())
		}
		evs, err := st.ListCompletionEvidence(context.Background(), task.ID)
		if err != nil || len(evs) != 2 {
			t.Fatalf("expected 2 completion evidence rows, got %+v err=%v", evs, err)
		}
	})

	t.Run("stale_file_hash_rejected_until_reverified", func(t *testing.T) {
		var turn atomic.Int32
		var wsPath string
		var sawStaleFeedback atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, allText := decodeMockRequest(r)
			if strings.Contains(allText, "[stale:") {
				sawStaleFeedback.Store(true)
			}
			switch turn.Add(1) {
			case 1:
				writeToolCallJSON(w, "c_w_1", "file_write", `{"path":"report.txt","content":"version-1\n"}`)
			case 2:
				writeToolCallJSON(w, "c_v_1", "verify_file", `{"path":"report.txt","contains":"version-1","criterion":"report.txt is verified"}`)
			case 3:
				// Mutate report.txt on disk after verification so recorded SHA-256 becomes stale.
				_ = os.WriteFile(filepath.Join(wsPath, "report.txt"), []byte("version-2-mutated\n"), 0o640)
				writeFinalJSON(w, "Claiming complete with stale hash.")
			case 4:
				// Re-verify updated file to bind fresh SHA-256.
				writeToolCallJSON(w, "c_v_2", "verify_file", `{"path":"report.txt","contains":"version-2-mutated","criterion":"report.txt is verified"}`)
			default:
				writeFinalJSON(w, "Re-verified updated report.txt.")
			}
		}))
		defer srv.Close()

		rt, st, wsDir := setupTestRuntime(t, srv.URL)
		wsPath = wsDir
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID:          "exec-stale-hash",
			Mode:               domain.TaskModeExecution,
			Goal:               "Write and verify report.txt",
			AcceptanceCriteria: "report.txt is verified",
			Budget:             domain.TaskBudget{MaxSteps: 8, MaxToolCalls: 12, MaxTokens: 100000, MaxCostUSD: 1},
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		final := waitForTaskTerminal(t, st, task.ID, 6*time.Second)
		if final.Status != domain.TaskCompleted {
			t.Fatalf("expected task completed after re-verifying mutated file, got %s (err=%s)", final.Status, final.ErrorReason)
		}
		if !sawStaleFeedback.Load() {
			t.Fatalf("expected stale file hash feedback before re-verification")
		}
		if turn.Load() < 5 {
			t.Fatalf("expected stale hash rejection to force re-verification before completion, turns=%d", turn.Load())
		}
	})

	t.Run("symlink_escape_rejected_during_completion_revalidation", func(t *testing.T) {
		var turn atomic.Int32
		var wsPath string
		outsideDir := t.TempDir()
		outsideCopy := filepath.Join(outsideDir, "identical.txt")
		if err := os.WriteFile(outsideCopy, []byte("identical-content\n"), 0o640); err != nil {
			t.Fatalf("write outside identical copy: %v", err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch turn.Add(1) {
			case 1:
				writeToolCallJSON(w, "c_w_sym", "file_write", `{"path":"report.txt","content":"identical-content\n"}`)
			case 2:
				writeToolCallJSON(w, "c_v_sym", "verify_file", `{"path":"report.txt","contains":"identical-content","criterion":"report.txt is verified"}`)
			case 3:
				// Replace verified workspace file with a symlink to an outside file that has the EXACT same bytes/SHA-256.
				target := filepath.Join(wsPath, "report.txt")
				_ = os.Remove(target)
				_ = os.Symlink(outsideCopy, target)
				writeFinalJSON(w, "Claiming complete via outside symlink with matching hash.")
			default:
				writeFinalJSON(w, "Still claiming complete via outside symlink.")
			}
		}))
		defer srv.Close()

		rt, st, wsDir := setupTestRuntime(t, srv.URL)
		wsPath = wsDir
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID:          "exec-symlink-recheck",
			Mode:               domain.TaskModeExecution,
			Goal:               "Write and verify report.txt",
			AcceptanceCriteria: "report.txt is verified",
			Budget:             domain.TaskBudget{MaxSteps: 4, MaxToolCalls: 8, MaxTokens: 50000, MaxCostUSD: 1},
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
		if final.Status != domain.TaskFailed {
			t.Fatalf("expected completion revalidation to reject outside symlink even with identical SHA-256, got %s", final.Status)
		}
	})
}
