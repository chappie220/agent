package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/local/new-agent/internal/domain"
)

const pausedByAncestor = "Paused because an ancestor task was paused"

// CheckRunActive fences a model response or a pending tool call against user
// control, including control of any ancestor.
func (s *Store) CheckRunActive(ctx context.Context, taskID, runID string, revision int64) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = checkRunActiveTx(ctx, tx, taskID, runID, revision)
	return err
}

func checkRunActiveTx(ctx context.Context, tx *sql.Tx, taskID, runID string, revision int64) (domain.Task, error) {
	task, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskCols+" FROM tasks WHERE id = ?", taskID))
	if err != nil {
		return domain.Task{}, err
	}
	if task.Status != domain.TaskRunning || task.ActiveRunID != runID || task.Revision != revision {
		return domain.Task{}, ErrRevisionConflict
	}
	ok, _, reason, err := validateAncestorChainTx(ctx, tx, task)
	if err == nil && !ok {
		return domain.Task{}, fmt.Errorf("%w: %s", ErrRevisionConflict, reason)
	}
	return task, err
}

// AppendRunMessage stores an observation only while the issuing run is current.
func (s *Store) AppendRunMessage(ctx context.Context, taskID, runID string, revision int64, role, content, calls, callID, tool string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	task, err := checkRunActiveTx(ctx, tx, taskID, runID, revision)
	if err != nil {
		return err
	}
	event, err := s.insertMessageTx(ctx, tx, task.SessionID, taskID, role, content, calls, callID, tool, time.Now().UTC())
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.broadcast(event)
	return nil
}

func directChildrenTx(ctx context.Context, tx *sql.Tx, parentID string) ([]domain.Task, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+taskCols+" FROM tasks WHERE parent_task_id = ? ORDER BY created_at, id", parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var children []domain.Task
	for rows.Next() {
		child, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		children = append(children, child)
	}
	return children, rows.Err()
}

func subtaskDependency(children []domain.Task, previous *domain.WakeupCondition) *domain.WakeupCondition {
	var ids []string
	if previous != nil && previous.Kind == "subtask" {
		ids = strings.Split(previous.RefID, ",")
	}
	for _, child := range children {
		if !isTerminalTaskStatus(child.Status) {
			ids = append(ids, child.ID)
		}
	}
	ids = dedupNonEmpty(ids)
	if len(ids) == 0 {
		return nil
	}
	return &domain.WakeupCondition{Kind: "subtask", RefID: strings.Join(ids, ","), Condition: "all_subtasks_terminal"}
}

func resumeTaskTx(ctx context.Context, tx *sql.Tx, task *domain.Task, children []domain.Task, now time.Time) error {
	ambiguous, err := hasAmbiguousSideEffectTx(ctx, tx, task.ID)
	if err != nil {
		return err
	}
	task.ErrorReason = ""
	task.NextStep = "Resume task"
	task.Status = domain.TaskQueued
	if ambiguous {
		task.Status = domain.TaskReconcilePending
		task.NextStep = "Reconcile interrupted tool invocation before continuing"
		task.ErrorReason = task.NextStep
		task.Wakeup = &domain.WakeupCondition{Kind: "reconcile"}
		return nil
	}
	if task.Wakeup != nil && task.Wakeup.Kind == budgetWakeupKind {
		task.Status = domain.TaskWaiting
		task.NextStep = "Waiting for shared task budget"
		return nil
	}
	if wakeup := subtaskDependency(children, task.Wakeup); wakeup != nil {
		task.Status = domain.TaskWaiting
		task.Wakeup = wakeup
		task.NextStep = "Waiting for subtasks to finish"
		return nil
	}
	task.Wakeup = nil
	if task.ParentTaskID != "" {
		return restoreChildReservationTx(ctx, tx, task, now)
	}
	return nil
}

func persistControlTaskTx(ctx context.Context, tx *sql.Tx, task domain.Task) error {
	var wakeup string
	if task.Wakeup != nil {
		raw, err := json.Marshal(task.Wakeup)
		if err != nil {
			return err
		}
		wakeup = string(raw)
	}
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET status = ?, revision = ?, active_run_id = ?, constraints = ?, next_step = ?, error_reason = ?, wakeup_json = ?, updated_at = ? WHERE id = ?`,
		task.Status, task.Revision, task.ActiveRunID, task.Constraints, task.NextStep, task.ErrorReason, wakeup, nowStr(task.UpdatedAt), task.ID)
	return err
}

func (s *Store) controlDescendantsTx(ctx context.Context, tx *sql.Tx, parent domain.Task, action string, now time.Time, result *ControlResult, events *[]domain.Event) error {
	queue := []domain.Task{parent}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if action == "resume" && current.Status != domain.TaskWaiting {
			continue
		}
		children, err := directChildrenTx(ctx, tx, current.ID)
		if err != nil {
			return err
		}
		for _, child := range children {
			if action == "pause" {
				queue = append(queue, child)
				if isTerminalTaskStatus(child.Status) || child.Status == domain.TaskPaused {
					continue
				}
				child.Status = domain.TaskPaused
				child.NextStep = pausedByAncestor
				result.CancelledChildIDs = append(result.CancelledChildIDs, child.ID)
				if _, err := tx.ExecContext(ctx, "UPDATE runs SET status = ?, finished_at = ? WHERE task_id = ? AND finished_at = ''",
					domain.RunPaused, nowStr(now), child.ID); err != nil {
					return err
				}
			} else {
				if child.Status == domain.TaskWaiting && child.Wakeup != nil && child.Wakeup.Kind == "subtask" {
					queue = append(queue, child)
					continue
				}
				if child.Status != domain.TaskPaused || child.NextStep != pausedByAncestor {
					continue
				}
				grandchildren, err := directChildrenTx(ctx, tx, child.ID)
				if err != nil {
					return err
				}
				if err := resumeTaskTx(ctx, tx, &child, grandchildren, now); err != nil {
					return err
				}
				queue = append(queue, child)
			}
			child.ActiveRunID = ""
			child.Revision++
			child.UpdatedAt = now
			if err := persistControlTaskTx(ctx, tx, child); err != nil {
				return err
			}
			if action == "resume" && child.Status == domain.TaskWaiting && child.Wakeup.Kind == "subtask" {
				woke, wakeEvents, err := s.tryWakeParentTaskTx(ctx, tx, child, "", "", now)
				if err != nil {
					return err
				}
				*events = append(*events, wakeEvents...)
				if woke {
					result.ResumedChildIDs = append(result.ResumedChildIDs, child.ID)
					continue
				}
			}
			if action == "resume" && child.Status == domain.TaskQueued {
				result.ResumedChildIDs = append(result.ResumedChildIDs, child.ID)
			}
			ev, err := s.emitEventTx(tx, child.SessionID, child.ID, "", "task.updated", map[string]any{"task": child})
			if err != nil {
				return err
			}
			*events = append(*events, ev)
		}
	}
	return nil
}
