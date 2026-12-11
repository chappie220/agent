package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/local/new-agent/internal/domain"
)

const budgetWakeupKind = "shared_budget"

type childBudgetCapacity struct {
	rootID      string
	parentKey   string
	available   budgetAmount
	rootCeiling budgetAmount
}

func normalizeChildBudget(b domain.TaskBudget) domain.TaskBudget {
	if b.MaxSteps <= 0 {
		b.MaxSteps = 8
	}
	b.MaxSteps = min(16, b.MaxSteps)
	if b.MaxToolCalls <= 0 {
		b.MaxToolCalls = b.MaxSteps * 2
	}
	if b.MaxTokens <= 0 {
		b.MaxTokens = 100000
	}
	if b.MaxCostUSD <= 0 {
		b.MaxCostUSD = 0.5
	}
	return b
}

func childBudgetCapacityTx(ctx context.Context, tx *sql.Tx, parent domain.Task, now time.Time) (childBudgetCapacity, error) {
	root, err := resolveRootTaskTx(ctx, tx, parent.ID)
	if err != nil {
		return childBudgetCapacity{}, err
	}
	ledger, err := ensureBudgetLedgerTx(ctx, tx, root, now)
	if err != nil {
		return childBudgetCapacity{}, err
	}
	c := childBudgetCapacity{
		rootID:      root.ID,
		available:   budgetAmount{ledger.AvailableSteps, ledger.AvailableToolCalls, ledger.AvailableTokens, ledger.AvailableCostUSD},
		rootCeiling: budgetAmount{ledger.MaxSteps, ledger.MaxToolCalls, ledger.MaxTokens, ledger.MaxCostUSD},
	}
	if parent.ID == root.ID {
		return c, nil
	}

	a := &c.available
	err = tx.QueryRowContext(ctx, `
		SELECT idempotency_key, rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd
		FROM task_budget_entries WHERE task_id = ? AND entry_kind = 'child_reserve' AND settled = 0`, parent.ID).
		Scan(&c.parentKey, &a.steps, &a.tools, &a.tokens, &a.cost)
	if errors.Is(err, sql.ErrNoRows) {
		return childBudgetCapacity{}, ErrBudgetExhausted
	}
	if err != nil {
		return childBudgetCapacity{}, err
	}
	a.steps = min(a.steps, ledger.MaxSteps-ledger.UsedSteps)
	a.tools = min(a.tools, ledger.MaxToolCalls-ledger.UsedToolCalls)
	a.tokens = min(a.tokens, ledger.MaxTokens-ledger.UsedTokens)
	a.cost = math.Min(a.cost, ledger.MaxCostUSD-ledger.UsedCostUSD)
	return c, nil
}

func fitChildBudget(requested domain.TaskBudget, available budgetAmount) (domain.TaskBudget, bool) {
	out := domain.TaskBudget{
		MaxSteps:     min(requested.MaxSteps, available.steps),
		MaxToolCalls: min(requested.MaxToolCalls, available.tools),
		MaxTokens:    min(requested.MaxTokens, available.tokens),
		MaxCostUSD:   math.Min(requested.MaxCostUSD, available.cost),
	}
	return out, out.MaxSteps > 0 && out.MaxToolCalls > 0 && out.MaxTokens > 0 && out.MaxCostUSD > costEpsilon
}

func reserveChildBudgetTx(ctx context.Context, tx *sql.Tx, capacity childBudgetCapacity, child domain.Task, now time.Time) error {
	b := budgetLimit(child.Budget)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_budget_entries(idempotency_key, root_task_id, task_id, parent_task_id, entry_kind,
			steps, tool_calls, tokens, cost_usd, rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd, settled, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'child_reserve', ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		"reserve:"+child.ID, capacity.rootID, child.ID, child.ParentTaskID, b.steps, b.tools, b.tokens, b.cost,
		b.steps, b.tools, b.tokens, b.cost, nowStr(now), nowStr(now))
	if err != nil {
		return err
	}
	if capacity.parentKey != "" {
		_, err = tx.ExecContext(ctx, `
			UPDATE task_budget_entries SET rem_steps = rem_steps - ?, rem_tool_calls = rem_tool_calls - ?,
				rem_tokens = rem_tokens - ?, rem_cost_usd = max(0, rem_cost_usd - ?), updated_at = ?
			WHERE idempotency_key = ?`,
			b.steps, b.tools, b.tokens, b.cost, nowStr(now), capacity.parentKey)
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE task_budget_ledgers SET reserved_steps = reserved_steps + ?, reserved_tool_calls = reserved_tool_calls + ?,
			reserved_tokens = reserved_tokens + ?, reserved_cost_usd = reserved_cost_usd + ?, updated_at = ?
		WHERE root_task_id = ?`, b.steps, b.tools, b.tokens, b.cost, nowStr(now), capacity.rootID)
	return err
}

func budgetBatchShare(c childBudgetCapacity, count int) budgetAmount {
	// Keep capacity for the parent to summarize the batch and verify results.
	floor := budgetAmount{steps: 1, tools: 1, tokens: 1, cost: costEpsilon}
	if c.parentKey == "" {
		floor = budgetAmount{steps: 2, tools: 2, tokens: max(1, c.rootCeiling.tokens/10), cost: c.rootCeiling.cost / 10}
	}
	remaining := c.available.remaining(floor)
	return budgetAmount{
		steps:  (remaining.steps + count - 1) / count,
		tools:  (remaining.tools + count - 1) / count,
		tokens: (remaining.tokens + int64(count) - 1) / int64(count),
		cost:   remaining.cost / float64(count),
	}
}

func isBudgetWaiter(task domain.Task) bool {
	return task.Status == domain.TaskWaiting && task.Wakeup != nil && task.Wakeup.Kind == budgetWakeupKind
}

// DispatchBudgetWaiters admits persistent children after the parent parks.
// Called at startup and after runs or controls release reservations.
func (s *Store) DispatchBudgetWaiters(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT waiting.parent_task_id FROM tasks waiting JOIN tasks parent ON waiting.parent_task_id = parent.id
		WHERE waiting.status = 'waiting' AND waiting.wakeup_json LIKE '%"shared_budget"%'
		  AND parent.status = 'waiting' ORDER BY waiting.parent_task_id`)
	if err != nil {
		return nil, err
	}
	var parents []string
	for rows.Next() {
		var parentID string
		if err := rows.Scan(&parentID); err != nil {
			rows.Close()
			return nil, err
		}
		parents = append(parents, parentID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(parents) == 0 {
		return nil, nil
	}

	now := time.Now().UTC()
	var queued []string
	var events []domain.Event
	for _, id := range parents {
		parent, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskCols+" FROM tasks WHERE id = ?", id))
		if err != nil {
			return nil, err
		}
		ok, _, _, err := validateAncestorChainTx(ctx, tx, parent)
		if err != nil {
			return nil, err
		}
		if !ok || parent.Wakeup == nil || parent.Wakeup.Kind != "subtask" {
			continue
		}
		ids, evs, err := s.dispatchChildBatchTx(ctx, tx, parent, now)
		if err != nil {
			return nil, err
		}
		queued = append(queued, ids...)
		events = append(events, evs...)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, event := range events {
		s.broadcast(event)
	}
	return queued, nil
}

func (s *Store) dispatchChildBatchTx(ctx context.Context, tx *sql.Tx, parent domain.Task, now time.Time) ([]string, []domain.Event, error) {
	children, err := directChildrenTx(ctx, tx, parent.ID)
	if err != nil {
		return nil, nil, err
	}
	var waiters []domain.Task
	var otherChildren int
	for _, child := range children {
		if isBudgetWaiter(child) {
			waiters = append(waiters, child)
		} else if !isTerminalTaskStatus(child.Status) {
			otherChildren++
		}
	}

	var queued []string
	var events []domain.Event
	for i, child := range waiters {
		capacity, err := childBudgetCapacityTx(ctx, tx, parent, now)
		if err != nil && !errors.Is(err, ErrBudgetExhausted) {
			return nil, nil, err
		}
		budget, fits := fitChildBudget(child.Budget, budgetBatchShare(capacity, len(waiters)-i))
		if !fits && otherChildren != 0 {
			break
		}

		child.Revision++
		child.UpdatedAt = now
		child.Wakeup = nil
		if fits {
			child.Budget = budget
			child.Status = domain.TaskQueued
			child.NextStep = "Analyze goal and execute first step"
			if err := reserveChildBudgetTx(ctx, tx, capacity, child, now); err != nil {
				return nil, nil, err
			}
			queued = append(queued, child.ID)
			otherChildren++
		} else {
			child.Status = domain.TaskFailed
			child.ErrorReason = "Shared task budget exhausted after preserving parent completion capacity"
			child.NextStep = child.ErrorReason
		}
		budgetJSON, err := json.Marshal(child.Budget)
		if err != nil {
			return nil, nil, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET budget_json = ?, status = ?, revision = ?, wakeup_json = '', error_reason = ?, next_step = ?, updated_at = ?
			WHERE id = ?`, string(budgetJSON), child.Status, child.Revision, child.ErrorReason, child.NextStep, nowStr(now), child.ID); err != nil {
			return nil, nil, err
		}
		ev, err := s.emitEventTx(tx, child.SessionID, child.ID, "", "task.updated", map[string]any{"task": child})
		if err != nil {
			return nil, nil, err
		}
		events = append(events, ev)
		if !fits {
			woken, evs, err := s.onChildTerminalTx(ctx, tx, child, now)
			if err != nil {
				return nil, nil, err
			}
			events = append(events, evs...)
			if woken != "" {
				queued = append(queued, woken)
			}
		}
	}
	return queued, events, nil
}
