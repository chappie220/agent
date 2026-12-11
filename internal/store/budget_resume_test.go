package store

import (
	"context"
	"math"
	"path/filepath"
	"testing"

	"github.com/local/new-agent/internal/domain"
)

func TestFailedChildResumeWaitsAndReservesOnlyUnspentBudget(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	root, _, err := st.CreateTask(ctx, CreateTaskInput{Goal: "Parent", Budget: domain.TaskBudget{
		MaxSteps: 10, MaxToolCalls: 12, MaxTokens: 1000, MaxCostUSD: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	rootRun, root, err := st.StartRun(ctx, root.ID, root.Revision)
	if err != nil {
		t.Fatal(err)
	}
	createChild := func(goal string, budget domain.TaskBudget) domain.Task {
		t.Helper()
		child, _, err := st.CreateSubtaskAtomic(ctx, CreateSubtaskAtomicInput{
			ParentTaskID: root.ID, Goal: goal, RequestedBudget: budget,
		})
		if err != nil {
			t.Fatal(err)
		}
		return child
	}
	initial := domain.TaskBudget{MaxSteps: 5, MaxToolCalls: 6, MaxTokens: 500, MaxCostUSD: 0.5}
	retry := createChild("Already consumed some budget", initial)
	run, retry, err := st.StartRun(ctx, retry.ID, retry.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RecordBudgetUsage(ctx, retry.ID, "partial-use", "model_usage", 1, 2, 100, 0.1); err != nil {
		t.Fatal(err)
	}
	// Leave the persisted usage snapshot behind the durable ledger entry.
	if _, err := st.UpdateTaskFromRun(ctx, retry.ID, run.ID, retry.Revision, domain.TaskFailed, "", "fixture failure", domain.TaskUsage{}, nil); err != nil {
		t.Fatal(err)
	}

	sibling := createChild("Temporarily holds all available budget", root.Budget)
	if _, parked, _, err := st.ParkTaskForSubtasks(ctx, root.ID, rootRun.ID, root.Revision, root.Usage, []string{retry.ID, sibling.ID}); err != nil || !parked {
		t.Fatalf("park parent=%v err=%v", parked, err)
	}
	waiting, err := st.ApplyUserControl(ctx, retry.ID, "resume", "")
	if err != nil || !isBudgetWaiter(waiting) {
		t.Fatalf("expected budget wait, got %+v err=%v", waiting, err)
	}
	if ids, err := st.DispatchBudgetWaiters(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("dispatched before budget release: %v err=%v", ids, err)
	}
	if _, err := st.ApplyUserControl(ctx, sibling.ID, "cancel", ""); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.DispatchBudgetWaiters(ctx); err != nil || len(ids) != 1 || ids[0] != retry.ID {
		t.Fatalf("dispatch after release: %v err=%v", ids, err)
	}
	queued, err := st.ApplyUserControl(ctx, retry.ID, "resume", "")
	if err != nil || queued.Status != domain.TaskQueued || queued.Budget != initial {
		t.Fatalf("repeated resume=%+v err=%v", queued, err)
	}
	ledger, err := st.GetTaskBudgetLedger(ctx, retry.ID)
	if err != nil || ledger.UsedSteps != 1 || ledger.UsedToolCalls != 2 || ledger.UsedTokens != 100 ||
		math.Abs(ledger.UsedCostUSD-0.1) > costEpsilon ||
		ledger.ReservedSteps != 4 || ledger.ReservedToolCalls != 4 || ledger.ReservedTokens != 400 ||
		math.Abs(ledger.ReservedCostUSD-0.4) > costEpsilon {
		t.Fatalf("unexpected ledger after repeated resume: %+v err=%v", ledger, err)
	}
}
