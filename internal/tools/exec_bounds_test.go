package tools

import (
	"context"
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
		_, _, err = tr.Run(ctx, tc, "act-test-evidence-pass", "exec_cmd", `{"command":"sh","args":["-c","true"],"criterion":"test_result:sh -c true"}`)
		if err != nil {
			t.Fatalf("expected exact successful test command to record evidence: %v", err)
		}
		evidence, err := st.ListCompletionEvidence(ctx, task.ID)
		if err != nil || len(evidence) != 1 || evidence[0].EvidenceKind != "test_result" {
			t.Fatalf("expected one test_result evidence row, got %+v err=%v", evidence, err)
		}
		artifact, err := st.GetArtifact(ctx, evidence[0].ArtifactID)
		if err != nil || artifact.Kind != "test_result" || !artifact.Verified {
			t.Fatalf("expected verified test_result artifact, got %+v err=%v", artifact, err)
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
}
