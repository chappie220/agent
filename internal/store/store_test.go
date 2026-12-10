package store

import (
	"context"
	"database/sql"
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
func TestListMessagesByTaskReturnsNewestInChronologicalOrder(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	task, _, err := st.CreateTask(ctx, CreateTaskInput{
		SessionID: "msg-sess",
		Goal:      "Verify bounded task message ordering",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	const oldCount = 105
	for i := 0; i < oldCount; i++ {
		content := "old-message"
		if i == 0 {
			content = "oldest-marker"
		}
		msg, err := st.AppendMessage(ctx, task.SessionID, task.ID, "user", content, "", "", "")
		if err != nil {
			t.Fatalf("append old message %d: %v", i, err)
		}
		ts := baseTime.Add(time.Duration(i) * time.Second).UTC().Format(time.RFC3339Nano)
		if _, err := st.DB().ExecContext(ctx, `UPDATE messages SET created_at = ? WHERE id = ?`, ts, msg.ID); err != nil {
			t.Fatalf("update old message %d created_at: %v", i, err)
		}
	}

	toolCallsJSON := `[{"id":"call_recent_1","name":"verify_file","arguments":"{}"}]`
	assistantMsg, err := st.AppendMessage(ctx, task.SessionID, task.ID, "assistant", "", toolCallsJSON, "", "")
	if err != nil {
		t.Fatalf("append assistant tool-call message: %v", err)
	}
	assistantTS := baseTime.Add(oldCount * time.Second).UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().ExecContext(ctx, `UPDATE messages SET created_at = ? WHERE id = ?`, assistantTS, assistantMsg.ID); err != nil {
		t.Fatalf("update assistant message created_at: %v", err)
	}

	toolMsg, err := st.AppendMessage(ctx, task.SessionID, task.ID, "tool", "verified-output", "", "call_recent_1", "verify_file")
	if err != nil {
		t.Fatalf("append tool result message: %v", err)
	}
	toolTS := baseTime.Add((oldCount + 1) * time.Second).UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().ExecContext(ctx, `UPDATE messages SET created_at = ? WHERE id = ?`, toolTS, toolMsg.ID); err != nil {
		t.Fatalf("update tool message created_at: %v", err)
	}

	got, err := st.ListMessagesByTask(ctx, task.ID, 100)
	if err != nil {
		t.Fatalf("list messages by task: %v", err)
	}
	if len(got) != 100 {
		t.Fatalf("expected exactly 100 messages, got %d", len(got))
	}

	for i, m := range got {
		if m.Content == "oldest-marker" {
			t.Fatalf("expected oldest-marker to be excluded, found at index %d", i)
		}
		if i > 0 && m.CreatedAt.Before(got[i-1].CreatedAt) {
			t.Fatalf("expected nondecreasing timestamps at index %d: %s < %s", i, m.CreatedAt, got[i-1].CreatedAt)
		}
	}

	prev := got[len(got)-2]
	last := got[len(got)-1]
	if prev.ID != assistantMsg.ID || prev.Role != "assistant" || prev.ToolCallsJSON != toolCallsJSON {
		t.Fatalf("expected second-to-last message to be recent assistant tool call %s, got %+v", assistantMsg.ID, prev)
	}
	if last.ID != toolMsg.ID || last.Role != "tool" || last.ToolCallID != "call_recent_1" || last.ToolName != "verify_file" {
		t.Fatalf("expected last message to be matching tool result %s, got %+v", toolMsg.ID, last)
	}
}

func TestTaskModeMigrationAndDefaultCompatibility(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy.db")
	artDir := filepath.Join(dir, "artifacts")

	// Simulate an existing pre-v6 database (migrations 1..5 applied, no tasks.mode column).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy sqlite: %v", err)
	}
	if _, err := rawDB.Exec(`
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TEXT NOT NULL
		);
	`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, m := range migrations {
		if m.version >= 6 {
			continue
		}
		if _, err := rawDB.Exec(m.sql); err != nil {
			_ = rawDB.Close()
			t.Fatalf("exec legacy migration %d: %v", m.version, err)
		}
		if _, err := rawDB.Exec(`INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, datetime('now'))`, m.version, m.name); err != nil {
			_ = rawDB.Close()
			t.Fatalf("record legacy migration %d: %v", m.version, err)
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := rawDB.Exec(`INSERT INTO sessions(id, title, created_at, updated_at) VALUES ('default', 'Main', ?, ?)`, now, now); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert legacy session: %v", err)
	}
	if _, err := rawDB.Exec(`
		INSERT INTO tasks(
			id, session_id, parent_task_id, title, goal, constraints, acceptance_criteria,
			next_step, status, revision, active_run_id, error_reason,
			budget_json, usage_json, wakeup_json, idempotency_key, created_at, updated_at
		) VALUES (
			'task_legacy_1', 'default', '', 'Legacy Task', 'Do legacy work', '', '',
			'', 'queued', 1, '', '',
			'{"max_steps":8,"max_tool_calls":16,"max_tokens":10000,"max_cost_usd":1}',
			'{}', '', '', ?, ?
		)`, now, now); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert legacy task: %v", err)
	}
	_ = rawDB.Close()

	// Reopening via store.Open applies additive migration v6 cleanly.
	st, err := Open(dbPath, artDir)
	if err != nil {
		t.Fatalf("open upgraded store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	legacyTask, err := st.GetTask(ctx, "task_legacy_1")
	if err != nil {
		t.Fatalf("get legacy task: %v", err)
	}
	if legacyTask.Mode != domain.TaskModeExecution {
		t.Fatalf("expected legacy task mode to default to execution, got %q", legacyTask.Mode)
	}

	// Callers omitting mode default to execution; explicit conversation persists; invalid mode fails.
	defaultTask, _, err := st.CreateTask(ctx, CreateTaskInput{SessionID: "default", Goal: "Default mode goal"})
	if err != nil || defaultTask.Mode != domain.TaskModeExecution {
		t.Fatalf("expected default mode execution, got mode=%q err=%v", defaultTask.Mode, err)
	}
	convTask, _, err := st.CreateTask(ctx, CreateTaskInput{SessionID: "default", Mode: domain.TaskModeConversation, Goal: "Chat question"})
	if err != nil || convTask.Mode != domain.TaskModeConversation {
		t.Fatalf("expected conversation mode, got mode=%q err=%v", convTask.Mode, err)
	}
	if _, _, err := st.CreateTask(ctx, CreateTaskInput{SessionID: "default", Mode: domain.TaskMode("bogus"), Goal: "Bad mode"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid mode, got %v", err)
	}
}

func TestCompletionEvidenceLedgerValidation(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	task1, _, err := st.CreateTask(ctx, CreateTaskInput{
		SessionID:          "ev-sess",
		Goal:               "Deliver two files",
		AcceptanceCriteria: "- a.txt exists\n- b.txt exists\n- make it feel nice",
	})
	if err != nil {
		t.Fatalf("create task1: %v", err)
	}
	task2, _, err := st.CreateTask(ctx, CreateTaskInput{
		SessionID:          "ev-sess",
		Goal:               "Other task",
		AcceptanceCriteria: "other.txt exists",
	})
	if err != nil {
		t.Fatalf("create task2: %v", err)
	}

	verArt, err := st.SaveArtifactBytes(ctx, task1.ID, "run_1", "a.txt", "verification", "text/plain", []byte("alpha"), true)
	if err != nil {
		t.Fatalf("save verified artifact: %v", err)
	}
	unverArt, err := st.SaveArtifactBytes(ctx, task1.ID, "run_1", "raw.txt", "file", "text/plain", []byte("raw"), false)
	if err != nil {
		t.Fatalf("save unverified artifact: %v", err)
	}
	cmdLogArt, err := st.SaveArtifactBytes(ctx, task1.ID, "run_1", "exec.log", "command_log", "text/plain", []byte("ok"), true)
	if err != nil {
		t.Fatalf("save command_log artifact: %v", err)
	}
	otherTaskArt, err := st.SaveArtifactBytes(ctx, task2.ID, "run_2", "other.txt", "verification", "text/plain", []byte("other"), true)
	if err != nil {
		t.Fatalf("save task2 artifact: %v", err)
	}

	// Reject invalid bindings: unrelated criterion, mismatched fingerprint, unverified, command_log, cross-task, wrong hash/path.
	badCases := []struct {
		name string
		in   RecordCompletionEvidenceInput
	}{
		{
			name: "unrelated_criterion",
			in: RecordCompletionEvidenceInput{
				TaskID: task1.ID, RunID: "run_1", CriterionText: "c.txt exists",
				ArtifactID: verArt.ID, ArtifactPath: verArt.Path, ArtifactSHA256: verArt.SHA256,
			},
		},
		{
			name: "unknown_unstructured_criterion",
			in: RecordCompletionEvidenceInput{
				TaskID: task1.ID, RunID: "run_1", CriterionText: "make it feel nice",
				ArtifactID: verArt.ID, ArtifactPath: verArt.Path, ArtifactSHA256: verArt.SHA256,
			},
		},
		{
			name: "mismatched_fingerprint",
			in: RecordCompletionEvidenceInput{
				TaskID: task1.ID, RunID: "run_1", CriterionText: "a.txt exists", CriterionFingerprint: "deadbeef",
				ArtifactID: verArt.ID, ArtifactPath: verArt.Path, ArtifactSHA256: verArt.SHA256,
			},
		},
		{
			name: "unverified_artifact",
			in: RecordCompletionEvidenceInput{
				TaskID: task1.ID, RunID: "run_1", CriterionText: "a.txt exists",
				ArtifactID: unverArt.ID, ArtifactPath: unverArt.Path, ArtifactSHA256: unverArt.SHA256,
			},
		},
		{
			name: "command_log_artifact",
			in: RecordCompletionEvidenceInput{
				TaskID: task1.ID, RunID: "run_1", CriterionText: "a.txt exists",
				ArtifactID: cmdLogArt.ID, ArtifactPath: cmdLogArt.Path, ArtifactSHA256: cmdLogArt.SHA256,
			},
		},
		{
			name: "cross_task_artifact",
			in: RecordCompletionEvidenceInput{
				TaskID: task1.ID, RunID: "run_1", CriterionText: "a.txt exists",
				ArtifactID: otherTaskArt.ID, ArtifactPath: otherTaskArt.Path, ArtifactSHA256: otherTaskArt.SHA256,
			},
		},
		{
			name: "mismatched_sha256",
			in: RecordCompletionEvidenceInput{
				TaskID: task1.ID, RunID: "run_1", CriterionText: "a.txt exists",
				ArtifactID: verArt.ID, ArtifactPath: verArt.Path, ArtifactSHA256: "0000000000000000000000000000000000000000000000000000000000000000",
			},
		},
		{
			name: "mismatched_path",
			in: RecordCompletionEvidenceInput{
				TaskID: task1.ID, RunID: "run_1", CriterionText: "a.txt exists",
				ArtifactID: verArt.ID, ArtifactPath: "/wrong/path.txt", ArtifactSHA256: verArt.SHA256,
			},
		},
	}
	for _, tc := range badCases {
		if _, err := st.RecordCompletionEvidence(ctx, tc.in); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s: expected ErrInvalidInput, got %v", tc.name, err)
		}
	}

	// Valid exact binding persists and reads back cleanly.
	rec, err := st.RecordCompletionEvidence(ctx, RecordCompletionEvidenceInput{
		TaskID:         task1.ID,
		RunID:          "run_1",
		CriterionText:  "- a.txt exists",
		ArtifactID:     verArt.ID,
		ArtifactPath:   verArt.Path,
		ArtifactSHA256: verArt.SHA256,
		EvidenceKind:   "verify_file",
	})
	if err != nil {
		t.Fatalf("record valid evidence: %v", err)
	}
	if rec.CriterionText != "a.txt exists" || rec.CriterionFingerprint != domain.CriterionFingerprint("a.txt exists") || rec.ArtifactSHA256 != verArt.SHA256 {
		t.Fatalf("unexpected evidence record: %+v", rec)
	}
	list, err := st.ListCompletionEvidence(ctx, task1.ID)
	if err != nil || len(list) != 1 || list[0].ID != rec.ID {
		t.Fatalf("expected 1 evidence row, got %+v err=%v", list, err)
	}
}

func TestListConversationMessagesBySessionWindowAndToolPairBoundary(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	conv1, _, err := st.CreateTask(ctx, CreateTaskInput{
		SessionID: "telegram:1001",
		Mode:      domain.TaskModeConversation,
		Goal:      "First chat turn",
	})
	if err != nil {
		t.Fatalf("create conv1: %v", err)
	}
	execTask, _, err := st.CreateTask(ctx, CreateTaskInput{
		SessionID: "telegram:1001",
		Mode:      domain.TaskModeExecution,
		Goal:      "Execution task in same session",
	})
	if err != nil {
		t.Fatalf("create execTask: %v", err)
	}
	otherSessConv, _, err := st.CreateTask(ctx, CreateTaskInput{
		SessionID: "telegram:2002",
		Mode:      domain.TaskModeConversation,
		Goal:      "Other chat session",
	})
	if err != nil {
		t.Fatalf("create otherSessConv: %v", err)
	}
	conv2, _, err := st.CreateTask(ctx, CreateTaskInput{
		SessionID: "telegram:1001",
		Mode:      domain.TaskModeConversation,
		Goal:      "Follow-up chat turn",
	})
	if err != nil {
		t.Fatalf("create conv2: %v", err)
	}

	baseTime := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	seq := 0
	appendAt := func(sessID, taskID, role, content, toolCallsJSON, toolCallID, toolName string) domain.Message {
		t.Helper()
		m, aerr := st.AppendMessage(ctx, sessID, taskID, role, content, toolCallsJSON, toolCallID, toolName)
		if aerr != nil {
			t.Fatalf("append message: %v", aerr)
		}
		ts := baseTime.Add(time.Duration(seq) * time.Second).UTC().Format(time.RFC3339Nano)
		seq++
		if _, uerr := st.DB().ExecContext(ctx, `UPDATE messages SET created_at = ? WHERE id = ?`, ts, m.ID); uerr != nil {
			t.Fatalf("update message created_at: %v", uerr)
		}
		return m
	}

	// Older conversation messages in telegram:1001.
	appendAt("telegram:1001", conv1.ID, "user", "oldest-1", "", "", "")
	appendAt("telegram:1001", conv1.ID, "assistant", "oldest-2", "", "", "")
	// Execution-task and other-session messages interleaved in time (must be excluded).
	appendAt("telegram:1001", execTask.ID, "user", "exec-excluded-user", "", "", "")
	appendAt("telegram:1001", execTask.ID, "assistant", "exec-excluded-assistant", "", "", "")
	appendAt("telegram:2002", otherSessConv.ID, "user", "other-session-excluded", "", "", "")
	// Multi-tool-call turn in conv1.
	tcJSON := `[{"id":"call_a","name":"memory_search","arguments":"{}"},{"id":"call_b","name":"file_read","arguments":"{}"}]`
	asstTC := appendAt("telegram:1001", conv1.ID, "assistant", "", tcJSON, "", "")
	toolA := appendAt("telegram:1001", conv1.ID, "tool", "tool-a-out", "", "call_a", "memory_search")
	toolB := appendAt("telegram:1001", conv1.ID, "tool", "tool-b-out", "", "call_b", "file_read")
	ans1 := appendAt("telegram:1001", conv1.ID, "assistant", "turn1-answer", "", "", "")
	// Follow-up conversation task in the same session.
	followUp := appendAt("telegram:1001", conv2.ID, "user", "follow-up-question", "", "", "")

	// 1. Cutoff of 2 lands cleanly on non-tool boundary: returns newest 2 in chronological order (not oldest 2).
	got2, err := st.ListConversationMessagesBySession(ctx, "telegram:1001", 2)
	if err != nil {
		t.Fatalf("list conv limit 2: %v", err)
	}
	if len(got2) != 2 || got2[0].ID != ans1.ID || got2[1].ID != followUp.ID {
		t.Fatalf("expected newest 2 [turn1-answer, follow-up-question], got %+v", got2)
	}

	// 2. Cutoff of 3 splits mid-tool-pair ([toolB, ans1, followUp]): must prepend asstTC and toolA so pair stays complete.
	got3, err := st.ListConversationMessagesBySession(ctx, "telegram:1001", 3)
	if err != nil {
		t.Fatalf("list conv limit 3: %v", err)
	}
	wantIDs := []string{asstTC.ID, toolA.ID, toolB.ID, ans1.ID, followUp.ID}
	if len(got3) != len(wantIDs) {
		t.Fatalf("expected %d messages with preserved tool pair, got %d: %+v", len(wantIDs), len(got3), got3)
	}
	for i, wantID := range wantIDs {
		if got3[i].ID != wantID {
			t.Fatalf("got3[%d].ID = %s, want %s", i, got3[i].ID, wantID)
		}
		if i > 0 && got3[i].CreatedAt.Before(got3[i-1].CreatedAt) {
			t.Fatalf("expected chronological order at index %d", i)
		}
	}

	// 3. Full conversation list for telegram:1001 includes conv1+conv2 and excludes execution task & other session.
	gotAll, err := st.ListConversationMessagesBySession(ctx, "telegram:1001", 50)
	if err != nil {
		t.Fatalf("list conv limit 50: %v", err)
	}
	if len(gotAll) != 7 {
		t.Fatalf("expected 7 conversation messages in telegram:1001, got %d", len(gotAll))
	}
	for _, m := range gotAll {
		if m.TaskID == execTask.ID || m.SessionID != "telegram:1001" {
			t.Fatalf("unexpected excluded message returned: %+v", m)
		}
	}

	// 4. ListMessagesByTask also preserves the assistant tool-call / tool-result pair at its fetch cutoff.
	gotTask, err := st.ListMessagesByTask(ctx, conv1.ID, 2)
	if err != nil {
		t.Fatalf("list task messages limit 2: %v", err)
	}
	wantTaskIDs := []string{asstTC.ID, toolA.ID, toolB.ID, ans1.ID}
	if len(gotTask) != len(wantTaskIDs) {
		t.Fatalf("expected %d task messages with preserved tool pair, got %d: %+v", len(wantTaskIDs), len(gotTask), gotTask)
	}
	for i, wantID := range wantTaskIDs {
		if gotTask[i].ID != wantID {
			t.Fatalf("gotTask[%d].ID = %s, want %s", i, gotTask[i].ID, wantID)
		}
	}
}

