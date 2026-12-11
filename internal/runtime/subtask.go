package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/provider"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

const (
	maxSubtaskDepth      = 3
	maxSubtasksPerParent = 8
)

type spawnSubtaskTool struct {
	store *store.Store
}

func (t *spawnSubtaskTool) IsHeavy() bool { return false }

func (t *spawnSubtaskTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "spawn_subtask",
		Description: "Delegate a bounded sub-goal to an independent persistent subtask with its own Run context. The parent task will enter waiting state (releasing its turn slot) and automatically wake once all spawned subtasks reach a terminal state (completed, failed, or cancelled).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":               map[string]any{"type": "string", "description": "Short title for the subtask"},
				"goal":                map[string]any{"type": "string", "description": "Clear goal and deliverable for the subtask"},
				"constraints":         map[string]any{"type": "string", "description": "Optional constraints for the subtask"},
				"acceptance_criteria": map[string]any{"type": "string", "description": "Optional acceptance criteria requiring verified artifact evidence"},
				"max_steps":           map[string]any{"type": "integer", "description": "Optional step budget for the subtask (1-16)"},
				"idempotency_key":     map[string]any{"type": "string", "description": "Optional stable deduplication key"},
			},
			"required": []string{"goal"},
		},
	}
}

func (t *spawnSubtaskTool) Execute(ctx context.Context, tc tools.ToolContext, argsJSON string) (tools.ToolResult, error) {
	var args struct {
		Title              string `json:"title"`
		Goal               string `json:"goal"`
		Constraints        string `json:"constraints"`
		AcceptanceCriteria string `json:"acceptance_criteria"`
		MaxSteps           int    `json:"max_steps"`
		IdempotencyKey     string `json:"idempotency_key"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return tools.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	goal := strings.TrimSpace(args.Goal)
	if goal == "" {
		return tools.ToolResult{}, fmt.Errorf("subtask goal is required")
	}
	if tc.TaskID == "" {
		return tools.ToolResult{}, fmt.Errorf("parent task context is missing")
	}

	depth, err := subtaskDepth(ctx, t.store, tc.TaskID)
	if err != nil {
		return tools.ToolResult{}, err
	}
	if depth >= maxSubtaskDepth {
		return tools.ToolResult{}, fmt.Errorf("subtask nesting depth limit (%d) exceeded", maxSubtaskDepth)
	}

	parent, perr := t.store.GetTask(ctx, tc.TaskID)
	if perr != nil {
		return tools.ToolResult{}, fmt.Errorf("load parent task: %w", perr)
	}

	sessionID := tc.SessionID
	if sessionID == "" {
		if parent.SessionID != "" {
			sessionID = parent.SessionID
		} else {
			sessionID = "default"
		}
	}

	idemKey := strings.TrimSpace(args.IdempotencyKey)
	if idemKey != "" {
		idemKey = "subtask:" + tc.TaskID + ":" + idemKey
	} else if tc.ActionID != "" {
		idemKey = "subtask:" + tc.ActionID
	}

	children, cerr := t.store.ListChildTasks(ctx, tc.TaskID)
	if cerr != nil {
		return tools.ToolResult{}, fmt.Errorf("list existing subtasks: %w", cerr)
	}
	for _, existing := range children {
		if idemKey != "" && existing.IdempotencyKey == idemKey {
			return tools.ToolResult{
				Output: fmt.Sprintf("spawned subtask %s (title=%q, status=%s, duplicate=%v); parent will wait until subtasks complete",
					existing.ID, existing.Title, existing.Status, true),
				SubtaskID: existing.ID,
			}, nil
		}
	}
	if len(children) >= maxSubtasksPerParent {
		return tools.ToolResult{}, fmt.Errorf("subtask count limit (%d per parent) exceeded", maxSubtasksPerParent)
	}

	// Cap subtask budget strictly within the parent's remaining budget (accounting for
	// parent usage, the current spawn_subtask tool call, and existing children's consumed/reserved budgets).
	durableTools, _ := t.store.CountTaskToolInvocations(ctx, tc.TaskID)
	usedTools := parent.Usage.ToolCalls
	if durableTools > usedTools {
		usedTools = durableTools
	}
	if usedTools == parent.Usage.ToolCalls {
		// Account for this in-flight spawn_subtask call if not yet reflected in parent.Usage.
		usedTools++
	}
	usedSteps := parent.Usage.Steps
	usedTokens := parent.Usage.TokensIn + parent.Usage.TokensOut
	usedCost := parent.Usage.CostUSD
	for _, c := range children {
		if c.Status == domain.TaskCompleted || c.Status == domain.TaskFailed || c.Status == domain.TaskCancelled {
			usedSteps += c.Usage.Steps
			usedTools += c.Usage.ToolCalls
			usedTokens += c.Usage.TokensIn + c.Usage.TokensOut
			usedCost += c.Usage.CostUSD
		} else {
			usedSteps += c.Budget.MaxSteps
			usedTools += c.Budget.MaxToolCalls
			usedTokens += c.Budget.MaxTokens
			usedCost += c.Budget.MaxCostUSD
		}
	}

	remSteps := parent.Budget.MaxSteps - usedSteps
	remTools := parent.Budget.MaxToolCalls - usedTools
	remTokens := parent.Budget.MaxTokens - usedTokens
	remCost := parent.Budget.MaxCostUSD - usedCost
	if remSteps <= 0 || remTools <= 0 || remTokens <= 0 || (parent.Budget.MaxCostUSD > 0 && remCost <= 0) {
		return tools.ToolResult{}, fmt.Errorf("parent remaining budget exhausted (steps=%d, tool_calls=%d, tokens=%d); cannot spawn subtask",
			remSteps, remTools, remTokens)
	}

	maxSteps := args.MaxSteps
	if maxSteps <= 0 {
		maxSteps = 8
	}
	if maxSteps > 16 {
		maxSteps = 16
	}
	if maxSteps > remSteps {
		maxSteps = remSteps
	}
	maxTools := maxSteps * 2
	if maxTools > remTools {
		maxTools = remTools
	}
	maxTokens := int64(100000)
	if maxTokens > remTokens {
		maxTokens = remTokens
	}
	maxCost := 0.5
	if parent.Budget.MaxCostUSD > 0 && maxCost > remCost {
		maxCost = remCost
	}

	child, dup, err := t.store.CreateTask(ctx, store.CreateTaskInput{
		SessionID:          sessionID,
		ParentTaskID:       tc.TaskID,
		Title:              strings.TrimSpace(args.Title),
		Goal:               goal,
		Constraints:        strings.TrimSpace(args.Constraints),
		AcceptanceCriteria: strings.TrimSpace(args.AcceptanceCriteria),
		Budget: domain.TaskBudget{
			MaxSteps:     maxSteps,
			MaxToolCalls: maxTools,
			MaxTokens:    maxTokens,
			MaxCostUSD:   maxCost,
		},
		IdempotencyKey: idemKey,
	})
	if err != nil {
		return tools.ToolResult{}, fmt.Errorf("create subtask: %w", err)
	}
	if !dup {
		if _, err := t.store.AppendMessage(ctx, child.SessionID, child.ID, "user", child.Goal, "", "", ""); err != nil {
			return tools.ToolResult{}, fmt.Errorf("append subtask goal message: %w", err)
		}
	}

	return tools.ToolResult{
		Output: fmt.Sprintf("spawned subtask %s (title=%q, status=%s, duplicate=%v); parent will wait until subtasks complete",
			child.ID, child.Title, child.Status, dup),
		SubtaskID: child.ID,
	}, nil
}

func subtaskDepth(ctx context.Context, st *store.Store, taskID string) (int, error) {
	depth := 0
	cur := taskID
	for cur != "" && depth <= maxSubtaskDepth {
		task, err := st.GetTask(ctx, cur)
		if err != nil {
			return depth, err
		}
		if task.ParentTaskID == "" {
			return depth, nil
		}
		depth++
		cur = task.ParentTaskID
	}
	return depth, nil
}
