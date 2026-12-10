package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/local/new-agent/internal/domain"
)

const scheduleCols = `id, session_id, title, cron_expr, goal, constraints, acceptance_criteria, enabled, catchup_policy, last_run_at, next_run_at, last_task_id, created_at, updated_at`

type CreateScheduleInput struct {
	SessionID          string
	Title              string
	CronExpr           string
	Goal               string
	Constraints        string
	AcceptanceCriteria string
	Enabled            bool
	CatchupPolicy      domain.CatchupPolicy
	NextRunAt          *time.Time
}

type UpdateScheduleInput struct {
	Title              *string
	CronExpr           *string
	Goal               *string
	Constraints        *string
	AcceptanceCriteria *string
	Enabled            *bool
	CatchupPolicy      *domain.CatchupPolicy
	NextRunAt          *time.Time
	ClearNextRunAt     bool
}

func scanSchedule(scanner interface{ Scan(dest ...any) error }) (domain.Schedule, error) {
	var sc domain.Schedule
	var enabledInt int
	var policyStr, lastRunStr, nextRunStr, cStr, uStr string
	err := scanner.Scan(
		&sc.ID, &sc.SessionID, &sc.Title, &sc.CronExpr, &sc.Goal,
		&sc.Constraints, &sc.AcceptanceCriteria, &enabledInt, &policyStr,
		&lastRunStr, &nextRunStr, &sc.LastTaskID, &cStr, &uStr,
	)
	if err != nil {
		return domain.Schedule{}, err
	}
	sc.Enabled = enabledInt == 1
	sc.CatchupPolicy = domain.CatchupPolicy(policyStr)
	if sc.CatchupPolicy == "" {
		sc.CatchupPolicy = domain.CatchupSkip
	}
	if lastRunStr != "" {
		t := parseTime(lastRunStr)
		if !t.IsZero() {
			sc.LastRunAt = &t
		}
	}
	if nextRunStr != "" {
		t := parseTime(nextRunStr)
		if !t.IsZero() {
			sc.NextRunAt = &t
		}
	}
	sc.CreatedAt = parseTime(cStr)
	sc.UpdatedAt = parseTime(uStr)
	return sc, nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (s *Store) CreateSchedule(ctx context.Context, in CreateScheduleInput) (domain.Schedule, error) {
	if in.SessionID == "" {
		in.SessionID = "default"
	}
	if _, err := s.EnsureSession(ctx, in.SessionID, ""); err != nil {
		return domain.Schedule{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if in.Title == "" {
		in.Title = summarizeTitle(in.Goal)
	}
	if in.CatchupPolicy == "" {
		in.CatchupPolicy = domain.CatchupSkip
	}

	now := time.Now().UTC()
	sc := domain.Schedule{
		ID:                 "sched_" + uuid.NewString()[:12],
		SessionID:          in.SessionID,
		Title:              in.Title,
		CronExpr:           strings.TrimSpace(in.CronExpr),
		Goal:               strings.TrimSpace(in.Goal),
		Constraints:        strings.TrimSpace(in.Constraints),
		AcceptanceCriteria: strings.TrimSpace(in.AcceptanceCriteria),
		Enabled:            in.Enabled,
		CatchupPolicy:      in.CatchupPolicy,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	nextStr := ""
	if in.NextRunAt != nil && !in.NextRunAt.IsZero() {
		t := in.NextRunAt.UTC()
		sc.NextRunAt = &t
		nextStr = nowStr(t)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Schedule{}, err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO schedules(
			id, session_id, title, cron_expr, goal, constraints, acceptance_criteria,
			enabled, catchup_policy, last_run_at, next_run_at, last_task_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, '', ?, ?)`,
		sc.ID, sc.SessionID, sc.Title, sc.CronExpr, sc.Goal, sc.Constraints, sc.AcceptanceCriteria,
		boolToInt(sc.Enabled), string(sc.CatchupPolicy), nextStr, nowStr(now), nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, err
	}
	ev, err := s.emitEventTx(tx, sc.SessionID, "", "", "schedule.created", map[string]any{
		"schedule": sc,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Schedule{}, err
	}
	s.broadcast(ev)
	return sc, nil
}

func (s *Store) GetSchedule(ctx context.Context, id string) (domain.Schedule, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+scheduleCols+` FROM schedules WHERE id = ?`, id)
	sc, err := scanSchedule(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Schedule{}, ErrNotFound
	}
	return sc, err
}

func (s *Store) ListSchedules(ctx context.Context, sessionID string, enabledOnly bool) ([]domain.Schedule, error) {
	var where []string
	var args []any
	if sessionID != "" {
		where = append(where, "session_id = ?")
		args = append(args, sessionID)
	}
	if enabledOnly {
		where = append(where, "enabled = 1")
	}
	q := `SELECT ` + scheduleCols + ` FROM schedules`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY created_at DESC`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Schedule
	for rows.Next() {
		sc, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

func (s *Store) UpdateSchedule(ctx context.Context, id string, in UpdateScheduleInput) (domain.Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Schedule{}, err
	}
	sc, err := scanSchedule(tx.QueryRowContext(ctx, `SELECT `+scheduleCols+` FROM schedules WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Schedule{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, err
	}

	if in.Title != nil {
		sc.Title = strings.TrimSpace(*in.Title)
	}
	if in.CronExpr != nil {
		sc.CronExpr = strings.TrimSpace(*in.CronExpr)
	}
	if in.Goal != nil {
		sc.Goal = strings.TrimSpace(*in.Goal)
	}
	if in.Constraints != nil {
		sc.Constraints = strings.TrimSpace(*in.Constraints)
	}
	if in.AcceptanceCriteria != nil {
		sc.AcceptanceCriteria = strings.TrimSpace(*in.AcceptanceCriteria)
	}
	if in.Enabled != nil {
		sc.Enabled = *in.Enabled
	}
	if in.CatchupPolicy != nil {
		sc.CatchupPolicy = *in.CatchupPolicy
	}
	if in.ClearNextRunAt {
		sc.NextRunAt = nil
	} else if in.NextRunAt != nil {
		t := in.NextRunAt.UTC()
		sc.NextRunAt = &t
	}
	sc.UpdatedAt = time.Now().UTC()

	nextStr := ""
	if sc.NextRunAt != nil && !sc.NextRunAt.IsZero() {
		nextStr = nowStr(*sc.NextRunAt)
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE schedules
		SET title = ?, cron_expr = ?, goal = ?, constraints = ?, acceptance_criteria = ?,
		    enabled = ?, catchup_policy = ?, next_run_at = ?, updated_at = ?
		WHERE id = ?`,
		sc.Title, sc.CronExpr, sc.Goal, sc.Constraints, sc.AcceptanceCriteria,
		boolToInt(sc.Enabled), string(sc.CatchupPolicy), nextStr, nowStr(sc.UpdatedAt), sc.ID,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, err
	}
	ev, err := s.emitEventTx(tx, sc.SessionID, "", "", "schedule.updated", map[string]any{
		"schedule": sc,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Schedule{}, err
	}
	s.broadcast(ev)
	return sc, nil
}

func (s *Store) DeleteSchedule(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	sc, err := scanSchedule(tx.QueryRowContext(ctx, `SELECT `+scheduleCols+` FROM schedules WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM schedules WHERE id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	ev, err := s.emitEventTx(tx, sc.SessionID, "", "", "schedule.deleted", map[string]any{
		"schedule_id": id,
	})
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.broadcast(ev)
	return nil
}

// AdvanceScheduleNextRun updates next_run_at atomically for initialization or catchup skip.
// When skipped is true, a durable schedule.skipped event is emitted.
func (s *Store) AdvanceScheduleNextRun(ctx context.Context, id string, expectedNext *time.Time, newNext time.Time, skipped bool, reason string) (domain.Schedule, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Schedule{}, false, err
	}
	sc, err := scanSchedule(tx.QueryRowContext(ctx, `SELECT `+scheduleCols+` FROM schedules WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Schedule{}, false, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, false, err
	}
	if !sc.Enabled {
		_ = tx.Rollback()
		return sc, false, nil
	}
	if expectedNext != nil {
		if sc.NextRunAt == nil || !sc.NextRunAt.UTC().Equal(expectedNext.UTC()) {
			_ = tx.Rollback()
			return sc, false, nil
		}
	}

	now := time.Now().UTC()
	nextUTC := newNext.UTC()
	missed := sc.NextRunAt
	sc.NextRunAt = &nextUTC
	sc.UpdatedAt = now

	_, err = tx.ExecContext(ctx, `UPDATE schedules SET next_run_at = ?, updated_at = ? WHERE id = ?`,
		nowStr(nextUTC), nowStr(now), sc.ID)
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, false, err
	}

	var pendingEvents []domain.Event
	if skipped {
		missedStr := ""
		if missed != nil {
			missedStr = nowStr(*missed)
		}
		ev, eerr := s.emitEventTx(tx, sc.SessionID, "", "", "schedule.skipped", map[string]any{
			"schedule_id":    sc.ID,
			"missed_run_at":  missedStr,
			"next_run_at":    nowStr(nextUTC),
			"catchup_policy": sc.CatchupPolicy,
			"reason":         reason,
		})
		if eerr != nil {
			_ = tx.Rollback()
			return domain.Schedule{}, false, eerr
		}
		pendingEvents = append(pendingEvents, ev)
	}
	if err := tx.Commit(); err != nil {
		return domain.Schedule{}, false, err
	}
	for _, pev := range pendingEvents {
		s.broadcast(pev)
	}
	return sc, true, nil
}

// TriggerScheduleRun atomically checks that an enabled schedule is due at triggeredAt,
// creates its persistent Task + initial user Message with a deterministic slot idempotency key,
// advances last_run_at / next_run_at / last_task_id, and emits durable events in a single transaction.
// Returns created=true only when a brand-new task was inserted.
func (s *Store) TriggerScheduleRun(
	ctx context.Context,
	scheduleID string,
	scheduledAt, triggeredAt, nextRunAt time.Time,
	catchup bool,
) (domain.Schedule, domain.Task, bool, error) {
	scCheck, err := s.GetSchedule(ctx, scheduleID)
	if err != nil {
		return domain.Schedule{}, domain.Task{}, false, err
	}
	sessionID := scCheck.SessionID
	if sessionID == "" {
		sessionID = "default"
	}
	if _, err := s.EnsureSession(ctx, sessionID, ""); err != nil {
		return domain.Schedule{}, domain.Task{}, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Schedule{}, domain.Task{}, false, err
	}
	sc, err := scanSchedule(tx.QueryRowContext(ctx, `SELECT `+scheduleCols+` FROM schedules WHERE id = ?`, scheduleID))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Schedule{}, domain.Task{}, false, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, domain.Task{}, false, err
	}
	if !sc.Enabled {
		_ = tx.Rollback()
		return sc, domain.Task{}, false, nil
	}
	// Fence: only fire if next_run_at is still due (<= triggeredAt) and matches the expected slot.
	trigUTC := triggeredAt.UTC()
	schedUTC := scheduledAt.UTC()
	nextUTC := nextRunAt.UTC()
	if sc.NextRunAt == nil || sc.NextRunAt.UTC().After(trigUTC) || !sc.NextRunAt.UTC().Equal(schedUTC) {
		_ = tx.Rollback()
		return sc, domain.Task{}, false, nil
	}
	if sc.SessionID == "" {
		sc.SessionID = "default"
	}

	idemKey := fmt.Sprintf("schedule:%s:%d", sc.ID, schedUTC.Unix())
	var existingTaskID string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM tasks WHERE session_id = ? AND idempotency_key = ?`,
		sc.SessionID, idemKey,
	).Scan(&existingTaskID)

	if err == nil && existingTaskID != "" {
		// Task for this schedule slot already exists; advance pointers idempotently without creating a duplicate task.
		existingTask, terr := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, existingTaskID))
		if terr != nil {
			_ = tx.Rollback()
			return domain.Schedule{}, domain.Task{}, false, terr
		}
		sc.LastRunAt = &trigUTC
		sc.NextRunAt = &nextUTC
		sc.LastTaskID = existingTask.ID
		sc.UpdatedAt = trigUTC
		if _, err := tx.ExecContext(ctx,
			`UPDATE schedules SET last_run_at = ?, next_run_at = ?, last_task_id = ?, updated_at = ? WHERE id = ?`,
			nowStr(trigUTC), nowStr(nextUTC), existingTask.ID, nowStr(trigUTC), sc.ID,
		); err != nil {
			_ = tx.Rollback()
			return domain.Schedule{}, domain.Task{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return domain.Schedule{}, domain.Task{}, false, err
		}
		return sc, existingTask, false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Schedule{}, domain.Task{}, false, err
	}

	budget := domain.TaskBudget{
		MaxSteps:     16,
		MaxToolCalls: 32,
		MaxTokens:    200000,
		MaxCostUSD:   1.0,
	}
	task := domain.Task{
		ID:                 "task_" + uuid.NewString()[:12],
		SessionID:          sc.SessionID,
		Mode:               domain.TaskModeExecution,
		Title:              sc.Title,
		Goal:               sc.Goal,
		Constraints:        sc.Constraints,
		AcceptanceCriteria: sc.AcceptanceCriteria,
		NextStep:           "Analyze scheduled goal and execute first step",
		Status:             domain.TaskQueued,
		Revision:           1,
		Budget:             budget,
		IdempotencyKey:     idemKey,
		CreatedAt:          trigUTC,
		UpdatedAt:          trigUTC,
	}
	budgetRaw, _ := json.Marshal(task.Budget)
	usageRaw, _ := json.Marshal(task.Usage)

	_, err = tx.ExecContext(ctx, `
		INSERT INTO tasks(
			id, session_id, parent_task_id, mode, title, goal, constraints, acceptance_criteria,
			next_step, status, revision, active_run_id, error_reason,
			budget_json, usage_json, wakeup_json, idempotency_key, created_at, updated_at
		) VALUES (?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?, ?, '', ?, ?, ?)`,
		task.ID, task.SessionID, string(task.Mode), task.Title, task.Goal, task.Constraints,
		task.AcceptanceCriteria, task.NextStep, string(task.Status), task.Revision,
		string(budgetRaw), string(usageRaw), task.IdempotencyKey, nowStr(trigUTC), nowStr(trigUTC),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, domain.Task{}, false, err
	}
	if err := insertAcceptanceRulesTx(ctx, tx, task.ID, task.AcceptanceCriteria, trigUTC); err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, domain.Task{}, false, err
	}
	_, _ = tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, nowStr(trigUTC), task.SessionID)

	sc.LastRunAt = &trigUTC
	sc.NextRunAt = &nextUTC
	sc.LastTaskID = task.ID
	sc.UpdatedAt = trigUTC
	_, err = tx.ExecContext(ctx,
		`UPDATE schedules SET last_run_at = ?, next_run_at = ?, last_task_id = ?, updated_at = ? WHERE id = ?`,
		nowStr(trigUTC), nowStr(nextUTC), task.ID, nowStr(trigUTC), sc.ID,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, domain.Task{}, false, err
	}

	var pendingEvents []domain.Event
	evTask, err := s.emitEventTx(tx, task.SessionID, task.ID, "", "task.created", map[string]any{
		"task_id":     task.ID,
		"title":       task.Title,
		"status":      task.Status,
		"schedule_id": sc.ID,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, domain.Task{}, false, err
	}
	evMsg, err := s.insertMessageTx(ctx, tx, task.SessionID, task.ID, "user", task.Goal, "", "", "", trigUTC)
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, domain.Task{}, false, err
	}
	evSched, err := s.emitEventTx(tx, sc.SessionID, task.ID, "", "schedule.triggered", map[string]any{
		"schedule":     sc,
		"task_id":      task.ID,
		"scheduled_at": nowStr(schedUTC),
		"triggered_at": nowStr(trigUTC),
		"catchup":      catchup,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Schedule{}, domain.Task{}, false, err
	}
	pendingEvents = append(pendingEvents, evTask, evMsg, evSched)

	if err := tx.Commit(); err != nil {
		return domain.Schedule{}, domain.Task{}, false, err
	}
	for _, pev := range pendingEvents {
		s.broadcast(pev)
	}
	return sc, task, true, nil
}
