package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/local/new-agent/internal/domain"
)

var ErrBudgetExhausted = errors.New("task tree budget exhausted")

const (
	budgetEntryModelUsage   = "model_usage"
	budgetEntryToolCall     = "tool_call"
	budgetEntryChildReserve = "child_reserve"
	costEpsilon             = 1e-9
)

type CreateSubtaskAtomicInput struct {
	ParentTaskID       string
	ExpectedParentRev  int64
	SessionID          string
	Title              string
	Goal               string
	Constraints        string
	AcceptanceCriteria string
	RequestedBudget    domain.TaskBudget
	IdempotencyKey     string
	MaxDepth           int
	MaxChildren        int
}

type RunUpdateResult struct {
	Task            domain.Task
	WokenParentID   string
	StoppedChildIDs []string
}

func resolveRootTaskTx(ctx context.Context, tx *sql.Tx, taskID string) (domain.Task, error) {
	curID := strings.TrimSpace(taskID)
	if curID == "" {
		return domain.Task{}, ErrNotFound
	}
	for hop := 0; hop < 32; hop++ {
		t, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, curID))
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Task{}, ErrNotFound
		}
		if err != nil {
			return domain.Task{}, err
		}
		if strings.TrimSpace(t.ParentTaskID) == "" {
			return t, nil
		}
		curID = t.ParentTaskID
	}
	return domain.Task{}, fmt.Errorf("%w: task ancestry exceeds maximum depth", ErrInvalidTransition)
}

// validateAncestorChainTx verifies that every ancestor of taskID (from its immediate parent
// up to the root task) is in an active delegating state (running or waiting).
// It reports terminalAncestor=true if any ancestor has reached a terminal or cancelling state
// (failed, cancelled, cancelling, completed), or authorized=false if paused/reconcile_pending.
func validateAncestorChainTx(ctx context.Context, tx *sql.Tx, task domain.Task) (authorized bool, terminalAncestor bool, reason string, err error) {
	curParentID := strings.TrimSpace(task.ParentTaskID)
	for hop := 0; curParentID != "" && hop < 32; hop++ {
		anc, aerr := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, curParentID))
		if errors.Is(aerr, sql.ErrNoRows) {
			return false, true, fmt.Sprintf("ancestor task %s no longer exists", curParentID), nil
		}
		if aerr != nil {
			return false, false, "", aerr
		}
		switch anc.Status {
		case domain.TaskRunning, domain.TaskWaiting:
			// Valid active delegating ancestor.
		case domain.TaskFailed, domain.TaskCancelled, domain.TaskCancelling, domain.TaskCompleted:
			return false, true, fmt.Sprintf("ancestor task %s is in non-delegating status %s", anc.ID, anc.Status), nil
		default:
			// queued, paused, reconcile_pending
			return false, false, fmt.Sprintf("ancestor task %s is in non-runnable status %s", anc.ID, anc.Status), nil
		}
		curParentID = strings.TrimSpace(anc.ParentTaskID)
	}
	return true, false, "", nil
}

func ensureBudgetLedgerTx(ctx context.Context, tx *sql.Tx, root domain.Task, now time.Time) (domain.TaskBudgetLedger, error) {
	var l domain.TaskBudgetLedger
	var uStr string
	err := tx.QueryRowContext(ctx, `
		SELECT root_task_id, max_steps, max_tool_calls, max_tokens, max_cost_usd,
		       used_steps, used_tool_calls, used_tokens, used_cost_usd,
		       reserved_steps, reserved_tool_calls, reserved_tokens, reserved_cost_usd,
		       updated_at
		FROM task_budget_ledgers WHERE root_task_id = ?`, root.ID,
	).Scan(
		&l.RootTaskID, &l.MaxSteps, &l.MaxToolCalls, &l.MaxTokens, &l.MaxCostUSD,
		&l.UsedSteps, &l.UsedToolCalls, &l.UsedTokens, &l.UsedCostUSD,
		&l.ReservedSteps, &l.ReservedToolCalls, &l.ReservedTokens, &l.ReservedCostUSD,
		&uStr,
	)
	if err == nil {
		l.UpdatedAt = parseTime(uStr)
		computeLedgerAvailable(&l)
		return l, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.TaskBudgetLedger{}, err
	}

	b := root.Budget
	if b.MaxSteps <= 0 {
		b.MaxSteps = 16
	}
	if b.MaxToolCalls <= 0 {
		b.MaxToolCalls = 32
	}
	if b.MaxTokens <= 0 {
		b.MaxTokens = 200000
	}
	if b.MaxCostUSD <= 0 {
		b.MaxCostUSD = 1.0
	}

	usedSteps := root.Usage.Steps
	usedTools := root.Usage.ToolCalls
	usedTokens := root.Usage.TokensIn + root.Usage.TokensOut
	usedCost := root.Usage.CostUSD

	l = domain.TaskBudgetLedger{
		RootTaskID:    root.ID,
		MaxSteps:      b.MaxSteps,
		MaxToolCalls:  b.MaxToolCalls,
		MaxTokens:     b.MaxTokens,
		MaxCostUSD:    b.MaxCostUSD,
		UsedSteps:     usedSteps,
		UsedToolCalls: usedTools,
		UsedTokens:    usedTokens,
		UsedCostUSD:   usedCost,
		UpdatedAt:     now,
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO task_budget_ledgers(
			root_task_id, max_steps, max_tool_calls, max_tokens, max_cost_usd,
			used_steps, used_tool_calls, used_tokens, used_cost_usd,
			reserved_steps, reserved_tool_calls, reserved_tokens, reserved_cost_usd,
			updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, 0, ?)`,
		l.RootTaskID, l.MaxSteps, l.MaxToolCalls, l.MaxTokens, l.MaxCostUSD,
		l.UsedSteps, l.UsedToolCalls, l.UsedTokens, l.UsedCostUSD, nowStr(now),
	)
	if err != nil {
		return domain.TaskBudgetLedger{}, err
	}
	computeLedgerAvailable(&l)
	return l, nil
}

func computeLedgerAvailable(l *domain.TaskBudgetLedger) {
	l.AvailableSteps = l.MaxSteps - l.UsedSteps - l.ReservedSteps
	l.AvailableToolCalls = l.MaxToolCalls - l.UsedToolCalls - l.ReservedToolCalls
	l.AvailableTokens = l.MaxTokens - l.UsedTokens - l.ReservedTokens
	l.AvailableCostUSD = l.MaxCostUSD - l.UsedCostUSD - l.ReservedCostUSD
	if math.Abs(l.AvailableCostUSD) < costEpsilon {
		l.AvailableCostUSD = 0
	}
}

func (s *Store) GetTaskBudgetLedger(ctx context.Context, taskID string) (domain.TaskBudgetLedger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.TaskBudgetLedger{}, err
	}
	root, err := resolveRootTaskTx(ctx, tx, taskID)
	if err != nil {
		_ = tx.Rollback()
		return domain.TaskBudgetLedger{}, err
	}
	l, err := ensureBudgetLedgerTx(ctx, tx, root, time.Now().UTC())
	if err != nil {
		_ = tx.Rollback()
		return domain.TaskBudgetLedger{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.TaskBudgetLedger{}, err
	}
	return l, nil
}

// RecordBudgetUsage idempotently deducts actual consumed steps, tool calls, tokens, and cost
// from the task tree's persistent shared budget ledger.
// For child tasks holding an active reservation, usage draws down that reservation first so
// used+reserved never double-counts, while post-response token/cost overruns beyond the
// reservation are recorded truthfully in used_* without driving reserved_* negative.
func (s *Store) RecordBudgetUsage(
	ctx context.Context,
	taskID, idempotencyKey, entryKind string,
	steps, toolCalls int,
	tokens int64,
	costUSD float64,
) (domain.TaskBudgetLedger, bool, error) {
	if strings.TrimSpace(idempotencyKey) == "" {
		return domain.TaskBudgetLedger{}, false, fmt.Errorf("%w: budget entry idempotency_key is required", ErrInvalidInput)
	}
	if steps < 0 {
		steps = 0
	}
	if toolCalls < 0 {
		toolCalls = 0
	}
	if tokens < 0 {
		tokens = 0
	}
	if costUSD < 0 {
		costUSD = 0
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.TaskBudgetLedger{}, false, err
	}
	now := time.Now().UTC()

	task, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.TaskBudgetLedger{}, false, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.TaskBudgetLedger{}, false, err
	}
	root, err := resolveRootTaskTx(ctx, tx, task.ID)
	if err != nil {
		_ = tx.Rollback()
		return domain.TaskBudgetLedger{}, false, err
	}
	l, err := ensureBudgetLedgerTx(ctx, tx, root, now)
	if err != nil {
		_ = tx.Rollback()
		return domain.TaskBudgetLedger{}, false, err
	}

	var existing int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM task_budget_entries WHERE idempotency_key = ?`, idempotencyKey).Scan(&existing); err != nil {
		_ = tx.Rollback()
		return domain.TaskBudgetLedger{}, false, err
	}
	if existing > 0 {
		if err := tx.Commit(); err != nil {
			return domain.TaskBudgetLedger{}, false, err
		}
		return l, true, nil
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO task_budget_entries(
			idempotency_key, root_task_id, task_id, parent_task_id, entry_kind,
			steps, tool_calls, tokens, cost_usd,
			rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd, settled,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, 0, 1, ?, ?)`,
		idempotencyKey, root.ID, task.ID, task.ParentTaskID, entryKind,
		steps, toolCalls, tokens, costUSD, nowStr(now), nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.TaskBudgetLedger{}, false, err
	}

	// If this is a child task with an active reservation, draw down its remaining reservation
	// by up to the consumed amount so total used+reserved remains invariant within reservation.
	var drawSteps, drawTools int
	var drawTokens int64
	var drawCost float64
	if task.ID != root.ID {
		var resKey string
		var remS, remTC int
		var remTok int64
		var remC float64
		rerr := tx.QueryRowContext(ctx, `
			SELECT idempotency_key, rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd
			FROM task_budget_entries
			WHERE task_id = ? AND entry_kind = ? AND settled = 0
			LIMIT 1`, task.ID, budgetEntryChildReserve,
		).Scan(&resKey, &remS, &remTC, &remTok, &remC)
		if rerr == nil {
			drawSteps = min(steps, max(0, remS))
			drawTools = min(toolCalls, max(0, remTC))
			drawTokens = min(tokens, max(int64(0), remTok))
			if remC > 0 {
				drawCost = math.Min(costUSD, remC)
			}
			newRemS := max(0, remS-drawSteps)
			newRemTC := max(0, remTC-drawTools)
			newRemTok := max(int64(0), remTok-drawTokens)
			newRemC := math.Max(0, remC-drawCost)
			if newRemC < costEpsilon {
				newRemC = 0
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_budget_entries
				SET rem_steps = ?, rem_tool_calls = ?, rem_tokens = ?, rem_cost_usd = ?, updated_at = ?
				WHERE idempotency_key = ?`,
				newRemS, newRemTC, newRemTok, newRemC, nowStr(now), resKey,
			); err != nil {
				_ = tx.Rollback()
				return domain.TaskBudgetLedger{}, false, err
			}
		} else if !errors.Is(rerr, sql.ErrNoRows) {
			_ = tx.Rollback()
			return domain.TaskBudgetLedger{}, false, rerr
		}
	}

	l.UsedSteps += steps
	l.UsedToolCalls += toolCalls
	l.UsedTokens += tokens
	l.UsedCostUSD += costUSD
	l.ReservedSteps = max(0, l.ReservedSteps-drawSteps)
	l.ReservedToolCalls = max(0, l.ReservedToolCalls-drawTools)
	l.ReservedTokens = max(int64(0), l.ReservedTokens-drawTokens)
	l.ReservedCostUSD = math.Max(0, l.ReservedCostUSD-drawCost)
	if l.ReservedCostUSD < costEpsilon {
		l.ReservedCostUSD = 0
	}
	l.UpdatedAt = now
	computeLedgerAvailable(&l)

	_, err = tx.ExecContext(ctx, `
		UPDATE task_budget_ledgers
		SET used_steps = ?, used_tool_calls = ?, used_tokens = ?, used_cost_usd = ?,
		    reserved_steps = ?, reserved_tool_calls = ?, reserved_tokens = ?, reserved_cost_usd = ?,
		    updated_at = ?
		WHERE root_task_id = ?`,
		l.UsedSteps, l.UsedToolCalls, l.UsedTokens, l.UsedCostUSD,
		l.ReservedSteps, l.ReservedToolCalls, l.ReservedTokens, l.ReservedCostUSD,
		nowStr(now), root.ID,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.TaskBudgetLedger{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return domain.TaskBudgetLedger{}, false, err
	}
	return l, false, nil
}

// CheckTaskTreeBudget reports whether taskID has remaining shared-tree budget to execute
// the next step (forToolCall=false) or the next tool call (forToolCall=true).
// Returns (exhausted, reason, ledger, err).
func (s *Store) CheckTaskTreeBudget(ctx context.Context, taskID string, forToolCall bool) (bool, string, domain.TaskBudgetLedger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", domain.TaskBudgetLedger{}, err
	}
	defer func() { _ = tx.Rollback() }()

	task, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, taskID))
	if err != nil {
		return false, "", domain.TaskBudgetLedger{}, err
	}
	root, err := resolveRootTaskTx(ctx, tx, task.ID)
	if err != nil {
		return false, "", domain.TaskBudgetLedger{}, err
	}
	l, err := ensureBudgetLedgerTx(ctx, tx, root, time.Now().UTC())
	if err != nil {
		return false, "", domain.TaskBudgetLedger{}, err
	}

	// Global tree ceiling check (catches any post-response token/cost overrun across the entire tree).
	if !forToolCall && l.MaxSteps > 0 && l.UsedSteps >= l.MaxSteps {
		return true, fmt.Sprintf("task tree step budget exhausted (used=%d/%d)", l.UsedSteps, l.MaxSteps), l, nil
	}
	if l.MaxToolCalls > 0 && l.UsedToolCalls >= l.MaxToolCalls {
		return true, fmt.Sprintf("task tree tool-call budget exhausted (used=%d/%d)", l.UsedToolCalls, l.MaxToolCalls), l, nil
	}
	if l.MaxTokens > 0 && l.UsedTokens >= l.MaxTokens {
		return true, fmt.Sprintf("task tree token budget exhausted (used=%d/%d)", l.UsedTokens, l.MaxTokens), l, nil
	}
	if l.MaxCostUSD > 0 && l.UsedCostUSD >= l.MaxCostUSD-costEpsilon {
		return true, fmt.Sprintf("task tree cost budget exhausted (used=%.6f/%.6f USD)", l.UsedCostUSD, l.MaxCostUSD), l, nil
	}

	if task.ID == root.ID {
		// Root cannot double-spend budget currently reserved by active children.
		if !forToolCall && l.MaxSteps > 0 && l.AvailableSteps <= 0 {
			return true, fmt.Sprintf("task tree available steps exhausted (used=%d, reserved=%d, max=%d)", l.UsedSteps, l.ReservedSteps, l.MaxSteps), l, nil
		}
		if l.MaxToolCalls > 0 && l.AvailableToolCalls <= 0 {
			return true, fmt.Sprintf("task tree available tool calls exhausted (used=%d, reserved=%d, max=%d)", l.UsedToolCalls, l.ReservedToolCalls, l.MaxToolCalls), l, nil
		}
		if l.MaxTokens > 0 && l.AvailableTokens <= 0 {
			return true, fmt.Sprintf("task tree available tokens exhausted (used=%d, reserved=%d, max=%d)", l.UsedTokens, l.ReservedTokens, l.MaxTokens), l, nil
		}
		if l.MaxCostUSD > 0 && l.AvailableCostUSD <= costEpsilon {
			return true, fmt.Sprintf("task tree available cost exhausted (used=%.6f, reserved=%.6f, max=%.6f USD)", l.UsedCostUSD, l.ReservedCostUSD, l.MaxCostUSD), l, nil
		}
		return false, "", l, nil
	}

	// Child task draws strictly from its own active reservation (cannot exceed its reserved share).
	var remS, remTC int
	var remTok int64
	var remC float64
	rerr := tx.QueryRowContext(ctx, `
		SELECT rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd
		FROM task_budget_entries
		WHERE task_id = ? AND entry_kind = ? AND settled = 0
		LIMIT 1`, task.ID, budgetEntryChildReserve,
	).Scan(&remS, &remTC, &remTok, &remC)
	if rerr == nil {
		if !forToolCall && remS <= 0 {
			return true, fmt.Sprintf("subtask reserved step budget exhausted (tree used=%d/%d)", l.UsedSteps, l.MaxSteps), l, nil
		}
		if remTC <= 0 {
			return true, fmt.Sprintf("subtask reserved tool-call budget exhausted (tree used=%d/%d)", l.UsedToolCalls, l.MaxToolCalls), l, nil
		}
		if remTok <= 0 {
			return true, fmt.Sprintf("subtask reserved token budget exhausted (tree used=%d/%d)", l.UsedTokens, l.MaxTokens), l, nil
		}
		if l.MaxCostUSD > 0 && remC <= costEpsilon {
			return true, fmt.Sprintf("subtask reserved cost budget exhausted (tree used=%.6f/%.6f USD)", l.UsedCostUSD, l.MaxCostUSD), l, nil
		}
	}
	return false, "", l, nil
}

// CreateSubtaskAtomic validates the parent and full ancestor chain, enforces depth/count/shared-budget
// limits, reserves child budget in the persistent task-tree ledger (carving from parent's reservation
// for multi-depth trees so reservations can never double-spend), and creates the child task, rules,
// initial user message, and task.created event in a single SQLite transaction.
func (s *Store) CreateSubtaskAtomic(ctx context.Context, in CreateSubtaskAtomicInput) (domain.Task, bool, error) {
	if strings.TrimSpace(in.ParentTaskID) == "" {
		return domain.Task{}, false, fmt.Errorf("%w: parent_task_id is required", ErrInvalidInput)
	}
	if strings.TrimSpace(in.Goal) == "" {
		return domain.Task{}, false, fmt.Errorf("%w: subtask goal is required", ErrInvalidInput)
	}
	if in.MaxDepth <= 0 {
		in.MaxDepth = 3
	}
	if in.MaxChildren <= 0 {
		in.MaxChildren = 8
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Task{}, false, err
	}
	now := time.Now().UTC()

	parent, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, in.ParentTaskID))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Task{}, false, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}
	if in.ExpectedParentRev > 0 && parent.Revision != in.ExpectedParentRev {
		_ = tx.Rollback()
		return domain.Task{}, false, ErrRevisionConflict
	}
	if parent.Status != domain.TaskRunning {
		_ = tx.Rollback()
		return domain.Task{}, false, fmt.Errorf("%w: parent task %s is in non-running status %s", ErrInvalidTransition, parent.ID, parent.Status)
	}

	authorized, _, ancReason, aerr := validateAncestorChainTx(ctx, tx, parent)
	if aerr != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, aerr
	}
	if !authorized {
		_ = tx.Rollback()
		return domain.Task{}, false, fmt.Errorf("%w: cannot spawn subtask: %s", ErrInvalidTransition, ancReason)
	}

	sessionID := strings.TrimSpace(in.SessionID)
	if sessionID == "" {
		sessionID = parent.SessionID
	}
	if sessionID == "" {
		sessionID = "default"
	}

	if in.IdempotencyKey != "" {
		var existingID string
		qerr := tx.QueryRowContext(ctx, `SELECT id FROM tasks WHERE session_id = ? AND idempotency_key = ?`, sessionID, in.IdempotencyKey).Scan(&existingID)
		if qerr == nil {
			existingTask, serr := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, existingID))
			if serr != nil {
				_ = tx.Rollback()
				return domain.Task{}, false, serr
			}
			_ = tx.Rollback()
			return existingTask, true, nil
		}
	}

	// Verify depth limit.
	depth := 0
	curID := parent.ID
	for curID != "" && depth <= in.MaxDepth {
		t, gerr := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, curID))
		if gerr != nil {
			_ = tx.Rollback()
			return domain.Task{}, false, gerr
		}
		if t.ParentTaskID == "" {
			break
		}
		depth++
		curID = t.ParentTaskID
	}
	if depth >= in.MaxDepth {
		_ = tx.Rollback()
		return domain.Task{}, false, fmt.Errorf("%w: subtask nesting depth limit (%d) exceeded", ErrInvalidInput, in.MaxDepth)
	}

	var childCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM tasks WHERE parent_task_id = ?`, parent.ID).Scan(&childCount); err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}
	if childCount >= in.MaxChildren {
		_ = tx.Rollback()
		return domain.Task{}, false, fmt.Errorf("%w: subtask count limit (%d per parent) exceeded", ErrInvalidInput, in.MaxChildren)
	}

	root, err := resolveRootTaskTx(ctx, tx, parent.ID)
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}
	ledger, err := ensureBudgetLedgerTx(ctx, tx, root, now)
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}

	// Compute available capacity that this parent can reserve for the new child without double-spending.
	availSteps := ledger.AvailableSteps
	availTools := ledger.AvailableToolCalls
	availTokens := ledger.AvailableTokens
	availCost := ledger.AvailableCostUSD

	var parentReserveKey string
	var parentRemS, parentRemTC int
	var parentRemTok int64
	var parentRemC float64
	carveFromParentReserve := false
	if parent.ID != root.ID {
		rerr := tx.QueryRowContext(ctx, `
			SELECT idempotency_key, rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd
			FROM task_budget_entries
			WHERE task_id = ? AND entry_kind = ? AND settled = 0
			LIMIT 1`, parent.ID, budgetEntryChildReserve,
		).Scan(&parentReserveKey, &parentRemS, &parentRemTC, &parentRemTok, &parentRemC)
		if errors.Is(rerr, sql.ErrNoRows) {
			_ = tx.Rollback()
			return domain.Task{}, false, fmt.Errorf("%w: parent subtask %s has no active budget reservation", ErrBudgetExhausted, parent.ID)
		}
		if rerr != nil {
			_ = tx.Rollback()
			return domain.Task{}, false, rerr
		}
		carveFromParentReserve = true
		availSteps = min(parentRemS, max(0, ledger.MaxSteps-ledger.UsedSteps))
		availTools = min(parentRemTC, max(0, ledger.MaxToolCalls-ledger.UsedToolCalls))
		availTokens = min(parentRemTok, max(int64(0), ledger.MaxTokens-ledger.UsedTokens))
		availCost = math.Min(parentRemC, math.Max(0, ledger.MaxCostUSD-ledger.UsedCostUSD))
	}

	if availSteps <= 0 || availTools <= 0 || availTokens <= 0 || (ledger.MaxCostUSD > 0 && availCost <= costEpsilon) {
		_ = tx.Rollback()
		return domain.Task{}, false, fmt.Errorf("%w: parent remaining tree budget exhausted (avail steps=%d, tool_calls=%d, tokens=%d, cost=%.6f)",
			ErrBudgetExhausted, availSteps, availTools, availTokens, availCost)
	}

	req := in.RequestedBudget
	if req.MaxSteps <= 0 {
		req.MaxSteps = 8
	}
	if req.MaxSteps > 16 {
		req.MaxSteps = 16
	}
	if req.MaxToolCalls <= 0 {
		req.MaxToolCalls = req.MaxSteps * 2
	}
	if req.MaxTokens <= 0 {
		req.MaxTokens = 100000
	}
	if req.MaxCostUSD <= 0 {
		req.MaxCostUSD = 0.5
	}

	childBudget := domain.TaskBudget{
		MaxSteps:     min(req.MaxSteps, availSteps),
		MaxToolCalls: min(req.MaxToolCalls, availTools),
		MaxTokens:    min(req.MaxTokens, availTokens),
		MaxCostUSD:   req.MaxCostUSD,
	}
	if ledger.MaxCostUSD > 0 && childBudget.MaxCostUSD > availCost {
		childBudget.MaxCostUSD = availCost
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = summarizeTitle(in.Goal)
	}
	child := domain.Task{
		ID:                 "task_" + uuid.NewString()[:12],
		SessionID:          sessionID,
		ParentTaskID:       parent.ID,
		Mode:               domain.TaskModeExecution,
		Title:              title,
		Goal:               strings.TrimSpace(in.Goal),
		Constraints:        strings.TrimSpace(in.Constraints),
		AcceptanceCriteria: strings.TrimSpace(in.AcceptanceCriteria),
		NextStep:           "Analyze goal and execute first step",
		Status:             domain.TaskQueued,
		Revision:           1,
		Budget:             childBudget,
		IdempotencyKey:     strings.TrimSpace(in.IdempotencyKey),
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	budgetRaw, _ := json.Marshal(child.Budget)
	usageRaw, _ := json.Marshal(child.Usage)

	_, err = tx.ExecContext(ctx, `
		INSERT INTO tasks(
			id, session_id, parent_task_id, mode, title, goal, constraints, acceptance_criteria,
			next_step, status, revision, active_run_id, error_reason,
			budget_json, usage_json, wakeup_json, idempotency_key, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?, ?, '', ?, ?, ?)`,
		child.ID, child.SessionID, child.ParentTaskID, string(child.Mode), child.Title, child.Goal, child.Constraints,
		child.AcceptanceCriteria, child.NextStep, string(child.Status), child.Revision,
		string(budgetRaw), string(usageRaw), child.IdempotencyKey, nowStr(now), nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}
	if err := insertAcceptanceRulesTx(ctx, tx, child.ID, child.AcceptanceCriteria, now); err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}

	// Persist child budget reservation atomically.
	reserveKey := "reserve:" + child.ID
	_, err = tx.ExecContext(ctx, `
		INSERT INTO task_budget_entries(
			idempotency_key, root_task_id, task_id, parent_task_id, entry_kind,
			steps, tool_calls, tokens, cost_usd,
			rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd, settled,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		reserveKey, root.ID, child.ID, parent.ID, budgetEntryChildReserve,
		childBudget.MaxSteps, childBudget.MaxToolCalls, childBudget.MaxTokens, childBudget.MaxCostUSD,
		childBudget.MaxSteps, childBudget.MaxToolCalls, childBudget.MaxTokens, childBudget.MaxCostUSD,
		nowStr(now), nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}

	if carveFromParentReserve {
		newParentRemC := math.Max(0, parentRemC-childBudget.MaxCostUSD)
		if newParentRemC < costEpsilon {
			newParentRemC = 0
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE task_budget_entries
			SET rem_steps = ?, rem_tool_calls = ?, rem_tokens = ?, rem_cost_usd = ?, updated_at = ?
			WHERE idempotency_key = ?`,
			max(0, parentRemS-childBudget.MaxSteps),
			max(0, parentRemTC-childBudget.MaxToolCalls),
			max(int64(0), parentRemTok-childBudget.MaxTokens),
			newParentRemC,
			nowStr(now),
			parentReserveKey,
		)
		if err != nil {
			_ = tx.Rollback()
			return domain.Task{}, false, err
		}
	} else {
		_, err = tx.ExecContext(ctx, `
			UPDATE task_budget_ledgers
			SET reserved_steps = reserved_steps + ?,
			    reserved_tool_calls = reserved_tool_calls + ?,
			    reserved_tokens = reserved_tokens + ?,
			    reserved_cost_usd = reserved_cost_usd + ?,
			    updated_at = ?
			WHERE root_task_id = ?`,
			childBudget.MaxSteps, childBudget.MaxToolCalls, childBudget.MaxTokens, childBudget.MaxCostUSD,
			nowStr(now), root.ID,
		)
		if err != nil {
			_ = tx.Rollback()
			return domain.Task{}, false, err
		}
	}

	msgEv, err := s.insertMessageTx(ctx, tx, child.SessionID, child.ID, "user", child.Goal, "", "", "", now)
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}
	taskEv, err := s.emitEventTx(tx, child.SessionID, child.ID, "", "task.created", map[string]any{
		"task_id":        child.ID,
		"parent_task_id": child.ParentTaskID,
		"mode":           child.Mode,
		"title":          child.Title,
		"status":         child.Status,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Task{}, false, err
	}
	s.broadcast(msgEv)
	s.broadcast(taskEv)
	return child, false, nil
}

// settleChildReservationTx idempotently settles any active child budget reservation for childID.
// Unused reserved capacity returns to the child's active parent reservation (for multi-depth trees)
// or directly back to the root ledger's available pool.
func settleChildReservationTx(ctx context.Context, tx *sql.Tx, childID string, now time.Time) error {
	var resKey, rootID, parentID string
	var remS, remTC int
	var remTok int64
	var remC float64
	err := tx.QueryRowContext(ctx, `
		SELECT idempotency_key, root_task_id, parent_task_id, rem_steps, rem_tool_calls, rem_tokens, rem_cost_usd
		FROM task_budget_entries
		WHERE task_id = ? AND entry_kind = ? AND settled = 0
		LIMIT 1`, childID, budgetEntryChildReserve,
	).Scan(&resKey, &rootID, &parentID, &remS, &remTC, &remTok, &remC)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE task_budget_entries
		SET rem_steps = 0, rem_tool_calls = 0, rem_tokens = 0, rem_cost_usd = 0, settled = 1, updated_at = ?
		WHERE idempotency_key = ?`, nowStr(now), resKey,
	); err != nil {
		return err
	}

	// If parent is itself a non-root subtask with an unsettled reservation, return unused
	// capacity to parent's reservation (root.reserved stays invariant).
	if parentID != "" && parentID != rootID {
		res, uerr := tx.ExecContext(ctx, `
			UPDATE task_budget_entries
			SET rem_steps = rem_steps + ?,
			    rem_tool_calls = rem_tool_calls + ?,
			    rem_tokens = rem_tokens + ?,
			    rem_cost_usd = rem_cost_usd + ?,
			    updated_at = ?
			WHERE task_id = ? AND entry_kind = ? AND settled = 0`,
			remS, remTC, remTok, remC, nowStr(now), parentID, budgetEntryChildReserve,
		)
		if uerr != nil {
			return uerr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE task_budget_ledgers
		SET reserved_steps = MAX(0, reserved_steps - ?),
		    reserved_tool_calls = MAX(0, reserved_tool_calls - ?),
		    reserved_tokens = MAX(0, reserved_tokens - ?),
		    reserved_cost_usd = CASE WHEN reserved_cost_usd - ? < 1e-9 THEN 0 ELSE reserved_cost_usd - ? END,
		    updated_at = ?
		WHERE root_task_id = ?`,
		remS, remTC, remTok, remC, remC, nowStr(now), rootID,
	)
	return err
}

// reconcileLedgerReservationsTx settles reservations for any terminal or reconcile_pending child
// and recomputes each root ledger's reserved_* directly from active unsettled child_reserve rows
// so crash recovery never leaks or double-counts reservations.
func reconcileLedgerReservationsTx(ctx context.Context, tx *sql.Tx, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT e.task_id
		FROM task_budget_entries e
		INNER JOIN tasks t ON t.id = e.task_id
		WHERE e.entry_kind = ? AND e.settled = 0
		  AND t.status IN ('completed', 'failed', 'cancelled', 'reconcile_pending')`,
		budgetEntryChildReserve,
	)
	if err != nil {
		return err
	}
	var toSettle []string
	for rows.Next() {
		var tid string
		if serr := rows.Scan(&tid); serr != nil {
			_ = rows.Close()
			return serr
		}
		toSettle = append(toSettle, tid)
	}
	_ = rows.Close()
	for _, tid := range toSettle {
		if err := settleChildReservationTx(ctx, tx, tid, now); err != nil {
			return err
		}
	}

	// Recompute root reserved totals from ground truth active reservations.
	_, err = tx.ExecContext(ctx, `
		UPDATE task_budget_ledgers
		SET reserved_steps = COALESCE((
		        SELECT SUM(rem_steps) FROM task_budget_entries
		        WHERE root_task_id = task_budget_ledgers.root_task_id AND entry_kind = 'child_reserve' AND settled = 0
		    ), 0),
		    reserved_tool_calls = COALESCE((
		        SELECT SUM(rem_tool_calls) FROM task_budget_entries
		        WHERE root_task_id = task_budget_ledgers.root_task_id AND entry_kind = 'child_reserve' AND settled = 0
		    ), 0),
		    reserved_tokens = COALESCE((
		        SELECT SUM(rem_tokens) FROM task_budget_entries
		        WHERE root_task_id = task_budget_ledgers.root_task_id AND entry_kind = 'child_reserve' AND settled = 0
		    ), 0),
		    reserved_cost_usd = COALESCE((
		        SELECT SUM(rem_cost_usd) FROM task_budget_entries
		        WHERE root_task_id = task_budget_ledgers.root_task_id AND entry_kind = 'child_reserve' AND settled = 0
		    ), 0),
		    updated_at = ?`, nowStr(now),
	)
	return err
}

func hasAmbiguousSideEffectTx(ctx context.Context, tx *sql.Tx, taskID string) (bool, error) {
	var cnt int
	err := tx.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM tool_invocations
		WHERE task_id = ? AND status IN ('intent', 'running', 'reconcile_pending')`, taskID,
	).Scan(&cnt)
	return cnt > 0, err
}

// cascadeTerminateDescendantsTx stops all non-terminal descendants of ancestorID inside tx.
// It distinguishes:
//   - queued / clean-running descendants -> transitioned to cancelled, reservation settled
//   - side-effect-ambiguous descendants (in-flight intent/running/reconcile_pending tool) ->
//     transitioned/preserved as reconcile_pending so unconfirmed external side effects are never
//     silently discarded or auto-resumed on restart.
func (s *Store) cascadeTerminateDescendantsTx(ctx context.Context, tx *sql.Tx, ancestorID, action, reason string, now time.Time) ([]string, []domain.Event, error) {
	queue := []string{ancestorID}
	var stoppedIDs []string
	var events []domain.Event

	for len(queue) > 0 {
		curParent := queue[0]
		queue = queue[1:]

		rows, err := tx.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE parent_task_id = ?`, curParent)
		if err != nil {
			return nil, nil, err
		}
		var children []domain.Task
		for rows.Next() {
			c, serr := scanTask(rows)
			if serr != nil {
				_ = rows.Close()
				return nil, nil, serr
			}
			children = append(children, c)
		}
		_ = rows.Close()

		for _, c := range children {
			queue = append(queue, c.ID)
			if isTerminalTaskStatus(c.Status) {
				if err := settleChildReservationTx(ctx, tx, c.ID, now); err != nil {
					return nil, nil, err
				}
				continue
			}

			ambiguous, aerr := hasAmbiguousSideEffectTx(ctx, tx, c.ID)
			if aerr != nil {
				return nil, nil, aerr
			}

			if ambiguous || c.Status == domain.TaskReconcilePending {
				// Side-effect-ambiguous descendant: mark reconcile_pending rather than falsely claiming clean cancel.
				wakeup := &domain.WakeupCondition{
					Kind:      "reconcile",
					RefID:     ancestorID,
					Condition: "ancestor_terminated_with_ambiguous_side_effect",
				}
				wakeupRaw, _ := json.Marshal(wakeup)
				c.Status = domain.TaskReconcilePending
				c.ActiveRunID = ""
				c.Wakeup = wakeup
				c.Revision++
				c.NextStep = "Reconcile ambiguous side effect after ancestor stopped"
				c.ErrorReason = reason
				c.UpdatedAt = now
				_, err = tx.ExecContext(ctx, `
					UPDATE tasks SET status = ?, revision = ?, active_run_id = '', next_step = ?, error_reason = ?, wakeup_json = ?, updated_at = ?
					WHERE id = ?`,
					string(c.Status), c.Revision, c.NextStep, c.ErrorReason, string(wakeupRaw), nowStr(now), c.ID,
				)
				if err != nil {
					return nil, nil, err
				}
				_, _ = tx.ExecContext(ctx, `
					UPDATE tool_invocations SET status = ?, error = 'ancestor stopped while side effect unconfirmed', updated_at = ?
					WHERE task_id = ? AND status IN ('intent', 'running')`,
					string(domain.InvocationReconcilePending), nowStr(now), c.ID,
				)
				_, _ = tx.ExecContext(ctx, `UPDATE runs SET status = ?, error = ?, finished_at = ? WHERE task_id = ? AND finished_at = ''`,
					string(domain.RunWaiting), reason, nowStr(now), c.ID)
			} else {
				c.Status = domain.TaskCancelled
				c.ActiveRunID = ""
				c.Wakeup = nil
				c.Revision++
				c.NextStep = reason
				c.ErrorReason = reason
				c.UpdatedAt = now
				_, err = tx.ExecContext(ctx, `
					UPDATE tasks SET status = ?, revision = ?, active_run_id = '', next_step = ?, error_reason = ?, wakeup_json = '', updated_at = ?
					WHERE id = ?`,
					string(c.Status), c.Revision, c.NextStep, c.ErrorReason, nowStr(now), c.ID,
				)
				if err != nil {
					return nil, nil, err
				}
				_, _ = tx.ExecContext(ctx, `UPDATE runs SET status = ?, error = ?, finished_at = ? WHERE task_id = ? AND finished_at = ''`,
					string(domain.RunCancelled), reason, nowStr(now), c.ID)
			}

			if err := settleChildReservationTx(ctx, tx, c.ID, now); err != nil {
				return nil, nil, err
			}
			ev, eerr := s.emitEventTx(tx, c.SessionID, c.ID, "", "task.control", map[string]any{
				"action":         action,
				"parent_task_id": curParent,
				"task":           c,
			})
			if eerr != nil {
				return nil, nil, eerr
			}
			events = append(events, ev)
			stoppedIDs = append(stoppedIDs, c.ID)
		}
	}
	return stoppedIDs, events, nil
}
