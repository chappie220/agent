package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/provider"
	"github.com/local/new-agent/internal/review"
	"github.com/local/new-agent/internal/store"
)

const (
	MaxToolOutputBytes    = 32 * 1024
	MaxToolArgumentBytes  = 256 * 1024
	maxWorkspaceReadBytes = 10 << 20
)

type ToolContext struct {
	SessionID       string
	TaskID          string
	RunID           string
	StepID          string
	ActionID        string
	TaskTitle       string
	TaskGoal        string
	TaskConstraints string
	Store           *store.Store
	WorkDir         string
	CheckActive     func(context.Context) error
	ToolCallID      string
}

type ToolResult struct {
	Output           string   `json:"output"`
	ArtifactIDs      []string `json:"artifact_ids,omitempty"`
	Verified         bool     `json:"verified,omitempty"`
	Heavy            bool     `json:"heavy,omitempty"`
	SubtaskID        string   `json:"subtask_id,omitempty"`
	ObservationSaved bool     `json:"-"`
}

var ErrSideEffectUnconfirmed = errors.New("tool side effect requires reconciliation")

type Tool interface {
	Definition() provider.ToolDef
	IsHeavy() bool
	Execute(ctx context.Context, tc ToolContext, argsJSON string) (ToolResult, error)
}

type Runner struct {
	store          *store.Store
	workspaceDir   string
	mu             sync.RWMutex
	tools          map[string]Tool
	heavySemaphore chan struct{}

	reviewMu      sync.RWMutex
	reviewMode    string
	reviewModeErr error
	reviewer      review.Reviewer
	approvals     ApprovalService
}

func NewRunner(st *store.Store, workspaceDir string, maxHeavy int) (*Runner, error) {
	if maxHeavy <= 0 {
		maxHeavy = 1
	}
	absWs, err := filepath.Abs(workspaceDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absWs, 0o750); err != nil {
		return nil, err
	}
	r := &Runner{
		store:          st,
		workspaceDir:   absWs,
		tools:          make(map[string]Tool),
		heavySemaphore: make(chan struct{}, maxHeavy),
		reviewMode:     review.ModeReview,
	}
	r.Register(&fileReadTool{ws: absWs})
	r.Register(&fileWriteTool{ws: absWs})
	r.Register(&fileSearchTool{ws: absWs})
	r.Register(newExecCmdTool(absWs))
	r.Register(newHTTPFetchTool())
	r.Register(&verifyFileTool{ws: absWs})
	return r, nil
}

// SetExecLimitsForTest adjusts exec_cmd timeout and output/drain limits for deterministic tests.
func (r *Runner) SetExecLimitsForTest(timeout time.Duration, maxCapture, maxDrain int) {
	r.mu.RLock()
	t := r.tools["exec_cmd"]
	r.mu.RUnlock()
	if ec, ok := t.(*execCmdTool); ok {
		ec.setLimits(timeout, maxCapture, maxDrain)
	}
}

// ConfigureReview configures the central M4 review gate for exec_cmd and browser_interact.
// Default mode is "review" (fail-closed when unconfigured); "full_access" is opt-in bypass.
func (r *Runner) ConfigureReview(rawMode string, rev review.Reviewer, approvals ApprovalService) {
	mode, err := review.NormalizeMode(rawMode)
	r.reviewMu.Lock()
	r.reviewMode = mode
	r.reviewModeErr = err
	r.reviewer = rev
	r.approvals = approvals
	r.reviewMu.Unlock()
}

func (r *Runner) SetReviewer(rev review.Reviewer) {
	r.reviewMu.Lock()
	r.reviewer = rev
	r.reviewMu.Unlock()
}

func (r *Runner) SetReviewMode(rawMode string) {
	mode, err := review.NormalizeMode(rawMode)
	r.reviewMu.Lock()
	r.reviewMode = mode
	r.reviewModeErr = err
	r.reviewMu.Unlock()
}

func (r *Runner) SetApprovalService(approvals ApprovalService) {
	r.reviewMu.Lock()
	r.approvals = approvals
	r.reviewMu.Unlock()
}

func (r *Runner) ApprovalService() ApprovalService {
	r.reviewMu.RLock()
	defer r.reviewMu.RUnlock()
	return r.approvals
}

func (r *Runner) Register(t Tool) {
	def := t.Definition()
	r.mu.Lock()
	r.tools[def.Name] = t
	r.mu.Unlock()
}

func (r *Runner) UnregisterPrefix(prefix string) {
	r.mu.Lock()
	for name := range r.tools {
		if strings.HasPrefix(name, prefix) {
			delete(r.tools, name)
		}
	}
	r.mu.Unlock()
}

func (r *Runner) Definitions() []provider.ToolDef {
	r.mu.RLock()
	defs := make([]provider.ToolDef, 0, len(r.tools))
	for _, t := range r.tools {
		defs = append(defs, t.Definition())
	}
	r.mu.RUnlock()
	sort.Slice(defs, func(i, j int) bool {
		return defs[i].Name < defs[j].Name
	})
	return defs
}

func (r *Runner) WorkspaceDir() string { return r.workspaceDir }

func (r *Runner) Run(ctx context.Context, tc ToolContext, actionID, toolName, argsJSON string) (domain.ToolInvocation, ToolResult, error) {
	r.mu.RLock()
	t, ok := r.tools[toolName]
	r.mu.RUnlock()
	if !ok {
		return domain.ToolInvocation{}, ToolResult{}, fmt.Errorf("unknown tool %q", toolName)
	}
	if len(argsJSON) > MaxToolArgumentBytes {
		return domain.ToolInvocation{}, ToolResult{}, fmt.Errorf("tool arguments exceed maximum size (%d bytes > %d-byte limit)", len(argsJSON), MaxToolArgumentBytes)
	}
	tc.ActionID = actionID
	tc.Store = r.store
	tc.WorkDir = r.workspaceDir

	// Preserve ActionID idempotency before review/approval so already-succeeded side effects
	// are never re-reviewed or re-executed, and in-flight/reconcile_pending actions remain blocked.
	if r.store != nil && strings.TrimSpace(actionID) != "" {
		existing, err := r.store.FindBlockingInvocation(ctx, actionID)
		if err != nil {
			return domain.ToolInvocation{}, ToolResult{}, err
		}
		if existing != nil {
			if existing.Status == domain.InvocationSucceeded {
				var res ToolResult
				_ = json.Unmarshal([]byte(existing.ResultJSON), &res)
				return *existing, res, nil
			}
			return *existing, ToolResult{}, fmt.Errorf("invocation %s requires reconciliation (status=%s)", existing.ActionID, existing.Status)
		}
	}

	if tc.CheckActive != nil && mayRepeatSideEffect(toolName) {
		raw, found, err := r.store.SupersededToolReceipt(ctx, tc.TaskID, toolName, review.HashArgs(argsJSON)[:12])
		if err != nil {
			return domain.ToolInvocation{}, ToolResult{}, err
		}
		if found {
			var receipt ToolResult
			if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
				return domain.ToolInvocation{}, ToolResult{}, fmt.Errorf("read previously executed tool receipt: %w", err)
			}
			receipt.Output = "This operation already ran before the subtask retry. Recorded result: " + receipt.Output
			return domain.ToolInvocation{}, receipt, nil
		}
	}

	// Enforce mandatory M4 review & approval gate at the central execution boundary
	// before recording side-effect intent or executing exec_cmd / browser_interact.
	if review.RequiresReview(toolName) {
		if blockErr := r.enforceToolReview(ctx, tc, actionID, toolName, argsJSON); blockErr != nil {
			status := domain.InvocationFailed
			if errors.Is(blockErr, context.Canceled) {
				status = domain.InvocationCancelled
			}
			// Never persist raw tool arguments on blocked/unexecuted calls; retain only SHA-256 binding.
			blockedArgs, _ := json.Marshal(map[string]any{
				"redacted":    true,
				"args_sha256": review.HashArgs(argsJSON),
			})
			safeBlockErr := review.RedactSecrets(blockErr.Error())
			inv := domain.ToolInvocation{
				ActionID: actionID,
				TaskID:   tc.TaskID,
				RunID:    tc.RunID,
				StepID:   tc.StepID,
				ToolName: toolName,
				ArgsJSON: string(blockedArgs),
				Status:   status,
				Error:    safeBlockErr,
			}
			if r.store != nil {
				if recorded, rerr := r.store.RecordBlockedInvocation(context.Background(), inv, status, safeBlockErr); rerr == nil {
					inv = recorded
				}
			}
			return inv, ToolResult{}, blockErr
		}
	}

	// Persist redacted arguments while passing raw argsJSON to execution/hash checks so
	// tool behavior and ActionID idempotency are never broken.
	persistedArgsJSON := review.RedactJSON(argsJSON)
	inv, existing, err := r.store.RecordInvocationIntent(ctx, domain.ToolInvocation{
		ActionID: actionID,
		TaskID:   tc.TaskID,
		RunID:    tc.RunID,
		StepID:   tc.StepID,
		ToolName: toolName,
		ArgsJSON: persistedArgsJSON,
	})
	if err != nil {
		return domain.ToolInvocation{}, ToolResult{}, err
	}
	if existing != nil {
		if existing.Status == domain.InvocationSucceeded {
			var res ToolResult
			_ = json.Unmarshal([]byte(existing.ResultJSON), &res)
			return *existing, res, nil
		}
		return *existing, ToolResult{}, fmt.Errorf("invocation %s requires reconciliation (status=%s)", existing.ActionID, existing.Status)
	}

	if t.IsHeavy() {
		select {
		case r.heavySemaphore <- struct{}{}:
			defer func() { <-r.heavySemaphore }()
		case <-ctx.Done():
			_ = r.store.CompleteInvocation(context.Background(), inv.ID, domain.InvocationCancelled, "", ctx.Err().Error(), nil)
			return inv, ToolResult{}, ctx.Err()
		}
	}

	if tc.CheckActive != nil {
		if err := tc.CheckActive(ctx); err != nil {
			if saveErr := r.store.CompleteInvocation(context.Background(), inv.ID, domain.InvocationCancelled, "", err.Error(), nil); saveErr != nil {
				return inv, ToolResult{}, errors.Join(err, saveErr)
			}
			return inv, ToolResult{}, err
		}
	}

	execCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	res, execErr := t.Execute(execCtx, tc, argsJSON)
	res.Output = review.RedactSecrets(res.Output)
	if len(res.Output) > MaxToolOutputBytes {
		res.Output = res.Output[:MaxToolOutputBytes] + "\n...[truncated]"
	}
	rawRes, _ := json.Marshal(res)
	if len(rawRes) > MaxToolOutputBytes*2 {
		res.Output = truncateBytesWithMarker(res.Output, MaxToolOutputBytes/2, "\n...[truncated]")
		rawRes, _ = json.Marshal(res)
	}
	if execErr != nil {
		status := domain.InvocationFailed
		if errors.Is(execErr, ErrSideEffectUnconfirmed) || (tc.CheckActive != nil && (ctx.Err() != nil || errors.Is(execErr, context.Canceled) || errors.Is(execErr, context.DeadlineExceeded))) {
			status = domain.InvocationReconcilePending
		} else if errors.Is(execErr, context.Canceled) {
			status = domain.InvocationCancelled
		}
		safeErrText := review.RedactSecrets(execErr.Error())
		errStr := truncateBytesWithMarker(safeErrText, maxToolErrorBytes, "...[truncated]")
		if saveErr := r.store.CompleteInvocation(context.Background(), inv.ID, status, string(rawRes), errStr, res.ArtifactIDs); saveErr != nil {
			inv.Status = domain.InvocationReconcilePending
			return inv, res, fmt.Errorf("persist failed tool invocation: %w", saveErr)
		}
		inv.Status = status
		inv.Error = errStr
		inv.ResultJSON = string(rawRes)
		if safeErrText == execErr.Error() {
			return inv, res, execErr
		}
		if errors.Is(execErr, context.Canceled) {
			return inv, res, context.Canceled
		}
		if errors.Is(execErr, context.DeadlineExceeded) {
			return inv, res, fmt.Errorf("%s: %w", errStr, context.DeadlineExceeded)
		}
		return inv, res, errors.New(errStr)
	}

	var observation *store.ToolObservation
	if tc.ToolCallID != "" {
		observation = &store.ToolObservation{SessionID: tc.SessionID, TaskID: tc.TaskID,
			CallID: tc.ToolCallID, ToolName: toolName, Content: res.Output}
	}
	if err := r.store.CompleteInvocationWithObservation(context.Background(), inv.ID, domain.InvocationSucceeded, string(rawRes), "", res.ArtifactIDs, observation); err != nil {
		inv.Status = domain.InvocationReconcilePending
		return inv, res, err
	}
	inv.Status = domain.InvocationSucceeded
	inv.ResultJSON = string(rawRes)
	inv.ArtifactIDs = res.ArtifactIDs
	res.ObservationSaved = observation != nil
	return inv, res, nil
}

func mayRepeatSideEffect(toolName string) bool {
	switch toolName {
	case "file_write", "exec_cmd", "browser_interact", "spawn_subtask", "memory_save", "memory_delete":
		return true
	default:
		return strings.HasPrefix(toolName, "mcp__")
	}
}

func (r *Runner) enforceToolReview(ctx context.Context, tc ToolContext, actionID, toolName, argsJSON string) error {
	r.reviewMu.RLock()
	mode := r.reviewMode
	modeErr := r.reviewModeErr
	reviewer := r.reviewer
	approvals := r.approvals
	r.reviewMu.RUnlock()

	argsHash := review.HashArgs(argsJSON)

	if modeErr != nil {
		r.recordReviewEvent(tc, actionID, toolName, argsHash, mode, "error", nil, "invalid NEW_AGENT_TOOL_REVIEW_MODE", "", "", time.Now().UTC())
		return fmt.Errorf("tool %s blocked (fail-closed): invalid NEW_AGENT_TOOL_REVIEW_MODE configuration (admin action required)", toolName)
	}

	if mode == review.ModeFullAccess {
		r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeFullAccess, "bypass", nil, "explicit operator full_access bypass enabled", "", "", time.Now().UTC())
		return nil
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if reviewer == nil {
		r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "error", nil, "reviewer admin configuration missing", "", "", time.Now().UTC())
		return fmt.Errorf("tool %s blocked (fail-closed): reviewer admin configuration required (set NEW_AGENT_REVIEW_API_KEY or OPENAI_API_KEY for OpenAI Decisions model %s, or opt into NEW_AGENT_TOOL_REVIEW_MODE=full_access)", toolName, review.SupportedDecisionModel)
	}

	if utf8.RuneCountInString(argsJSON) > review.MaxReviewArgsRunes || utf8.RuneCountInString(review.RedactSecrets(argsJSON)) > review.MaxReviewArgsRunes {
		r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "error", nil, review.ErrArgsTooLarge.Error(), "", "", time.Now().UTC())
		return fmt.Errorf("tool %s blocked (fail-closed): %s", toolName, review.ErrArgsTooLarge.Error())
	}

	decision, err := reviewer.Review(ctx, review.ReviewRequest{
		TaskTitle:       tc.TaskTitle,
		TaskGoal:        tc.TaskGoal,
		TaskConstraints: tc.TaskConstraints,
		ToolName:        toolName,
		ArgsJSON:        argsJSON,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "cancelled", nil, "review cancelled", "", "", time.Now().UTC())
			return context.Canceled
		}
		if errors.Is(err, review.ErrConfigMissing) {
			r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "error", nil, "reviewer admin configuration missing or unsupported model", "", "", time.Now().UTC())
			return fmt.Errorf("tool %s blocked (fail-closed): reviewer admin configuration required (set NEW_AGENT_REVIEW_API_KEY or OPENAI_API_KEY and use supported OpenAI Decisions model %s, or opt into NEW_AGENT_TOOL_REVIEW_MODE=full_access)", toolName, review.SupportedDecisionModel)
		}
		if errors.Is(err, review.ErrArgsTooLarge) {
			r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "error", nil, review.ErrArgsTooLarge.Error(), "", "", time.Now().UTC())
			return fmt.Errorf("tool %s blocked (fail-closed): %s", toolName, review.ErrArgsTooLarge.Error())
		}
		category := "reviewer error"
		switch {
		case errors.Is(err, review.ErrRefusal):
			category = "reviewer refused evaluation"
		case errors.Is(err, review.ErrInvalidResponse):
			category = "invalid structured review response"
		case errors.Is(err, review.ErrProviderError):
			category = "reviewer API error or timeout"
		}
		r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "error", nil, category, "", "", time.Now().UTC())
		return fmt.Errorf("tool %s blocked (fail-closed): %s; manual user action or retry needed", toolName, category)
	}

	if decision.RawScore != nil {
		rs := *decision.RawScore
		if math.IsNaN(rs) || math.IsInf(rs, 0) || rs < 0 || rs > review.MaxDecisionScoreLevel {
			r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "error", nil, "invalid decisions score range", decision.Model, "", time.Now().UTC())
			return fmt.Errorf("tool %s blocked (fail-closed): invalid decisions review response; manual user action or retry needed", toolName)
		}
	}

	cleanReason := capReasonRunes(review.RedactSecrets(strings.TrimSpace(decision.Reason)), review.MaxReasonRunes)
	if decision.RiskScore < 0 || decision.RiskScore > 100 || cleanReason == "" {
		r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "error", nil, "invalid risk score or empty reason", decision.Model, "", time.Now().UTC())
		return fmt.Errorf("tool %s blocked (fail-closed): invalid structured review response; manual user action or retry needed", toolName)
	}

	reviewedAt := decision.ReviewedAt
	if reviewedAt.IsZero() {
		reviewedAt = time.Now().UTC()
	}
	score := decision.RiskScore
	needsApproval := decision.RequiresApproval()
	if needsApproval && score <= review.AutoAllowMaxRiskScore {
		score = review.AutoAllowMaxRiskScore + 1
	}

	if !needsApproval {
		r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "allow", &score, cleanReason, decision.Model, "", reviewedAt)
		return nil
	}

	r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "approval_required", &score, cleanReason, decision.Model, "", reviewedAt)
	if approvals == nil {
		r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "error", &score, "approval service not configured", decision.Model, "", time.Now().UTC())
		return fmt.Errorf("tool %s requires user approval (risk score estimate %d/100), but approval service is not configured (fail-closed)", toolName, score)
	}

	safeSummary, summaryTruncated := review.FormatSafeArgsSummary(toolName, argsJSON)
	if summaryTruncated {
		r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "error", &score, "approval preview exceeded display limit and was truncated (fail-closed)", decision.Model, "", time.Now().UTC())
		return fmt.Errorf("tool %s blocked (fail-closed): approval preview exceeded display limit and was truncated; cannot authorize incomplete operation", toolName)
	}

	approval, approved, aerr := approvals.RequestAndWait(ctx, ApprovalRequest{
		SessionID:    tc.SessionID,
		TaskID:       tc.TaskID,
		RunID:        tc.RunID,
		StepID:       tc.StepID,
		ActionID:     actionID,
		ToolName:     toolName,
		ArgsSHA256:   argsHash,
		ArgsSummary:  safeSummary,
		TaskTitle:    review.FormatSafeTaskTitle(tc.TaskTitle),
		RiskScore:    score,
		ReviewReason: cleanReason,
		ReviewModel:  decision.Model,
	})
	if aerr != nil {
		if errors.Is(aerr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "cancelled", &score, "approval cancelled", decision.Model, approval.ID, time.Now().UTC())
			return context.Canceled
		}
		if errors.Is(aerr, ErrApprovalRejected) {
			r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "rejected", &score, "rejected by user", decision.Model, approval.ID, time.Now().UTC())
			return fmt.Errorf("tool %s rejected by user (approval_id=%s, risk score estimate=%d/100)", toolName, approval.ID, score)
		}
		if errors.Is(aerr, ErrApprovalTimeout) || errors.Is(aerr, store.ErrApprovalExpired) {
			r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "expired", &score, "user approval timed out (default deny)", decision.Model, approval.ID, time.Now().UTC())
			return fmt.Errorf("tool %s denied: user approval timed out after 5 minutes (default deny; approval_id=%s, risk score estimate=%d/100)", toolName, approval.ID, score)
		}
		r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "error", &score, "approval verification failed", decision.Model, approval.ID, time.Now().UTC())
		return fmt.Errorf("tool %s blocked (fail-closed): user approval verification failed", toolName)
	}
	if !approved {
		r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "rejected", &score, "not approved by user", decision.Model, approval.ID, time.Now().UTC())
		return fmt.Errorf("tool %s not approved by user (approval_id=%s)", toolName, approval.ID)
	}

	r.recordReviewEvent(tc, actionID, toolName, argsHash, review.ModeReview, "approved", &score, cleanReason, decision.Model, approval.ID, time.Now().UTC())
	return nil
}

func (r *Runner) recordReviewEvent(
	tc ToolContext,
	actionID, toolName, argsHash, mode, outcome string,
	riskScore *int,
	reason, model, approvalID string,
	reviewedAt time.Time,
) {
	if r.store == nil {
		return
	}
	payload := map[string]any{
		"action_id":   actionID,
		"tool_name":   toolName,
		"args_sha256": argsHash,
		"mode":        mode,
		"outcome":     outcome,
		"reason":      capReasonRunes(review.RedactSecrets(strings.TrimSpace(reason)), review.MaxReasonRunes),
		"reviewed_at": reviewedAt.UTC().Format(time.RFC3339Nano),
	}
	if riskScore != nil {
		payload["risk_score"] = *riskScore
	}
	if model != "" {
		payload["model"] = model
	}
	if approvalID != "" {
		payload["approval_id"] = approvalID
	}
	_, _ = r.store.RecordEvent(context.Background(), tc.SessionID, tc.TaskID, tc.RunID, "tool.review", payload)
}

func capReasonRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

func resolveWorkspaceRelPath(ws, rawPath string) (string, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", fmt.Errorf("path %q must refer to a file inside workspace", rawPath)
	}
	absWs, err := filepath.Abs(ws)
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(rawPath)
	var relToWs string
	if filepath.IsAbs(clean) {
		relToWs, err = filepath.Rel(absWs, clean)
		if err != nil || relToWs == ".." || strings.HasPrefix(relToWs, ".."+string(filepath.Separator)) {
			if wsReal, rerr := filepath.EvalSymlinks(absWs); rerr == nil {
				relReal, rerr2 := filepath.Rel(wsReal, clean)
				if rerr2 == nil && relReal != ".." && !strings.HasPrefix(relReal, ".."+string(filepath.Separator)) {
					relToWs = relReal
					err = nil
				}
			}
		}
	} else {
		target := filepath.Join(absWs, clean)
		relToWs, err = filepath.Rel(absWs, target)
	}
	if err != nil || relToWs == ".." || strings.HasPrefix(relToWs, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes workspace %q", rawPath, ws)
	}
	if relToWs == "" || relToWs == "." {
		return "", fmt.Errorf("path %q must refer to a file inside workspace", rawPath)
	}
	return relToWs, nil
}

func resolveConfinedArtifactPath(ws, relPath string) (string, string, error) {
	absWs, err := filepath.Abs(ws)
	if err != nil {
		return "", "", err
	}
	wsReal, err := filepath.EvalSymlinks(absWs)
	if err != nil {
		return "", "", err
	}
	targetReal, err := filepath.EvalSymlinks(filepath.Join(absWs, relPath))
	if err != nil {
		return "", "", err
	}
	relReal, err := filepath.Rel(wsReal, targetReal)
	if err != nil || relReal == "" || relReal == "." || relReal == ".." || strings.HasPrefix(relReal, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %q escapes workspace %q", relPath, ws)
	}
	return filepath.Join(absWs, relReal), relReal, nil
}

func mkdirAllInRoot(root *os.Root, relDir string, perm os.FileMode) error {
	clean := filepath.Clean(relDir)
	if clean == "." || clean == "" {
		return nil
	}
	parts := strings.Split(filepath.ToSlash(clean), "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return fmt.Errorf("directory %q escapes workspace", relDir)
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		info, err := root.Stat(cur)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("path %q exists and is not a directory", cur)
			}
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if merr := root.Mkdir(cur, perm); merr != nil && !errors.Is(merr, fs.ErrExist) {
			return merr
		}
		info, err = root.Stat(cur)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("path %q exists and is not a directory", cur)
		}
	}
	return nil
}

func readWorkspaceFile(ws, rawPath string) ([]byte, string, string, error) {
	relPath, err := resolveWorkspaceRelPath(ws, rawPath)
	if err != nil {
		return nil, "", "", err
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		return nil, "", "", err
	}
	defer root.Close()

	f, err := root.Open(relPath)
	if err != nil {
		return nil, "", "", err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, "", "", err
	}
	if !info.Mode().IsRegular() {
		return nil, "", "", fmt.Errorf("path %q is not a regular file", rawPath)
	}
	if info.Size() > maxWorkspaceReadBytes {
		return nil, "", "", fmt.Errorf("file %q exceeds maximum read size (%d bytes)", rawPath, maxWorkspaceReadBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxWorkspaceReadBytes+1))
	if err != nil {
		return nil, "", "", err
	}
	if int64(len(data)) > maxWorkspaceReadBytes {
		return nil, "", "", fmt.Errorf("file %q exceeds maximum read size (%d bytes)", rawPath, maxWorkspaceReadBytes)
	}
	absPath, relReal, err := resolveConfinedArtifactPath(ws, relPath)
	if err != nil {
		return nil, "", "", err
	}
	pathInfo, err := root.Stat(relReal)
	if err != nil || !os.SameFile(info, pathInfo) {
		return nil, "", "", fmt.Errorf("path %q changed during read; aborting confined access", rawPath)
	}
	return data, absPath, filepath.ToSlash(relReal), nil
}

func writeWorkspaceFile(ws, rawPath string, data []byte) (string, error) {
	relPath, err := resolveWorkspaceRelPath(ws, rawPath)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		return "", err
	}
	defer root.Close()

	if parent := filepath.Dir(relPath); parent != "." && parent != "" {
		if err := mkdirAllInRoot(root, parent, 0o750); err != nil {
			return "", err
		}
	}
	f, err := root.OpenFile(relPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640)
	if err != nil {
		return "", err
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return "", statErr
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return "", fmt.Errorf("path %q is not a regular file", rawPath)
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	absPath, relReal, err := resolveConfinedArtifactPath(ws, relPath)
	if err != nil {
		return "", err
	}
	pathInfo, err := root.Stat(relReal)
	if err != nil || !os.SameFile(info, pathInfo) {
		return "", fmt.Errorf("path %q changed during write; aborting confined access", rawPath)
	}
	return absPath, nil
}

func readFileInRootBounded(root *os.Root, relPath string, maxBytes int64) ([]byte, error) {
	f, err := root.Open(relPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, fs.ErrInvalid
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, fs.ErrInvalid
	}
	return b, nil
}

type fileReadTool struct{ ws string }

func (t *fileReadTool) IsHeavy() bool { return false }
func (t *fileReadTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "file_read",
		Description: "Read a UTF-8 text file inside the workspace.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Relative path inside workspace"},
			},
			"required": []string{"path"},
		},
	}
}
func (t *fileReadTool) Execute(_ context.Context, _ ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	b, _, _, err := readWorkspaceFile(t.ws, args.Path)
	if err != nil {
		return ToolResult{}, err
	}
	return ToolResult{Output: string(b)}, nil
}

type fileWriteTool struct{ ws string }

func (t *fileWriteTool) IsHeavy() bool { return false }
func (t *fileWriteTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "file_write",
		Description: "Write a file inside the workspace and register it as a task artifact.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": "Relative path inside workspace"},
				"content": map[string]any{"type": "string", "description": "File contents"},
			},
			"required": []string{"path", "content"},
		},
	}
}
func (t *fileWriteTool) Execute(ctx context.Context, tc ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	data := []byte(args.Content)
	p, err := writeWorkspaceFile(t.ws, args.Path, data)
	if err != nil {
		return ToolResult{}, err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	var artIDs []string
	if tc.Store != nil {
		art, err := tc.Store.RegisterExistingArtifact(ctx, tc.TaskID, tc.RunID, "", filepath.Base(p), "file", p, digest, int64(len(data)), "text/plain; charset=utf-8", false)
		if err != nil {
			return ToolResult{}, fmt.Errorf("%w: file was written but artifact registration failed: %v", ErrSideEffectUnconfirmed, err)
		}
		artIDs = append(artIDs, art.ID)
	}
	return ToolResult{
		Output:      fmt.Sprintf("wrote %d bytes to %s (sha256=%s)", len(data), args.Path, digest[:12]),
		ArtifactIDs: artIDs,
	}, nil
}

type fileSearchTool struct{ ws string }

func (t *fileSearchTool) IsHeavy() bool { return false }
func (t *fileSearchTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "file_search",
		Description: "Search file names and text occurrences inside the workspace.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Substring to search for"},
			},
			"required": []string{"query"},
		},
	}
}
func (t *fileSearchTool) Execute(ctx context.Context, _ ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	root, err := os.OpenRoot(t.ws)
	if err != nil {
		return ToolResult{}, err
	}
	defer root.Close()

	var matches []string
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			if rel == "." {
				return walkErr
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			info, serr := root.Stat(rel)
			if serr != nil || !info.Mode().IsRegular() {
				return nil
			}
		} else if !d.Type().IsRegular() {
			return nil
		}

		displayRel := filepath.FromSlash(rel)
		if strings.Contains(displayRel, args.Query) {
			matches = append(matches, displayRel)
		}
		if len(matches) < 50 {
			if b, rerr := readFileInRootBounded(root, rel, 256*1024); rerr == nil && strings.Contains(string(b), args.Query) {
				matches = append(matches, fmt.Sprintf("%s (content match)", displayRel))
			}
		}
		if len(matches) >= 50 {
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return ToolResult{}, err
	}
	if len(matches) == 0 {
		return ToolResult{Output: "no matches found"}, nil
	}
	return ToolResult{Output: strings.Join(matches, "\n")}, nil
}

type verifyFileTool struct{ ws string }

func (t *verifyFileTool) IsHeavy() bool { return false }
func (t *verifyFileTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "verify_file",
		Description: "Verify that a workspace file exists, is non-empty, optionally contains a required substring, and record verified artifact evidence. When the task has acceptance criteria, pass the exact criterion text in 'criterion' to bind this verified file artifact to that single criterion.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":      map[string]any{"type": "string", "description": "Relative path inside workspace"},
				"contains":  map[string]any{"type": "string", "description": "Optional required substring that must appear in the file"},
				"criterion": map[string]any{"type": "string", "description": "Optional exact acceptance criterion text satisfied by this file verification"},
			},
			"required": []string{"path"},
		},
	}
}
func (t *verifyFileTool) Execute(ctx context.Context, tc ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		Path      string `json:"path"`
		Contains  string `json:"contains"`
		Criterion string `json:"criterion"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	b, p, relSlash, err := readWorkspaceFile(t.ws, args.Path)
	if err != nil {
		return ToolResult{}, fmt.Errorf("verification failed: %w", err)
	}
	if len(b) == 0 {
		return ToolResult{}, fmt.Errorf("verification failed: %s is empty", args.Path)
	}
	if args.Contains != "" && !strings.Contains(string(b), args.Contains) {
		return ToolResult{}, fmt.Errorf("verification failed: %s does not contain %q", args.Path, args.Contains)
	}
	sum := sha256.Sum256(b)
	digest := hex.EncodeToString(sum[:])

	var artIDs []string
	if tc.Store != nil && tc.TaskID != "" {
		rules, rerr := tc.Store.ListAcceptanceRules(ctx, tc.TaskID)
		if rerr != nil {
			return ToolResult{}, fmt.Errorf("verification failed: load acceptance rules: %w", rerr)
		}
		if len(rules) > 0 {
			matchedRule, ok := domain.MatchAcceptanceRule(rules, args.Criterion)
			if !ok {
				if art, aerr := tc.Store.RegisterExistingArtifact(ctx, tc.TaskID, tc.RunID, "", filepath.Base(p), "file", p, digest, int64(len(b)), "text/plain; charset=utf-8", false); aerr == nil {
					artIDs = append(artIDs, art.ID)
				}
				reason := "omitted 'criterion'"
				if strings.TrimSpace(args.Criterion) != "" {
					reason = "provided 'criterion' did not exactly match any server-side acceptance rule"
				}
				return ToolResult{
					Output:      fmt.Sprintf("CHECKED %s (%d bytes, sha256=%s), recorded as ordinary unverified artifact only: %s; re-run verify_file with the exact acceptance criterion text and matching file.", args.Path, len(b), digest[:12], reason),
					ArtifactIDs: artIDs,
					Verified:    false,
				}, nil
			}
			// Enforce immutable server-side acceptance rule directly against the actual
			// workspace-relative path, bytes, and SHA-256. Model tool args are claims only.
			if ruleErr := domain.EvaluateFileRule(matchedRule, relSlash, b, digest); ruleErr != nil {
				if art, aerr := tc.Store.RegisterExistingArtifact(ctx, tc.TaskID, tc.RunID, "", filepath.Base(p), "file", p, digest, int64(len(b)), "text/plain; charset=utf-8", false); aerr == nil {
					artIDs = append(artIDs, art.ID)
				}
				return ToolResult{
					Output:      fmt.Sprintf("REJECTED %s (%d bytes, sha256=%s) for criterion %q: %s", args.Path, len(b), digest[:12], matchedRule.RawText, ruleErr.Error()),
					ArtifactIDs: artIDs,
					Verified:    false,
				}, nil
			}
			art, aerr := tc.Store.RegisterExistingArtifact(ctx, tc.TaskID, tc.RunID, "", filepath.Base(p), "verification", p, digest, int64(len(b)), "text/plain; charset=utf-8", true)
			if aerr != nil {
				return ToolResult{}, fmt.Errorf("verification failed: record artifact: %w", aerr)
			}
			artIDs = append(artIDs, art.ID)
			if _, eerr := tc.Store.RecordCompletionEvidence(ctx, store.RecordCompletionEvidenceInput{
				TaskID:               tc.TaskID,
				RunID:                tc.RunID,
				CriterionFingerprint: matchedRule.Fingerprint,
				CriterionText:        matchedRule.RawText,
				ArtifactID:           art.ID,
				ArtifactPath:         art.Path,
				ArtifactSHA256:       art.SHA256,
				EvidenceKind:         "verify_file",
			}); eerr != nil {
				return ToolResult{}, fmt.Errorf("verification failed: record evidence: %w", eerr)
			}
			return ToolResult{
				Output:      fmt.Sprintf("VERIFIED %s (%d bytes, sha256=%s) — evidence bound to server rule [%s]: %s", relSlash, len(b), digest[:12], matchedRule.Kind, matchedRule.RawText),
				ArtifactIDs: artIDs,
				Verified:    true,
			}, nil
		}

		art, aerr := tc.Store.RegisterExistingArtifact(ctx, tc.TaskID, tc.RunID, "", filepath.Base(p), "verification", p, digest, int64(len(b)), "text/plain; charset=utf-8", true)
		if aerr != nil {
			return ToolResult{}, fmt.Errorf("verification failed: record artifact: %w", aerr)
		}
		artIDs = append(artIDs, art.ID)
	}
	return ToolResult{
		Output:      fmt.Sprintf("VERIFIED %s (%d bytes, sha256=%s)", args.Path, len(b), digest[:12]),
		ArtifactIDs: artIDs,
		Verified:    true,
	}, nil
}
