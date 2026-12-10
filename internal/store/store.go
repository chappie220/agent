package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/local/new-agent/internal/domain"
	_ "modernc.org/sqlite"
)

var (
	ErrNotFound         = errors.New("not found")
	ErrRevisionConflict = errors.New("task revision conflict")
)

type Store struct {
	db           *sql.DB
	artifactsDir string
	mu           sync.Mutex // serializes SQLite write transactions cleanly inside single-process monolith
	subscribers  map[int]chan domain.Event
	subMu        sync.RWMutex
	nextSubID    int
}

func Open(dbPath, artifactsDir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		return nil, fmt.Errorf("mkdir db dir: %w", err)
	}
	if err := os.MkdirAll(artifactsDir, 0o750); err != nil {
		return nil, fmt.Errorf("mkdir artifacts dir: %w", err)
	}

	dsn := dbPath + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)

	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("configure pragmas: %w", err)
	}
	if err := applyMigrations(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	s := &Store{
		db:           db,
		artifactsDir: artifactsDir,
		subscribers:  make(map[int]chan domain.Event),
	}
	return s, nil
}

func (s *Store) Close() error {
	s.subMu.Lock()
	for id, ch := range s.subscribers {
		close(ch)
		delete(s.subscribers, id)
	}
	s.subMu.Unlock()
	return s.db.Close()
}

func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) Subscribe() (int, <-chan domain.Event) {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	s.nextSubID++
	id := s.nextSubID
	ch := make(chan domain.Event, 64)
	s.subscribers[id] = ch
	return id, ch
}

func (s *Store) Unsubscribe(id int) {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	if ch, ok := s.subscribers[id]; ok {
		close(ch)
		delete(s.subscribers, id)
	}
}

func (s *Store) broadcast(ev domain.Event) {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	for _, ch := range s.subscribers {
		select {
		case ch <- ev:
		default:
			// Slow consumer; SSE client can catch up via Last-Event-ID / snapshot.
		}
	}
}

func nowStr(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(v string) time.Time {
	if v == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		t2, _ := time.Parse(time.RFC3339, v)
		return t2
	}
	return t
}

func (s *Store) emitEventTx(tx *sql.Tx, sessionID, taskID, runID, evType string, payload any) (domain.Event, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte("{}")
	}
	now := time.Now().UTC()
	res, err := tx.Exec(
		`INSERT INTO events(session_id, task_id, run_id, type, payload_json, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		sessionID, taskID, runID, evType, string(raw), nowStr(now),
	)
	if err != nil {
		return domain.Event{}, err
	}
	seq, _ := res.LastInsertId()
	return domain.Event{
		Seq:         seq,
		SessionID:   sessionID,
		TaskID:      taskID,
		RunID:       runID,
		Type:        evType,
		PayloadJSON: raw,
		CreatedAt:   now,
	}, nil
}

func (s *Store) EnsureSession(ctx context.Context, id, title string) (domain.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if id == "" {
		id = "default"
	}
	if title == "" {
		title = "Main Session"
	}
	var existing domain.Session
	var cStr, uStr string
	err := s.db.QueryRowContext(ctx, `SELECT id, title, created_at, updated_at FROM sessions WHERE id = ?`, id).
		Scan(&existing.ID, &existing.Title, &cStr, &uStr)
	if err == nil {
		existing.CreatedAt = parseTime(cStr)
		existing.UpdatedAt = parseTime(uStr)
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.Session{}, err
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO sessions(id, title, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		id, title, nowStr(now), nowStr(now),
	)
	if err != nil {
		return domain.Session{}, err
	}
	return domain.Session{ID: id, Title: title, CreatedAt: now, UpdatedAt: now}, nil
}

func (s *Store) ListSessions(ctx context.Context) ([]domain.Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, title, created_at, updated_at FROM sessions ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Session
	for rows.Next() {
		var sess domain.Session
		var cStr, uStr string
		if err := rows.Scan(&sess.ID, &sess.Title, &cStr, &uStr); err != nil {
			return nil, err
		}
		sess.CreatedAt = parseTime(cStr)
		sess.UpdatedAt = parseTime(uStr)
		out = append(out, sess)
	}
	return out, rows.Err()
}

type CreateTaskInput struct {
	SessionID          string
	ParentTaskID       string
	Title              string
	Goal               string
	Constraints        string
	AcceptanceCriteria string
	NextStep           string
	Budget             domain.TaskBudget
	IdempotencyKey     string
}

func (s *Store) CreateTask(ctx context.Context, in CreateTaskInput) (domain.Task, bool, error) {
	if _, err := s.EnsureSession(ctx, in.SessionID, ""); err != nil {
		return domain.Task{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if in.SessionID == "" {
		in.SessionID = "default"
	}
	if in.IdempotencyKey != "" {
		var existingID string
		err := s.db.QueryRowContext(ctx,
			`SELECT id FROM tasks WHERE session_id = ? AND idempotency_key = ?`,
			in.SessionID, in.IdempotencyKey,
		).Scan(&existingID)
		if err == nil {
			t, err := s.getTaskLocked(ctx, existingID)
			return t, true, err
		}
	}

	if in.Budget.MaxSteps <= 0 {
		in.Budget.MaxSteps = 16
	}
	if in.Budget.MaxToolCalls <= 0 {
		in.Budget.MaxToolCalls = 32
	}
	if in.Budget.MaxTokens <= 0 {
		in.Budget.MaxTokens = 200000
	}
	if in.Budget.MaxCostUSD <= 0 {
		in.Budget.MaxCostUSD = 1.0
	}
	if in.Title == "" {
		in.Title = summarizeTitle(in.Goal)
	}
	if in.NextStep == "" {
		in.NextStep = "Analyze goal and execute first step"
	}

	now := time.Now().UTC()
	task := domain.Task{
		ID:                 "task_" + uuid.NewString()[:12],
		SessionID:          in.SessionID,
		ParentTaskID:       in.ParentTaskID,
		Title:              in.Title,
		Goal:               in.Goal,
		Constraints:        in.Constraints,
		AcceptanceCriteria: in.AcceptanceCriteria,
		NextStep:           in.NextStep,
		Status:             domain.TaskQueued,
		Revision:           1,
		Budget:             in.Budget,
		IdempotencyKey:     in.IdempotencyKey,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	budgetRaw, _ := json.Marshal(task.Budget)
	usageRaw, _ := json.Marshal(task.Usage)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Task{}, false, err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO tasks(
			id, session_id, parent_task_id, title, goal, constraints, acceptance_criteria,
			next_step, status, revision, active_run_id, error_reason,
			budget_json, usage_json, wakeup_json, idempotency_key, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?, ?, '', ?, ?, ?)`,
		task.ID, task.SessionID, task.ParentTaskID, task.Title, task.Goal, task.Constraints,
		task.AcceptanceCriteria, task.NextStep, string(task.Status), task.Revision,
		string(budgetRaw), string(usageRaw), task.IdempotencyKey, nowStr(now), nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}
	_, _ = tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, nowStr(now), task.SessionID)

	ev, err := s.emitEventTx(tx, task.SessionID, task.ID, "", "task.created", map[string]any{
		"task_id": task.ID,
		"title":   task.Title,
		"status":  task.Status,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Task{}, false, err
	}
	s.broadcast(ev)
	return task, false, nil
}

func summarizeTitle(goal string) string {
	g := strings.TrimSpace(goal)
	runes := []rune(g)
	if len(runes) <= 48 {
		return g
	}
	return string(runes[:48]) + "..."
}

func scanTask(scanner interface{ Scan(dest ...any) error }) (domain.Task, error) {
	var t domain.Task
	var statusStr, budgetStr, usageStr, wakeupStr, cStr, uStr string
	err := scanner.Scan(
		&t.ID, &t.SessionID, &t.ParentTaskID, &t.Title, &t.Goal, &t.Constraints,
		&t.AcceptanceCriteria, &t.NextStep, &statusStr, &t.Revision, &t.ActiveRunID,
		&t.ErrorReason, &budgetStr, &usageStr, &wakeupStr, &t.IdempotencyKey, &cStr, &uStr,
	)
	if err != nil {
		return domain.Task{}, err
	}
	t.Status = domain.TaskStatus(statusStr)
	_ = json.Unmarshal([]byte(budgetStr), &t.Budget)
	_ = json.Unmarshal([]byte(usageStr), &t.Usage)
	if wakeupStr != "" {
		var w domain.WakeupCondition
		if json.Unmarshal([]byte(wakeupStr), &w) == nil && w.Kind != "" {
			t.Wakeup = &w
		}
	}
	t.CreatedAt = parseTime(cStr)
	t.UpdatedAt = parseTime(uStr)
	return t, nil
}

const taskCols = `id, session_id, parent_task_id, title, goal, constraints, acceptance_criteria, next_step, status, revision, active_run_id, error_reason, budget_json, usage_json, wakeup_json, idempotency_key, created_at, updated_at`

func (s *Store) getTaskLocked(ctx context.Context, id string) (domain.Task, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, id)
	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Task{}, ErrNotFound
	}
	return t, err
}

func (s *Store) GetTask(ctx context.Context, id string) (domain.Task, error) {
	return s.getTaskLocked(ctx, id)
}

func (s *Store) ListTasks(ctx context.Context, sessionID string) ([]domain.Task, error) {
	var rows *sql.Rows
	var err error
	if sessionID != "" {
		rows, err = s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE session_id = ? ORDER BY created_at DESC`, sessionID)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks ORDER BY created_at DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) AppendMessage(ctx context.Context, sessionID, taskID, role, content, toolCallsJSON, toolCallID, toolName string) (domain.Message, error) {
	if _, err := s.EnsureSession(ctx, sessionID, ""); err != nil {
		return domain.Message{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sessionID == "" {
		sessionID = "default"
	}
	now := time.Now().UTC()
	msg := domain.Message{
		ID:            "msg_" + uuid.NewString()[:12],
		SessionID:     sessionID,
		TaskID:        taskID,
		Role:          role,
		Content:       content,
		ToolCallsJSON: toolCallsJSON,
		ToolCallID:    toolCallID,
		ToolName:      toolName,
		CreatedAt:     now,
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Message{}, err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO messages(id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.SessionID, msg.TaskID, msg.Role, msg.Content, msg.ToolCallsJSON, msg.ToolCallID, msg.ToolName, nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Message{}, err
	}
	ev, err := s.emitEventTx(tx, msg.SessionID, msg.TaskID, "", "message.appended", map[string]any{
		"message": msg,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Message{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Message{}, err
	}
	s.broadcast(ev)
	return msg, nil
}

func (s *Store) ListMessages(ctx context.Context, sessionID string, limit int) ([]domain.Message, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at
		FROM messages WHERE session_id = ? ORDER BY created_at ASC LIMIT ?`, sessionID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Message
	for rows.Next() {
		var m domain.Message
		var cStr string
		if err := rows.Scan(&m.ID, &m.SessionID, &m.TaskID, &m.Role, &m.Content, &m.ToolCallsJSON, &m.ToolCallID, &m.ToolName, &cStr); err != nil {
			return nil, err
		}
		m.CreatedAt = parseTime(cStr)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) ListMessagesByTask(ctx context.Context, taskID string, limit int) ([]domain.Message, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at
		FROM messages WHERE task_id = ? ORDER BY created_at ASC LIMIT ?`, taskID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Message
	for rows.Next() {
		var m domain.Message
		var cStr string
		if err := rows.Scan(&m.ID, &m.SessionID, &m.TaskID, &m.Role, &m.Content, &m.ToolCallsJSON, &m.ToolCallID, &m.ToolName, &cStr); err != nil {
			return nil, err
		}
		m.CreatedAt = parseTime(cStr)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) ListRuns(ctx context.Context, taskID string) ([]domain.Run, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, task_id, session_id, attempt_no, revision, status, error, started_at, finished_at
		FROM runs WHERE task_id = ? ORDER BY attempt_no ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Run
	for rows.Next() {
		var r domain.Run
		var stStr, startStr, finStr string
		if err := rows.Scan(&r.ID, &r.TaskID, &r.SessionID, &r.AttemptNo, &r.Revision, &stStr, &r.Error, &startStr, &finStr); err != nil {
			return nil, err
		}
		r.Status = domain.RunStatus(stStr)
		r.StartedAt = parseTime(startStr)
		if finStr != "" {
			ft := parseTime(finStr)
			r.FinishedAt = &ft
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) StartRun(ctx context.Context, taskID string, expectedRev int64) (domain.Run, domain.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Run{}, domain.Task{}, err
	}
	row := tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, taskID)
	task, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Run{}, domain.Task{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.Run{}, domain.Task{}, err
	}
	if expectedRev > 0 && task.Revision != expectedRev {
		_ = tx.Rollback()
		return domain.Run{}, domain.Task{}, ErrRevisionConflict
	}
	if task.Status == domain.TaskPaused || task.Status == domain.TaskCancelled || task.Status == domain.TaskCancelling || task.Status == domain.TaskCompleted {
		_ = tx.Rollback()
		return domain.Run{}, task, fmt.Errorf("task in terminal/halted status %s", task.Status)
	}

	var maxAttempt int
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(attempt_no), 0) FROM runs WHERE task_id = ?`, taskID).Scan(&maxAttempt)

	now := time.Now().UTC()
	newRev := task.Revision + 1
	run := domain.Run{
		ID:        "run_" + uuid.NewString()[:12],
		TaskID:    task.ID,
		SessionID: task.SessionID,
		AttemptNo: maxAttempt + 1,
		Revision:  newRev,
		Status:    domain.RunRunning,
		StartedAt: now,
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO runs(id, task_id, session_id, attempt_no, revision, status, error, started_at, finished_at)
		VALUES (?, ?, ?, ?, ?, ?, '', ?, '')`,
		run.ID, run.TaskID, run.SessionID, run.AttemptNo, run.Revision, string(run.Status), nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Run{}, domain.Task{}, err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE tasks SET status = ?, revision = ?, active_run_id = ?, wakeup_json = '', updated_at = ?
		WHERE id = ?`,
		string(domain.TaskRunning), newRev, run.ID, nowStr(now), task.ID,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Run{}, domain.Task{}, err
	}
	task.Status = domain.TaskRunning
	task.Revision = newRev
	task.ActiveRunID = run.ID
	task.Wakeup = nil
	task.UpdatedAt = now

	ev, err := s.emitEventTx(tx, task.SessionID, task.ID, run.ID, "run.started", map[string]any{
		"run":  run,
		"task": task,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Run{}, domain.Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Run{}, domain.Task{}, err
	}
	s.broadcast(ev)
	return run, task, nil
}

func (s *Store) UpdateTaskFromRun(
	ctx context.Context,
	taskID, runID string,
	expectedRev int64,
	status domain.TaskStatus,
	nextStep, errorReason string,
	usage domain.TaskUsage,
	wakeup *domain.WakeupCondition,
) (domain.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Task{}, err
	}
	task, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, taskID))
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, err
	}
	// Fencing: late run updates cannot overwrite newer revisions or user-halted tasks.
	if task.Revision != expectedRev || (task.ActiveRunID != "" && task.ActiveRunID != runID) {
		_ = tx.Rollback()
		return domain.Task{}, ErrRevisionConflict
	}
	if task.Status == domain.TaskCancelled || task.Status == domain.TaskCancelling || task.Status == domain.TaskPaused {
		if status != domain.TaskCancelled && status != domain.TaskPaused {
			_ = tx.Rollback()
			return domain.Task{}, ErrRevisionConflict
		}
	}

	now := time.Now().UTC()
	newRev := task.Revision + 1
	usageRaw, _ := json.Marshal(usage)
	wakeupStr := ""
	if wakeup != nil && wakeup.Kind != "" {
		b, _ := json.Marshal(wakeup)
		wakeupStr = string(b)
	}
	activeRun := runID
	if status == domain.TaskCompleted || status == domain.TaskFailed || status == domain.TaskCancelled || status == domain.TaskPaused || status == domain.TaskWaiting || status == domain.TaskQueued {
		activeRun = ""
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE tasks SET status = ?, revision = ?, active_run_id = ?, next_step = ?, error_reason = ?, usage_json = ?, wakeup_json = ?, updated_at = ?
		WHERE id = ?`,
		string(status), newRev, activeRun, nextStep, errorReason, string(usageRaw), wakeupStr, nowStr(now), taskID,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, err
	}
	if activeRun == "" && runID != "" {
		runStatus := domain.RunCompleted
		switch status {
		case domain.TaskFailed:
			runStatus = domain.RunFailed
		case domain.TaskCancelled:
			runStatus = domain.RunCancelled
		case domain.TaskPaused:
			runStatus = domain.RunPaused
		case domain.TaskWaiting, domain.TaskQueued:
			runStatus = domain.RunWaiting
		}
		_, _ = tx.ExecContext(ctx, `UPDATE runs SET status = ?, error = ?, finished_at = ? WHERE id = ?`,
			string(runStatus), errorReason, nowStr(now), runID)
	}

	task.Status = status
	task.Revision = newRev
	task.ActiveRunID = activeRun
	task.NextStep = nextStep
	task.ErrorReason = errorReason
	task.Usage = usage
	task.Wakeup = wakeup
	task.UpdatedAt = now

	ev, err := s.emitEventTx(tx, task.SessionID, task.ID, runID, "task.updated", map[string]any{
		"task": task,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Task{}, err
	}
	s.broadcast(ev)
	return task, nil
}

func (s *Store) ApplyUserControl(ctx context.Context, taskID, action, instruction string) (domain.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Task{}, err
	}
	task, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Task{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, err
	}
	now := time.Now().UTC()
	newRev := task.Revision + 1

	switch action {
	case "pause":
		if task.Status == domain.TaskCompleted || task.Status == domain.TaskCancelled {
			_ = tx.Rollback()
			return task, nil
		}
		task.Status = domain.TaskPaused
		task.ActiveRunID = ""
		task.NextStep = "Paused by user"
	case "resume":
		if task.Status == domain.TaskCompleted || task.Status == domain.TaskCancelled {
			_ = tx.Rollback()
			return task, fmt.Errorf("cannot resume %s task", task.Status)
		}
		task.Status = domain.TaskQueued
		task.ErrorReason = ""
		task.Wakeup = nil
		if instruction != "" {
			task.Constraints = strings.TrimSpace(task.Constraints + "\nUser update: " + instruction)
			task.NextStep = "Incorporate user instruction: " + instruction
		}
	case "cancel":
		if task.Status == domain.TaskCompleted || task.Status == domain.TaskCancelled {
			_ = tx.Rollback()
			return task, nil
		}
		task.Status = domain.TaskCancelled
		task.ActiveRunID = ""
		task.NextStep = "Cancelled by user"
	case "steer":
		if instruction != "" {
			if task.Constraints == "" {
				task.Constraints = "User steering: " + instruction
			} else {
				task.Constraints = task.Constraints + "\nUser steering: " + instruction
			}
			task.NextStep = "Follow user steering: " + instruction
		}
		if task.Status == domain.TaskFailed || task.Status == domain.TaskPaused || task.Status == domain.TaskWaiting {
			task.Status = domain.TaskQueued
			task.ErrorReason = ""
		}
	default:
		_ = tx.Rollback()
		return domain.Task{}, fmt.Errorf("unknown action %q", action)
	}

	task.Revision = newRev
	task.UpdatedAt = now
	_, err = tx.ExecContext(ctx, `
		UPDATE tasks SET status = ?, revision = ?, active_run_id = ?, constraints = ?, next_step = ?, error_reason = ?, wakeup_json = '', updated_at = ?
		WHERE id = ?`,
		string(task.Status), task.Revision, task.ActiveRunID, task.Constraints, task.NextStep, task.ErrorReason, nowStr(now), task.ID,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, err
	}
	if task.Status == domain.TaskCancelled || task.Status == domain.TaskPaused {
		_, _ = tx.ExecContext(ctx, `UPDATE runs SET status = ?, finished_at = ? WHERE task_id = ? AND finished_at = ''`,
			string(task.Status), nowStr(now), task.ID)
	}
	ev, err := s.emitEventTx(tx, task.SessionID, task.ID, "", "task.control", map[string]any{
		"action":      action,
		"instruction": instruction,
		"task":        task,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Task{}, err
	}
	s.broadcast(ev)
	return task, nil
}

func (s *Store) AddStep(ctx context.Context, taskID, runID, kind, title, status, summary, nextStep string) (domain.Step, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Step{}, err
	}
	var maxSeq int
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM steps WHERE task_id = ?`, taskID).Scan(&maxSeq)
	var sessionID string
	_ = tx.QueryRowContext(ctx, `SELECT session_id FROM tasks WHERE id = ?`, taskID).Scan(&sessionID)
	now := time.Now().UTC()
	step := domain.Step{
		ID:        "step_" + uuid.NewString()[:12],
		TaskID:    taskID,
		RunID:     runID,
		Seq:       maxSeq + 1,
		Kind:      kind,
		Title:     title,
		Status:    status,
		Summary:   summary,
		NextStep:  nextStep,
		CreatedAt: now,
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO steps(id, task_id, run_id, seq, kind, title, status, summary, next_step, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		step.ID, step.TaskID, step.RunID, step.Seq, step.Kind, step.Title, step.Status, step.Summary, step.NextStep, nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Step{}, err
	}
	ev, err := s.emitEventTx(tx, sessionID, taskID, runID, "step.recorded", map[string]any{
		"step": step,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Step{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Step{}, err
	}
	s.broadcast(ev)
	return step, nil
}

func (s *Store) ListSteps(ctx context.Context, taskID string) ([]domain.Step, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, task_id, run_id, seq, kind, title, status, summary, next_step, created_at
		FROM steps WHERE task_id = ? ORDER BY seq ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Step
	for rows.Next() {
		var st domain.Step
		var cStr string
		if err := rows.Scan(&st.ID, &st.TaskID, &st.RunID, &st.Seq, &st.Kind, &st.Title, &st.Status, &st.Summary, &st.NextStep, &cStr); err != nil {
			return nil, err
		}
		st.CreatedAt = parseTime(cStr)
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *Store) RecordInvocationIntent(ctx context.Context, inv domain.ToolInvocation) (domain.ToolInvocation, *domain.ToolInvocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Idempotency check across runs/restarts by stable action_id.
	var existing domain.ToolInvocation
	var artRaw, cStr, uStr, stStr string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, action_id, attempt_id, task_id, run_id, step_id, tool_name, args_json, status, result_json, error, artifact_ids_json, reconcile_key, created_at, updated_at
		FROM tool_invocations WHERE action_id = ? AND status IN ('succeeded', 'reconcile_pending', 'running')
		ORDER BY created_at DESC LIMIT 1`, inv.ActionID,
	).Scan(&existing.ID, &existing.ActionID, &existing.AttemptID, &existing.TaskID, &existing.RunID, &existing.StepID,
		&existing.ToolName, &existing.ArgsJSON, &stStr, &existing.ResultJSON, &existing.Error, &artRaw, &existing.ReconcileKey, &cStr, &uStr)
	if err == nil {
		existing.Status = domain.InvocationStatus(stStr)
		_ = json.Unmarshal([]byte(artRaw), &existing.ArtifactIDs)
		existing.CreatedAt = parseTime(cStr)
		existing.UpdatedAt = parseTime(uStr)
		return existing, &existing, nil
	}

	now := time.Now().UTC()
	if inv.ID == "" {
		inv.ID = "inv_" + uuid.NewString()[:12]
	}
	if inv.AttemptID == "" {
		inv.AttemptID = "att_" + uuid.NewString()[:10]
	}
	if inv.ActionID == "" {
		inv.ActionID = "act_" + uuid.NewString()[:12]
	}
	inv.Status = domain.InvocationIntent
	inv.CreatedAt = now
	inv.UpdatedAt = now
	artJSON, _ := json.Marshal(inv.ArtifactIDs)

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO tool_invocations(
			id, action_id, attempt_id, task_id, run_id, step_id, tool_name, args_json, status, result_json, error, artifact_ids_json, reconcile_key, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?, ?, ?, ?)`,
		inv.ID, inv.ActionID, inv.AttemptID, inv.TaskID, inv.RunID, inv.StepID, inv.ToolName, inv.ArgsJSON,
		string(inv.Status), string(artJSON), inv.ReconcileKey, nowStr(now), nowStr(now),
	)
	if err != nil {
		return domain.ToolInvocation{}, nil, err
	}
	return inv, nil, nil
}

func (s *Store) CompleteInvocation(ctx context.Context, invID string, status domain.InvocationStatus, resultJSON, errMsg string, artifactIDs []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	artJSON, _ := json.Marshal(artifactIDs)
	_, err := s.db.ExecContext(ctx, `
		UPDATE tool_invocations SET status = ?, result_json = ?, error = ?, artifact_ids_json = ?, updated_at = ?
		WHERE id = ?`,
		string(status), resultJSON, errMsg, string(artJSON), nowStr(now), invID,
	)
	return err
}

func (s *Store) ListInvocations(ctx context.Context, taskID string) ([]domain.ToolInvocation, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, action_id, attempt_id, task_id, run_id, step_id, tool_name, args_json, status, result_json, error, artifact_ids_json, reconcile_key, created_at, updated_at
		FROM tool_invocations WHERE task_id = ? ORDER BY created_at ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ToolInvocation
	for rows.Next() {
		var inv domain.ToolInvocation
		var stStr, artRaw, cStr, uStr string
		if err := rows.Scan(&inv.ID, &inv.ActionID, &inv.AttemptID, &inv.TaskID, &inv.RunID, &inv.StepID,
			&inv.ToolName, &inv.ArgsJSON, &stStr, &inv.ResultJSON, &inv.Error, &artRaw, &inv.ReconcileKey, &cStr, &uStr); err != nil {
			return nil, err
		}
		inv.Status = domain.InvocationStatus(stStr)
		_ = json.Unmarshal([]byte(artRaw), &inv.ArtifactIDs)
		inv.CreatedAt = parseTime(cStr)
		inv.UpdatedAt = parseTime(uStr)
		out = append(out, inv)
	}
	return out, rows.Err()
}

func (s *Store) SaveArtifactBytes(ctx context.Context, taskID, runID, name, kind, mimeType string, data []byte, verified bool) (domain.Artifact, error) {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])

	taskArtDir := filepath.Join(s.artifactsDir, taskID)
	if err := os.MkdirAll(taskArtDir, 0o750); err != nil {
		return domain.Artifact{}, err
	}
	id := "art_" + uuid.NewString()[:12]
	safeName := filepath.Base(name)
	if safeName == "." || safeName == "/" || safeName == "" {
		safeName = "artifact.bin"
	}
	diskPath := filepath.Join(taskArtDir, id+"_"+safeName)
	if err := os.WriteFile(diskPath, data, 0o640); err != nil {
		return domain.Artifact{}, err
	}
	return s.RegisterExistingArtifact(ctx, taskID, runID, id, safeName, kind, diskPath, digest, int64(len(data)), mimeType, verified)
}

func (s *Store) RegisterExistingArtifact(ctx context.Context, taskID, runID, id, name, kind, absPath, digest string, size int64, mimeType string, verified bool) (domain.Artifact, error) {
	if digest == "" || size == 0 {
		b, err := os.ReadFile(absPath)
		if err != nil {
			return domain.Artifact{}, err
		}
		sum := sha256.Sum256(b)
		digest = hex.EncodeToString(sum[:])
		size = int64(len(b))
	}
	if id == "" {
		id = "art_" + uuid.NewString()[:12]
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	verInt := 0
	if verified {
		verInt = 1
	}
	var sessionID string
	_ = s.db.QueryRowContext(ctx, `SELECT session_id FROM tasks WHERE id = ?`, taskID).Scan(&sessionID)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Artifact{}, err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO artifacts(id, task_id, run_id, name, kind, path, sha256, size_bytes, mime_type, verified, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, taskID, runID, name, kind, absPath, digest, size, mimeType, verInt, nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Artifact{}, err
	}
	art := domain.Artifact{
		ID:        id,
		TaskID:    taskID,
		RunID:     runID,
		Name:      name,
		Kind:      kind,
		Path:      absPath,
		SHA256:    digest,
		SizeBytes: size,
		MimeType:  mimeType,
		Verified:  verified,
		CreatedAt: now,
	}
	ev, err := s.emitEventTx(tx, sessionID, taskID, runID, "artifact.created", map[string]any{"artifact": art})
	if err != nil {
		_ = tx.Rollback()
		return domain.Artifact{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Artifact{}, err
	}
	s.broadcast(ev)
	return art, nil
}

func (s *Store) GetArtifact(ctx context.Context, id string) (domain.Artifact, error) {
	var a domain.Artifact
	var ver int
	var cStr string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, task_id, run_id, name, kind, path, sha256, size_bytes, mime_type, verified, created_at
		FROM artifacts WHERE id = ?`, id,
	).Scan(&a.ID, &a.TaskID, &a.RunID, &a.Name, &a.Kind, &a.Path, &a.SHA256, &a.SizeBytes, &a.MimeType, &ver, &cStr)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Artifact{}, ErrNotFound
	}
	if err != nil {
		return domain.Artifact{}, err
	}
	a.Verified = ver == 1
	a.CreatedAt = parseTime(cStr)
	return a, nil
}

func (s *Store) ListArtifacts(ctx context.Context, taskID string) ([]domain.Artifact, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, task_id, run_id, name, kind, path, sha256, size_bytes, mime_type, verified, created_at
		FROM artifacts WHERE task_id = ? ORDER BY created_at ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Artifact
	for rows.Next() {
		var a domain.Artifact
		var ver int
		var cStr string
		if err := rows.Scan(&a.ID, &a.TaskID, &a.RunID, &a.Name, &a.Kind, &a.Path, &a.SHA256, &a.SizeBytes, &a.MimeType, &ver, &cStr); err != nil {
			return nil, err
		}
		a.Verified = ver == 1
		a.CreatedAt = parseTime(cStr)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) ListEventsSince(ctx context.Context, afterSeq int64, limit int) ([]domain.Event, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT seq, session_id, task_id, run_id, type, payload_json, created_at
		FROM events WHERE seq > ? ORDER BY seq ASC LIMIT ?`, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Event
	for rows.Next() {
		var ev domain.Event
		var payloadStr, cStr string
		if err := rows.Scan(&ev.Seq, &ev.SessionID, &ev.TaskID, &ev.RunID, &ev.Type, &payloadStr, &cStr); err != nil {
			return nil, err
		}
		ev.PayloadJSON = json.RawMessage(payloadStr)
		ev.CreatedAt = parseTime(cStr)
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *Store) LatestEventSeq(ctx context.Context) (int64, error) {
	var seq int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&seq)
	return seq, err
}

func (s *Store) SetSetting(ctx context.Context, key string, val any) error {
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO settings(key, value_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		key, string(raw), nowStr(time.Now().UTC()),
	)
	return err
}

func (s *Store) GetSetting(ctx context.Context, key string, out any) (bool, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value_json FROM settings WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		return false, err
	}
	return true, nil
}

// ReconcileOnStartup inspects orphaned running runs & unknown-outcome tool invocations after a crash/restart.
func (s *Store) ReconcileOnStartup(ctx context.Context) (resumedIDs []string, reconcileIDs []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().UTC()

	// Any run still marked running belongs to a dead process.
	_, err = tx.ExecContext(ctx, `UPDATE runs SET status = ?, error = 'interrupted by process restart', finished_at = ? WHERE status = ?`,
		string(domain.RunOrphaned), nowStr(now), string(domain.RunRunning))
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}

	// Any in-flight external invocation (intent or running) whose result was not recorded enters reconcile_pending.
	_, err = tx.ExecContext(ctx, `UPDATE tool_invocations SET status = ?, error = 'process restarted before result confirmed', updated_at = ? WHERE status IN ('intent', 'running')`,
		string(domain.InvocationReconcilePending), nowStr(now))
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}

	rows, err := tx.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE status IN ('running', 'queued', 'reconcile_pending')`)
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	var tasks []domain.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			_ = rows.Close()
			_ = tx.Rollback()
			return nil, nil, err
		}
		tasks = append(tasks, t)
	}
	_ = rows.Close()

	for _, t := range tasks {
		var pendingInvCount int
		_ = tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM tool_invocations WHERE task_id = ? AND status = 'reconcile_pending'`, t.ID).Scan(&pendingInvCount)

		newStatus := domain.TaskQueued
		nextStep := t.NextStep
		if pendingInvCount > 0 {
			newStatus = domain.TaskReconcilePending
			nextStep = "Reconcile interrupted tool invocation before continuing"
			reconcileIDs = append(reconcileIDs, t.ID)
		} else {
			resumedIDs = append(resumedIDs, t.ID)
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE tasks SET status = ?, active_run_id = '', revision = revision + 1, next_step = ?, updated_at = ?
			WHERE id = ?`,
			string(newStatus), nextStep, nowStr(now), t.ID,
		)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}
		ev, err := s.emitEventTx(tx, t.SessionID, t.ID, "", "task.recovered", map[string]any{
			"task_id":           t.ID,
			"new_status":        newStatus,
			"pending_reconcile": pendingInvCount,
		})
		if err == nil {
			defer s.broadcast(ev)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return resumedIDs, reconcileIDs, nil
}
