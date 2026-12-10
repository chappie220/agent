package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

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

func TestReconcileOnStartupPreservesPausedAndCancelled(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	// 1. Running task without pending tool invocation -> should recover to queued.
	runTask, _, err := st.CreateTask(ctx, CreateTaskInput{SessionID: "s1", Goal: "Running task"})
	if err != nil {
		t.Fatalf("create runTask: %v", err)
	}
	run1, _, err := st.StartRun(ctx, runTask.ID, runTask.Revision)
	if err != nil {
		t.Fatalf("start run1: %v", err)
	}

	// 2. Paused task -> must stay paused and never be re-queued.
	pausedTask, _, err := st.CreateTask(ctx, CreateTaskInput{SessionID: "s1", Goal: "Paused task"})
	if err != nil {
		t.Fatalf("create pausedTask: %v", err)
	}
	if _, err := st.ApplyUserControl(ctx, pausedTask.ID, "pause", ""); err != nil {
		t.Fatalf("pause task: %v", err)
	}

	// 3. Cancelled task -> must stay cancelled and never be re-queued.
	cancelledTask, _, err := st.CreateTask(ctx, CreateTaskInput{SessionID: "s1", Goal: "Cancelled task"})
	if err != nil {
		t.Fatalf("create cancelledTask: %v", err)
	}
	if _, err := st.ApplyUserControl(ctx, cancelledTask.ID, "cancel", ""); err != nil {
		t.Fatalf("cancel task: %v", err)
	}

	// 4. Task caught in 'cancelling' -> must finalize to cancelled, never re-queued.
	cancellingTask, _, err := st.CreateTask(ctx, CreateTaskInput{SessionID: "s1", Goal: "Cancelling task"})
	if err != nil {
		t.Fatalf("create cancellingTask: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE tasks SET status = 'cancelling' WHERE id = ?`, cancellingTask.ID); err != nil {
		t.Fatalf("set cancelling: %v", err)
	}

	// 5. Running task with an in-flight intent tool invocation -> must enter reconcile_pending.
	recTask, _, err := st.CreateTask(ctx, CreateTaskInput{SessionID: "s1", Goal: "Interrupted tool task"})
	if err != nil {
		t.Fatalf("create recTask: %v", err)
	}
	recRun, _, err := st.StartRun(ctx, recTask.ID, recTask.Revision)
	if err != nil {
		t.Fatalf("start recRun: %v", err)
	}
	if _, _, err := st.RecordInvocationIntent(ctx, domain.ToolInvocation{
		ActionID: "act-interrupted-1",
		TaskID:   recTask.ID,
		RunID:    recRun.ID,
		ToolName: "http_fetch",
		ArgsJSON: `{"url":"https://example.com"}`,
	}); err != nil {
		t.Fatalf("record intent: %v", err)
	}

	resumedIDs, reconcileIDs, err := st.ReconcileOnStartup(ctx)
	if err != nil {
		t.Fatalf("reconcile on startup: %v", err)
	}

	contains := func(list []string, id string) bool {
		for _, v := range list {
			if v == id {
				return true
			}
		}
		return false
	}

	if !contains(resumedIDs, runTask.ID) {
		t.Fatalf("expected %s in resumedIDs, got %v", runTask.ID, resumedIDs)
	}
	if contains(resumedIDs, pausedTask.ID) || contains(resumedIDs, cancelledTask.ID) || contains(resumedIDs, cancellingTask.ID) || contains(resumedIDs, recTask.ID) {
		t.Fatalf("unexpected task re-queued in resumedIDs: %v", resumedIDs)
	}
	if !contains(reconcileIDs, recTask.ID) {
		t.Fatalf("expected %s in reconcileIDs, got %v", recTask.ID, reconcileIDs)
	}

	// Verify DB states after reconciliation.
	gotPaused, _ := st.GetTask(ctx, pausedTask.ID)
	if gotPaused.Status != domain.TaskPaused {
		t.Fatalf("expected paused task to remain paused, got %s", gotPaused.Status)
	}
	gotCancelled, _ := st.GetTask(ctx, cancelledTask.ID)
	if gotCancelled.Status != domain.TaskCancelled {
		t.Fatalf("expected cancelled task to remain cancelled, got %s", gotCancelled.Status)
	}
	gotCancelling, _ := st.GetTask(ctx, cancellingTask.ID)
	if gotCancelling.Status != domain.TaskCancelled {
		t.Fatalf("expected cancelling task to finalize as cancelled, got %s", gotCancelling.Status)
	}
	gotRec, _ := st.GetTask(ctx, recTask.ID)
	if gotRec.Status != domain.TaskReconcilePending {
		t.Fatalf("expected interrupted tool task to be reconcile_pending, got %s", gotRec.Status)
	}

	// Verify orphaned run status.
	runs, err := st.ListRuns(ctx, runTask.ID)
	if err != nil || len(runs) != 1 || runs[0].ID != run1.ID || runs[0].Status != domain.RunOrphaned {
		t.Fatalf("expected orphaned run1, got %+v err=%v", runs, err)
	}

	// Verify StartRun and steer reject halted/terminal tasks with ErrInvalidTransition.
	if _, _, err := st.StartRun(ctx, pausedTask.ID, gotPaused.Revision); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition starting paused task, got %v", err)
	}
	if _, err := st.ApplyUserControl(ctx, cancelledTask.ID, "steer", "try again"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition steering cancelled task, got %v", err)
	}
}

func TestScheduleStoreTriggerIdempotency(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	slot0 := time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)
	slot1 := time.Date(2026, 6, 1, 10, 10, 0, 0, time.UTC)

	sc, err := st.CreateSchedule(ctx, CreateScheduleInput{
		SessionID:     "sched-sess",
		Title:         "Heartbeat",
		CronExpr:      "*/5 * * * *",
		Goal:          "Check status",
		Enabled:       true,
		CatchupPolicy: domain.CatchupRunOnce,
		NextRunAt:     &slot0,
	})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}

	updated, task1, created1, err := st.TriggerScheduleRun(ctx, sc.ID, slot0, slot0, slot1, false)
	if err != nil || !created1 || task1.ID == "" {
		t.Fatalf("first trigger failed: created=%v task=%+v err=%v", created1, task1, err)
	}
	if updated.LastTaskID != task1.ID || updated.NextRunAt == nil || !updated.NextRunAt.Equal(slot1) {
		t.Fatalf("unexpected updated schedule metadata: %+v", updated)
	}

	// Duplicate trigger for same slot must be a no-op.
	_, _, created2, err := st.TriggerScheduleRun(ctx, sc.ID, slot0, slot0, slot1, false)
	if err != nil || created2 {
		t.Fatalf("expected duplicate trigger to be skipped, got created=%v err=%v", created2, err)
	}

	// Even if next_run_at were rewound to slot0 (e.g. stale replay), task idempotency key prevents duplicate task.
	if _, _, err := st.AdvanceScheduleNextRun(ctx, sc.ID, &slot1, slot0, false, ""); err != nil {
		t.Fatalf("rewind next_run_at: %v", err)
	}
	_, existingTask, created3, err := st.TriggerScheduleRun(ctx, sc.ID, slot0, slot0, slot1, false)
	if err != nil || created3 || existingTask.ID != task1.ID {
		t.Fatalf("expected idempotent replay to reuse task %s without creating new task, got created=%v id=%s err=%v", task1.ID, created3, existingTask.ID, err)
	}

	tasks, err := st.ListTasks(ctx, "sched-sess")
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected exactly 1 task in sched-sess, got %d err=%v", len(tasks), err)
	}
}
