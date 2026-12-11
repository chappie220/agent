package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/local/new-agent/internal/domain"
)

const SubtaskResultsPrefix = "[Subtask results]\n"
const SupersededSubtaskResultsPrefix = "[Superseded subtask results]\n"
const supersededSubtaskRunReason = "Subtask result superseded by retry"

func validateTaskControlAncestorsTx(ctx context.Context, tx *sql.Tx, task domain.Task, reopening bool) error {
	if reopening {
		parent, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskCols+" FROM tasks WHERE id = ?", task.ParentTaskID))
		if err != nil {
			return err
		}
		// A just-woken parent is still active. Restore its waiting state
		// before authorizing a child run.
		if parent.Status == domain.TaskQueued {
			task = parent
		}
	}
	ok, _, reason, err := validateAncestorChainTx(ctx, tx, task)
	if err == nil && !ok {
		return fmt.Errorf("%w: %s", ErrInvalidTransition, reason)
	}
	return err
}

func finishSupersededRunTx(ctx context.Context, tx *sql.Tx, runID, reason string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE runs SET status = ?, error = ?, finished_at = ?
		WHERE id = ? AND finished_at = ''`, domain.RunCancelled, reason, nowStr(now), runID)
	return err
}

func (s *Store) reopenParentDependencyTx(ctx context.Context, tx *sql.Tx, child domain.Task, now time.Time) ([]domain.Run, []domain.Event, error) {
	parent, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskCols+" FROM tasks WHERE id = ?", child.ParentTaskID))
	if err != nil {
		return nil, nil, err
	}
	ambiguous, err := hasAmbiguousSideEffectTx(ctx, tx, parent.ID)
	if err != nil {
		return nil, nil, err
	}
	if ambiguous || isBudgetWaiter(parent) {
		return nil, nil, fmt.Errorf("%w: parent is awaiting budget or tool reconciliation", ErrInvalidTransition)
	}
	// The child row still has its old terminal status in this transaction.
	children, err := directChildrenTx(ctx, tx, parent.ID)
	if err != nil {
		return nil, nil, err
	}
	for i := range children {
		if children[i].ID == child.ID {
			children[i] = child
		}
	}
	var runs []domain.Run
	if parent.ActiveRunID != "" {
		if err := finishSupersededRunTx(ctx, tx, parent.ActiveRunID, supersededSubtaskRunReason, now); err != nil {
			return nil, nil, err
		}
		runs = append(runs, domain.Run{ID: parent.ActiveRunID, TaskID: parent.ID})
	}
	parent.Status = domain.TaskWaiting
	parent.ActiveRunID = ""
	parent.Wakeup = subtaskDependency(children, parent.Wakeup)
	parent.NextStep = "Waiting for current subtask results"
	parent.Revision++
	parent.UpdatedAt = now
	if err := persistControlTaskTx(ctx, tx, parent); err != nil {
		return nil, nil, err
	}
	// The checkpoint may already include an authorized response from the
	// superseded summary attempt. Rebuild replay from durable messages,
	// including previously completed tool observations, on the next run.
	if _, err := tx.ExecContext(ctx, `UPDATE task_provider_state SET run_id = '', previous_response_id = ''
		WHERE task_id = ?`, parent.ID); err != nil {
		return nil, nil, err
	}

	if err := supersedeSubtaskSummaryTx(ctx, tx, parent.ID); err != nil {
		return nil, nil, err
	}
	event, err := s.emitEventTx(tx, parent.SessionID, parent.ID, "", "subtask.reopened", map[string]any{
		"task": parent, "child_task_id": child.ID,
	})
	if err != nil {
		return nil, nil, err
	}
	return runs, []domain.Event{event}, nil
}

func supersedeSubtaskSummaryTx(ctx context.Context, tx *sql.Tx, parentID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE messages SET content = ? || substr(content, ?)
		WHERE task_id = ? AND role = 'user' AND substr(content, 1, ?) = ?`,
		SupersededSubtaskResultsPrefix, len(SubtaskResultsPrefix)+1, parentID, len(SubtaskResultsPrefix), SubtaskResultsPrefix)
	return err
}

func (s *Store) replaceSubtaskSummaryTx(ctx context.Context, tx *sql.Tx, parent domain.Task, summary string, now time.Time) (domain.Event, error) {
	if err := supersedeSubtaskSummaryTx(ctx, tx, parent.ID); err != nil {
		return domain.Event{}, err
	}
	return s.insertMessageTx(ctx, tx, parent.SessionID, parent.ID, "user", SubtaskResultsPrefix+summary, "", "", "", now)
}

// SupersededToolReceipt returns a successful receipt from a parent run
// invalidated by a child retry, bound to the exact tool arguments.
func (s *Store) SupersededToolReceipt(ctx context.Context, taskID, toolName, digest string) (string, bool, error) {
	var result string
	err := s.db.QueryRowContext(ctx, `
		SELECT i.result_json FROM tool_invocations i JOIN runs r ON r.id = i.run_id
		WHERE i.task_id = ? AND i.tool_name = ? AND i.status = 'succeeded'
		  AND substr(i.action_id, -12) = ? AND r.error = ?
		ORDER BY i.created_at DESC LIMIT 1`, taskID, toolName, digest, supersededSubtaskRunReason).Scan(&result)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return result, err == nil, err
}
