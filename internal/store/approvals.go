package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/local/new-agent/internal/domain"
)

const toolApprovalCols = `id, session_id, task_id, run_id, step_id, action_id, tool_name, args_sha256, args_summary, task_title, risk_score, review_reason, review_model, status, decision_note, expires_at, decided_at, consumed_at, created_at, updated_at`

type CreateToolApprovalInput struct {
	ID           string
	SessionID    string
	TaskID       string
	RunID        string
	StepID       string
	ActionID     string
	ToolName     string
	ArgsSHA256   string
	ArgsSummary  string
	TaskTitle    string
	RiskScore    int
	ReviewReason string
	ReviewModel  string
	ExpiresAt    time.Time
	Now          time.Time
}

type ToolApprovalFilter struct {
	Status    string
	TaskID    string
	SessionID string
	Limit     int
}

func scanToolApproval(scanner interface{ Scan(dest ...any) error }) (domain.ToolApproval, error) {
	var a domain.ToolApproval
	var stStr, expStr, decStr, conStr, cStr, uStr string
	err := scanner.Scan(
		&a.ID, &a.SessionID, &a.TaskID, &a.RunID, &a.StepID,
		&a.ActionID, &a.ToolName, &a.ArgsSHA256, &a.ArgsSummary, &a.TaskTitle,
		&a.RiskScore, &a.ReviewReason, &a.ReviewModel, &stStr, &a.DecisionNote,
		&expStr, &decStr, &conStr, &cStr, &uStr,
	)
	if err != nil {
		return domain.ToolApproval{}, err
	}
	a.Status = domain.ToolApprovalStatus(stStr)
	a.ExpiresAt = parseTime(expStr)
	if decStr != "" {
		t := parseTime(decStr)
		a.DecidedAt = &t
	}
	if conStr != "" {
		t := parseTime(conStr)
		a.ConsumedAt = &t
	}
	a.CreatedAt = parseTime(cStr)
	a.UpdatedAt = parseTime(uStr)
	return a, nil
}

func (s *Store) CreateToolApproval(ctx context.Context, in CreateToolApprovalInput) (domain.ToolApproval, error) {
	if strings.TrimSpace(in.TaskID) == "" || strings.TrimSpace(in.ActionID) == "" || strings.TrimSpace(in.ToolName) == "" || strings.TrimSpace(in.ArgsSHA256) == "" {
		return domain.ToolApproval{}, fmt.Errorf("%w: task_id, action_id, tool_name, and args_sha256 are required", ErrInvalidInput)
	}
	now := in.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	exp := in.ExpiresAt.UTC()
	if exp.IsZero() || !exp.After(now) {
		return domain.ToolApproval{}, fmt.Errorf("%w: expires_at must be after created_at", ErrInvalidInput)
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = "apr_" + uuid.NewString()[:12]
	}

	approval := domain.ToolApproval{
		ID:           id,
		SessionID:    strings.TrimSpace(in.SessionID),
		TaskID:       strings.TrimSpace(in.TaskID),
		RunID:        strings.TrimSpace(in.RunID),
		StepID:       strings.TrimSpace(in.StepID),
		ActionID:     strings.TrimSpace(in.ActionID),
		ToolName:     strings.TrimSpace(in.ToolName),
		ArgsSHA256:   strings.TrimSpace(in.ArgsSHA256),
		ArgsSummary:  in.ArgsSummary,
		TaskTitle:    in.TaskTitle,
		RiskScore:    in.RiskScore,
		ReviewReason: in.ReviewReason,
		ReviewModel:  in.ReviewModel,
		Status:       domain.ToolApprovalPending,
		ExpiresAt:    exp,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.ToolApproval{}, err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO tool_approvals(
			id, session_id, task_id, run_id, step_id, action_id, tool_name, args_sha256,
			args_summary, task_title, risk_score, review_reason, review_model, status,
			decision_note, expires_at, decided_at, consumed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, '', '', ?, ?)`,
		approval.ID, approval.SessionID, approval.TaskID, approval.RunID, approval.StepID,
		approval.ActionID, approval.ToolName, approval.ArgsSHA256, approval.ArgsSummary,
		approval.TaskTitle, approval.RiskScore, approval.ReviewReason, approval.ReviewModel,
		string(approval.Status), nowStr(approval.ExpiresAt), nowStr(approval.CreatedAt), nowStr(approval.UpdatedAt),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, err
	}

	ev, err := s.emitEventTx(tx, approval.SessionID, approval.TaskID, approval.RunID, "tool.approval.requested", map[string]any{
		"approval": approval,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ToolApproval{}, err
	}
	s.broadcast(ev)
	return approval, nil
}

func (s *Store) GetToolApproval(ctx context.Context, id string) (domain.ToolApproval, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+toolApprovalCols+` FROM tool_approvals WHERE id = ?`, strings.TrimSpace(id))
	a, err := scanToolApproval(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ToolApproval{}, ErrNotFound
	}
	return a, err
}

func (s *Store) ListToolApprovals(ctx context.Context, filter ToolApprovalFilter) ([]domain.ToolApproval, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	var conds []string
	var args []any
	if st := strings.TrimSpace(strings.ToLower(filter.Status)); st != "" {
		conds = append(conds, "status = ?")
		args = append(args, st)
	}
	if tid := strings.TrimSpace(filter.TaskID); tid != "" {
		conds = append(conds, "task_id = ?")
		args = append(args, tid)
	}
	if sid := strings.TrimSpace(filter.SessionID); sid != "" {
		conds = append(conds, "session_id = ?")
		args = append(args, sid)
	}
	q := `SELECT ` + toolApprovalCols + ` FROM tool_approvals`
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, " AND ")
	}
	q += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.ToolApproval
	for rows.Next() {
		a, err := scanToolApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DecideToolApproval atomically records a human approve or reject decision for a pending approval.
// Expired or already-decided approvals are rejected cleanly without allowing replay.
func (s *Store) DecideToolApproval(ctx context.Context, id string, approve bool, note string, now time.Time) (domain.ToolApproval, error) {
	now = now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	note = strings.TrimSpace(note)
	if runes := []rune(note); len(runes) > 240 {
		note = string(runes[:240])
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.ToolApproval{}, err
	}
	a, err := scanToolApproval(tx.QueryRowContext(ctx, `SELECT `+toolApprovalCols+` FROM tool_approvals WHERE id = ?`, strings.TrimSpace(id)))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.ToolApproval{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, err
	}
	if a.Status != domain.ToolApprovalPending {
		_ = tx.Rollback()
		return a, fmt.Errorf("%w: tool approval %s is already %s", ErrInvalidTransition, a.ID, a.Status)
	}
	if !now.Before(a.ExpiresAt) {
		a.Status = domain.ToolApprovalExpired
		a.DecisionNote = "approval timed out (default deny)"
		a.UpdatedAt = now
		_, err = tx.ExecContext(ctx, `UPDATE tool_approvals SET status = ?, decision_note = ?, updated_at = ? WHERE id = ?`,
			string(a.Status), a.DecisionNote, nowStr(now), a.ID)
		if err != nil {
			_ = tx.Rollback()
			return domain.ToolApproval{}, err
		}
		ev, eerr := s.emitEventTx(tx, a.SessionID, a.TaskID, a.RunID, "tool.approval.expired", map[string]any{"approval": a})
		if eerr != nil {
			_ = tx.Rollback()
			return domain.ToolApproval{}, eerr
		}
		if err := tx.Commit(); err != nil {
			return domain.ToolApproval{}, err
		}
		s.broadcast(ev)
		return a, fmt.Errorf("%w: tool approval %s expired at %s", ErrApprovalExpired, a.ID, a.ExpiresAt.Format(time.RFC3339))
	}

	if approve {
		a.Status = domain.ToolApprovalApproved
	} else {
		a.Status = domain.ToolApprovalRejected
	}
	a.DecisionNote = note
	a.DecidedAt = &now
	a.UpdatedAt = now

	_, err = tx.ExecContext(ctx, `
		UPDATE tool_approvals SET status = ?, decision_note = ?, decided_at = ?, updated_at = ?
		WHERE id = ? AND status = 'pending'`,
		string(a.Status), a.DecisionNote, nowStr(now), nowStr(now), a.ID,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, err
	}
	ev, err := s.emitEventTx(tx, a.SessionID, a.TaskID, a.RunID, "tool.approval.decided", map[string]any{
		"approval": a,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ToolApproval{}, err
	}
	s.broadcast(ev)
	return a, nil
}

// ExpireToolApproval transitions a still-pending approval to expired.
func (s *Store) ExpireToolApproval(ctx context.Context, id string, now time.Time) (domain.ToolApproval, bool, error) {
	now = now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.ToolApproval{}, false, err
	}
	a, err := scanToolApproval(tx.QueryRowContext(ctx, `SELECT `+toolApprovalCols+` FROM tool_approvals WHERE id = ?`, strings.TrimSpace(id)))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.ToolApproval{}, false, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, false, err
	}
	if a.Status != domain.ToolApprovalPending {
		_ = tx.Rollback()
		return a, false, nil
	}

	a.Status = domain.ToolApprovalExpired
	a.DecisionNote = "approval timed out (default deny)"
	a.UpdatedAt = now
	_, err = tx.ExecContext(ctx, `
		UPDATE tool_approvals SET status = ?, decision_note = ?, updated_at = ?
		WHERE id = ? AND status = 'pending'`,
		string(a.Status), a.DecisionNote, nowStr(now), a.ID,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, false, err
	}
	ev, err := s.emitEventTx(tx, a.SessionID, a.TaskID, a.RunID, "tool.approval.expired", map[string]any{
		"approval": a,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ToolApproval{}, false, err
	}
	s.broadcast(ev)
	return a, true, nil
}

// CancelToolApproval revokes a pending or unconsumed approved approval (e.g. on task cancel or disconnect).
func (s *Store) CancelToolApproval(ctx context.Context, id, reason string, now time.Time) (domain.ToolApproval, bool, error) {
	now = now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "cancelled"
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.ToolApproval{}, false, err
	}
	a, err := scanToolApproval(tx.QueryRowContext(ctx, `SELECT `+toolApprovalCols+` FROM tool_approvals WHERE id = ?`, strings.TrimSpace(id)))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.ToolApproval{}, false, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, false, err
	}
	if a.Status != domain.ToolApprovalPending && a.Status != domain.ToolApprovalApproved {
		_ = tx.Rollback()
		return a, false, nil
	}

	a.Status = domain.ToolApprovalCancelled
	a.DecisionNote = reason
	a.UpdatedAt = now
	_, err = tx.ExecContext(ctx, `
		UPDATE tool_approvals SET status = ?, decision_note = ?, updated_at = ?
		WHERE id = ? AND status IN ('pending', 'approved')`,
		string(a.Status), a.DecisionNote, nowStr(now), a.ID,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, false, err
	}
	ev, err := s.emitEventTx(tx, a.SessionID, a.TaskID, a.RunID, "tool.approval.cancelled", map[string]any{
		"approval": a,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ToolApproval{}, false, err
	}
	s.broadcast(ev)
	return a, true, nil
}

// ConsumeToolApproval atomically consumes an approved, unexpired approval strictly bound to
// exact (id, taskID, actionID, toolName, argsSHA256). Any mismatch, expiry, or replay fails closed.
func (s *Store) ConsumeToolApproval(ctx context.Context, id, taskID, actionID, toolName, argsSHA256 string, now time.Time) (domain.ToolApproval, error) {
	now = now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.ToolApproval{}, err
	}
	a, err := scanToolApproval(tx.QueryRowContext(ctx, `SELECT `+toolApprovalCols+` FROM tool_approvals WHERE id = ?`, strings.TrimSpace(id)))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.ToolApproval{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, err
	}
	if a.Status != domain.ToolApprovalApproved || a.ConsumedAt != nil {
		_ = tx.Rollback()
		return a, fmt.Errorf("%w: tool approval %s is not consumable (status=%s)", ErrInvalidTransition, a.ID, a.Status)
	}
	if a.TaskID != taskID || a.ActionID != actionID || a.ToolName != toolName || a.ArgsSHA256 != argsSHA256 {
		_ = tx.Rollback()
		return a, fmt.Errorf("%w: tool approval %s binding mismatch", ErrInvalidTransition, a.ID)
	}
	if !now.Before(a.ExpiresAt) {
		a.Status = domain.ToolApprovalExpired
		a.DecisionNote = "approval expired before consumption"
		a.UpdatedAt = now
		_, err = tx.ExecContext(ctx, `UPDATE tool_approvals SET status = ?, decision_note = ?, updated_at = ? WHERE id = ?`,
			string(a.Status), a.DecisionNote, nowStr(now), a.ID)
		if err != nil {
			_ = tx.Rollback()
			return domain.ToolApproval{}, err
		}
		ev, eerr := s.emitEventTx(tx, a.SessionID, a.TaskID, a.RunID, "tool.approval.expired", map[string]any{"approval": a})
		if eerr != nil {
			_ = tx.Rollback()
			return domain.ToolApproval{}, eerr
		}
		if err := tx.Commit(); err != nil {
			return domain.ToolApproval{}, err
		}
		s.broadcast(ev)
		return a, fmt.Errorf("%w: tool approval %s expired at %s", ErrApprovalExpired, a.ID, a.ExpiresAt.Format(time.RFC3339))
	}

	a.Status = domain.ToolApprovalConsumed
	a.ConsumedAt = &now
	a.UpdatedAt = now
	res, err := tx.ExecContext(ctx, `
		UPDATE tool_approvals SET status = ?, consumed_at = ?, updated_at = ?
		WHERE id = ? AND status = 'approved' AND consumed_at = '' AND task_id = ? AND action_id = ? AND tool_name = ? AND args_sha256 = ?`,
		string(a.Status), nowStr(now), nowStr(now),
		a.ID, taskID, actionID, toolName, argsSHA256,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, err
	}
	rowsAff, _ := res.RowsAffected()
	if rowsAff != 1 {
		_ = tx.Rollback()
		return a, fmt.Errorf("%w: tool approval %s could not be consumed once", ErrInvalidTransition, a.ID)
	}
	ev, err := s.emitEventTx(tx, a.SessionID, a.TaskID, a.RunID, "tool.approval.consumed", map[string]any{
		"approval": a,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.ToolApproval{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ToolApproval{}, err
	}
	s.broadcast(ev)
	return a, nil
}

func (s *Store) cancelPendingApprovalsOnStartupTx(ctx context.Context, tx *sql.Tx, now time.Time) ([]domain.Event, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+toolApprovalCols+` FROM tool_approvals WHERE status IN ('pending', 'approved')`)
	if err != nil {
		return nil, err
	}
	var stale []domain.ToolApproval
	for rows.Next() {
		a, serr := scanToolApproval(rows)
		if serr != nil {
			_ = rows.Close()
			return nil, serr
		}
		stale = append(stale, a)
	}
	_ = rows.Close()
	if len(stale) == 0 {
		return nil, nil
	}

	var events []domain.Event
	for _, a := range stale {
		a.Status = domain.ToolApprovalCancelled
		a.DecisionNote = "cancelled by process restart"
		a.UpdatedAt = now
		_, err := tx.ExecContext(ctx, `
			UPDATE tool_approvals SET status = ?, decision_note = ?, updated_at = ?
			WHERE id = ? AND status IN ('pending', 'approved')`,
			string(a.Status), a.DecisionNote, nowStr(now), a.ID,
		)
		if err != nil {
			return nil, err
		}
		ev, eerr := s.emitEventTx(tx, a.SessionID, a.TaskID, a.RunID, "tool.approval.cancelled", map[string]any{
			"approval": a,
		})
		if eerr == nil {
			events = append(events, ev)
		}
	}
	return events, nil
}
