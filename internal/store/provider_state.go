package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// TaskProviderState stores opaque provider-level multi-turn continuation state
// (such as OpenAI Responses API previous_response_id and exact reasoning/function_call/compaction items)
// strictly separate from user-visible messages so internal reasoning is never exposed to users.
type TaskProviderState struct {
	TaskID             string
	RunID              string
	Protocol           string
	PreviousResponseID string
	Stateless          bool
	StateItems         []json.RawMessage
	UpdatedAt          time.Time
}

func (s *Store) GetTaskProviderState(ctx context.Context, taskID string) (TaskProviderState, bool, error) {
	var st TaskProviderState
	var statelessInt int
	var itemsJSON, uStr string
	err := s.db.QueryRowContext(ctx, `
		SELECT task_id, run_id, protocol, previous_response_id, stateless, state_items_json, updated_at
		FROM task_provider_state
		WHERE task_id = ?`, strings.TrimSpace(taskID),
	).Scan(&st.TaskID, &st.RunID, &st.Protocol, &st.PreviousResponseID, &statelessInt, &itemsJSON, &uStr)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskProviderState{}, false, nil
	}
	if err != nil {
		return TaskProviderState{}, false, err
	}
	st.Stateless = statelessInt == 1
	st.UpdatedAt = parseTime(uStr)
	trimmedItems := strings.TrimSpace(itemsJSON)
	if trimmedItems == "" {
		if strings.TrimSpace(st.PreviousResponseID) == "" {
			return TaskProviderState{}, false, fmt.Errorf("corrupt empty task_provider_state for task %s", st.TaskID)
		}
		return st, true, nil
	}
	if err := json.Unmarshal([]byte(trimmedItems), &st.StateItems); err != nil {
		return TaskProviderState{}, false, fmt.Errorf("corrupt task_provider_state state_items_json for task %s: %w", st.TaskID, err)
	}
	for i, item := range st.StateItems {
		tr := bytes.TrimSpace(item)
		if len(tr) == 0 || tr[0] != '{' || !json.Valid(tr) {
			return TaskProviderState{}, false, fmt.Errorf("corrupt task_provider_state item[%d] for task %s: expected JSON object", i, st.TaskID)
		}
	}
	return st, true, nil
}

func (s *Store) SaveTaskProviderState(ctx context.Context, st TaskProviderState) error {
	return s.saveTaskProviderState(ctx, st, nil)
}

func (s *Store) SaveTaskProviderStateForRun(ctx context.Context, st TaskProviderState, revision int64) error {
	return s.saveTaskProviderState(ctx, st, &revision)
}

func (s *Store) saveTaskProviderState(ctx context.Context, st TaskProviderState, revision *int64) error {
	taskID := strings.TrimSpace(st.TaskID)
	if taskID == "" {
		return ErrInvalidInput
	}
	items := st.StateItems
	if items == nil {
		items = []json.RawMessage{}
	}
	for i, item := range items {
		tr := bytes.TrimSpace(item)
		if len(tr) == 0 || tr[0] != '{' || !json.Valid(tr) {
			return fmt.Errorf("%w: invalid task_provider_state item[%d]", ErrInvalidInput, i)
		}
	}
	rawItems, err := json.Marshal(items)
	if err != nil {
		return err
	}
	statelessInt := 0
	if st.Stateless {
		statelessInt = 1
	}
	now := nowStr(time.Now().UTC())

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if revision != nil {
		if _, err := checkRunActiveTx(ctx, tx, taskID, st.RunID, *revision); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO task_provider_state(
			task_id, run_id, protocol, previous_response_id, stateless, state_items_json, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(task_id) DO UPDATE SET
			run_id = excluded.run_id,
			protocol = excluded.protocol,
			previous_response_id = excluded.previous_response_id,
			stateless = excluded.stateless,
			state_items_json = excluded.state_items_json,
			updated_at = excluded.updated_at`,
		taskID, st.RunID, st.Protocol, st.PreviousResponseID, statelessInt, string(rawItems), now,
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ClearTaskProviderState(ctx context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM task_provider_state WHERE task_id = ?`, strings.TrimSpace(taskID))
	return err
}
