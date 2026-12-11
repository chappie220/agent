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
	"github.com/local/new-agent/internal/review"
	_ "modernc.org/sqlite"
)

var (
	ErrNotFound          = errors.New("not found")
	ErrRevisionConflict  = errors.New("task revision conflict")
	ErrInvalidInput      = errors.New("invalid input")
	ErrInvalidTransition = errors.New("invalid state transition")
	ErrApprovalExpired   = errors.New("tool approval expired")
)

type ControlResult struct {
	Task              domain.Task
	WokenParentID     string
	CancelledChildIDs []string
	ResumedChildIDs   []string
	Unchanged         bool
	InvalidatedRuns   []domain.Run
}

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

func (s *Store) ArtifactsDir() string { return s.artifactsDir }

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

const canonicalTimeFormat = "2006-01-02T15:04:05.000000000Z"

func nowStr(t time.Time) string {
	return t.UTC().Format(canonicalTimeFormat)
}

func normalizeTimestampCursor(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	t, err := time.Parse(time.RFC3339Nano, trimmed)
	if err != nil {
		t, err = time.Parse(time.RFC3339, trimmed)
		if err != nil {
			return "", fmt.Errorf("%w: timestamp must be RFC3339Nano", ErrInvalidInput)
		}
	}
	return t.UTC().Format(canonicalTimeFormat), nil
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
		return domain.Event{}, err
	}
	raw = []byte(review.RedactJSON(string(raw)))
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
	Mode               domain.TaskMode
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

	mode, err := domain.NormalizeTaskMode(string(in.Mode))
	if err != nil {
		return domain.Task{}, false, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}

	now := time.Now().UTC()
	task := domain.Task{
		ID:                 "task_" + uuid.NewString()[:12],
		SessionID:          in.SessionID,
		ParentTaskID:       in.ParentTaskID,
		Mode:               mode,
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
			id, session_id, parent_task_id, mode, title, goal, constraints, acceptance_criteria,
			next_step, status, revision, active_run_id, error_reason,
			budget_json, usage_json, wakeup_json, idempotency_key, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?, ?, '', ?, ?, ?)`,
		task.ID, task.SessionID, task.ParentTaskID, string(task.Mode), task.Title, task.Goal, task.Constraints,
		task.AcceptanceCriteria, task.NextStep, string(task.Status), task.Revision,
		string(budgetRaw), string(usageRaw), task.IdempotencyKey, nowStr(now), nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}
	if err := insertAcceptanceRulesTx(ctx, tx, task.ID, task.AcceptanceCriteria, now); err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, err
	}
	if task.ParentTaskID == "" {
		if _, err := ensureBudgetLedgerTx(ctx, tx, task, now); err != nil {
			_ = tx.Rollback()
			return domain.Task{}, false, err
		}
	}
	_, _ = tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, nowStr(now), task.SessionID)

	ev, err := s.emitEventTx(tx, task.SessionID, task.ID, "", "task.created", map[string]any{
		"task_id": task.ID,
		"mode":    task.Mode,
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
	var modeStr, statusStr, budgetStr, usageStr, wakeupStr, cStr, uStr string
	err := scanner.Scan(
		&t.ID, &t.SessionID, &t.ParentTaskID, &modeStr, &t.Title, &t.Goal, &t.Constraints,
		&t.AcceptanceCriteria, &t.NextStep, &statusStr, &t.Revision, &t.ActiveRunID,
		&t.ErrorReason, &budgetStr, &usageStr, &wakeupStr, &t.IdempotencyKey, &cStr, &uStr,
	)
	if err != nil {
		return domain.Task{}, err
	}
	t.Mode = domain.DefaultTaskMode(domain.TaskMode(modeStr))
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

const taskCols = `id, session_id, parent_task_id, mode, title, goal, constraints, acceptance_criteria, next_step, status, revision, active_run_id, error_reason, budget_json, usage_json, wakeup_json, idempotency_key, created_at, updated_at`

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

func (s *Store) ListChildTasks(ctx context.Context, parentTaskID string) ([]domain.Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE parent_task_id = ? ORDER BY created_at ASC`, parentTaskID)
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
		Content:       review.RedactSecrets(content),
		ToolCallsJSON: review.RedactSecrets(toolCallsJSON),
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
		FROM (SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at
		      FROM messages WHERE session_id = ? ORDER BY created_at DESC, id DESC LIMIT ?) AS newest
		ORDER BY created_at ASC, id ASC`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Message, 0)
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

// ListMessagesPage returns the newest page (or the page immediately before the stable
// (created_at,id) cursor) in chronological order, plus whether older rows remain.
func (s *Store) ListMessagesPage(ctx context.Context, sessionID string, limit int, beforeCreatedAt, beforeID string) ([]domain.Message, bool, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var rows *sql.Rows
	var err error
	if beforeCreatedAt == "" && beforeID == "" {
		rows, err = s.db.QueryContext(ctx, `SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at FROM (SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at FROM messages WHERE session_id = ? ORDER BY created_at DESC, id DESC LIMIT ?) AS newest ORDER BY created_at ASC, id ASC`, sessionID, limit+1)
	} else if beforeCreatedAt != "" && beforeID != "" {
		normBefore, nerr := normalizeTimestampCursor(beforeCreatedAt)
		if nerr != nil {
			return nil, false, nerr
		}
		rows, err = s.db.QueryContext(ctx, `SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at FROM (SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at FROM messages WHERE session_id = ? AND (created_at < ? OR (created_at = ? AND id < ?)) ORDER BY created_at DESC, id DESC LIMIT ?) AS older ORDER BY created_at ASC, id ASC`, sessionID, normBefore, normBefore, beforeID, limit+1)
	} else {
		return nil, false, fmt.Errorf("both history cursor fields are required")
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	items := make([]domain.Message, 0, limit+1)
	for rows.Next() {
		var m domain.Message
		var cStr string
		if err := rows.Scan(&m.ID, &m.SessionID, &m.TaskID, &m.Role, &m.Content, &m.ToolCallsJSON, &m.ToolCallID, &m.ToolName, &cStr); err != nil {
			return nil, false, err
		}
		m.CreatedAt = parseTime(cStr)
		items = append(items, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[1:]
	} // Drop the extra oldest row; its existence proves another page remains.
	return items, hasMore, nil
}

// ListMessagesAfter returns up to limit messages strictly newer than the stable
// (afterCreatedAt, afterID) cursor in chronological order, plus whether more newer rows remain.
// Used for deterministic multi-page gap-filling on SSE reconnect.
func (s *Store) ListMessagesAfter(ctx context.Context, sessionID string, limit int, afterCreatedAt, afterID string) ([]domain.Message, bool, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	if strings.TrimSpace(afterCreatedAt) == "" || strings.TrimSpace(afterID) == "" {
		return nil, false, fmt.Errorf("%w: both after_created_at and after_id are required", ErrInvalidInput)
	}
	normAfter, err := normalizeTimestampCursor(afterCreatedAt)
	if err != nil {
		return nil, false, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at
		FROM messages
		WHERE session_id = ? AND (created_at > ? OR (created_at = ? AND id > ?))
		ORDER BY created_at ASC, id ASC
		LIMIT ?`,
		sessionID, normAfter, normAfter, afterID, limit+1,
	)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	items := make([]domain.Message, 0, limit+1)
	for rows.Next() {
		var m domain.Message
		var cStr string
		if err := rows.Scan(&m.ID, &m.SessionID, &m.TaskID, &m.Role, &m.Content, &m.ToolCallsJSON, &m.ToolCallID, &m.ToolName, &cStr); err != nil {
			return nil, false, err
		}
		m.CreatedAt = parseTime(cStr)
		items = append(items, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	return items, hasMore, nil
}

func (s *Store) ListMessagesByTask(ctx context.Context, taskID string, limit int) ([]domain.Message, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at
		FROM (
			SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at
			FROM messages
			WHERE task_id = ?
			ORDER BY created_at DESC, id DESC
			LIMIT ?
		) AS recent
		ORDER BY created_at ASC, id ASC`, taskID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, firstCreatedAtRaw, err := scanMessagesWithFirstRaw(rows)
	if err != nil {
		return nil, err
	}
	return s.preserveLeadingToolPair(ctx, out, firstCreatedAtRaw)
}

// ListConversationMessagesBySession returns the newest bounded messages belonging to
// conversation-mode tasks in sessionID, ordered chronologically (created_at ASC, id ASC).
// Execution-mode tasks and other sessions are excluded, and if the window cutoff lands
// inside an assistant tool-call / tool-result sequence, the preceding matching assistant
// message and any earlier sibling tool results from that turn are prepended so the pair
// remains complete.
func (s *Store) ListConversationMessagesBySession(ctx context.Context, sessionID string, limit int) ([]domain.Message, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at
		FROM (
			SELECT m.id, m.session_id, m.task_id, m.role, m.content, m.tool_calls_json, m.tool_call_id, m.tool_name, m.created_at
			FROM messages m
			INNER JOIN tasks t ON t.id = m.task_id
			WHERE m.session_id = ? AND t.session_id = ? AND t.mode = ?
			ORDER BY m.created_at DESC, m.id DESC
			LIMIT ?
		) AS recent
		ORDER BY created_at ASC, id ASC`,
		sessionID, sessionID, string(domain.TaskModeConversation), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, firstCreatedAtRaw, err := scanMessagesWithFirstRaw(rows)
	if err != nil {
		return nil, err
	}
	return s.preserveLeadingToolPair(ctx, out, firstCreatedAtRaw)
}

func scanMessagesWithFirstRaw(rows *sql.Rows) ([]domain.Message, string, error) {
	var out []domain.Message
	var firstCreatedAtRaw string
	for rows.Next() {
		var m domain.Message
		var cStr string
		if err := rows.Scan(&m.ID, &m.SessionID, &m.TaskID, &m.Role, &m.Content, &m.ToolCallsJSON, &m.ToolCallID, &m.ToolName, &cStr); err != nil {
			return nil, "", err
		}
		if len(out) == 0 {
			firstCreatedAtRaw = cStr
		}
		m.CreatedAt = parseTime(cStr)
		out = append(out, m)
	}
	return out, firstCreatedAtRaw, rows.Err()
}

func (s *Store) preserveLeadingToolPair(ctx context.Context, msgs []domain.Message, firstCreatedAtRaw string) ([]domain.Message, error) {
	if len(msgs) == 0 || msgs[0].Role != "tool" {
		return msgs, nil
	}
	first := msgs[0]
	if first.TaskID == "" || firstCreatedAtRaw == "" {
		return trimLeadingOrphanTools(msgs), nil
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at
		FROM messages
		WHERE task_id = ? AND session_id = ?
		  AND (created_at < ? OR (created_at = ? AND id < ?))
		ORDER BY created_at DESC, id DESC
		LIMIT 32`,
		first.TaskID, first.SessionID, firstCreatedAtRaw, firstCreatedAtRaw, first.ID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var prefixRev []domain.Message
	foundAssistant := false
	for rows.Next() {
		var m domain.Message
		var cStr string
		if err := rows.Scan(&m.ID, &m.SessionID, &m.TaskID, &m.Role, &m.Content, &m.ToolCallsJSON, &m.ToolCallID, &m.ToolName, &cStr); err != nil {
			return nil, err
		}
		m.CreatedAt = parseTime(cStr)
		if m.Role == "tool" {
			prefixRev = append(prefixRev, m)
			continue
		}
		if m.Role == "assistant" && strings.TrimSpace(m.ToolCallsJSON) != "" {
			prefixRev = append(prefixRev, m)
			foundAssistant = true
		}
		break
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !foundAssistant {
		return trimLeadingOrphanTools(msgs), nil
	}

	out := make([]domain.Message, 0, len(prefixRev)+len(msgs))
	for i := len(prefixRev) - 1; i >= 0; i-- {
		out = append(out, prefixRev[i])
	}
	out = append(out, msgs...)
	return out, nil
}

func trimLeadingOrphanTools(msgs []domain.Message) []domain.Message {
	i := 0
	for i < len(msgs) && msgs[i].Role == "tool" {
		i++
	}
	return msgs[i:]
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
	if task.Status != domain.TaskQueued && task.Status != domain.TaskRunning {
		_ = tx.Rollback()
		return domain.Run{}, task, fmt.Errorf("%w: task in non-runnable status %s", ErrInvalidTransition, task.Status)
	}

	if task.ActiveRunID != "" {
		_ = tx.Rollback()
		return domain.Run{}, task, ErrRevisionConflict
	}

	now := time.Now().UTC()
	// Validate full ancestor chain before dispatching any child task so orphaned,
	// paused-parent, or failed-parent children can never start unauthorized runs.
	if task.ParentTaskID != "" {
		authorized, terminalAnc, ancReason, aerr := validateAncestorChainTx(ctx, tx, task)
		if aerr != nil {
			_ = tx.Rollback()
			return domain.Run{}, domain.Task{}, aerr
		}
		if !authorized {
			if terminalAnc {
				ambiguous, _ := hasAmbiguousSideEffectTx(ctx, tx, task.ID)
				nextStatus := domain.TaskCancelled
				nextStep := "Cancelled because ancestor task is no longer active"
				if ambiguous {
					nextStatus = domain.TaskReconcilePending
					nextStep = "Reconcile ambiguous side effect after ancestor stopped"
				}
				_, _ = tx.ExecContext(ctx, `
					UPDATE tasks SET status = ?, revision = revision + 1, active_run_id = '', next_step = ?, error_reason = ?, wakeup_json = '', updated_at = ?
					WHERE id = ?`, string(nextStatus), nextStep, ancReason, nowStr(now), task.ID)
				_ = settleChildReservationTx(ctx, tx, task.ID, now)
				if cerr := tx.Commit(); cerr != nil {
					return domain.Run{}, domain.Task{}, cerr
				}
			} else {
				_ = tx.Rollback()
			}
			return domain.Run{}, task, fmt.Errorf("%w: %s", ErrInvalidTransition, ancReason)
		}
	}

	var maxAttempt int
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(attempt_no), 0) FROM runs WHERE task_id = ?`, taskID).Scan(&maxAttempt)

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
	task, _, err := s.UpdateTaskFromRunWithWakeup(ctx, taskID, runID, expectedRev, status, nextStep, errorReason, usage, wakeup)
	return task, err
}

func (s *Store) UpdateTaskFromRunWithWakeup(
	ctx context.Context,
	taskID, runID string,
	expectedRev int64,
	status domain.TaskStatus,
	nextStep, errorReason string,
	usage domain.TaskUsage,
	wakeup *domain.WakeupCondition,
) (domain.Task, string, error) {
	res, err := s.UpdateTaskFromRunDetailed(ctx, taskID, runID, expectedRev, status, nextStep, errorReason, usage, wakeup)
	return res.Task, res.WokenParentID, err
}

func (s *Store) UpdateTaskFromRunDetailed(
	ctx context.Context,
	taskID, runID string,
	expectedRev int64,
	status domain.TaskStatus,
	nextStep, errorReason string,
	usage domain.TaskUsage,
	wakeup *domain.WakeupCondition,
) (RunUpdateResult, error) {
	return s.updateTaskFromRun(ctx, taskID, runID, expectedRev, status, nextStep, errorReason, usage, wakeup, nil)
}

func (s *Store) CompleteRun(ctx context.Context, taskID, runID string, revision int64, usage domain.TaskUsage, content string) (RunUpdateResult, error) {
	return s.updateTaskFromRun(ctx, taskID, runID, revision, domain.TaskCompleted, "Completed", "", usage, nil, &content)
}

func (s *Store) updateTaskFromRun(
	ctx context.Context,
	taskID, runID string,
	expectedRev int64,
	status domain.TaskStatus,
	nextStep, errorReason string,
	usage domain.TaskUsage,
	wakeup *domain.WakeupCondition,
	finalContent *string,
) (RunUpdateResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RunUpdateResult{}, err
	}
	task, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, taskID))
	if err != nil {
		_ = tx.Rollback()
		return RunUpdateResult{}, err
	}
	// Fencing: late run updates cannot overwrite newer revisions or user-halted tasks.
	if task.Revision != expectedRev || (runID != "" && task.ActiveRunID != runID) {
		_ = tx.Rollback()
		return RunUpdateResult{}, ErrRevisionConflict
	}
	if task.Status == domain.TaskCancelled || task.Status == domain.TaskCancelling || task.Status == domain.TaskPaused {
		if status != domain.TaskCancelled && status != domain.TaskPaused {
			_ = tx.Rollback()
			return RunUpdateResult{}, ErrRevisionConflict
		}
	}

	if status == domain.TaskCompleted {
		children, err := directChildrenTx(ctx, tx, task.ID)
		if err != nil {
			_ = tx.Rollback()
			return RunUpdateResult{}, err
		}
		if dependency := subtaskDependency(children, nil); dependency != nil {
			status = domain.TaskWaiting
			nextStep = "Waiting for subtasks to finish before completing"
			wakeup = dependency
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
	if status == domain.TaskCompleted || status == domain.TaskFailed || status == domain.TaskCancelled || status == domain.TaskPaused || status == domain.TaskWaiting || status == domain.TaskQueued || status == domain.TaskReconcilePending {
		activeRun = ""
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE tasks SET status = ?, revision = ?, active_run_id = ?, next_step = ?, error_reason = ?, usage_json = ?, wakeup_json = ?, updated_at = ?
		WHERE id = ?`,
		string(status), newRev, activeRun, nextStep, errorReason, string(usageRaw), wakeupStr, nowStr(now), taskID,
	)
	if err != nil {
		_ = tx.Rollback()
		return RunUpdateResult{}, err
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
		case domain.TaskWaiting, domain.TaskQueued, domain.TaskReconcilePending:
			runStatus = domain.RunWaiting
		}
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET status = ?, error = ?, finished_at = ? WHERE id = ?`,
			runStatus, errorReason, nowStr(now), runID); err != nil {
			_ = tx.Rollback()
			return RunUpdateResult{}, err
		}
	}

	task.Status = status
	task.Revision = newRev
	task.ActiveRunID = activeRun
	task.NextStep = nextStep
	task.ErrorReason = errorReason
	task.Usage = usage
	task.Wakeup = wakeup
	task.UpdatedAt = now

	var pendingEvents []domain.Event
	if finalContent != nil && status == domain.TaskCompleted {
		message, err := s.insertMessageTx(ctx, tx, task.SessionID, task.ID, "assistant", *finalContent, "", "", "", now)
		if err != nil {
			_ = tx.Rollback()
			return RunUpdateResult{}, err
		}
		pendingEvents = append(pendingEvents, message)
	}
	ev, err := s.emitEventTx(tx, task.SessionID, task.ID, runID, "task.updated", map[string]any{
		"task": task,
	})
	if err != nil {
		_ = tx.Rollback()
		return RunUpdateResult{}, err
	}
	pendingEvents = append(pendingEvents, ev)

	var stoppedChildIDs []string
	if status == domain.TaskFailed || status == domain.TaskCancelled {
		cascadeReason := "Cancelled because parent task stopped (" + string(status) + ")"
		if strings.TrimSpace(errorReason) != "" {
			cascadeReason = "Cancelled because parent task failed: " + strings.TrimSpace(errorReason)
		}
		cids, cascadeEvs, cerr := s.cascadeTerminateDescendantsTx(ctx, tx, task.ID, "ancestor_"+string(status), cascadeReason, now)
		if cerr != nil {
			_ = tx.Rollback()
			return RunUpdateResult{}, cerr
		}
		stoppedChildIDs = cids
		pendingEvents = append(pendingEvents, cascadeEvs...)
	}

	if task.ParentTaskID != "" && (isTerminalTaskStatus(status) || status == domain.TaskReconcilePending) {
		if serr := settleChildReservationTx(ctx, tx, task.ID, now); serr != nil {
			_ = tx.Rollback()
			return RunUpdateResult{}, serr
		}
	}

	var wokenParentID string
	if task.ParentTaskID != "" && isTerminalTaskStatus(status) {
		pid, wakeEvs, werr := s.onChildTerminalTx(ctx, tx, task, now)
		if werr != nil {
			_ = tx.Rollback()
			return RunUpdateResult{}, werr
		}
		wokenParentID = pid
		pendingEvents = append(pendingEvents, wakeEvs...)
	}

	if err := tx.Commit(); err != nil {
		return RunUpdateResult{}, err
	}
	for _, pev := range pendingEvents {
		s.broadcast(pev)
	}
	return RunUpdateResult{
		Task:            task,
		WokenParentID:   wokenParentID,
		StoppedChildIDs: stoppedChildIDs,
	}, nil
}

// ParkTaskForSubtasks atomically inspects spawned subtasks. If any awaited child is non-terminal,
// the parent transitions to TaskWaiting (releasing its run & worker slot). If all awaited children
// are already terminal (e.g. during crash replay), the parent stays running and receives a summary.
func (s *Store) ParkTaskForSubtasks(
	ctx context.Context,
	taskID, runID string,
	expectedRev int64,
	usage domain.TaskUsage,
	childIDs []string,
) (domain.Task, bool, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Task{}, false, "", err
	}
	task, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, taskID))
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, "", err
	}
	if task.Revision != expectedRev || (task.ActiveRunID != "" && task.ActiveRunID != runID) {
		_ = tx.Rollback()
		return domain.Task{}, false, "", ErrRevisionConflict
	}
	if task.Status == domain.TaskCancelled || task.Status == domain.TaskCancelling || task.Status == domain.TaskPaused {
		_ = tx.Rollback()
		return domain.Task{}, false, "", ErrRevisionConflict
	}

	dedupIDs := dedupNonEmpty(childIDs)
	if len(dedupIDs) == 0 {
		_ = tx.Rollback()
		return task, false, "", nil
	}

	var pendingIDs []string
	var children []domain.Task
	for _, cid := range dedupIDs {
		child, cerr := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, cid))
		if cerr != nil {
			_ = tx.Rollback()
			return domain.Task{}, false, "", cerr
		}
		children = append(children, child)
		if !isTerminalTaskStatus(child.Status) {
			pendingIDs = append(pendingIDs, cid)
		}
	}

	now := time.Now().UTC()
	newRev := task.Revision + 1
	usageRaw, _ := json.Marshal(usage)
	var pendingEvents []domain.Event

	if len(pendingIDs) > 0 {
		wakeup := &domain.WakeupCondition{
			Kind:      "subtask",
			RefID:     strings.Join(dedupIDs, ","),
			Condition: "all_subtasks_terminal",
		}
		wakeupRaw, _ := json.Marshal(wakeup)
		nextStep := fmt.Sprintf("Waiting for %d subtask(s) to finish", len(pendingIDs))

		_, err = tx.ExecContext(ctx, `
			UPDATE tasks SET status = ?, revision = ?, active_run_id = '', next_step = ?, error_reason = '', usage_json = ?, wakeup_json = ?, updated_at = ?
			WHERE id = ?`,
			string(domain.TaskWaiting), newRev, nextStep, string(usageRaw), string(wakeupRaw), nowStr(now), task.ID,
		)
		if err != nil {
			_ = tx.Rollback()
			return domain.Task{}, false, "", err
		}
		if runID != "" {
			_, _ = tx.ExecContext(ctx, `UPDATE runs SET status = ?, finished_at = ? WHERE id = ?`,
				string(domain.RunWaiting), nowStr(now), runID)
		}

		task.Status = domain.TaskWaiting
		task.Revision = newRev
		task.ActiveRunID = ""
		task.NextStep = nextStep
		task.ErrorReason = ""
		task.Usage = usage
		task.Wakeup = wakeup
		task.UpdatedAt = now

		ev1, err := s.emitEventTx(tx, task.SessionID, task.ID, runID, "task.updated", map[string]any{"task": task})
		if err != nil {
			_ = tx.Rollback()
			return domain.Task{}, false, "", err
		}
		ev2, err := s.emitEventTx(tx, task.SessionID, task.ID, runID, "subtask.waiting", map[string]any{
			"parent_task_id":   task.ID,
			"child_task_ids":   dedupIDs,
			"pending_task_ids": pendingIDs,
		})
		if err != nil {
			_ = tx.Rollback()
			return domain.Task{}, false, "", err
		}
		pendingEvents = append(pendingEvents, ev1, ev2)

		if err := tx.Commit(); err != nil {
			return domain.Task{}, false, "", err
		}
		for _, pev := range pendingEvents {
			s.broadcast(pev)
		}
		return task, true, "", nil
	}

	// All awaited subtasks are already terminal; summarize them and let parent continue immediately.
	summary := buildSubtaskSummaryTx(ctx, tx, children)
	nextStep := "Integrate subtask results and continue verification"
	_, err = tx.ExecContext(ctx, `
		UPDATE tasks SET status = ?, revision = ?, active_run_id = ?, next_step = ?, usage_json = ?, wakeup_json = '', updated_at = ?
		WHERE id = ?`,
		string(domain.TaskRunning), newRev, runID, nextStep, string(usageRaw), nowStr(now), task.ID,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, "", err
	}
	task.Status = domain.TaskRunning
	task.Revision = newRev
	task.ActiveRunID = runID
	task.NextStep = nextStep
	task.Usage = usage
	task.Wakeup = nil
	task.UpdatedAt = now

	msgEv, err := s.replaceSubtaskSummaryTx(ctx, tx, task, summary, now)
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, "", err
	}
	updEv, err := s.emitEventTx(tx, task.SessionID, task.ID, runID, "task.updated", map[string]any{"task": task})
	if err != nil {
		_ = tx.Rollback()
		return domain.Task{}, false, "", err
	}
	pendingEvents = append(pendingEvents, msgEv, updEv)

	if err := tx.Commit(); err != nil {
		return domain.Task{}, false, "", err
	}
	for _, pev := range pendingEvents {
		s.broadcast(pev)
	}
	return task, false, summary, nil
}

func (s *Store) ApplyUserControl(ctx context.Context, taskID, action, instruction string) (domain.Task, error) {
	res, err := s.ApplyUserControlDetailed(ctx, taskID, action, instruction)
	return res.Task, err
}

func (s *Store) ApplyUserControlDetailed(ctx context.Context, taskID, action, instruction string) (ControlResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ControlResult{}, err
	}
	task, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return ControlResult{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return ControlResult{}, err
	}
	defer tx.Rollback()
	instruction = strings.TrimSpace(instruction)
	now := time.Now().UTC()
	newRev := task.Revision + 1
	previous := task
	var invalidated []domain.Run
	var pendingEvents []domain.Event

	switch action {
	case "pause":
		if task.Status == domain.TaskCompleted || task.Status == domain.TaskCancelled {
			_ = tx.Rollback()
			return ControlResult{Task: task}, nil
		}
		task.Status = domain.TaskPaused
		task.ActiveRunID = ""
		task.NextStep = "Paused by user"
	case "resume", "steer":
		if task.Status == domain.TaskCompleted || task.Status == domain.TaskCancelled || task.Status == domain.TaskReconcilePending {
			return ControlResult{}, fmt.Errorf("%w: cannot %s %s task", ErrInvalidTransition, action, task.Status)
		}
		if action == "resume" && instruction == "" &&
			(task.Status == domain.TaskQueued || task.Status == domain.TaskRunning || task.Status == domain.TaskWaiting) {
			return ControlResult{Task: task, Unchanged: true}, nil
		}
		reopening := task.Status == domain.TaskFailed && task.ParentTaskID != ""
		if err := validateTaskControlAncestorsTx(ctx, tx, task, reopening); err != nil {
			return ControlResult{}, err
		}
		if task.Status != domain.TaskWaiting {
			children, err := directChildrenTx(ctx, tx, task.ID)
			if err != nil {
				return ControlResult{}, err
			}
			if err := resumeTaskTx(ctx, tx, &task, children, now); err != nil {
				return ControlResult{}, err
			}
		}
		task.ActiveRunID = ""
		if reopening && (task.Status == domain.TaskQueued || task.Status == domain.TaskWaiting) {
			runs, events, err := s.reopenParentDependencyTx(ctx, tx, task, now)
			if err != nil {
				return ControlResult{}, err
			}
			invalidated = append(invalidated, runs...)
			pendingEvents = append(pendingEvents, events...)
		}
		if instruction != "" {
			task.Constraints = strings.TrimSpace(task.Constraints + "\nUser instruction: " + instruction)
			event, err := s.insertMessageTx(ctx, tx, task.SessionID, task.ID, "user",
				"[User control: "+action+"] "+instruction, "", "", "", now)
			if err != nil {
				return ControlResult{}, err
			}
			pendingEvents = append(pendingEvents, event)
		}
	case "cancel":
		if task.Status == domain.TaskCompleted || task.Status == domain.TaskCancelled {
			_ = tx.Rollback()
			return ControlResult{Task: task}, nil
		}
		task.Status = domain.TaskCancelled
		task.ActiveRunID = ""
		task.Wakeup = nil
		task.NextStep = "Cancelled by user"
	default:
		_ = tx.Rollback()
		return ControlResult{}, fmt.Errorf("%w: unknown action %q", ErrInvalidInput, action)
	}

	task.Revision = newRev
	task.UpdatedAt = now
	err = persistControlTaskTx(ctx, tx, task)
	if err != nil {
		_ = tx.Rollback()
		return ControlResult{}, err
	}
	if task.Status == domain.TaskCancelled || task.Status == domain.TaskPaused {
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET status = ?, finished_at = ? WHERE task_id = ? AND finished_at = ''`,
			string(task.Status), nowStr(now), task.ID); err != nil {
			_ = tx.Rollback()
			return ControlResult{}, err
		}
	} else if previous.ActiveRunID != "" {
		if err := finishSupersededRunTx(ctx, tx, previous.ActiveRunID, "superseded by user control", now); err != nil {
			return ControlResult{}, err
		}
		invalidated = append(invalidated, domain.Run{ID: previous.ActiveRunID, TaskID: previous.ID})
	}

	ev, err := s.emitEventTx(tx, task.SessionID, task.ID, "", "task.control", map[string]any{
		"action":      action,
		"instruction": instruction,
		"task":        task,
	})
	if err != nil {
		_ = tx.Rollback()
		return ControlResult{}, err
	}
	pendingEvents = append(pendingEvents, ev)

	res := ControlResult{Task: task, InvalidatedRuns: invalidated}
	if action == "pause" || ((action == "resume" || action == "steer") && previous.Status == domain.TaskPaused) {
		cascade := action
		if cascade == "steer" {
			cascade = "resume"
		}
		if err := s.controlDescendantsTx(ctx, tx, task, cascade, now, &res, &pendingEvents); err != nil {
			_ = tx.Rollback()
			return ControlResult{}, err
		}
	}
	if action == "resume" && task.Status == domain.TaskWaiting && task.Wakeup.Kind == "subtask" {
		woke, wakeEvents, err := s.tryWakeParentTaskTx(ctx, tx, task, "", "", now)
		if err != nil {
			_ = tx.Rollback()
			return ControlResult{}, err
		}
		pendingEvents = append(pendingEvents, wakeEvents...)
		if woke {
			res.Task, err = scanTask(tx.QueryRowContext(ctx, "SELECT "+taskCols+" FROM tasks WHERE id = ?", task.ID))
			if err != nil {
				_ = tx.Rollback()
				return ControlResult{}, err
			}
		}
	}
	if task.Status == domain.TaskCancelled {
		if task.ParentTaskID != "" {
			if serr := settleChildReservationTx(ctx, tx, task.ID, now); serr != nil {
				_ = tx.Rollback()
				return ControlResult{}, serr
			}
		}
		// Cascade-terminate non-terminal descendants (distinguishing queued/running vs side-effect-ambiguous).
		cancelledChildren, cascadeEvs, cerr := s.cascadeTerminateDescendantsTx(ctx, tx, task.ID, "cancel_cascade", "Cancelled because parent task was cancelled", now)
		if cerr != nil {
			_ = tx.Rollback()
			return ControlResult{}, cerr
		}
		res.CancelledChildIDs = cancelledChildren
		pendingEvents = append(pendingEvents, cascadeEvs...)

		// If this cancelled task is itself a subtask, notify and potentially wake its waiting parent.
		if task.ParentTaskID != "" {
			wokenParentID, wakeEvs, werr := s.onChildTerminalTx(ctx, tx, task, now)
			if werr != nil {
				_ = tx.Rollback()
				return ControlResult{}, werr
			}
			res.WokenParentID = wokenParentID
			pendingEvents = append(pendingEvents, wakeEvs...)
		}
	}

	if err := tx.Commit(); err != nil {
		return ControlResult{}, err
	}
	for _, pev := range pendingEvents {
		s.broadcast(pev)
	}
	return res, nil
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

func (s *Store) FindBlockingInvocation(ctx context.Context, actionID string) (*domain.ToolInvocation, error) {
	if strings.TrimSpace(actionID) == "" {
		return nil, nil
	}
	var existing domain.ToolInvocation
	var artRaw, cStr, uStr, stStr string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, action_id, attempt_id, task_id, run_id, step_id, tool_name, args_json, status, result_json, error, artifact_ids_json, reconcile_key, created_at, updated_at
		FROM tool_invocations WHERE action_id = ? AND status IN ('succeeded', 'reconcile_pending', 'running')
		ORDER BY created_at DESC LIMIT 1`, actionID,
	).Scan(&existing.ID, &existing.ActionID, &existing.AttemptID, &existing.TaskID, &existing.RunID, &existing.StepID,
		&existing.ToolName, &existing.ArgsJSON, &stStr, &existing.ResultJSON, &existing.Error, &artRaw, &existing.ReconcileKey, &cStr, &uStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	existing.Status = domain.InvocationStatus(stStr)
	_ = json.Unmarshal([]byte(artRaw), &existing.ArtifactIDs)
	existing.CreatedAt = parseTime(cStr)
	existing.UpdatedAt = parseTime(uStr)
	return &existing, nil
}

func (s *Store) RecordBlockedInvocation(ctx context.Context, inv domain.ToolInvocation, status domain.InvocationStatus, errMsg string) (domain.ToolInvocation, error) {
	if status != domain.InvocationCancelled {
		status = domain.InvocationFailed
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
	inv.Status = status
	inv.Error = errMsg
	inv.CreatedAt = now
	inv.UpdatedAt = now
	if inv.TaskID == "" || inv.RunID == "" {
		return inv, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	artJSON, _ := json.Marshal(inv.ArtifactIDs)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO tool_invocations(
			id, action_id, attempt_id, task_id, run_id, step_id, tool_name, args_json, status, result_json, error, artifact_ids_json, reconcile_key, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?)`,
		inv.ID, inv.ActionID, inv.AttemptID, inv.TaskID, inv.RunID, inv.StepID, inv.ToolName, inv.ArgsJSON,
		string(inv.Status), inv.Error, string(artJSON), inv.ReconcileKey, nowStr(now), nowStr(now),
	)
	if err != nil {
		return inv, err
	}
	return inv, nil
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
	inv.ArgsJSON = review.RedactJSON(inv.ArgsJSON)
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
	return s.CompleteInvocationWithObservation(ctx, invID, status, resultJSON, errMsg, artifactIDs, nil)
}

type ToolObservation struct {
	SessionID, TaskID, CallID, ToolName, Content string
}

// CompleteInvocationWithObservation commits the side-effect receipt and its
// model-visible tool observation together, even if pause cancelled the run.
func (s *Store) CompleteInvocationWithObservation(ctx context.Context, invID string, status domain.InvocationStatus, resultJSON, errMsg string, artifactIDs []string, observation *ToolObservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	artJSON, _ := json.Marshal(artifactIDs)
	res, err := tx.ExecContext(ctx, `
		UPDATE tool_invocations SET status = ?, result_json = ?, error = ?, artifact_ids_json = ?, updated_at = ?
		WHERE id = ?`,
		status, review.RedactJSON(resultJSON), review.RedactSecrets(errMsg), string(artJSON), nowStr(now), invID)
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrNotFound
	}
	var event domain.Event
	if observation != nil {
		event, err = s.insertMessageTx(ctx, tx, observation.SessionID, observation.TaskID, "tool",
			observation.Content, "", observation.CallID, observation.ToolName, now)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if observation != nil {
		s.broadcast(event)
	}
	return nil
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

// CountTaskToolInvocations returns the number of durable tool_invocation rows recorded for taskID
// so crash recovery and pause/resume cannot reset consumed tool-call budget below durable history.
func (s *Store) CountTaskToolInvocations(ctx context.Context, taskID string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM tool_invocations WHERE task_id = ?`, taskID).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// CountTaskModelSteps returns the number of durable model-turn steps recorded for taskID
// so crash recovery and pause/resume cannot reset consumed step budget below durable history.
func (s *Store) CountTaskModelSteps(ctx context.Context, taskID string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM steps WHERE task_id = ? AND kind = 'model'`, taskID).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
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

// RecordEvent persists a sequenced event in SQLite and broadcasts it post-commit.
func (s *Store) RecordEvent(ctx context.Context, sessionID, taskID, runID, evType string, payload any) (domain.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Event{}, err
	}
	ev, err := s.emitEventTx(tx, sessionID, taskID, runID, evType, payload)
	if err != nil {
		_ = tx.Rollback()
		return domain.Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Event{}, err
	}
	s.broadcast(ev)
	return ev, nil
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

// ReconcileOnStartup inspects orphaned running runs, cancelling tasks, waiting parent tasks,
// and unknown-outcome tool invocations after a crash/restart.
// Paused, cancelled, completed, and failed tasks are never re-queued.
func (s *Store) ReconcileOnStartup(ctx context.Context) (resumedIDs []string, reconcileIDs []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().UTC()
	var pendingEvents []domain.Event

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

	// Cancel any pending or unconsumed approved tool approvals from before restart so no stale approval can execute.
	approvalEvs, err := s.cancelPendingApprovalsOnStartupTx(ctx, tx, now)
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	pendingEvents = append(pendingEvents, approvalEvs...)

	// Finalize any tasks caught mid-cancellation so they are never re-queued.
	cancellingRows, err := tx.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE status = 'cancelling'`)
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	var cancellingTasks []domain.Task
	for cancellingRows.Next() {
		t, serr := scanTask(cancellingRows)
		if serr != nil {
			_ = cancellingRows.Close()
			_ = tx.Rollback()
			return nil, nil, serr
		}
		cancellingTasks = append(cancellingTasks, t)
	}
	_ = cancellingRows.Close()
	for _, t := range cancellingTasks {
		_, err = tx.ExecContext(ctx, `
			UPDATE tasks SET status = ?, active_run_id = '', revision = revision + 1, next_step = 'Cancelled before restart', wakeup_json = '', updated_at = ?
			WHERE id = ?`,
			string(domain.TaskCancelled), nowStr(now), t.ID,
		)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}
		t.Status = domain.TaskCancelled
		t.ActiveRunID = ""
		t.Revision++
		if t.ParentTaskID != "" {
			if serr := settleChildReservationTx(ctx, tx, t.ID, now); serr != nil {
				_ = tx.Rollback()
				return nil, nil, serr
			}
		}
		if _, cEvs, cerr := s.cascadeTerminateDescendantsTx(ctx, tx, t.ID, "cancel_cascade", "Cancelled because ancestor was cancelling before restart", now); cerr != nil {
			_ = tx.Rollback()
			return nil, nil, cerr
		} else {
			pendingEvents = append(pendingEvents, cEvs...)
		}
		ev, eerr := s.emitEventTx(tx, t.SessionID, t.ID, "", "task.recovered", map[string]any{
			"task_id":    t.ID,
			"new_status": domain.TaskCancelled,
		})
		if eerr == nil {
			pendingEvents = append(pendingEvents, ev)
		}
	}

	// Recover active runnable / reconcile_pending tasks.
	// Order root tasks before child tasks so parent status reconciliation happens deterministically.
	rows, err := tx.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE status IN ('running', 'queued', 'reconcile_pending') ORDER BY CASE WHEN parent_task_id = '' THEN 0 ELSE 1 END, created_at ASC`)
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	var tasks []domain.Task
	for rows.Next() {
		t, serr := scanTask(rows)
		if serr != nil {
			_ = rows.Close()
			_ = tx.Rollback()
			return nil, nil, serr
		}
		tasks = append(tasks, t)
	}
	_ = rows.Close()

	for _, t := range tasks {
		var pendingInvCount int
		_ = tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM tool_invocations WHERE task_id = ? AND status = 'reconcile_pending'`, t.ID).Scan(&pendingInvCount)

		// Never auto-run unauthorized queued/running children after restart: validate every ancestor first.
		if t.ParentTaskID != "" {
			authorized, terminalAnc, ancReason, aerr := validateAncestorChainTx(ctx, tx, t)
			if aerr != nil {
				_ = tx.Rollback()
				return nil, nil, aerr
			}
			if !authorized {
				if pendingInvCount > 0 || t.Status == domain.TaskReconcilePending {
					_, err = tx.ExecContext(ctx, `
						UPDATE tasks SET status = ?, active_run_id = '', revision = revision + 1, next_step = 'Reconcile ambiguous side effect after ancestor stopped', error_reason = ?, updated_at = ?
						WHERE id = ?`, string(domain.TaskReconcilePending), ancReason, nowStr(now), t.ID)
					if err != nil {
						_ = tx.Rollback()
						return nil, nil, err
					}
					_ = settleChildReservationTx(ctx, tx, t.ID, now)
					reconcileIDs = append(reconcileIDs, t.ID)
					if ev, eerr := s.emitEventTx(tx, t.SessionID, t.ID, "", "task.recovered", map[string]any{
						"task_id":           t.ID,
						"new_status":        domain.TaskReconcilePending,
						"pending_reconcile": pendingInvCount,
						"reason":            ancReason,
					}); eerr == nil {
						pendingEvents = append(pendingEvents, ev)
					}
					continue
				}
				if terminalAnc {
					_, err = tx.ExecContext(ctx, `
						UPDATE tasks SET status = ?, active_run_id = '', revision = revision + 1, next_step = 'Cancelled on recovery: ancestor task is no longer active', error_reason = ?, wakeup_json = '', updated_at = ?
						WHERE id = ?`, string(domain.TaskCancelled), ancReason, nowStr(now), t.ID)
					if err != nil {
						_ = tx.Rollback()
						return nil, nil, err
					}
					_ = settleChildReservationTx(ctx, tx, t.ID, now)
					if ev, eerr := s.emitEventTx(tx, t.SessionID, t.ID, "", "task.recovered", map[string]any{
						"task_id":    t.ID,
						"new_status": domain.TaskCancelled,
						"reason":     ancReason,
					}); eerr == nil {
						pendingEvents = append(pendingEvents, ev)
					}
					continue
				}
				// Ancestor is paused/reconcile_pending/non-delegating: park child as paused (never auto-enqueue).
				_, err = tx.ExecContext(ctx, `
					UPDATE tasks SET status = ?, active_run_id = '', revision = revision + 1, next_step = ?, updated_at = ?
					WHERE id = ?`, string(domain.TaskPaused), pausedByAncestor, nowStr(now), t.ID)
				if err != nil {
					_ = tx.Rollback()
					return nil, nil, err
				}
				continue
			}
		}

		newStatus := domain.TaskQueued
		nextStep := t.NextStep
		if pendingInvCount > 0 || t.Status == domain.TaskReconcilePending {
			newStatus = domain.TaskReconcilePending
			nextStep = "Reconcile interrupted tool invocation before continuing"
			reconcileIDs = append(reconcileIDs, t.ID)
			if t.ParentTaskID != "" {
				_ = settleChildReservationTx(ctx, tx, t.ID, now)
			}
		} else {
			children, err := directChildrenTx(ctx, tx, t.ID)
			if err != nil {
				_ = tx.Rollback()
				return nil, nil, err
			}
			if dependency := subtaskDependency(children, nil); dependency != nil {
				newStatus = domain.TaskWaiting
				nextStep = "Waiting for subtasks to finish"
				t.Wakeup = dependency
			} else {
				resumedIDs = append(resumedIDs, t.ID)
			}
		}

		t.Status = newStatus
		t.ActiveRunID = ""
		t.Revision++
		t.NextStep = nextStep
		t.UpdatedAt = now
		err = persistControlTaskTx(ctx, tx, t)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}
		ev, eerr := s.emitEventTx(tx, t.SessionID, t.ID, "", "task.recovered", map[string]any{
			"task_id":           t.ID,
			"new_status":        newStatus,
			"pending_reconcile": pendingInvCount,
		})
		if eerr == nil {
			pendingEvents = append(pendingEvents, ev)
		}
	}

	// Inspect waiting parent tasks whose awaited subtasks may have already finished before restart.
	waitRows, err := tx.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE status = 'waiting'`)
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	var waitingTasks []domain.Task
	for waitRows.Next() {
		t, serr := scanTask(waitRows)
		if serr != nil {
			_ = waitRows.Close()
			_ = tx.Rollback()
			return nil, nil, serr
		}
		waitingTasks = append(waitingTasks, t)
	}
	_ = waitRows.Close()

	for _, wt := range waitingTasks {
		if wt.ParentTaskID != "" {
			authorized, terminalAnc, ancReason, aerr := validateAncestorChainTx(ctx, tx, wt)
			if aerr != nil {
				_ = tx.Rollback()
				return nil, nil, aerr
			}
			if !authorized {
				if terminalAnc {
					_, err = tx.ExecContext(ctx, `
						UPDATE tasks SET status = ?, active_run_id = '', revision = revision + 1, next_step = 'Cancelled on recovery: ancestor task is no longer active', error_reason = ?, wakeup_json = '', updated_at = ?
						WHERE id = ?`, string(domain.TaskCancelled), ancReason, nowStr(now), wt.ID)
					if err != nil {
						_ = tx.Rollback()
						return nil, nil, err
					}
					_ = settleChildReservationTx(ctx, tx, wt.ID, now)
					if _, cEvs, cerr := s.cascadeTerminateDescendantsTx(ctx, tx, wt.ID, "cancel_cascade", ancReason, now); cerr != nil {
						_ = tx.Rollback()
						return nil, nil, cerr
					} else {
						pendingEvents = append(pendingEvents, cEvs...)
					}
				}
				continue
			}
		}
		if wt.Wakeup == nil || wt.Wakeup.Kind != "subtask" {
			continue
		}
		woken, wakeEvs, werr := s.tryWakeParentTaskTx(ctx, tx, wt, "", "", now)
		if werr != nil {
			_ = tx.Rollback()
			return nil, nil, werr
		}
		if woken {
			resumedIDs = append(resumedIDs, wt.ID)
			pendingEvents = append(pendingEvents, wakeEvs...)
			recEv, rerr := s.emitEventTx(tx, wt.SessionID, wt.ID, "", "task.recovered", map[string]any{
				"task_id":    wt.ID,
				"new_status": domain.TaskQueued,
				"woken_from": "subtask_waiting",
			})
			if rerr == nil {
				pendingEvents = append(pendingEvents, recEv)
			}
		}
	}

	if err := reconcileLedgerReservationsTx(ctx, tx, now); err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	for _, pev := range pendingEvents {
		s.broadcast(pev)
	}
	return resumedIDs, reconcileIDs, nil
}

func isTerminalTaskStatus(st domain.TaskStatus) bool {
	return st == domain.TaskCompleted || st == domain.TaskFailed || st == domain.TaskCancelled
}

func dedupNonEmpty(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (s *Store) insertMessageTx(ctx context.Context, tx *sql.Tx, sessionID, taskID, role, content, toolCallsJSON, toolCallID, toolName string, now time.Time) (domain.Event, error) {
	msg := domain.Message{
		ID:            "msg_" + uuid.NewString()[:12],
		SessionID:     sessionID,
		TaskID:        taskID,
		Role:          role,
		Content:       review.RedactSecrets(content),
		ToolCallsJSON: review.RedactSecrets(toolCallsJSON),
		ToolCallID:    toolCallID,
		ToolName:      toolName,
		CreatedAt:     now,
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO messages(id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.SessionID, msg.TaskID, msg.Role, msg.Content, msg.ToolCallsJSON, msg.ToolCallID, msg.ToolName, nowStr(now),
	)
	if err != nil {
		return domain.Event{}, err
	}
	return s.emitEventTx(tx, msg.SessionID, msg.TaskID, "", "message.appended", map[string]any{
		"message": msg,
	})
}

func (s *Store) cascadeCancelChildrenTx(ctx context.Context, tx *sql.Tx, parentID string, now time.Time) ([]string, []domain.Event, error) {
	queue := []string{parentID}
	var cancelledIDs []string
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
				continue
			}
			c.Status = domain.TaskCancelled
			c.ActiveRunID = ""
			c.Wakeup = nil
			c.Revision++
			c.NextStep = "Cancelled because parent task was cancelled"
			c.UpdatedAt = now
			_, err = tx.ExecContext(ctx, `
				UPDATE tasks SET status = ?, revision = ?, active_run_id = '', next_step = ?, wakeup_json = '', updated_at = ?
				WHERE id = ?`,
				string(c.Status), c.Revision, c.NextStep, nowStr(now), c.ID,
			)
			if err != nil {
				return nil, nil, err
			}
			_, _ = tx.ExecContext(ctx, `UPDATE runs SET status = ?, finished_at = ? WHERE task_id = ? AND finished_at = ''`,
				string(domain.RunCancelled), nowStr(now), c.ID)
			ev, eerr := s.emitEventTx(tx, c.SessionID, c.ID, "", "task.control", map[string]any{
				"action":         "cancel_cascade",
				"parent_task_id": curParent,
				"task":           c,
			})
			if eerr != nil {
				return nil, nil, eerr
			}
			events = append(events, ev)
			cancelledIDs = append(cancelledIDs, c.ID)
		}
	}
	return cancelledIDs, events, nil
}

func (s *Store) onChildTerminalTx(ctx context.Context, tx *sql.Tx, child domain.Task, now time.Time) (string, []domain.Event, error) {
	var events []domain.Event
	lastSummary := latestAssistantContentTx(ctx, tx, child.ID)
	verifiedArts := verifiedArtifactRefsTx(ctx, tx, child.ID)

	finEv, err := s.emitEventTx(tx, child.SessionID, child.ParentTaskID, "", "subtask.finished", map[string]any{
		"parent_task_id":     child.ParentTaskID,
		"child_task_id":      child.ID,
		"title":              child.Title,
		"status":             child.Status,
		"error_reason":       child.ErrorReason,
		"summary":            lastSummary,
		"verified_artifacts": verifiedArts,
	})
	if err != nil {
		return "", nil, err
	}
	events = append(events, finEv)

	parent, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, child.ParentTaskID))
	if errors.Is(err, sql.ErrNoRows) {
		return "", events, nil
	}
	if err != nil {
		return "", nil, err
	}
	if parent.Status != domain.TaskWaiting || parent.Wakeup == nil || parent.Wakeup.Kind != "subtask" {
		return "", events, nil
	}

	woken, wakeEvs, err := s.tryWakeParentTaskTx(ctx, tx, parent, child.ID, string(child.Status), now)
	if err != nil {
		return "", nil, err
	}
	events = append(events, wakeEvs...)
	if !woken {
		return "", events, nil
	}
	return parent.ID, events, nil
}

func (s *Store) tryWakeParentTaskTx(ctx context.Context, tx *sql.Tx, parent domain.Task, triggerChildID, triggerStatus string, now time.Time) (bool, []domain.Event, error) {
	if parent.ParentTaskID != "" {
		authorized, _, _, aerr := validateAncestorChainTx(ctx, tx, parent)
		if aerr != nil {
			return false, nil, aerr
		}
		if !authorized {
			return false, nil, nil
		}
	}
	awaited, err := directChildrenTx(ctx, tx, parent.ID)
	if err != nil {
		return false, nil, err
	}

	for _, c := range awaited {
		if !isTerminalTaskStatus(c.Status) {
			return false, nil, nil
		}
	}

	summary := buildSubtaskSummaryTx(ctx, tx, awaited)
	nextStep := "Integrate subtask results and continue verification"
	parent.Status = domain.TaskQueued
	parent.ActiveRunID = ""
	parent.Wakeup = nil
	parent.Revision++
	parent.NextStep = nextStep
	parent.UpdatedAt = now

	_, err = tx.ExecContext(ctx, `
		UPDATE tasks SET status = ?, revision = ?, active_run_id = '', next_step = ?, wakeup_json = '', updated_at = ?
		WHERE id = ?`,
		string(parent.Status), parent.Revision, parent.NextStep, nowStr(now), parent.ID,
	)
	if err != nil {
		return false, nil, err
	}

	var events []domain.Event
	var lastRunID string
	_ = tx.QueryRowContext(ctx, `SELECT id FROM runs WHERE task_id = ? ORDER BY attempt_no DESC LIMIT 1`, parent.ID).Scan(&lastRunID)
	if lastRunID != "" {
		var maxSeq int
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM steps WHERE task_id = ?`, parent.ID).Scan(&maxSeq)
		step := domain.Step{
			ID:        "step_" + uuid.NewString()[:12],
			TaskID:    parent.ID,
			RunID:     lastRunID,
			Seq:       maxSeq + 1,
			Kind:      "control",
			Title:     "Subtasks finished; parent woken",
			Status:    "completed",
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
			return false, nil, err
		}
		stepEv, err := s.emitEventTx(tx, parent.SessionID, parent.ID, lastRunID, "step.recorded", map[string]any{"step": step})
		if err != nil {
			return false, nil, err
		}
		events = append(events, stepEv)
	}

	msgEv, err := s.replaceSubtaskSummaryTx(ctx, tx, parent, summary, now)
	if err != nil {
		return false, nil, err
	}
	events = append(events, msgEv)

	wokeEv, err := s.emitEventTx(tx, parent.SessionID, parent.ID, "", "task.woken", map[string]any{
		"parent_task_id": parent.ID,
		"child_task_id":  triggerChildID,
		"child_status":   triggerStatus,
		"task":           parent,
	})
	if err != nil {
		return false, nil, err
	}
	events = append(events, wokeEv)
	return true, events, nil
}

func latestAssistantContentTx(ctx context.Context, tx *sql.Tx, taskID string) string {
	var content string
	_ = tx.QueryRowContext(ctx, `
		SELECT content FROM messages
		WHERE task_id = ? AND role = 'assistant' AND content != ''
		AND created_at >= COALESCE((SELECT started_at FROM runs WHERE task_id = ? ORDER BY attempt_no DESC LIMIT 1), '')
		ORDER BY created_at DESC LIMIT 1`, taskID, taskID,
	).Scan(&content)
	return strings.TrimSpace(content)
}

func verifiedArtifactRefsTx(ctx context.Context, tx *sql.Tx, taskID string) []string {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, name FROM artifacts WHERE task_id = ? AND verified = 1 ORDER BY created_at ASC`, taskID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil {
			out = append(out, fmt.Sprintf("%s (%s)", name, id))
		}
	}
	return out
}

func buildSubtaskSummaryTx(ctx context.Context, tx *sql.Tx, children []domain.Task) string {
	if len(children) == 0 {
		return "All awaited subtasks have finished."
	}
	var sb strings.Builder
	for _, c := range children {
		fmt.Fprintf(&sb, "- Subtask %s (%s): status=%s", c.ID, c.Title, c.Status)
		if c.ErrorReason != "" {
			fmt.Fprintf(&sb, ", error=%s", c.ErrorReason)
		}
		if content := latestAssistantContentTx(ctx, tx, c.ID); content != "" {
			if runes := []rune(content); len(runes) > 400 {
				content = string(runes[:400]) + "..."
			}
			fmt.Fprintf(&sb, ", output=%q", content)
		}
		if arts := verifiedArtifactRefsTx(ctx, tx, c.ID); len(arts) > 0 {
			fmt.Fprintf(&sb, ", verified_artifacts=[%s]", strings.Join(arts, ", "))
		}
		sb.WriteString("\n")
	}
	return strings.TrimSpace(sb.String())
}
