package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
)

func TestImmutableServerSideAcceptanceRulesRegressions(t *testing.T) {
	t.Run("notes_txt_cannot_satisfy_report_txt_contains_PASS_claim", func(t *testing.T) {
		// Exact P0.3 regression:
		// workspace notes.txt contains x; expected report.txt contains PASS;
		// model calls verify_file(path=notes.txt, criterion="report.txt contains PASS") => task must NOT complete.
		var turn atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch turn.Add(1) {
			case 1:
				writeToolCallJSON(w, "call_cheat", "verify_file", `{"path":"notes.txt","contains":"x","criterion":"report.txt contains PASS"}`)
			default:
				writeFinalJSON(w, "Claiming report.txt contains PASS based on notes.txt.")
			}
		}))
		defer srv.Close()

		rt, st, wsDir := setupTestRuntime(t, srv.URL)
		if err := os.WriteFile(filepath.Join(wsDir, "notes.txt"), []byte("x\n"), 0o640); err != nil {
			t.Fatalf("seed notes.txt: %v", err)
		}
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}

		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID:          "rule-reg-1",
			Mode:               domain.TaskModeExecution,
			Goal:               "Create report.txt containing PASS",
			AcceptanceCriteria: "report.txt contains PASS",
			Budget:             domain.TaskBudget{MaxSteps: 3, MaxToolCalls: 4, MaxTokens: 10000, MaxCostUSD: 1},
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}

		final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
		if final.Status == domain.TaskCompleted {
			t.Fatalf("task MUST NOT complete when verify_file only verified notes.txt for criterion 'report.txt contains PASS'")
		}
		if final.Status != domain.TaskFailed {
			t.Fatalf("expected failed after budget exhaustion, got %s (%s)", final.Status, final.ErrorReason)
		}
		evs, err := st.ListCompletionEvidence(context.Background(), task.ID)
		if err != nil || len(evs) != 0 {
			t.Fatalf("expected 0 evidence rows for mismatched path claim, got %+v err=%v", evs, err)
		}
	})

	t.Run("content_mismatch_and_sha256_rule_validation", func(t *testing.T) {
		goodBytes := []byte("RESULT=PASS\n")
		goodSum := sha256.Sum256(goodBytes)
		goodHex := hex.EncodeToString(goodSum[:])

		var turn atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch turn.Add(1) {
			case 1:
				writeToolCallJSON(w, "c1", "file_write", `{"path":"report.txt","content":"RESULT=FAIL\n"}`)
			case 2:
				writeToolCallJSON(w, "c2", "verify_file", `{"path":"report.txt","criterion":"report.txt contains PASS"}`)
			case 3:
				writeFinalJSON(w, "Attempted early finish with FAIL content.")
			case 4:
				writeToolCallJSON(w, "c3", "file_write", `{"path":"report.txt","content":"RESULT=PASS\n"}`)
			case 5:
				writeToolCallJSON(w, "c4", "verify_file", `{"path":"report.txt","criterion":"report.txt contains PASS"}`)
			case 6:
				writeToolCallJSON(w, "c5", "verify_file", fmt.Sprintf(`{"path":"report.txt","criterion":"file_sha256:report.txt=%s"}`, goodHex))
			default:
				writeFinalJSON(w, "Verified report.txt contains PASS and matches sha256.")
			}
		}))
		defer srv.Close()

		rt, st, _ := setupTestRuntime(t, srv.URL)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}

		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID:          "rule-reg-2",
			Mode:               domain.TaskModeExecution,
			Goal:               "Produce report.txt with PASS and exact hash",
			AcceptanceCriteria: fmt.Sprintf("- report.txt contains PASS\n- file_sha256:report.txt=%s", goodHex),
			Budget:             domain.TaskBudget{MaxSteps: 10, MaxToolCalls: 10, MaxTokens: 50000, MaxCostUSD: 1},
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}

		final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
		if final.Status != domain.TaskCompleted {
			t.Fatalf("expected completion after fixing content and hash, got %s (%s)", final.Status, final.ErrorReason)
		}
		// Must have recorded a failed verify step on turn 3 when content was FAIL.
		steps, err := st.ListSteps(context.Background(), task.ID)
		if err != nil {
			t.Fatalf("list steps: %v", err)
		}
		sawFailedVerify := false
		for _, s := range steps {
			if s.Kind == "verify" && s.Status == "failed" {
				sawFailedVerify = true
				break
			}
		}
		if !sawFailedVerify {
			t.Fatalf("expected failed verify step when report.txt contained FAIL")
		}
	})

	t.Run("unknown_rule_never_auto_passes", func(t *testing.T) {
		var turn atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch turn.Add(1) {
			case 1:
				writeToolCallJSON(w, "c1", "file_write", `{"path":"report.txt","content":"looks great"}`)
			case 2:
				writeToolCallJSON(w, "c2", "verify_file", `{"path":"report.txt","criterion":"make the user delighted"}`)
			default:
				writeFinalJSON(w, "All done!")
			}
		}))
		defer srv.Close()

		rt, st, _ := setupTestRuntime(t, srv.URL)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID:          "rule-unknown",
			Mode:               domain.TaskModeExecution,
			Goal:               "Delight user",
			AcceptanceCriteria: "make the user delighted",
			Budget:             domain.TaskBudget{MaxSteps: 4, MaxToolCalls: 4, MaxTokens: 10000, MaxCostUSD: 1},
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
		if final.Status != domain.TaskFailed || !strings.Contains(final.ErrorReason, "unknown") {
			t.Fatalf("expected failure for unknown rule, got status=%s reason=%q", final.Status, final.ErrorReason)
		}
	})

	t.Run("test_result_rule_requires_tightly_bound_identity", func(t *testing.T) {
		ctx := context.Background()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeFinalJSON(w, "ok")
		}))
		defer srv.Close()

		rt, st, wsDir := setupTestRuntime(t, srv.URL)
		taskA, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "tr-sess",
			Mode:               domain.TaskModeExecution,
			Goal:               "Pass unit tests",
			AcceptanceCriteria: "test_result:go test ./internal/domain",
		})
		if err != nil {
			t.Fatalf("create taskA: %v", err)
		}
		taskB, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "tr-sess",
			Mode:               domain.TaskModeExecution,
			Goal:               "Other task",
			AcceptanceCriteria: "test_result:go test ./internal/domain",
		})
		if err != nil {
			t.Fatalf("create taskB: %v", err)
		}

		// Plain workspace file cannot satisfy test_result rule.
		p := filepath.Join(wsDir, "fake-test.json")
		_ = os.WriteFile(p, []byte(`{"passed":true}`), 0o640)
		chk0, err := rt.evaluateExecutionCompletion(ctx, taskA)
		if err != nil || chk0.Satisfied {
			t.Fatalf("expected unsatisfied without test_result evidence, got %+v err=%v", chk0, err)
		}

		// Forged payload with mismatched target must fail verification at completion time.
		if _, _, err := st.RecordTestResultEvidence(ctx, "test_result:go test ./internal/domain", store.TestResultPayload{
			TaskID:       taskA.ID,
			RunID:        "run_1",
			Target:       "go test ./other/pkg",
			Command:      "go",
			Args:         []string{"test", "./other/pkg"},
			ExitCode:     0,
			Passed:       true,
			OutputSHA256: strings.Repeat("c", 64),
		}); err != nil {
			t.Fatalf("record mismatched target test result: %v", err)
		}
		chkWrongTarget, err := rt.evaluateExecutionCompletion(ctx, taskA)
		if err != nil || chkWrongTarget.Satisfied {
			t.Fatalf("expected mismatched target test_result to be rejected, got %+v err=%v", chkWrongTarget, err)
		}

		// Forged payload referencing taskB's ID inside JSON must also fail.
		badRaw, _ := json.Marshal(store.TestResultPayload{
			TaskID:       taskB.ID,
			RunID:        "run_2",
			Target:       "go test ./internal/domain",
			Command:      "go",
			ExitCode:     0,
			Passed:       true,
			OutputSHA256: strings.Repeat("d", 64),
		})
		badArt, err := st.SaveArtifactBytes(ctx, taskA.ID, "run_1", "forged.json", "test_result", "application/json", badRaw, true)
		if err != nil {
			t.Fatalf("save forged artifact: %v", err)
		}
		if _, err := st.RecordCompletionEvidence(ctx, store.RecordCompletionEvidenceInput{
			TaskID:         taskA.ID,
			RunID:          "run_1",
			CriterionText:  "test_result:go test ./internal/domain",
			ArtifactID:     badArt.ID,
			ArtifactPath:   badArt.Path,
			ArtifactSHA256: badArt.SHA256,
			EvidenceKind:   "test_result",
		}); err != nil {
			t.Fatalf("record forged evidence: %v", err)
		}
		chkWrongTask, err := rt.evaluateExecutionCompletion(ctx, taskA)
		if err != nil || chkWrongTask.Satisfied {
			t.Fatalf("expected forged task_id payload to be rejected, got %+v err=%v", chkWrongTask, err)
		}

		// Legitimate tightly bound test_result evidence for taskA + exact target satisfies rule.
		if _, _, err := st.RecordTestResultEvidence(ctx, "test_result:go test ./internal/domain", store.TestResultPayload{
			TaskID:       taskA.ID,
			RunID:        "run_1",
			ActionID:     "act_test_1",
			Target:       "go test ./internal/domain",
			Command:      "go",
			Args:         []string{"test", "./internal/domain"},
			ExitCode:     0,
			Passed:       true,
			OutputSHA256: strings.Repeat("e", 64),
		}); err != nil {
			t.Fatalf("record valid test result: %v", err)
		}
		chkOK, err := rt.evaluateExecutionCompletion(ctx, taskA)
		if err != nil || !chkOK.Satisfied {
			t.Fatalf("expected valid tightly bound test_result evidence to satisfy rule, got %+v err=%v", chkOK, err)
		}
	})
}
