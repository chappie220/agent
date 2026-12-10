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
	"github.com/local/new-agent/internal/review"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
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
		p := filepath.Join(wsDir, "src.txt")
		if err := os.WriteFile(p, []byte("v1\n"), 0o640); err != nil {
			t.Fatalf("seed src.txt: %v", err)
		}
		fpV1, err := store.ComputeWorkspaceFingerprint(wsDir, nil)
		if err != nil {
			t.Fatalf("compute workspace fingerprint v1: %v", err)
		}
		chk0, err := rt.evaluateExecutionCompletion(ctx, taskA)
		if err != nil || chk0.Satisfied {
			t.Fatalf("expected unsatisfied without test_result evidence, got %+v err=%v", chk0, err)
		}

		// Forged payload with mismatched target must fail verification at completion time.
		if _, _, err := st.RecordTestResultEvidence(ctx, "test_result:go test ./internal/domain", store.TestResultPayload{
			TaskID:               taskA.ID,
			RunID:                "run_1",
			Target:               "go test ./other/pkg",
			Command:              "go",
			Args:                 []string{"test", "./other/pkg"},
			ExitCode:             0,
			Passed:               true,
			OutputSHA256:         strings.Repeat("c", 64),
			WorkspaceFingerprint: fpV1,
		}); err != nil {
			t.Fatalf("record mismatched target test result: %v", err)
		}
		chkWrongTarget, err := rt.evaluateExecutionCompletion(ctx, taskA)
		if err != nil || chkWrongTarget.Satisfied {
			t.Fatalf("expected mismatched target test_result to be rejected, got %+v err=%v", chkWrongTarget, err)
		}

		// Forged payload referencing taskB's ID inside JSON must also fail.
		badRaw, _ := json.Marshal(store.TestResultPayload{
			TaskID:               taskB.ID,
			RunID:                "run_2",
			Target:               "go test ./internal/domain",
			Command:              "go",
			ExitCode:             0,
			Passed:               true,
			OutputSHA256:         strings.Repeat("d", 64),
			WorkspaceFingerprint: fpV1,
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

		// 1. Valid PASS bound to workspace fingerprint v1 satisfies completion.
		if _, _, err := st.RecordTestResultEvidence(ctx, "test_result:go test ./internal/domain", store.TestResultPayload{
			TaskID:               taskA.ID,
			RunID:                "run_1",
			ActionID:             "act_test_1",
			Target:               "go test ./internal/domain",
			Command:              "go",
			Args:                 []string{"test", "./internal/domain"},
			ExitCode:             0,
			Passed:               true,
			OutputSHA256:         strings.Repeat("e", 64),
			WorkspaceFingerprint: fpV1,
		}); err != nil {
			t.Fatalf("record valid test result: %v", err)
		}
		chkOK, err := rt.evaluateExecutionCompletion(ctx, taskA)
		if err != nil || !chkOK.Satisfied {
			t.Fatalf("expected valid tightly bound test_result evidence to satisfy rule, got %+v err=%v", chkOK, err)
		}

		// 2. PASS -> workspace file modified without re-running tests MUST invalidate completion.
		if err := os.WriteFile(p, []byte("v2-broken\n"), 0o640); err != nil {
			t.Fatalf("mutate src.txt: %v", err)
		}
		chkStale, err := rt.evaluateExecutionCompletion(ctx, taskA)
		if err != nil || chkStale.Satisfied || !strings.Contains(chkStale.Summary, "workspace/input files changed") {
			t.Fatalf("expected workspace change after PASS to block completion, got %+v err=%v", chkStale, err)
		}

		// 3. PASS -> change -> FAIL must persist the failed attempt AND block completion (never fall back to earlier PASS!).
		fpV2, err := store.ComputeWorkspaceFingerprint(wsDir, nil)
		if err != nil {
			t.Fatalf("compute workspace fingerprint v2: %v", err)
		}
		failArt, failEv, err := st.RecordTestResultEvidence(ctx, "test_result:go test ./internal/domain", store.TestResultPayload{
			TaskID:               taskA.ID,
			RunID:                "run_1",
			ActionID:             "act_test_2",
			Target:               "go test ./internal/domain",
			Command:              "go",
			Args:                 []string{"test", "./internal/domain"},
			ExitCode:             1,
			Passed:               false,
			OutputSHA256:         strings.Repeat("f", 64),
			WorkspaceFingerprint: fpV2,
		})
		if err != nil {
			t.Fatalf("expected failed test_result attempt to be persisted, got err=%v", err)
		}
		if failArt.Verified || failEv.EvidenceKind != store.EvidenceKindTestResultFailed {
			t.Fatalf("expected unverified failed test_result artifact & ledger entry, got art=%+v ev=%+v", failArt, failEv)
		}
		// Even if the file is reverted back to v1, the latest recorded test attempt is FAIL and must still block completion!
		if err := os.WriteFile(p, []byte("v1\n"), 0o640); err != nil {
			t.Fatalf("revert src.txt: %v", err)
		}
		chkFailLatest, err := rt.evaluateExecutionCompletion(ctx, taskA)
		if err != nil || chkFailLatest.Satisfied || !strings.Contains(chkFailLatest.Summary, "latest test_result attempt failed") {
			t.Fatalf("expected latest FAIL attempt to block completion even if earlier PASS existed, got %+v err=%v", chkFailLatest, err)
		}

		// 4. Subsequent fresh PASS after fix with current fingerprint satisfies completion again.
		if _, _, err := st.RecordTestResultEvidence(ctx, "test_result:go test ./internal/domain", store.TestResultPayload{
			TaskID:               taskA.ID,
			RunID:                "run_1",
			ActionID:             "act_test_3",
			Target:               "go test ./internal/domain",
			Command:              "go",
			Args:                 []string{"test", "./internal/domain"},
			ExitCode:             0,
			Passed:               true,
			OutputSHA256:         strings.Repeat("1", 64),
			WorkspaceFingerprint: fpV1,
		}); err != nil {
			t.Fatalf("record fresh passing test result: %v", err)
		}
		chkFixed, err := rt.evaluateExecutionCompletion(ctx, taskA)
		if err != nil || !chkFixed.Satisfied {
			t.Fatalf("expected fresh PASS after FAIL to satisfy completion, got %+v err=%v", chkFixed, err)
		}
	})
}

func TestExecCmdTestResultPassMutateFailEndToEnd(t *testing.T) {
	// Real end-to-end Runtime + exec_cmd regression:
	// Turn 1: exec_cmd runs `sh check.sh` (PASS on data.txt=GOOD).
	// Turn 2: file_write mutates data.txt=BAD.
	// Turn 3: model tries to complete -> blocked because workspace fingerprint changed after PASS.
	// Turn 4: exec_cmd runs `sh check.sh` -> exits 1 -> FAIL attempt persisted by exec_cmd.
	// Turn 5: file_write reverts data.txt=GOOD without re-running tests.
	// Turn 6: model tries to complete -> STILL blocked because latest recorded attempt is FAIL!
	// Turn 7: exec_cmd runs `sh check.sh` -> exits 0 -> fresh PASS bound to current fingerprint.
	// Turn 8: model returns final text -> Runtime completes cleanly.
	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch turn.Add(1) {
		case 1:
			writeToolCallJSON(w, "call_pass_1", "exec_cmd", `{"command":"sh","args":["check.sh"],"criterion":"test_result:sh check.sh"}`)
		case 2:
			writeToolCallJSON(w, "call_mutate", "file_write", `{"path":"data.txt","content":"BAD\n"}`)
		case 3:
			writeFinalJSON(w, "Attempting early completion after mutating data.txt without re-running tests.")
		case 4:
			writeToolCallJSON(w, "call_fail_2", "exec_cmd", `{"command":"sh","args":["check.sh"],"criterion":"test_result:sh check.sh"}`)
		case 5:
			writeToolCallJSON(w, "call_revert", "file_write", `{"path":"data.txt","content":"GOOD\n"}`)
		case 6:
			writeFinalJSON(w, "Attempting completion after reverting data.txt without re-running tests after FAIL.")
		case 7:
			writeToolCallJSON(w, "call_pass_3", "exec_cmd", `{"command":"sh","args":["check.sh"],"criterion":"test_result:sh check.sh"}`)
		default:
			writeFinalJSON(w, "All tests passed on current workspace state.")
		}
	}))
	defer srv.Close()

	rt, st, wsDir := setupTestRuntime(t, srv.URL)
	rt.tools.ConfigureReview(review.ModeFullAccess, nil, nil)

	if err := os.WriteFile(filepath.Join(wsDir, "check.sh"), []byte("grep -q '^GOOD$' data.txt\n"), 0o640); err != nil {
		t.Fatalf("seed check.sh: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "data.txt"), []byte("GOOD\n"), 0o640); err != nil {
		t.Fatalf("seed data.txt: %v", err)
	}
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}

	task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
		SessionID:          "exec-e2e-test-result",
		Mode:               domain.TaskModeExecution,
		Goal:               "Run check.sh and ensure it passes on final workspace state",
		AcceptanceCriteria: "test_result:sh check.sh",
		Budget:             domain.TaskBudget{MaxSteps: 12, MaxToolCalls: 12, MaxTokens: 50000, MaxCostUSD: 1},
	})
	if err != nil {
		t.Fatalf("submit goal: %v", err)
	}

	final := waitForTaskTerminal(t, st, task.ID, 10*time.Second)
	if final.Status != domain.TaskCompleted {
		t.Fatalf("expected task completed after fresh passing exec_cmd, got status=%s reason=%q", final.Status, final.ErrorReason)
	}

	// Verify all 3 real exec_cmd attempts were persisted chronologically: PASS -> FAIL -> PASS.
	evs, err := st.ListCompletionEvidence(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("list completion evidence: %v", err)
	}
	if len(evs) != 3 {
		t.Fatalf("expected 3 chronological test_result attempts (PASS, FAIL, PASS), got %d: %+v", len(evs), evs)
	}
	if evs[0].EvidenceKind != store.EvidenceKindTestResult ||
		evs[1].EvidenceKind != store.EvidenceKindTestResultFailed ||
		evs[2].EvidenceKind != store.EvidenceKindTestResult {
		t.Fatalf("expected attempt sequence [test_result, test_result_failed, test_result], got [%s, %s, %s]",
			evs[0].EvidenceKind, evs[1].EvidenceKind, evs[2].EvidenceKind)
	}

	// Verify both verification-gate blocks actually happened (turn 3 stale fingerprint, turn 6 latest attempt failed).
	steps, err := st.ListSteps(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("list steps: %v", err)
	}
	sawStaleBlock := false
	sawFailedLatestBlock := false
	for _, s := range steps {
		if s.Kind == "verify" && s.Status == "failed" {
			if strings.Contains(s.Summary, "workspace/input files changed") {
				sawStaleBlock = true
			}
			if strings.Contains(s.Summary, "latest test_result attempt failed") {
				sawFailedLatestBlock = true
			}
		}
	}
	if !sawStaleBlock {
		t.Fatalf("expected failed verify step blocking completion after workspace mutation; steps=%+v", steps)
	}
	if !sawFailedLatestBlock {
		t.Fatalf("expected failed verify step blocking completion after real exec_cmd FAIL even after revert; steps=%+v", steps)
	}
}

func TestExecCmdTestResultNarrowingMidRunMutationAndFinalizeFailureBlocksOldPass(t *testing.T) {
	ctx := context.Background()

	t.Run("model_input_paths_narrowing_rejected_and_g_txt_change_invalidates", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeFinalJSON(w, "ok")
		}))
		defer srv.Close()

		rt, st, wsDir := setupTestRuntime(t, srv.URL)
		rt.tools.ConfigureReview(review.ModeFullAccess, nil, nil)

		if err := os.WriteFile(filepath.Join(wsDir, "other.txt"), []byte("unchanged\n"), 0o640); err != nil {
			t.Fatalf("seed other.txt: %v", err)
		}
		gPath := filepath.Join(wsDir, "g.txt")
		if err := os.WriteFile(gPath, []byte("PASS\n"), 0o640); err != nil {
			t.Fatalf("seed g.txt: %v", err)
		}

		task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "rt-narrowing",
			Mode:               domain.TaskModeExecution,
			Goal:               "Check g.txt contains PASS",
			AcceptanceCriteria: "test_result:grep -q PASS g.txt",
		})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		run, _, err := st.StartRun(ctx, task.ID, task.Revision)
		if err != nil {
			t.Fatalf("start run: %v", err)
		}
		tc := tools.ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}

		// 1. Model attempts to narrow fingerprint to other.txt -> MUST be rejected.
		if _, _, err := rt.tools.Run(ctx, tc, "act-narrow-attempt", "exec_cmd", `{"command":"grep","args":["-q","PASS","g.txt"],"criterion":"test_result:grep -q PASS g.txt","input_paths":["other.txt"]}`); err == nil || !strings.Contains(err.Error(), "input_paths is not permitted") {
			t.Fatalf("expected input_paths narrowing rejection, got err=%v", err)
		}

		// 2. Legitimate exec_cmd run binds full workspace fingerprint -> satisfies completion.
		if _, _, err := rt.tools.Run(ctx, tc, "act-full-pass", "exec_cmd", `{"command":"grep","args":["-q","PASS","g.txt"],"criterion":"test_result:grep -q PASS g.txt"}`); err != nil {
			t.Fatalf("expected full-workspace pass, got err=%v", err)
		}
		chkPass, err := rt.evaluateExecutionCompletion(ctx, task)
		if err != nil || !chkPass.Satisfied {
			t.Fatalf("expected completion satisfied after valid full-workspace pass, got %+v err=%v", chkPass, err)
		}

		// 3. Mutate g.txt (leaving other.txt untouched) -> MUST invalidate completion.
		if err := os.WriteFile(gPath, []byte("BROKEN\n"), 0o640); err != nil {
			t.Fatalf("mutate g.txt: %v", err)
		}
		chkMutated, err := rt.evaluateExecutionCompletion(ctx, task)
		if err != nil || chkMutated.Satisfied || !strings.Contains(chkMutated.Summary, "workspace/input files changed") {
			t.Fatalf("expected g.txt mutation to invalidate completion, got %+v err=%v", chkMutated, err)
		}

		// 4. Defense-in-depth: even a directly persisted narrowed InputPaths payload must be rejected by runtime gate.
		otherFP, err := store.ComputeWorkspaceFingerprint(wsDir, []string{"other.txt"})
		if err != nil {
			t.Fatalf("compute narrowed fp: %v", err)
		}
		if _, _, err := st.RecordTestResultEvidence(ctx, "test_result:grep -q PASS g.txt", store.TestResultPayload{
			TaskID:               task.ID,
			RunID:                run.ID,
			Target:               "grep -q PASS g.txt",
			Command:              "grep",
			Args:                 []string{"-q", "PASS", "g.txt"},
			ExitCode:             0,
			Passed:               true,
			OutputSHA256:         strings.Repeat("a", 64),
			WorkspaceFingerprint: otherFP,
			InputPaths:           []string{"other.txt"},
		}); err != nil {
			t.Fatalf("record narrowed payload: %v", err)
		}
		chkForgedNarrow, err := rt.evaluateExecutionCompletion(ctx, task)
		if err != nil || chkForgedNarrow.Satisfied || !strings.Contains(chkForgedNarrow.Summary, "narrowed input_paths are not allowed") {
			t.Fatalf("expected runtime gate to reject narrowed input_paths payload, got %+v err=%v", chkForgedNarrow, err)
		}
	})

	t.Run("command_modifying_workspace_during_run_fails_and_supersedes_prior_pass", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeFinalJSON(w, "ok")
		}))
		defer srv.Close()

		rt, st, wsDir := setupTestRuntime(t, srv.URL)
		rt.tools.ConfigureReview(review.ModeFullAccess, nil, nil)

		scriptPath := filepath.Join(wsDir, "run_test.sh")
		if err := os.WriteFile(scriptPath, []byte("true\n"), 0o640); err != nil {
			t.Fatalf("seed run_test.sh: %v", err)
		}

		task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "rt-midrun-mutate",
			Mode:               domain.TaskModeExecution,
			Goal:               "Run non-mutating test script",
			AcceptanceCriteria: "test_result:sh run_test.sh",
		})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		run, _, err := st.StartRun(ctx, task.ID, task.Revision)
		if err != nil {
			t.Fatalf("start run: %v", err)
		}
		tc := tools.ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}

		// 1. First read-only run passes cleanly.
		if _, _, err := rt.tools.Run(ctx, tc, "act-ro-pass", "exec_cmd", `{"command":"sh","args":["run_test.sh"],"criterion":"test_result:sh run_test.sh"}`); err != nil {
			t.Fatalf("read-only run failed: %v", err)
		}
		chk1, err := rt.evaluateExecutionCompletion(ctx, task)
		if err != nil || !chk1.Satisfied {
			t.Fatalf("expected satisfied after read-only pass, got %+v err=%v", chk1, err)
		}

		// 2. Replace script with one that mutates workspace during execution and exits 0.
		if err := os.WriteFile(scriptPath, []byte("echo dirty > side_effect.txt\n"), 0o640); err != nil {
			t.Fatalf("update run_test.sh: %v", err)
		}
		if _, _, err := rt.tools.Run(ctx, tc, "act-mutating-run", "exec_cmd", `{"command":"sh","args":["run_test.sh"],"criterion":"test_result:sh run_test.sh"}`); err == nil || !strings.Contains(err.Error(), "workspace modified during test_result execution") {
			t.Fatalf("expected mid-run workspace mutation rejection, got err=%v", err)
		}

		// 3. Even if workspace is restored to original script without side_effect.txt, latest attempt is FAIL -> blocked!
		_ = os.Remove(filepath.Join(wsDir, "side_effect.txt"))
		if err := os.WriteFile(scriptPath, []byte("true\n"), 0o640); err != nil {
			t.Fatalf("restore run_test.sh: %v", err)
		}
		chk2, err := rt.evaluateExecutionCompletion(ctx, task)
		if err != nil || chk2.Satisfied || !strings.Contains(chk2.Summary, "latest test_result attempt failed") {
			t.Fatalf("expected mid-run mutation failure to supersede prior PASS, got %+v err=%v", chk2, err)
		}
	})

	t.Run("finalization_failure_after_prior_pass_blocks_old_pass", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeFinalJSON(w, "ok")
		}))
		defer srv.Close()

		rt, st, _ := setupTestRuntime(t, srv.URL)
		rt.tools.ConfigureReview(review.ModeFullAccess, nil, nil)

		task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "rt-finalize-fail",
			Mode:               domain.TaskModeExecution,
			Goal:               "Ensure finalization failure blocks old PASS",
			AcceptanceCriteria: "test_result:sh -c true",
		})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		run, _, err := st.StartRun(ctx, task.ID, task.Revision)
		if err != nil {
			t.Fatalf("start run: %v", err)
		}
		tc := tools.ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}

		// 1. Initial PASS succeeds and satisfies completion.
		if _, _, err := rt.tools.Run(ctx, tc, "act-pass-initial", "exec_cmd", `{"command":"sh","args":["-c","true"],"criterion":"test_result:sh -c true"}`); err != nil {
			t.Fatalf("initial pass failed: %v", err)
		}
		chk1, err := rt.evaluateExecutionCompletion(ctx, task)
		if err != nil || !chk1.Satisfied {
			t.Fatalf("expected satisfied after initial pass, got %+v err=%v", chk1, err)
		}

		// 2. Inject SQLite failure on UPDATE completion_evidence (finalization write failure).
		if _, err := st.DB().Exec(`CREATE TRIGGER fail_rt_finalize BEFORE UPDATE ON completion_evidence BEGIN SELECT RAISE(ABORT, 'simulated db finalize failure'); END;`); err != nil {
			t.Fatalf("install finalize trigger: %v", err)
		}
		_, resFail, err := rt.tools.Run(ctx, tc, "act-finalize-blocked", "exec_cmd", `{"command":"sh","args":["-c","true"],"criterion":"test_result:sh -c true"}`)
		if err == nil || !strings.Contains(err.Error(), "simulated db finalize failure") {
			t.Fatalf("expected propagated finalization failure, got err=%v res=%+v", err, resFail)
		}

		// 3. Old PASS MUST NOT be accepted because durable pre-execution pending marker is now latest!
		chkBlocked, err := rt.evaluateExecutionCompletion(ctx, task)
		if err != nil || chkBlocked.Satisfied || !strings.Contains(chkBlocked.Summary, "incomplete/pending") {
			t.Fatalf("expected pending latest attempt after finalization failure to block old PASS, got %+v err=%v", chkBlocked, err)
		}

		// 4. After DB recovers, a fresh passing run supersedes the pending attempt and allows completion.
		if _, err := st.DB().Exec(`DROP TRIGGER fail_rt_finalize`); err != nil {
			t.Fatalf("drop trigger: %v", err)
		}
		if _, _, err := rt.tools.Run(ctx, tc, "act-pass-recovery", "exec_cmd", `{"command":"sh","args":["-c","true"],"criterion":"test_result:sh -c true"}`); err != nil {
			t.Fatalf("recovery pass failed: %v", err)
		}
		chkRecovered, err := rt.evaluateExecutionCompletion(ctx, task)
		if err != nil || !chkRecovered.Satisfied {
			t.Fatalf("expected satisfied after fresh passing run, got %+v err=%v", chkRecovered, err)
		}
		evs, err := st.ListCompletionEvidence(ctx, task.ID)
		if err != nil || len(evs) != 3 ||
			evs[0].EvidenceKind != store.EvidenceKindTestResult ||
			evs[1].EvidenceKind != store.EvidenceKindTestResultPending ||
			evs[2].EvidenceKind != store.EvidenceKindTestResult {
			t.Fatalf("expected 3 chronological attempts [PASS, PENDING, PASS], got %+v err=%v", evs, err)
		}
	})
}
