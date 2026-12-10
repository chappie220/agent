package runtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

// TestSchedulerCatchupPoliciesAndRestartIdempotency verifies both 'skip' and 'run_once'
// catchup policies after simulated downtime, restart idempotency, and duplicate-trigger prevention.
func TestSchedulerCatchupPoliciesAndRestartIdempotency(t *testing.T) {
	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch turn.Add(1) {
		case 1:
			writeToolCallJSON(w, "cron_write_1", "file_write", `{"path":"cron_catchup.txt","content":"catchup ok\n"}`)
		case 2:
			writeToolCallJSON(w, "cron_verify_1", "verify_file", `{"path":"cron_catchup.txt","contains":"catchup ok"}`)
		default:
			writeFinalJSON(w, "Scheduled run complete.")
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	tr, err := tools.NewRunner(st, wsDir, 1)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	cfg := config.Config{
		AppName:         "new-agent-cron-test",
		DataDir:         dir,
		WorkspaceDir:    wsDir,
		MaxAgentTurns:   2,
		MaxHeavyTools:   1,
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  srv.URL,
		DefaultModel:    "fixture-model",
	}

	var clockMu sync.Mutex
	curTime := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curTime = ts
		clockMu.Unlock()
	}

	ctx := context.Background()
	rt1 := New(cfg, st, tr)
	rt1.SetClock(getNow)

	// Create two schedules every 5 minutes at 10:00 -> initial next_run_at = 10:05.
	schedSkip, err := rt1.CreateSchedule(ctx, CreateScheduleInput{
		SessionID:     "cron-skip",
		Title:         "Skip policy job",
		CronExpr:      "*/5 * * * *",
		Goal:          "Run skip policy check",
		CatchupPolicy: "skip",
	})
	if err != nil {
		t.Fatalf("create schedSkip: %v", err)
	}
	schedRunOnce, err := rt1.CreateSchedule(ctx, CreateScheduleInput{
		SessionID:     "cron-once",
		Title:         "RunOnce policy job",
		CronExpr:      "*/5 * * * *",
		Goal:          "Run catchup once check",
		CatchupPolicy: "run_once",
	})
	if err != nil {
		t.Fatalf("create schedRunOnce: %v", err)
	}
	wantInitialNext := time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)
	if schedSkip.NextRunAt == nil || !schedSkip.NextRunAt.Equal(wantInitialNext) {
		t.Fatalf("expected schedSkip next_run_at=%s, got %v", wantInitialNext, schedSkip.NextRunAt)
	}
	if schedRunOnce.NextRunAt == nil || !schedRunOnce.NextRunAt.Equal(wantInitialNext) {
		t.Fatalf("expected schedRunOnce next_run_at=%s, got %v", wantInitialNext, schedRunOnce.NextRunAt)
	}

	// Simulate 22 minutes of downtime (4 missed intervals: 10:05, 10:10, 10:15, 10:20).
	setNow(time.Date(2026, 6, 1, 10, 22, 0, 0, time.UTC))

	// Restart service as rt2.
	rt2 := New(cfg, st, tr)
	rt2.SetClock(getNow)
	if err := rt2.Start(ctx); err != nil {
		t.Fatalf("start rt2: %v", err)
	}

	wantAfterCatchup := time.Date(2026, 6, 1, 10, 25, 0, 0, time.UTC)

	// Skip policy must create 0 tasks and jump next_run_at to 10:25.
	skipTasks, err := st.ListTasks(ctx, "cron-skip")
	if err != nil || len(skipTasks) != 0 {
		t.Fatalf("expected 0 catchup tasks for skip policy, got %d err=%v", len(skipTasks), err)
	}
	gotSkip, _ := st.GetSchedule(ctx, schedSkip.ID)
	if gotSkip.NextRunAt == nil || !gotSkip.NextRunAt.Equal(wantAfterCatchup) {
		t.Fatalf("expected schedSkip next_run_at=%s, got %v", wantAfterCatchup, gotSkip.NextRunAt)
	}

	// RunOnce policy must create exactly 1 task (not 4), record last_task_id/last_run_at, and execute it.
	onceTasks, err := st.ListTasks(ctx, "cron-once")
	if err != nil || len(onceTasks) != 1 {
		t.Fatalf("expected exactly 1 catchup task for run_once policy, got %d err=%v", len(onceTasks), err)
	}
	finalOnce := waitForTaskTerminal(t, st, onceTasks[0].ID, 5*time.Second)
	if finalOnce.Status != domain.TaskCompleted {
		t.Fatalf("expected catchup task completed, got %s (err=%s)", finalOnce.Status, finalOnce.ErrorReason)
	}
	gotOnce, _ := st.GetSchedule(ctx, schedRunOnce.ID)
	if gotOnce.LastTaskID != onceTasks[0].ID || gotOnce.LastRunAt == nil || gotOnce.NextRunAt == nil || !gotOnce.NextRunAt.Equal(wantAfterCatchup) {
		t.Fatalf("unexpected schedRunOnce metadata after catchup: %+v", gotOnce)
	}

	rt2.Stop()

	// Immediate second restart at 10:22:30 must be strictly idempotent (0 new tasks).
	setNow(time.Date(2026, 6, 1, 10, 22, 30, 0, time.UTC))
	rt3 := New(cfg, st, tr)
	rt3.SetClock(getNow)
	triggeredOnRestart, err := rt3.ReconcileSchedules(ctx)
	if err != nil || len(triggeredOnRestart) != 0 {
		t.Fatalf("expected 0 tasks on immediate restart reconcile, got %v err=%v", triggeredOnRestart, err)
	}

	// Advance clock to 10:25:00 and run ProcessDueSchedules twice: first triggers once each, second is a no-op.
	dueAt := time.Date(2026, 6, 1, 10, 25, 0, 0, time.UTC)
	ids1, wait1, err := rt3.ProcessDueSchedules(ctx, dueAt)
	if err != nil || len(ids1) != 2 || wait1 != 5*time.Minute {
		t.Fatalf("expected 2 due tasks and 5m wait, got ids=%v wait=%v err=%v", ids1, wait1, err)
	}
	ids2, wait2, err := rt3.ProcessDueSchedules(ctx, dueAt)
	if err != nil || len(ids2) != 0 || wait2 != 5*time.Minute {
		t.Fatalf("expected 0 tasks on duplicate ProcessDueSchedules at same timestamp, got ids=%v wait=%v err=%v", ids2, wait2, err)
	}

	// Verify durable schedule.skipped and schedule.triggered events exist.
	events, err := st.ListEventsSince(ctx, 0, 200)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var sawSkipped, sawTriggered bool
	for _, ev := range events {
		if ev.Type == "schedule.skipped" {
			sawSkipped = true
		}
		if ev.Type == "schedule.triggered" {
			sawTriggered = true
		}
	}
	if !sawSkipped || !sawTriggered {
		t.Fatalf("expected both schedule.skipped (%v) and schedule.triggered (%v) events", sawSkipped, sawTriggered)
	}
}

// TestSchedulerBackgroundTimerWithoutClients verifies that an enabled schedule fires
// in the background via the non-busy-wait timer loop with zero HTTP/SSE clients connected,
// and stops firing once disabled.
func TestSchedulerBackgroundTimerWithoutClients(t *testing.T) {
	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch turn.Add(1) {
		case 1:
			writeToolCallJSON(w, "bg_write_1", "file_write", `{"path":"bg_timer.txt","content":"timer ok\n"}`)
		case 2:
			writeToolCallJSON(w, "bg_verify_1", "verify_file", `{"path":"bg_timer.txt","contains":"timer ok"}`)
		default:
			writeFinalJSON(w, "Background timer task finished.")
		}
	}))
	defer srv.Close()

	rt, st, _ := setupSingleSlotRuntime(t, srv.URL, 2)
	ctx := context.Background()
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("start runtime: %v", err)
	}

	sc, err := rt.CreateSchedule(ctx, CreateScheduleInput{
		SessionID:     "bg-cron",
		Title:         "One-second test schedule",
		CronExpr:      "@every 1s",
		Goal:          "Execute periodic background check",
		CatchupPolicy: "skip",
	})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var taskID string
	for time.Now().Before(deadline) {
		got, gerr := st.GetSchedule(ctx, sc.ID)
		if gerr == nil && got.LastTaskID != "" {
			taskID = got.LastTaskID
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if taskID == "" {
		t.Fatalf("timed out waiting for background schedule %s to trigger a task", sc.ID)
	}

	// Disable schedule immediately so no additional tasks fire.
	disabled := false
	updated, err := rt.UpdateSchedule(ctx, sc.ID, UpdateScheduleInput{Enabled: &disabled})
	if err != nil {
		t.Fatalf("disable schedule: %v", err)
	}
	if updated.Enabled || updated.NextRunAt != nil {
		t.Fatalf("expected disabled schedule with nil next_run_at, got %+v", updated)
	}

	finalTask := waitForTaskTerminal(t, st, taskID, 5*time.Second)
	if finalTask.Status != domain.TaskCompleted {
		t.Fatalf("expected scheduled task completed, got %s (err=%s)", finalTask.Status, finalTask.ErrorReason)
	}
}
