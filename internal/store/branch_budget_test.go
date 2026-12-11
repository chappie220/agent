package store

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/local/new-agent/internal/domain"
)

func TestNestedBranchRetryKeepsOriginalBudgetAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "agent.db")
	st, err := Open(dbPath, filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	start := func(task domain.Task) (domain.Run, domain.Task) {
		t.Helper()
		r, tsk, err := st.StartRun(ctx, task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		return r, tsk
	}
	child := func(parent domain.Task, goal string, budget budgetAmount) domain.Task {
		t.Helper()
		task, _, err := st.CreateSubtaskAtomic(ctx, CreateSubtaskAtomicInput{
			ParentTaskID: parent.ID, Goal: goal, RequestedBudget: budget.taskBudget(), MaxDepth: 3,
		})
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	record := func(task domain.Task, key string, usage budgetAmount) {
		t.Helper()
		if _, _, err := st.RecordBudgetUsage(ctx, task.ID, key, "model_usage", usage.steps, usage.tools, usage.tokens, usage.cost); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(task domain.Task, run domain.Run, status domain.TaskStatus, usage domain.TaskUsage) {
		t.Helper()
		if _, err := st.UpdateTaskFromRun(ctx, task.ID, run.ID, task.Revision, status, "", "", usage, nil); err != nil {
			t.Fatal(err)
		}
	}
	reserved := func(taskID string, want budgetAmount) {
		t.Helper()
		var got budgetAmount
		err := st.db.QueryRow(`SELECT rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd FROM task_budget_entries
			WHERE task_id = ? AND entry_kind = 'child_reserve' AND settled = 0`, taskID).
			Scan(&got.steps, &got.tools, &got.tokens, &got.cost)
		if err != nil || got.steps != want.steps || got.tools != want.tools || got.tokens != want.tokens || math.Abs(got.cost-want.cost) > costEpsilon {
			t.Fatalf("active reservation for %s: got %+v want %+v err=%v", taskID, got, want, err)
		}
	}

	root, _, err := st.CreateTask(ctx, CreateTaskInput{Goal: "root", Budget: budgetAmount{20, 40, 10000, 2}.taskBudget()})
	if err != nil {
		t.Fatal(err)
	}
	rootRun, root := start(root)
	sibling := child(root, "B stays active", budgetAmount{5, 7, 1000, 0.5})
	branchBudget := budgetAmount{4, 10, 1000, 0.5}
	aRun, a := start(child(root, "controlled branch", branchBudget))
	record(a, "a", budgetAmount{1, 2, 100, 0.1})
	a1Run, a1 := start(child(a, "grandchild", budgetAmount{2, 5, 500, 0.25}))
	record(a1, "a1", budgetAmount{1, 2, 120, 0.08})
	leafRun, leaf := start(child(a1, "maximum depth", budgetAmount{1, 2, 180, 0.12}))
	record(leaf, "leaf", budgetAmount{1, 2, 180, 0.12})
	finish(leaf, leafRun, domain.TaskCompleted, domain.TaskUsage{})
	finish(a1, a1Run, domain.TaskCompleted, domain.TaskUsage{Steps: 1, ToolCalls: 2, TokensIn: 120, CostUSD: 0.08})
	failedRun, failed := start(child(a, "unused failed hold", budgetAmount{1, 2, 200, 0.1}))
	finish(failed, failedRun, domain.TaskFailed, domain.TaskUsage{})
	cancelled := child(a, "unused cancelled hold", budgetAmount{1, 2, 200, 0.1})
	if _, err := st.ApplyUserControl(ctx, cancelled.ID, "cancel", ""); err != nil {
		t.Fatal(err)
	}
	want := budgetAmount{1, 4, 600, 0.2}
	reserved(a.ID, want)
	finish(a, aRun, domain.TaskFailed, domain.TaskUsage{Steps: 1, ToolCalls: 2, TokensIn: 100, CostUSD: 0.1})
	if _, parked, _, err := st.ParkTaskForSubtasks(ctx, root.ID, rootRun.ID, root.Revision, root.Usage, []string{a.ID, sibling.ID}); err != nil || !parked {
		t.Fatalf("park root=%v err=%v", parked, err)
	}

	for attempt := 0; attempt < 3; attempt++ {
		resumed, err := st.ApplyUserControl(ctx, a.ID, "resume", "")
		if err != nil || resumed.Status != domain.TaskQueued || resumed.Budget != branchBudget.taskBudget() {
			t.Fatalf("resume %d: %+v err=%v", attempt, resumed, err)
		}
		reserved(a.ID, want)
		ledger, err := st.GetTaskBudgetLedger(ctx, a.ID)
		if err != nil || ledger.UsedSteps != 3 || ledger.UsedToolCalls != 6 || ledger.UsedTokens != 400 ||
			math.Abs(ledger.UsedCostUSD-0.3) > costEpsilon ||
			ledger.ReservedSteps != 6 || ledger.ReservedToolCalls != 11 || ledger.ReservedTokens != 1600 ||
			math.Abs(ledger.ReservedCostUSD-0.7) > costEpsilon || ledger.AvailableSteps != 11 {
			t.Fatalf("resume %d ledger=%+v err=%v", attempt, ledger, err)
		}
		if attempt == 0 {
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			st, err = Open(dbPath, filepath.Join(dir, "artifacts"))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := st.ReconcileOnStartup(ctx); err != nil {
				t.Fatal(err)
			}
			after, err := st.GetTaskBudgetLedger(ctx, a.ID)
			after.UpdatedAt = ledger.UpdatedAt
			if err != nil || after != ledger {
				t.Fatalf("after restart: %+v before=%+v err=%v", after, ledger, err)
			}
			resumed, err = st.GetTask(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
		}
		run, current := start(resumed)
		if attempt == 2 {
			record(current, "last-branch-step", budgetAmount{1, 0, 10, 0.01})
		}
		finish(current, run, domain.TaskFailed, current.Usage)
	}
	if _, err := st.ApplyUserControl(ctx, a.ID, "resume", ""); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("exhausted branch resume: %v", err)
	}
	if _, err := st.ApplyUserControl(ctx, sibling.ID, "cancel", ""); err != nil {
		t.Fatal(err)
	}
	ledger, err := st.GetTaskBudgetLedger(ctx, root.ID)
	if err != nil || ledger.UsedSteps != 4 || ledger.ReservedSteps != 0 || ledger.ReservedToolCalls != 0 ||
		ledger.ReservedTokens != 0 || ledger.ReservedCostUSD != 0 {
		t.Fatalf("settled root ledger=%+v err=%v", ledger, err)
	}
}

func TestLegacyIndependentReserveDoesNotChargeNestedRetryBranch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "agent.db")
	raw := seedDatabaseThroughVersion(t, dbPath, 10)
	if _, err := raw.Exec(`
		INSERT INTO sessions(id,title,created_at,updated_at) VALUES ('legacy','legacy','2026-01-01','2026-01-01');
		INSERT INTO tasks(id,session_id,parent_task_id,title,goal,status,budget_json,usage_json,created_at,updated_at) VALUES
			('root','legacy','','root','root','waiting','{"max_steps":20,"max_tool_calls":40,"max_tokens":10000,"max_cost_usd":2}','{}','2026-01-01','2026-01-01'),
			('parent','legacy','root','parent','parent','queued','{"max_steps":4,"max_tool_calls":10,"max_tokens":1000,"max_cost_usd":0.5}','{}','2026-01-01','2026-01-01'),
			('grandchild','legacy','parent','grandchild','grandchild','queued','{"max_steps":4,"max_tool_calls":10,"max_tokens":1000,"max_cost_usd":0.5}','{"steps":1,"tool_calls":1,"tokens_in":100,"cost_usd":0.1}','2026-01-01','2026-01-01');
		INSERT INTO task_budget_entries(idempotency_key,root_task_id,task_id,parent_task_id,entry_kind,
			steps,tool_calls,tokens,cost_usd,rem_steps,rem_tool_calls,rem_tokens,rem_cost_usd,settled,created_at,updated_at)
		VALUES ('reserve:parent','root','parent','root','child_reserve',4,10,1000,0.5,4,10,1000,0.5,0,'2026-01-01','2026-01-01');
	`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(dbPath, filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	start := func(id string) (domain.Run, domain.Task) {
		t.Helper()
		task, err := st.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		run, task, err := st.StartRun(ctx, id, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		return run, task
	}
	complete := func(run domain.Run, task domain.Task, status domain.TaskStatus) {
		t.Helper()
		if _, err := st.UpdateTaskFromRun(ctx, task.ID, run.ID, task.Revision, status, "", "", task.Usage, nil); err != nil {
			t.Fatal(err)
		}
	}
	_, parent := start("parent")
	legacyRun, legacy := start("grandchild")
	complete(legacyRun, legacy, domain.TaskFailed)
	if _, err := st.ApplyUserControl(ctx, legacy.ID, "resume", ""); err != nil {
		t.Fatal(err)
	}
	fundedRun, funded := start(legacy.ID)
	if _, _, err := st.RecordBudgetUsage(ctx, funded.ID, "parent-funded", "model_usage", 1, 2, 200, 0.2); err != nil {
		t.Fatal(err)
	}
	complete(fundedRun, funded, domain.TaskCompleted)
	parentRun, parent := start(parent.ID)
	complete(parentRun, parent, domain.TaskFailed)
	if _, err := st.ApplyUserControl(ctx, parent.ID, "resume", ""); err != nil {
		t.Fatal(err)
	}
	var steps, calls int
	var tokens int64
	var cost float64
	if err := st.db.QueryRow(`SELECT rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd FROM task_budget_entries
		WHERE idempotency_key = 'reserve:parent'`).Scan(&steps, &calls, &tokens, &cost); err != nil {
		t.Fatal(err)
	}
	ledger, err := st.GetTaskBudgetLedger(ctx, "root")
	if err != nil || steps != 3 || calls != 8 || tokens != 800 || math.Abs(cost-0.3) > costEpsilon ||
		ledger.UsedSteps != 2 || ledger.UsedToolCalls != 3 || ledger.UsedTokens != 300 || math.Abs(ledger.UsedCostUSD-0.3) > costEpsilon {
		t.Errorf("independent charge crossed the reservation edge: hold=%d/%d/%d/%.2f ledger=%+v err=%v", steps, calls, tokens, cost, ledger, err)
	}
}

func TestFundedBranchLookupUsesParentAndLedgerIndexes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+fundedBranchUsageSQL, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		plan += step + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "idx_tasks_parent") || !strings.Contains(plan, "idx_budget_entries_task_kind") {
		t.Fatalf("unexpected query plan:\n%s", plan)
	}
	t.Logf("funded branch lookup plan:\n%s", plan)
}
