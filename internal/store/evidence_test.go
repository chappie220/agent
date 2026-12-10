package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestComputeWorkspaceFingerprintAndMonotonicEvidenceOrder(t *testing.T) {
	t.Run("determinism_mutation_and_input_paths_scoping", func(t *testing.T) {
		ws := t.TempDir()
		// Empty workspace must hash deterministically to a 64-hex SHA-256 digest.
		empty1, err := ComputeWorkspaceFingerprint(ws, nil)
		if err != nil || len(empty1) != 64 {
			t.Fatalf("expected 64-hex empty workspace fingerprint, got %q err=%v", empty1, err)
		}
		empty2, err := ComputeWorkspaceFingerprint(ws, nil)
		if err != nil || empty1 != empty2 {
			t.Fatalf("empty workspace fingerprint not deterministic: %q vs %q err=%v", empty1, empty2, err)
		}

		if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("alpha\n"), 0o640); err != nil {
			t.Fatalf("write a.txt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(ws, "b.txt"), []byte("beta\n"), 0o640); err != nil {
			t.Fatalf("write b.txt: %v", err)
		}

		full1, err := ComputeWorkspaceFingerprint(ws, nil)
		if err != nil || full1 == empty1 {
			t.Fatalf("expected full workspace fingerprint to change when files added, got %q err=%v", full1, err)
		}
		scopedA1, err := ComputeWorkspaceFingerprint(ws, []string{"a.txt"})
		if err != nil {
			t.Fatalf("scoped fingerprint a.txt: %v", err)
		}

		// Mutate b.txt: full workspace fingerprint MUST change, scoped a.txt fingerprint MUST remain stable.
		if err := os.WriteFile(filepath.Join(ws, "b.txt"), []byte("beta-v2\n"), 0o640); err != nil {
			t.Fatalf("mutate b.txt: %v", err)
		}
		full2, err := ComputeWorkspaceFingerprint(ws, nil)
		if err != nil || full2 == full1 {
			t.Fatalf("expected full workspace fingerprint to invalidate on b.txt edit")
		}
		scopedA2, err := ComputeWorkspaceFingerprint(ws, []string{"a.txt"})
		if err != nil || scopedA2 != scopedA1 {
			t.Fatalf("expected scoped a.txt fingerprint unchanged by b.txt edit: %q vs %q err=%v", scopedA1, scopedA2, err)
		}

		// Missing declared input path must change fingerprint when created.
		missing1, err := ComputeWorkspaceFingerprint(ws, []string{"missing.txt"})
		if err != nil {
			t.Fatalf("missing declared input fingerprint: %v", err)
		}
		if err := os.WriteFile(filepath.Join(ws, "missing.txt"), []byte("now-present\n"), 0o640); err != nil {
			t.Fatalf("create missing.txt: %v", err)
		}
		missing2, err := ComputeWorkspaceFingerprint(ws, []string{"missing.txt"})
		if err != nil || missing2 == missing1 {
			t.Fatalf("expected creating declared missing input to change fingerprint")
		}
	})

	t.Run("escaping_symlinks_fail_closed", func(t *testing.T) {
		outer := t.TempDir()
		secret := filepath.Join(outer, "outside.txt")
		if err := os.WriteFile(secret, []byte("secret\n"), 0o600); err != nil {
			t.Fatalf("write outside file: %v", err)
		}
		ws := filepath.Join(outer, "ws")
		if err := os.MkdirAll(ws, 0o750); err != nil {
			t.Fatalf("mkdir ws: %v", err)
		}
		if err := os.Symlink(secret, filepath.Join(ws, "escape.txt")); err != nil {
			t.Fatalf("symlink escape.txt: %v", err)
		}
		if _, err := ComputeWorkspaceFingerprint(ws, nil); err == nil {
			t.Fatal("expected full-workspace fingerprint to reject escaping symlink")
		}
		if _, err := ComputeWorkspaceFingerprint(ws, []string{"escape.txt"}); err == nil {
			t.Fatal("expected scoped input_paths fingerprint to reject escaping symlink")
		}
		if _, err := ComputeWorkspaceFingerprint(ws, []string{"../outside.txt"}); err == nil {
			t.Fatal("expected traversal input_paths entry to be rejected")
		}
	})

	t.Run("list_completion_evidence_preserves_monotonic_insertion_order", func(t *testing.T) {
		dir := t.TempDir()
		st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()
		ctx := context.Background()

		task, _, err := st.CreateTask(ctx, CreateTaskInput{
			SessionID:          "ev-order",
			Goal:               "Verify monotonic attempt order",
			AcceptanceCriteria: "test_result:sh -c true",
		})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		fp := strings.Repeat("a", 64)
		for i, passed := range []bool{true, false, true, false} {
			exitCode := 0
			if !passed {
				exitCode = 1
			}
			if _, _, err := st.RecordTestResultEvidence(ctx, "test_result:sh -c true", TestResultPayload{
				TaskID:               task.ID,
				RunID:                "run_1",
				Target:               "sh -c true",
				Command:              "sh",
				Args:                 []string{"-c", "true"},
				ExitCode:             exitCode,
				Passed:               passed,
				OutputSHA256:         strings.Repeat("b", 64),
				WorkspaceFingerprint: fp,
			}); err != nil {
				t.Fatalf("record attempt %d: %v", i, err)
			}
		}
		evs, err := st.ListCompletionEvidence(ctx, task.ID)
		if err != nil || len(evs) != 4 {
			t.Fatalf("expected 4 evidence entries, got %+v err=%v", evs, err)
		}
		want := []string{
			EvidenceKindTestResult,
			EvidenceKindTestResultFailed,
			EvidenceKindTestResult,
			EvidenceKindTestResultFailed,
		}
		for i, w := range want {
			if evs[i].EvidenceKind != w {
				t.Fatalf("attempt %d: want %s, got %s", i, w, evs[i].EvidenceKind)
			}
		}
	})

	t.Run("begin_and_finalize_single_record_and_reject_double_finalize", func(t *testing.T) {
		dir := t.TempDir()
		st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()
		ctx := context.Background()

		task, _, err := st.CreateTask(ctx, CreateTaskInput{
			SessionID:          "ev-begin-finalize",
			Goal:               "Verify single-row begin/finalize lifecycle",
			AcceptanceCriteria: "test_result:sh -c true",
		})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		fp := strings.Repeat("c", 64)
		attempt, pendingArt, pendingEv, err := st.BeginTestResultAttempt(ctx, "test_result:sh -c true", TestResultPayload{
			TaskID:               task.ID,
			RunID:                "run_1",
			ActionID:             "act_1",
			Target:               "sh -c true",
			Command:              "sh",
			Args:                 []string{"-c", "true"},
			WorkspaceFingerprint: fp,
		})
		if err != nil {
			t.Fatalf("begin attempt: %v", err)
		}
		if pendingArt.Verified || pendingEv.EvidenceKind != EvidenceKindTestResultPending {
			t.Fatalf("expected unverified pending artifact/evidence, got art=%+v ev=%+v", pendingArt, pendingEv)
		}

		finArt, finEv, err := st.FinalizeTestResultAttempt(ctx, attempt, "test_result:sh -c true", TestResultPayload{
			TaskID:               task.ID,
			RunID:                "run_1",
			ActionID:             "act_1",
			Target:               "sh -c true",
			Command:              "sh",
			Args:                 []string{"-c", "true"},
			ExitCode:             0,
			Passed:               true,
			OutputSHA256:         strings.Repeat("d", 64),
			WorkspaceFingerprint: fp,
		})
		if err != nil {
			t.Fatalf("finalize attempt: %v", err)
		}
		if !finArt.Verified || finEv.ID != pendingEv.ID || finEv.EvidenceKind != EvidenceKindTestResult {
			t.Fatalf("expected same evidence row finalized as verified PASS, got art=%+v ev=%+v", finArt, finEv)
		}
		evs, err := st.ListCompletionEvidence(ctx, task.ID)
		if err != nil || len(evs) != 1 || evs[0].ID != pendingEv.ID || evs[0].EvidenceKind != EvidenceKindTestResult {
			t.Fatalf("expected single finalized completion_evidence row, got %+v err=%v", evs, err)
		}

		// Double finalization must fail closed with ErrInvalidTransition.
		if _, _, err := st.FinalizeTestResultAttempt(ctx, attempt, "test_result:sh -c true", TestResultPayload{
			TaskID:               task.ID,
			RunID:                "run_1",
			Target:               "sh -c true",
			Command:              "sh",
			ExitCode:             1,
			Passed:               false,
			WorkspaceFingerprint: fp,
		}); err == nil {
			t.Fatal("expected double finalization of attempt to fail")
		}
	})

	t.Run("oversized_file_and_tail_byte_mutation_never_silently_truncated", func(t *testing.T) {
		if maxFingerprintFileBytes != 64<<20 || maxFingerprintTotalBytes != 256<<20 {
			t.Fatalf("unexpected production fingerprint limits: file=%d total=%d", maxFingerprintFileBytes, maxFingerprintTotalBytes)
		}
		origFileMax := maxFingerprintFileBytes
		origTotalMax := maxFingerprintTotalBytes
		maxFingerprintFileBytes = 4096
		maxFingerprintTotalBytes = 6144
		t.Cleanup(func() {
			maxFingerprintFileBytes = origFileMax
			maxFingerprintTotalBytes = origTotalMax
		})

		ws := t.TempDir()
		// 1. File right at the cap: mutating the final tail byte MUST change the fingerprint.
		buf := make([]byte, 4096)
		for i := range buf {
			buf[i] = 'A'
		}
		target := filepath.Join(ws, "tail.bin")
		if err := os.WriteFile(target, buf, 0o640); err != nil {
			t.Fatalf("write tail.bin: %v", err)
		}
		fp1, err := ComputeWorkspaceFingerprint(ws, nil)
		if err != nil {
			t.Fatalf("fingerprint at exact cap failed: %v", err)
		}
		buf[len(buf)-1] = 'Z'
		if err := os.WriteFile(target, buf, 0o640); err != nil {
			t.Fatalf("mutate tail byte: %v", err)
		}
		fp2, err := ComputeWorkspaceFingerprint(ws, nil)
		if err != nil {
			t.Fatalf("fingerprint after tail mutation failed: %v", err)
		}
		if fp1 == fp2 {
			t.Fatal("mutating the final tail byte did not change workspace fingerprint")
		}

		// 2. File 1 byte over per-file cap MUST fail closed (never silently truncated).
		over := append(buf, 'X')
		if err := os.WriteFile(target, over, 0o640); err != nil {
			t.Fatalf("write oversized file: %v", err)
		}
		if _, err := ComputeWorkspaceFingerprint(ws, nil); err == nil || !strings.Contains(err.Error(), "exceeds maximum fingerprint file size") {
			t.Fatalf("expected oversized file rejection, got err=%v", err)
		}

		// 3. Total workspace bytes exceeding total budget MUST fail closed.
		_ = os.Remove(target)
		chunk := make([]byte, 3500)
		if err := os.WriteFile(filepath.Join(ws, "part1.bin"), chunk, 0o640); err != nil {
			t.Fatalf("write part1: %v", err)
		}
		if err := os.WriteFile(filepath.Join(ws, "part2.bin"), chunk, 0o640); err != nil {
			t.Fatalf("write part2: %v", err)
		}
		if _, err := ComputeWorkspaceFingerprint(ws, nil); err == nil || !strings.Contains(err.Error(), "exceeds maximum fingerprint budget") {
			t.Fatalf("expected total workspace budget rejection, got err=%v", err)
		}
	})
}
