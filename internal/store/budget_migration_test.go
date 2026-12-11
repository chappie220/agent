package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/local/new-agent/internal/domain"
)

func TestUpgradeHistoricalTaskTreeBudget(t *testing.T) {
	for _, version := range []int{9, 10} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "agent.db")
			raw := seedDatabaseThroughVersion(t, dbPath, version)
			mustExec := func(query string, params ...any) {
				t.Helper()
				if _, err := raw.Exec(query, params...); err != nil {
					t.Fatal(err)
				}
			}
			mustExec("INSERT INTO sessions (id, title, created_at, updated_at) VALUES ('s', 's', '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z')")
			add := func(id, parent, status string, budget domain.TaskBudget, usage domain.TaskUsage) {
				t.Helper()
				budgetRaw, _ := json.Marshal(budget)
				usageRaw, _ := json.Marshal(usage)
				mustExec(`INSERT INTO tasks (id, session_id, parent_task_id, mode, title, goal, status, budget_json, usage_json, created_at, updated_at)
					VALUES (?, 's', ?, 'execution', ?, ?, ?, ?, ?, '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z')`,
					id, parent, id, id, status, string(budgetRaw), string(usageRaw))
			}
			add("root", "", "waiting", domain.TaskBudget{MaxSteps: 30, MaxToolCalls: 40, MaxTokens: 4000, MaxCostUSD: 4},
				domain.TaskUsage{Steps: 3, ToolCalls: 2, TokensIn: 55, TokensOut: 45, CostUSD: 0.3})
			add("child", "root", "waiting", domain.TaskBudget{MaxSteps: 8, MaxToolCalls: 9, MaxTokens: 500, MaxCostUSD: 0.8},
				domain.TaskUsage{Steps: 2, ToolCalls: 1, TokensIn: 100, TokensOut: 20, CostUSD: 0.2})
			add("grandchild", "child", "completed", domain.TaskBudget{MaxSteps: 3},
				domain.TaskUsage{Steps: 2, ToolCalls: 2, TokensIn: 30, TokensOut: 20, CostUSD: 0.1})
			add("incomplete", "root", "queued", domain.TaskBudget{MaxSteps: 3, MaxToolCalls: 4, MaxTokens: 400, MaxCostUSD: 0.2},
				domain.TaskUsage{Steps: 1, ToolCalls: 1})
			if version == 10 {
				mustExec(`INSERT INTO task_budget_ledgers (root_task_id, max_steps, max_tool_calls, max_tokens, max_cost_usd,
					used_steps, used_tool_calls, used_tokens, used_cost_usd, updated_at)
					VALUES ('root', 30, 40, 4000, 4, 4, 2, 160, 0.4, 'now')`)
				mustExec(`INSERT INTO task_budget_entries (idempotency_key, root_task_id, task_id, parent_task_id,
					entry_kind, steps, tokens, cost_usd, settled, created_at, updated_at)
					VALUES ('model:already-counted', 'root', 'child', 'root', 'model_usage', 1, 60, 0.1, 1, 'now', 'now')`)
				mustExec(`INSERT INTO task_budget_entries (idempotency_key, root_task_id, task_id, parent_task_id, entry_kind,
					steps, tool_calls, tokens, cost_usd, rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd, settled, created_at, updated_at)
					VALUES ('reserve:child', 'root', 'child', 'root', 'child_reserve', 8, 9, 500, 0.8, 7, 9, 440, 0.7, 0, 'now', 'now')`)
			}
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}
			for reopen := 0; reopen < 2; reopen++ {
				st, err := Open(dbPath, filepath.Join(dir, "artifacts"))
				if err != nil {
					t.Fatal(err)
				}
				if reopen == 0 {
					tx, err := st.db.Begin()
					if err != nil {
						t.Fatal(err)
					}
					if err := backfillHistoricalBudgets(tx); err != nil {
						_ = tx.Rollback()
						t.Fatalf("repeat migration reconciliation: %v", err)
					}
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				}
				ledger, err := st.GetTaskBudgetLedger(ctx, "grandchild")
				if err != nil || ledger.UsedSteps != 8 || ledger.UsedToolCalls != 6 || ledger.UsedTokens != 270 ||
					math.Abs(ledger.UsedCostUSD-0.6) > costEpsilon ||
					ledger.ReservedSteps != 8 || ledger.ReservedToolCalls != 11 || ledger.ReservedTokens != 780 ||
					math.Abs(ledger.ReservedCostUSD-0.8) > costEpsilon {
					t.Fatalf("reopen=%d ledger=%+v err=%v", reopen, ledger, err)
				}
				paused, err := st.GetTask(ctx, "incomplete")
				if err != nil || paused.Status != domain.TaskPaused || !strings.Contains(paused.ErrorReason, "Historical model usage is incomplete") {
					t.Fatalf("task with unreconciled history=%+v err=%v", paused, err)
				}
				if err := st.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestDispatchWaitersAfterReservationRelease(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	parent, _, err := st.CreateTask(ctx, CreateTaskInput{Goal: "parent", Budget: domain.TaskBudget{
		MaxSteps: 6, MaxToolCalls: 8, MaxTokens: 1000, MaxCostUSD: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	run, parent, err := st.StartRun(ctx, parent.ID, parent.Revision)
	if err != nil {
		t.Fatal(err)
	}
	blocking, _, err := st.CreateSubtaskAtomic(ctx, CreateSubtaskAtomicInput{
		ParentTaskID: parent.ID, Goal: "first", RequestedBudget: parent.Budget,
	})
	if err != nil {
		t.Fatal(err)
	}
	deferred, _, err := st.CreateSubtaskAtomic(ctx, CreateSubtaskAtomicInput{
		ParentTaskID: parent.ID, Goal: "deferred", RequestedBudget: parent.Budget, DeferReservation: true,
	})
	if err != nil || !isBudgetWaiter(deferred) {
		t.Fatalf("deferred task=%+v err=%v", deferred, err)
	}
	if _, parked, _, err := st.ParkTaskForSubtasks(ctx, parent.ID, run.ID, parent.Revision, parent.Usage, []string{blocking.ID, deferred.ID}); err != nil || !parked {
		t.Fatalf("park parent: parked=%v err=%v", parked, err)
	}
	if ids, err := st.DispatchBudgetWaiters(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("dispatched with no budget: %v, %v", ids, err)
	}
	if _, err := st.ApplyUserControl(ctx, blocking.ID, "cancel", ""); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.DispatchBudgetWaiters(ctx); err != nil || len(ids) != 1 || ids[0] != deferred.ID {
		t.Fatalf("dispatch after release: %v, %v", ids, err)
	}
	got, err := st.GetTask(ctx, deferred.ID)
	if err != nil || got.Status != domain.TaskQueued || got.Budget.MaxSteps != 4 || got.Budget.MaxToolCalls != 6 {
		t.Fatalf("allocated child=%+v err=%v", got, err)
	}
}
