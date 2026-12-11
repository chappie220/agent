package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/local/new-agent/internal/review"
	"github.com/local/new-agent/internal/store"
)

func TestExecCmdResourceBoundsTimeoutAndMinimalEnv(t *testing.T) {
	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	tr, err := NewRunner(st, wsDir, 1)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	tr.ConfigureReview(review.ModeFullAccess, nil, nil)
	ctx := context.Background()

	task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "exec-bounds",
		Goal:      "Exercise exec_cmd bounds",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	run, _, err := st.StartRun(ctx, task.ID, task.Revision)
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	tc := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}

	t.Run("minimal_env_blocks_api_and_proxy_secrets", func(t *testing.T) {
		t.Setenv("NEW_AGENT_API_KEY", "sk-leak-agent-secret")
		t.Setenv("OPENAI_API_KEY", "sk-leak-openai-secret")
		t.Setenv("NEW_AGENT_REVIEW_API_KEY", "sk-leak-review-secret")
		t.Setenv("NEW_AGENT_TELEGRAM_BOT_TOKEN", "12345:LEAK_TG_SECRET")
		t.Setenv("NEW_AGENT_AUTH_SECRET", "auth-leak-secret")
		t.Setenv("NEW_AGENT_PAIRING_CODE", "pair-leak-secret")
		t.Setenv("HTTPS_PROXY", "http://user:proxy-secret@proxy.internal:3128")
		t.Setenv("HTTP_PROXY", "http://user:proxy-secret@proxy.internal:3128")

		_, res, err := tr.Run(ctx, tc, "act-env-check", "exec_cmd", `{"command":"sh","args":["-c","env"]}`)
		if err != nil {
			t.Fatalf("exec_cmd env failed: %v", err)
		}
		for _, secret := range []string{
			"sk-leak-agent-secret",
			"sk-leak-openai-secret",
			"sk-leak-review-secret",
			"LEAK_TG_SECRET",
			"auth-leak-secret",
			"pair-leak-secret",
			"proxy-secret",
			"HTTPS_PROXY=",
			"HTTP_PROXY=",
			"OPENAI_API_KEY=",
			"NEW_AGENT_API_KEY=",
		} {
			if strings.Contains(res.Output, secret) {
				t.Fatalf("child env leaked secret %q in output:\n%s", secret, res.Output)
			}
		}
		if !strings.Contains(res.Output, "PATH=") {
			t.Fatalf("expected PATH in minimal env, got:\n%s", res.Output)
		}
	})

	t.Run("high_output_drains_caps_and_terminates_process_group", func(t *testing.T) {
		tr.SetExecLimitsForTest(5*time.Second, 2048, 8192)
		start := time.Now()
		inv, res, err := tr.Run(ctx, tc, "act-high-output", "exec_cmd", `{"command":"sh","args":["-c","yes A"]}`)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("output-limit process was not terminated promptly (elapsed=%s)", elapsed)
		}
		if err == nil {
			t.Fatalf("expected output limit error, got nil (output len=%d)", len(res.Output))
		}
		if !strings.Contains(err.Error(), "output limit exceeded") {
			t.Fatalf("expected output limit error message, got: %v", err)
		}
		if len(res.Output) > 2048+128 {
			t.Fatalf("expected capped tool output, got %d bytes", len(res.Output))
		}
		if len(inv.Error) > maxToolErrorBytes+64 {
			t.Fatalf("expected capped DB error string, got %d bytes", len(inv.Error))
		}
		if len(res.ArtifactIDs) > 0 {
			art, aerr := st.GetArtifact(ctx, res.ArtifactIDs[0])
			if aerr != nil {
				t.Fatalf("get command_log artifact: %v", aerr)
			}
			if art.SizeBytes > 2048+128 {
				t.Fatalf("expected capped command_log artifact size, got %d bytes", art.SizeBytes)
			}
		}
	})

	t.Run("timeout_kills_process_group_promptly", func(t *testing.T) {
		tr.SetExecLimitsForTest(200*time.Millisecond, 4096, 16384)
		start := time.Now()
		_, _, err := tr.Run(ctx, tc, "act-timeout", "exec_cmd", `{"command":"sh","args":["-c","sleep 30 & wait"]}`)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatalf("expected timeout error")
		}
		if !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected timed out error, got: %v", err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("process group did not terminate promptly on timeout (elapsed=%s)", elapsed)
		}
	})

	t.Run("test_result_evidence_requires_and_binds_exact_server_rule", func(t *testing.T) {
		tr.SetExecLimitsForTest(5*time.Second, 64*1024, 256*1024)
		if err := os.WriteFile(filepath.Join(wsDir, "app.txt"), []byte("v1\n"), 0o640); err != nil {
			t.Fatalf("seed app.txt: %v", err)
		}
		task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "exec-test-evidence",
			Goal:               "Run the exact requested test",
			AcceptanceCriteria: "test_result:sh -c true",
		})
		if err != nil {
			t.Fatalf("create test evidence task: %v", err)
		}
		run, _, err := st.StartRun(ctx, task.ID, task.Revision)
		if err != nil {
			t.Fatalf("start test evidence run: %v", err)
		}
		tc := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}
		_, res, err := tr.Run(ctx, tc, "act-test-evidence-pass", "exec_cmd", `{"command":"sh","args":["-c","true"],"criterion":"test_result:sh -c true"}`)
		if err != nil {
			t.Fatalf("expected exact successful test command to record evidence: %v", err)
		}
		if !res.Verified {
			t.Fatalf("expected ToolResult.Verified=true for passing bound test_result")
		}
		evidence, err := st.ListCompletionEvidence(ctx, task.ID)
		if err != nil || len(evidence) != 1 || evidence[0].EvidenceKind != store.EvidenceKindTestResult {
			t.Fatalf("expected one test_result evidence row, got %+v err=%v", evidence, err)
		}
		artifact, err := st.GetArtifact(ctx, evidence[0].ArtifactID)
		if err != nil || artifact.Kind != "test_result" || !artifact.Verified {
			t.Fatalf("expected verified test_result artifact, got %+v err=%v", artifact, err)
		}
		rawPayload, err := os.ReadFile(artifact.Path)
		if err != nil {
			t.Fatalf("read test_result artifact: %v", err)
		}
		var payload store.TestResultPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			t.Fatalf("unmarshal test_result payload: %v", err)
		}
		if len(payload.WorkspaceFingerprint) != 64 || !payload.Passed || payload.ExitCode != 0 || payload.ActionID != "act-test-evidence-pass" {
			t.Fatalf("unexpected passing test_result payload: %+v", payload)
		}
		curFP, err := store.ComputeWorkspaceFingerprint(wsDir, nil)
		if err != nil || curFP != payload.WorkspaceFingerprint {
			t.Fatalf("expected routine test_result command not to self-invalidate fingerprint (recorded=%q current=%q err=%v)", payload.WorkspaceFingerprint, curFP, err)
		}

		blockedTask, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "exec-test-evidence-mismatch",
			Goal:               "Reject a command different from the acceptance target",
			AcceptanceCriteria: "test_result:sh -c true",
		})
		if err != nil {
			t.Fatalf("create mismatch task: %v", err)
		}
		blockedRun, _, err := st.StartRun(ctx, blockedTask.ID, blockedTask.Revision)
		if err != nil {
			t.Fatalf("start mismatch run: %v", err)
		}
		marker := filepath.Join(wsDir, "must-not-run.txt")
		blockedTC := ToolContext{SessionID: blockedTask.SessionID, TaskID: blockedTask.ID, RunID: blockedRun.ID}
		_, _, err = tr.Run(ctx, blockedTC, "act-test-evidence-mismatch", "exec_cmd", `{"command":"sh","args":["-c","touch must-not-run.txt"],"criterion":"test_result:sh -c true"}`)
		if err == nil {
			t.Fatal("expected mismatched test command to be rejected")
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("mismatched test command executed: stat err=%v", statErr)
		}
	})

	t.Run("test_result_retry_without_criterion_supersedes_previous_pass", func(t *testing.T) {
		tr.SetExecLimitsForTest(5*time.Second, 64*1024, 256*1024)
		runnerDir := t.TempDir()
		runnerScript := filepath.Join(runnerDir, "runner.sh")
		stateFile := filepath.Join(runnerDir, "already-passed")
		script := "#!/bin/sh\nif [ -e '" + stateFile + "' ]; then exit 1; fi\n: > '" + stateFile + "'\nexit 0\n"
		if err := os.WriteFile(runnerScript, []byte(script), 0o700); err != nil {
			t.Fatalf("write external runner: %v", err)
		}
		criterion := "test_result:sh " + runnerScript
		task, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "exec-test-retry-no-criterion", Goal: "Record every attempt of the exact test command", AcceptanceCriteria: criterion})
		if err != nil {
			t.Fatalf("create retry evidence task: %v", err)
		}
		run, _, err := st.StartRun(ctx, task.ID, task.Revision)
		if err != nil {
			t.Fatalf("start retry evidence run: %v", err)
		}
		tc := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}
		makeArgs := func(includeCriterion bool) string {
			payload := map[string]any{"command": "sh", "args": []string{runnerScript}}
			if includeCriterion {
				payload["criterion"] = criterion
			}
			raw, _ := json.Marshal(payload)
			return string(raw)
		}
		if _, _, err := tr.Run(ctx, tc, "act-retry-pass", "exec_cmd", makeArgs(true)); err != nil {
			t.Fatalf("first successful test run: %v", err)
		}
		if _, _, err := tr.Run(ctx, tc, "act-retry-fail-no-criterion", "exec_cmd", makeArgs(false)); err == nil {
			t.Fatal("expected repeated test command to fail without criterion")
		}
		evidence, err := st.ListCompletionEvidence(ctx, task.ID)
		if err != nil || len(evidence) != 2 {
			t.Fatalf("expected both attempts persisted, got %+v err=%v", evidence, err)
		}
		if evidence[0].EvidenceKind != store.EvidenceKindTestResult || evidence[1].EvidenceKind != store.EvidenceKindTestResultFailed {
			t.Fatalf("latest omitted-criterion failure did not supersede PASS: %+v", evidence)
		}
		for i, ev := range evidence {
			art, err := st.GetArtifact(ctx, ev.ArtifactID)
			if err != nil {
				t.Fatalf("get attempt %d artifact: %v", i, err)
			}
			raw, err := os.ReadFile(art.Path)
			if err != nil {
				t.Fatalf("read attempt %d: %v", i, err)
			}
			var payload store.TestResultPayload
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("decode attempt %d: %v", i, err)
			}
			if payload.Command != "sh" || strings.Join(append([]string{payload.Command}, payload.Args...), " ") != strings.TrimPrefix(criterion, "test_result:") {
				t.Fatalf("attempt %d lost exact command binding: %+v", i, payload)
			}
			if i == 0 && !payload.Passed {
				t.Fatalf("first attempt should pass: %+v", payload)
			}
			if i == 1 && payload.Passed {
				t.Fatalf("latest failed attempt must not be stored as pass: %+v", payload)
			}
		}
	})

	t.Run("test_result_persists_failed_exit_timeout_output_limit_and_start_error", func(t *testing.T) {
		readLatestPayload := func(t *testing.T, taskID string) (store.TestResultPayload, string) {
			t.Helper()
			evs, err := st.ListCompletionEvidence(ctx, taskID)
			if err != nil || len(evs) == 0 {
				t.Fatalf("expected persisted failed test_result evidence for task %s, got %+v err=%v", taskID, evs, err)
			}
			last := evs[len(evs)-1]
			if last.EvidenceKind != store.EvidenceKindTestResultFailed {
				t.Fatalf("expected evidence_kind=%s, got %+v", store.EvidenceKindTestResultFailed, last)
			}
			art, err := st.GetArtifact(ctx, last.ArtifactID)
			if err != nil {
				t.Fatalf("get failed test_result artifact: %v", err)
			}
			if art.Verified || art.Kind != "test_result" {
				t.Fatalf("expected unverified test_result artifact, got %+v", art)
			}
			raw, err := os.ReadFile(art.Path)
			if err != nil {
				t.Fatalf("read failed test_result artifact: %v", err)
			}
			var p store.TestResultPayload
			if err := json.Unmarshal(raw, &p); err != nil {
				t.Fatalf("unmarshal failed test_result payload: %v", err)
			}
			return p, last.EvidenceKind
		}

		// 1. Nonzero exit code.
		tr.SetExecLimitsForTest(5*time.Second, 64*1024, 256*1024)
		exitTask, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "exec-fail-exit",
			Goal:               "Run failing exit test",
			AcceptanceCriteria: "test_result:sh -c false",
		})
		if err != nil {
			t.Fatalf("create exitTask: %v", err)
		}
		exitRun, _, err := st.StartRun(ctx, exitTask.ID, exitTask.Revision)
		if err != nil {
			t.Fatalf("start exitRun: %v", err)
		}
		_, _, err = tr.Run(ctx, ToolContext{SessionID: exitTask.SessionID, TaskID: exitTask.ID, RunID: exitRun.ID}, "act-fail-exit", "exec_cmd", `{"command":"sh","args":["-c","false"],"criterion":"test_result:sh -c false"}`)
		if err == nil {
			t.Fatal("expected nonzero exit error")
		}
		pExit, _ := readLatestPayload(t, exitTask.ID)
		if pExit.Passed || pExit.ExitCode == 0 || pExit.WorkspaceFingerprint == "" {
			t.Fatalf("expected persisted failed exit payload with nonzero exit_code and fingerprint, got %+v", pExit)
		}

		// 2. Timeout failure.
		tr.SetExecLimitsForTest(150*time.Millisecond, 4096, 16384)
		toTask, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "exec-fail-timeout",
			Goal:               "Run timed-out test",
			AcceptanceCriteria: "test_result:sleep 5",
		})
		if err != nil {
			t.Fatalf("create toTask: %v", err)
		}
		toRun, _, err := st.StartRun(ctx, toTask.ID, toTask.Revision)
		if err != nil {
			t.Fatalf("start toRun: %v", err)
		}
		_, _, err = tr.Run(ctx, ToolContext{SessionID: toTask.SessionID, TaskID: toTask.ID, RunID: toRun.ID}, "act-fail-timeout", "exec_cmd", `{"command":"sleep","args":["5"],"criterion":"test_result:sleep 5"}`)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected timeout error, got %v", err)
		}
		pTimeout, _ := readLatestPayload(t, toTask.ID)
		if pTimeout.Passed || pTimeout.ExitCode != -1 || !strings.Contains(pTimeout.FailureReason, "timed out") {
			t.Fatalf("expected persisted timeout failure payload, got %+v", pTimeout)
		}

		// 3. Output-limit failure.
		tr.SetExecLimitsForTest(5*time.Second, 1024, 4096)
		olTask, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "exec-fail-overlimit",
			Goal:               "Run over-limit output test",
			AcceptanceCriteria: "test_result:yes A",
		})
		if err != nil {
			t.Fatalf("create olTask: %v", err)
		}
		olRun, _, err := st.StartRun(ctx, olTask.ID, olTask.Revision)
		if err != nil {
			t.Fatalf("start olRun: %v", err)
		}
		_, _, err = tr.Run(ctx, ToolContext{SessionID: olTask.SessionID, TaskID: olTask.ID, RunID: olRun.ID}, "act-fail-overlimit", "exec_cmd", `{"command":"yes","args":["A"],"criterion":"test_result:yes A"}`)
		if err == nil || !strings.Contains(err.Error(), "output limit exceeded") {
			t.Fatalf("expected output limit error, got %v", err)
		}
		pOver, _ := readLatestPayload(t, olTask.ID)
		if pOver.Passed || pOver.ExitCode != -1 || !strings.Contains(pOver.FailureReason, "output limit exceeded") {
			t.Fatalf("expected persisted output-limit failure payload, got %+v", pOver)
		}

		// 4. Command start failure.
		tr.SetExecLimitsForTest(5*time.Second, 64*1024, 256*1024)
		startTask, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "exec-fail-start",
			Goal:               "Run missing binary test",
			AcceptanceCriteria: "test_result:nonexistent-test-bin-xyz-9999",
		})
		if err != nil {
			t.Fatalf("create startTask: %v", err)
		}
		startRun, _, err := st.StartRun(ctx, startTask.ID, startTask.Revision)
		if err != nil {
			t.Fatalf("start startRun: %v", err)
		}
		_, _, err = tr.Run(ctx, ToolContext{SessionID: startTask.SessionID, TaskID: startTask.ID, RunID: startRun.ID}, "act-fail-start", "exec_cmd", `{"command":"nonexistent-test-bin-xyz-9999","criterion":"test_result:nonexistent-test-bin-xyz-9999"}`)
		if err == nil || !strings.Contains(err.Error(), "command start failed") {
			t.Fatalf("expected command start failed error, got %v", err)
		}
		pStart, _ := readLatestPayload(t, startTask.ID)
		if pStart.Passed || pStart.ExitCode != -1 || !strings.Contains(pStart.FailureReason, "command start failed") {
			t.Fatalf("expected persisted start-failure payload, got %+v", pStart)
		}
		// Verify each failed attempt produced strictly one completion_evidence row (in-place finalization).
		for _, tid := range []string{exitTask.ID, toTask.ID, olTask.ID, startTask.ID} {
			evs, err := st.ListCompletionEvidence(ctx, tid)
			if err != nil || len(evs) != 1 {
				t.Fatalf("expected exactly 1 finalized evidence row for task %s, got %d err=%v", tid, len(evs), err)
			}
		}
	})

	t.Run("test_result_rejects_model_supplied_input_paths_narrowing", func(t *testing.T) {
		tr.SetExecLimitsForTest(5*time.Second, 64*1024, 256*1024)
		if err := os.WriteFile(filepath.Join(wsDir, "other.txt"), []byte("unrelated\n"), 0o640); err != nil {
			t.Fatalf("seed other.txt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "g.txt"), []byte("PASS\n"), 0o640); err != nil {
			t.Fatalf("seed g.txt: %v", err)
		}
		task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "exec-reject-narrowing",
			Goal:               "Verify g.txt contains PASS",
			AcceptanceCriteria: "test_result:grep -q PASS g.txt",
		})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		run, _, err := st.StartRun(ctx, task.ID, task.Revision)
		if err != nil {
			t.Fatalf("start run: %v", err)
		}
		tcNarrow := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}
		_, res, err := tr.Run(ctx, tcNarrow, "act-narrow-reject", "exec_cmd", `{"command":"grep","args":["-q","PASS","g.txt"],"criterion":"test_result:grep -q PASS g.txt","input_paths":["other.txt"]}`)
		if err == nil || !strings.Contains(err.Error(), "input_paths is not permitted") {
			t.Fatalf("expected model-supplied input_paths to be rejected, got err=%v res=%+v", err, res)
		}
		if res.Verified {
			t.Fatalf("rejected narrowing call must not return Verified=true")
		}
		evs, err := st.ListCompletionEvidence(ctx, task.ID)
		if err != nil || len(evs) != 0 {
			t.Fatalf("expected 0 evidence rows when input_paths rejected before execution, got %+v err=%v", evs, err)
		}
	})

	t.Run("test_result_rejects_command_that_modifies_workspace_during_run", func(t *testing.T) {
		tr.SetExecLimitsForTest(5*time.Second, 64*1024, 256*1024)
		if err := os.WriteFile(filepath.Join(wsDir, "touched.txt"), []byte("initial\n"), 0o640); err != nil {
			t.Fatalf("seed touched.txt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "mutator.sh"), []byte("echo mutated >> touched.txt\n"), 0o640); err != nil {
			t.Fatalf("seed mutator.sh: %v", err)
		}
		task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "exec-midrun-mutate",
			Goal:               "Reject test command that modifies workspace while running",
			AcceptanceCriteria: "test_result:sh mutator.sh",
		})
		if err != nil {
			t.Fatalf("create mutator task: %v", err)
		}
		run, _, err := st.StartRun(ctx, task.ID, task.Revision)
		if err != nil {
			t.Fatalf("start mutator run: %v", err)
		}
		tcMut := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}
		_, res, err := tr.Run(ctx, tcMut, "act-mutator-1", "exec_cmd", `{"command":"sh","args":["mutator.sh"],"criterion":"test_result:sh mutator.sh"}`)
		if err == nil || !strings.Contains(err.Error(), "workspace modified during test_result execution") {
			t.Fatalf("expected mid-run workspace modification error, got err=%v res=%+v", err, res)
		}
		if res.Verified {
			t.Fatalf("mid-run workspace mutation must not return Verified=true")
		}
		evs, err := st.ListCompletionEvidence(ctx, task.ID)
		if err != nil || len(evs) != 1 || evs[0].EvidenceKind != store.EvidenceKindTestResultFailed {
			t.Fatalf("expected single finalized test_result_failed row, got %+v err=%v", evs, err)
		}
	})

	t.Run("test_result_finalization_failure_propagates_and_leaves_pending_marker", func(t *testing.T) {
		tr.SetExecLimitsForTest(5*time.Second, 64*1024, 256*1024)
		task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
			SessionID:          "exec-finalize-fail",
			Goal:               "Propagate finalization failure and supersede prior PASS",
			AcceptanceCriteria: "test_result:sh -c true",
		})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		run, _, err := st.StartRun(ctx, task.ID, task.Revision)
		if err != nil {
			t.Fatalf("start run: %v", err)
		}
		tcFin := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}

		// First attempt passes cleanly.
		if _, _, err := tr.Run(ctx, tcFin, "act-fin-pass-1", "exec_cmd", `{"command":"sh","args":["-c","true"],"criterion":"test_result:sh -c true"}`); err != nil {
			t.Fatalf("first passing run failed: %v", err)
		}

		// Simulate SQLite finalization persistence failure on UPDATE completion_evidence.
		if _, err := st.DB().Exec(`CREATE TRIGGER fail_finalize_ev BEFORE UPDATE ON completion_evidence BEGIN SELECT RAISE(ABORT, 'simulated finalize write failure'); END;`); err != nil {
			t.Fatalf("install trigger: %v", err)
		}
		t.Cleanup(func() {
			_, _ = st.DB().Exec(`DROP TRIGGER IF EXISTS fail_finalize_ev`)
		})

		_, res2, err := tr.Run(ctx, tcFin, "act-fin-fail-2", "exec_cmd", `{"command":"sh","args":["-c","true"],"criterion":"test_result:sh -c true"}`)
		if err == nil || !strings.Contains(err.Error(), "simulated finalize write failure") {
			t.Fatalf("expected propagated finalization error, got err=%v res=%+v", err, res2)
		}
		if res2.Verified {
			t.Fatalf("finalization failure must not return Verified=true")
		}
		evs, err := st.ListCompletionEvidence(ctx, task.ID)
		if err != nil || len(evs) != 2 {
			t.Fatalf("expected 2 evidence rows [PASS, PENDING], got %+v err=%v", evs, err)
		}
		if evs[0].EvidenceKind != store.EvidenceKindTestResult || evs[1].EvidenceKind != store.EvidenceKindTestResultPending {
			t.Fatalf("expected [test_result, test_result_pending], got [%s, %s]", evs[0].EvidenceKind, evs[1].EvidenceKind)
		}
		_, _ = st.DB().Exec(`DROP TRIGGER IF EXISTS fail_finalize_ev`)
	})
}
