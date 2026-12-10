package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/local/new-agent/internal/domain"
)

func TestStoreLifecycleAndFencing(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	task, dup, err := st.CreateTask(ctx, CreateTaskInput{
		SessionID:          "sess-1",
		Goal:               "Write a summary file and verify it",
		AcceptanceCriteria: "file exists and non-empty",
		IdempotencyKey:     "req-1",
	})
	if err != nil || dup {
		t.Fatalf("create task failed: dup=%v err=%v", dup, err)
	}

	taskDup, dup2, err := st.CreateTask(ctx, CreateTaskInput{
		SessionID:      "sess-1",
		Goal:           "Write a summary file and verify it",
		IdempotencyKey: "req-1",
	})
	if err != nil || !dup2 || taskDup.ID != task.ID {
		t.Fatalf("expected idempotent task return, got dup=%v id=%s err=%v", dup2, taskDup.ID, err)
	}

	run1, startedTask, err := st.StartRun(ctx, task.ID, task.Revision)
	if err != nil {
		t.Fatalf("start run1: %v", err)
	}

	// Simulate user pausing task while run1 is executing.
	pausedTask, err := st.ApplyUserControl(ctx, task.ID, "pause", "")
	if err != nil || pausedTask.Status != domain.TaskPaused {
		t.Fatalf("pause task: status=%v err=%v", pausedTask.Status, err)
	}

	// Stale run1 trying to mark task completed must be rejected by revision fencing.
	_, err = st.UpdateTaskFromRun(ctx, task.ID, run1.ID, startedTask.Revision, domain.TaskCompleted, "done", "", domain.TaskUsage{}, nil)
	if err != ErrRevisionConflict {
		t.Fatalf("expected ErrRevisionConflict from stale run1, got %v", err)
	}

	// Artifact persistence + SHA-256 check.
	art, err := st.SaveArtifactBytes(ctx, task.ID, run1.ID, "out.txt", "file", "text/plain", []byte("hello world"), true)
	if err != nil {
		t.Fatalf("save artifact: %v", err)
	}
	if art.SizeBytes != 11 || len(art.SHA256) != 64 || !art.Verified {
		t.Fatalf("unexpected artifact metadata: %+v", art)
	}

	evs, err := st.ListEventsSince(ctx, 0, 50)
	if err != nil || len(evs) < 3 {
		t.Fatalf("expected >= 3 persisted events, got %d err=%v", len(evs), err)
	}
}
