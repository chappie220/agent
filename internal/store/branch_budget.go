package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/local/new-agent/internal/domain"
)

// A regular reserve is carved from its parent's hold; a legacy reserve was
// charged independently to the root. Follow only regular reserve edges and
// only include usage incurred after every edge on that path was funded.
const fundedBranchUsageSQL = `
	WITH RECURSIVE funded(id, since, depth, independent, path) AS (
		SELECT ?, '', 0, 0, '/' || ? || '/'
		UNION ALL
		SELECT child.id, max(funded.since, reserve.created_at), funded.depth + 1,
		       funded.independent OR EXISTS (
		           SELECT 1 FROM task_budget_entries WHERE idempotency_key = 'legacy-reserve:' || child.id
		       ), funded.path || child.id || '/'
		FROM funded
		JOIN tasks child ON child.parent_task_id = funded.id
		JOIN task_budget_entries reserve ON reserve.idempotency_key = 'reserve:' || child.id
		WHERE funded.depth < 32 AND instr(funded.path, '/' || child.id || '/') = 0
	)
	SELECT coalesce(sum(CASE WHEN e.created_at >= funded.since THEN e.steps END), 0),
	       coalesce(sum(CASE WHEN e.created_at >= funded.since THEN e.tool_calls END), 0),
	       coalesce(sum(CASE WHEN e.created_at >= funded.since THEN e.tokens END), 0),
	       coalesce(sum(CASE WHEN e.created_at >= funded.since THEN e.cost_usd END), 0),
	       funded.independent OR coalesce(min(e.created_at) < funded.since, 0),
	       task.usage_json
	FROM funded
	JOIN tasks task ON task.id = funded.id
	LEFT JOIN task_budget_entries e ON e.task_id = funded.id AND e.entry_kind != 'child_reserve'
	WHERE funded.depth > 0
	GROUP BY funded.id
`

func branchBudgetUsedTx(ctx context.Context, tx *sql.Tx, childID string, direct domain.TaskUsage) (budgetAmount, error) {
	recorded, err := totaledBudgetEntries(ctx, tx, "task_id", childID)
	if err != nil {
		return budgetAmount{}, err
	}
	used := usageAmount(direct)
	used = used.plus(recorded.remaining(used))
	rows, err := tx.QueryContext(ctx, fundedBranchUsageSQL, childID, childID)
	if err != nil {
		return budgetAmount{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var amount budgetAmount
		var partial bool
		var snapshot string
		if err := rows.Scan(&amount.steps, &amount.tools, &amount.tokens, &amount.cost, &partial, &snapshot); err != nil {
			return budgetAmount{}, err
		}
		// A lifetime snapshot cannot be apportioned across independent and
		// parent-funded usage. In a mixed branch use the attributable entries.
		if !partial {
			var usage domain.TaskUsage
			if err := json.Unmarshal([]byte(snapshot), &usage); err != nil {
				return budgetAmount{}, err
			}
			amount = amount.plus(usageAmount(usage).remaining(amount))
		}
		used = used.plus(amount)
	}
	return used, rows.Err()
}

func (a budgetAmount) runnable() bool {
	return a.steps > 0 && a.tools > 0 && a.tokens > 0 && a.cost > costEpsilon
}

// debitBranchHoldsTx charges actual usage against the active hold. If an
// older run returns after settlement, or a response overruns its hold, the
// rest still belongs to the funded branch and can consume the parent's hold.
func debitBranchHoldsTx(ctx context.Context, tx *sql.Tx, taskID, rootID string, amount budgetAmount, now time.Time) (budgetAmount, error) {
	var drawn budgetAmount
	for depth := 0; depth < 32 && taskID != rootID && amount.nonzero(); depth++ {
		var key, parentID string
		var settled bool
		var rem budgetAmount
		err := tx.QueryRowContext(ctx, `
			SELECT idempotency_key, parent_task_id, settled, rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd
			FROM task_budget_entries WHERE task_id = ? AND entry_kind = 'child_reserve'
			ORDER BY settled, created_at DESC LIMIT 1`, taskID).
			Scan(&key, &parentID, &settled, &rem.steps, &rem.tools, &rem.tokens, &rem.cost)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return budgetAmount{}, err
		}
		if !settled {
			draw := budgetAmount{min(amount.steps, rem.steps), min(amount.tools, rem.tools), min(amount.tokens, rem.tokens), min(amount.cost, rem.cost)}
			if draw.nonzero() {
				next := rem.remaining(draw)
				if _, err := tx.ExecContext(ctx, `
					UPDATE task_budget_entries SET rem_steps = ?, rem_tool_calls = ?, rem_tokens = ?, rem_cost_usd = ?, updated_at = ?
					WHERE idempotency_key = ?`, next.steps, next.tools, next.tokens, next.cost, nowStr(now), key); err != nil {
					return budgetAmount{}, err
				}
				drawn = drawn.plus(draw)
				amount = amount.remaining(draw)
			}
		}
		if key != "reserve:"+taskID {
			break
		}
		taskID = parentID
	}
	return drawn, nil
}
