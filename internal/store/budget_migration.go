package store

import (
	"context"
	"database/sql"
	"math"
	"time"

	"github.com/local/new-agent/internal/domain"
)

type budgetAmount struct {
	steps, tools int
	tokens       int64
	cost         float64
}

func (a budgetAmount) remaining(used budgetAmount) budgetAmount {
	return budgetAmount{
		steps:  max(0, a.steps-used.steps),
		tools:  max(0, a.tools-used.tools),
		tokens: max(0, a.tokens-used.tokens),
		cost:   math.Max(0, a.cost-used.cost),
	}
}

func (a budgetAmount) plus(b budgetAmount) budgetAmount {
	return budgetAmount{a.steps + b.steps, a.tools + b.tools, a.tokens + b.tokens, a.cost + b.cost}
}

func (a budgetAmount) nonzero() bool {
	return a.steps != 0 || a.tools != 0 || a.tokens != 0 || a.cost > costEpsilon
}

func (a budgetAmount) taskBudget() domain.TaskBudget {
	return domain.TaskBudget{MaxSteps: a.steps, MaxToolCalls: a.tools, MaxTokens: a.tokens, MaxCostUSD: a.cost}
}

func budgetLimit(b domain.TaskBudget) budgetAmount {
	return budgetAmount{b.MaxSteps, b.MaxToolCalls, b.MaxTokens, b.MaxCostUSD}
}

func usageAmount(u domain.TaskUsage) budgetAmount {
	return budgetAmount{u.Steps, u.ToolCalls, u.TokensIn + u.TokensOut, u.CostUSD}
}

func backfillHistoricalBudgets(tx *sql.Tx) error {
	ctx := context.Background()
	now := time.Now().UTC()
	roots, err := tx.QueryContext(ctx, "SELECT id FROM tasks WHERE parent_task_id = '' ORDER BY id")
	if err != nil {
		return err
	}
	var ids []string
	for roots.Next() {
		var id string
		if err := roots.Scan(&id); err != nil {
			roots.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := roots.Err(); err != nil {
		roots.Close()
		return err
	}
	roots.Close()
	for _, id := range ids {
		root, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskCols+" FROM tasks WHERE id = ?", id))
		if err != nil {
			return err
		}
		if _, err := loadBudgetLedgerTx(ctx, tx, root, now, false); err != nil {
			return err
		}
		if err := reconcileHistoricalTree(ctx, tx, root.ID, now); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `
		WITH RECURSIVE rooted(id) AS (
			SELECT id FROM tasks WHERE parent_task_id = ''
			UNION
			SELECT tasks.id FROM tasks JOIN rooted ON tasks.parent_task_id = rooted.id
		)
		UPDATE tasks SET status = 'paused', active_run_id = '', revision = revision + 1,
			error_reason = 'Historical budget cannot be reconciled: task has no rooted ancestry',
			next_step = 'Review historical task ancestry and budget', updated_at = ?
		WHERE status NOT IN ('completed', 'failed', 'cancelled') AND id NOT IN (SELECT id FROM rooted)`, nowStr(now))
	return err
}

// reconcileHistoricalTree uses existing entries as evidence before importing
// historical usage. A v10 ledger could include an unitemized root baseline,
// which also has to be counted before computing the missing usage.
func reconcileHistoricalTree(ctx context.Context, tx *sql.Tx, rootID string, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE tree(id) AS (
			SELECT ?
			UNION
			SELECT tasks.id FROM tasks JOIN tree ON tasks.parent_task_id = tree.id
		)
		SELECT `+taskCols+` FROM tasks WHERE id IN (SELECT id FROM tree)`, rootID)
	if err != nil {
		return err
	}
	var tasks []domain.Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return err
		}
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	var used, recorded budgetAmount
	err = tx.QueryRowContext(ctx, `
		SELECT used_steps, used_tool_calls, used_tokens, used_cost_usd
		FROM task_budget_ledgers WHERE root_task_id = ?`, rootID).Scan(&used.steps, &used.tools, &used.tokens, &used.cost)
	if err != nil {
		return err
	}
	recorded, err = totaledBudgetEntries(ctx, tx, "root_task_id", rootID)
	if err != nil {
		return err
	}
	baseline := used.remaining(recorded)
	used = recorded.plus(baseline)
	// Itemize the original v10 root baseline before adding missing entries,
	// so repeating the reconciliation never interprets it as child usage.
	if baseline.nonzero() {
		if err := insertHistoricalUsage(ctx, tx, rootID, rootID, "", "legacy-baseline:", baseline, now); err != nil {
			return err
		}
	}

	pauseReasons := make(map[string]string)
	for _, task := range tasks {
		effective := usageAmount(task.Usage)
		var modelSteps, toolCalls int
		var validUsage bool
		if err := tx.QueryRowContext(ctx, `
			SELECT (SELECT count(*) FROM steps WHERE task_id = ? AND kind = 'model'),
			       (SELECT count(*) FROM tool_invocations WHERE task_id = ?),
			       CASE WHEN json_valid(usage_json) THEN json_type(usage_json) = 'object' ELSE 0 END
			FROM tasks WHERE id = ?`, task.ID, task.ID, task.ID).
			Scan(&modelSteps, &toolCalls, &validUsage); err != nil {
			return err
		}
		accounted, err := totaledBudgetEntries(ctx, tx, "task_id", task.ID)
		if err != nil {
			return err
		}
		reliableSteps := max(effective.steps, accounted.steps)
		effective.steps = max(effective.steps, modelSteps)
		effective.tools = max(effective.tools, toolCalls)
		missing := effective.remaining(accounted)
		used = used.plus(missing)
		if missing.nonzero() {
			if err := insertHistoricalUsage(ctx, tx, rootID, task.ID, task.ParentTaskID, "legacy-usage:", missing, now); err != nil {
				return err
			}
			// Existing holds have not accounted for the newly imported usage.
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_budget_entries
				SET rem_steps = max(0, rem_steps - ?), rem_tool_calls = max(0, rem_tool_calls - ?),
					rem_tokens = max(0, rem_tokens - ?), rem_cost_usd = max(0, rem_cost_usd - ?), updated_at = ?
				WHERE task_id = ? AND entry_kind = 'child_reserve' AND settled = 0`,
				missing.steps, missing.tools, missing.tokens, missing.cost, nowStr(now), task.ID); err != nil {
				return err
			}
		}

		unreliable := !validUsage || modelSteps > reliableSteps || (missing.steps > 0 && (effective.tokens == 0 || effective.cost == 0))
		if isTerminalTaskStatus(task.Status) {
			if unreliable {
				pauseReasons[rootID] = "Completed task history has incomplete model usage; review the ledger before resuming"
			}
			continue
		}
		if task.ParentTaskID != "" && task.Status != domain.TaskReconcilePending {
			var priorReservations int
			if err := tx.QueryRowContext(ctx, `
				SELECT count(*) FROM task_budget_entries WHERE task_id = ? AND entry_kind = 'child_reserve'`, task.ID).Scan(&priorReservations); err != nil {
				return err
			}
			if priorReservations == 0 {
				remaining := budgetLimit(task.Budget).remaining(effective.plus(accounted.remaining(effective)))
				unreliable = unreliable || remaining.steps <= 0 || remaining.tokens <= 0 || remaining.cost <= costEpsilon
				if err := insertRestoredReservation(ctx, tx, rootID, task, remaining, now); err != nil {
					return err
				}
			}
		}
		if unreliable {
			pauseReasons[task.ID] = "Historical model usage is incomplete; review the ledger before resuming"
		}
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE task_budget_ledgers
		SET used_steps = ?, used_tool_calls = ?, used_tokens = ?, used_cost_usd = ?,
		    reserved_steps = COALESCE((SELECT sum(rem_steps) FROM task_budget_entries WHERE root_task_id = ? AND settled = 0), 0),
		    reserved_tool_calls = COALESCE((SELECT sum(rem_tool_calls) FROM task_budget_entries WHERE root_task_id = ? AND settled = 0), 0),
		    reserved_tokens = COALESCE((SELECT sum(rem_tokens) FROM task_budget_entries WHERE root_task_id = ? AND settled = 0), 0),
		    reserved_cost_usd = COALESCE((SELECT sum(rem_cost_usd) FROM task_budget_entries WHERE root_task_id = ? AND settled = 0), 0),
		    updated_at = ? WHERE root_task_id = ?`,
		used.steps, used.tools, used.tokens, used.cost, rootID, rootID, rootID, rootID, nowStr(now), rootID)
	if err != nil {
		return err
	}
	var overcommitted bool
	if err := tx.QueryRowContext(ctx, `
		SELECT used_steps + reserved_steps > max_steps OR used_tool_calls + reserved_tool_calls > max_tool_calls
			OR used_tokens + reserved_tokens > max_tokens OR used_cost_usd + reserved_cost_usd > max_cost_usd + 1e-9
		FROM task_budget_ledgers WHERE root_task_id = ?`, rootID).Scan(&overcommitted); err != nil {
		return err
	}
	if overcommitted {
		pauseReasons[rootID] = "Historical reservations exceed the shared task budget; review the ledger before resuming"
	}
	for _, task := range tasks {
		if reason := pauseReasons[task.ID]; reason != "" {
			if err := pauseHistoricalBudgetTask(ctx, tx, task.ID, reason, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func totaledBudgetEntries(ctx context.Context, tx *sql.Tx, field, id string) (budgetAmount, error) {
	var amount budgetAmount
	err := tx.QueryRowContext(ctx, `
		SELECT coalesce(sum(steps), 0), coalesce(sum(tool_calls), 0), coalesce(sum(tokens), 0), coalesce(sum(cost_usd), 0)
		FROM task_budget_entries WHERE `+field+` = ? AND entry_kind != 'child_reserve'`, id).
		Scan(&amount.steps, &amount.tools, &amount.tokens, &amount.cost)
	return amount, err
}

func insertHistoricalUsage(ctx context.Context, tx *sql.Tx, rootID, taskID, parentID, prefix string, amount budgetAmount, now time.Time) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_budget_entries(idempotency_key, root_task_id, task_id, parent_task_id, entry_kind,
			steps, tool_calls, tokens, cost_usd, settled, created_at, updated_at, cost_status)
		VALUES (?, ?, ?, ?, 'historical_usage', ?, ?, ?, ?, 1, ?, ?, CASE WHEN ? > 0 THEN 'historical' ELSE 'unknown' END)`,
		prefix+taskID, rootID, taskID, parentID, amount.steps, amount.tools, amount.tokens, amount.cost, nowStr(now), nowStr(now), amount.cost)
	return err
}

func insertRestoredReservation(ctx context.Context, tx *sql.Tx, rootID string, task domain.Task, remaining budgetAmount, now time.Time) error {
	limit := budgetLimit(task.Budget)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_budget_entries(idempotency_key, root_task_id, task_id, parent_task_id, entry_kind,
			steps, tool_calls, tokens, cost_usd, rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd, settled, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'child_reserve', ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		"legacy-reserve:"+task.ID, rootID, task.ID, task.ParentTaskID, limit.steps, limit.tools, limit.tokens, limit.cost,
		remaining.steps, remaining.tools, remaining.tokens, remaining.cost, nowStr(now), nowStr(now))
	return err
}

func pauseHistoricalBudgetTask(ctx context.Context, tx *sql.Tx, taskID, reason string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE tasks SET status = 'paused', active_run_id = '', revision = revision + 1,
			next_step = ?, error_reason = ?, updated_at = ?
		WHERE id = ? AND status NOT IN ('completed', 'failed', 'cancelled') AND error_reason != ?`,
		reason, reason, nowStr(now), taskID, reason)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE runs SET status = 'paused', finished_at = ?
		WHERE task_id = ? AND finished_at = '' AND EXISTS (SELECT 1 FROM tasks WHERE id = ? AND status = 'paused')`,
		nowStr(now), taskID, taskID)
	return err
}
