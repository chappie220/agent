package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/local/new-agent/internal/browser"
	"github.com/local/new-agent/internal/config"
	contextbuilder "github.com/local/new-agent/internal/context"
	"github.com/local/new-agent/internal/domain"
	mcpclient "github.com/local/new-agent/internal/mcp"
	"github.com/local/new-agent/internal/provider"
	"github.com/local/new-agent/internal/review"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

const (
	providerSettingKey       = "provider.config"
	maxProviderRetryAttempts = 3
	maxRepeatFailureCount    = 3
)

type ProviderFactory func(domain.ProviderConfig) provider.Provider

type SubmitGoalInput struct {
	SessionID          string
	ParentTaskID       string
	Title              string
	Goal               string
	Constraints        string
	AcceptanceCriteria string
	Budget             domain.TaskBudget
	IdempotencyKey     string
}

type Runtime struct {
	cfg        config.Config
	store       *store.Store
	tools       *tools.Runner
	ctxBuilder  *contextbuilder.Builder
	mcpMgr      *mcpclient.Manager
	approvalSvc *tools.StoreApprovalService

	mu               sync.RWMutex
	providerFactory  ProviderFactory
	nowFunc          func() time.Time
	reviewMode       string
	reviewModeErr    error
	reviewModelErr   error
	reviewConfigured bool
	reviewModel      string
	sessionLocks     map[string]*sync.Mutex
	activeCancels    map[string]context.CancelFunc
	queued           map[string]struct{}

	queue       chan string
	schedNotify chan struct{}
	rootCtx     context.Context
	rootCancel  context.CancelFunc
	wg          sync.WaitGroup
	started     bool
}

func New(cfg config.Config, st *store.Store, tr *tools.Runner) *Runtime {
	reviewMode, reviewModeErr := review.NormalizeMode(cfg.ToolReviewMode)
	reviewer := review.NewOpenAIReviewer(cfg.ReviewAPIKey, cfg.ReviewModel)
	approvalSvc := tools.NewStoreApprovalService(st)

	r := &Runtime{
		cfg:              cfg,
		store:            st,
		tools:            tr,
		ctxBuilder:       contextbuilder.New(st, cfg.AppName),
		mcpMgr:           mcpclient.NewManager(st, cfg.MaxMCPServers),
		approvalSvc:      approvalSvc,
		reviewMode:       reviewMode,
		reviewModeErr:    reviewModeErr,
		reviewModelErr:   reviewer.ConfigError(),
		reviewConfigured: reviewer.Configured(),
		reviewModel:      reviewer.Model(),
		providerFactory: func(pc domain.ProviderConfig) provider.Provider {
			return provider.NewOpenAICompatible(pc.BaseURL, pc.APIKey)
		},
		nowFunc:       func() time.Time { return time.Now().UTC() },
		sessionLocks:  make(map[string]*sync.Mutex),
		activeCancels: make(map[string]context.CancelFunc),
		queued:        make(map[string]struct{}),
		queue:         make(chan string, 256),
		schedNotify:   make(chan struct{}, 1),
	}
	if tr != nil {
		tr.ConfigureReview(cfg.ToolReviewMode, reviewer, approvalSvc)
		tr.Register(&spawnSubtaskTool{store: st})
		tr.Register(&loadSkillTool{store: st})
		tr.Register(&memorySearchTool{store: st})
		tr.Register(&memorySaveTool{store: st})
		tr.Register(browser.NewTool(browser.Options{
			ChromePath:    cfg.ChromePath,
			MaxConcurrent: cfg.MaxHeavyTools,
		}))
	}
	return r
}

// ToolReviewStatus returns public non-secret configuration state for M4 tool review.
// It never exposes any API key.
func (r *Runtime) ToolReviewStatus() domain.ToolReviewStatus {
	r.mu.RLock()
	mode := r.reviewMode
	modeErr := r.reviewModeErr
	modelErr := r.reviewModelErr
	configured := r.reviewConfigured
	model := r.reviewModel
	r.mu.RUnlock()

	st := domain.ToolReviewStatus{
		Mode:       mode,
		Configured: configured,
		Model:      model,
		Endpoint:   review.OpenAIDecisionsEndpoint,
		Bypass:     modeErr == nil && mode == review.ModeFullAccess,
	}
	if modeErr != nil {
		st.Mode = "invalid"
		st.Error = modeErr.Error()
	} else if modelErr != nil && !st.Bypass {
		st.Error = modelErr.Error()
	}
	return st
}

// SetToolReviewer overrides the M4 tool reviewer (useful for deterministic tests).
func (r *Runtime) SetToolReviewer(rev review.Reviewer) {
	r.mu.Lock()
	r.reviewConfigured = rev != nil
	r.reviewModelErr = nil
	r.mu.Unlock()
	if r.tools != nil {
		r.tools.SetReviewer(rev)
	}
}

// SetToolReviewMode overrides the M4 review mode (useful for deterministic tests).
func (r *Runtime) SetToolReviewMode(rawMode string) {
	mode, err := review.NormalizeMode(rawMode)
	r.mu.Lock()
	r.reviewMode = mode
	r.reviewModeErr = err
	r.mu.Unlock()
	if r.tools != nil {
		r.tools.SetReviewMode(rawMode)
	}
}

// SetApprovalTimeout overrides the pending approval wait window (useful for deterministic tests).
func (r *Runtime) SetApprovalTimeout(d time.Duration) {
	if r.approvalSvc != nil {
		r.approvalSvc.SetTimeout(d)
	}
}

// SetApprovalClock overrides the clock used for approval expiration (useful for deterministic tests).
func (r *Runtime) SetApprovalClock(fn func() time.Time) {
	if r.approvalSvc != nil {
		r.approvalSvc.SetClock(fn)
	}
}

func (r *Runtime) ListToolApprovals(ctx context.Context, filter store.ToolApprovalFilter) ([]domain.ToolApproval, error) {
	if r.approvalSvc == nil {
		return []domain.ToolApproval{}, nil
	}
	return r.approvalSvc.List(ctx, filter)
}

func (r *Runtime) GetToolApproval(ctx context.Context, id string) (domain.ToolApproval, error) {
	if r.approvalSvc == nil {
		return domain.ToolApproval{}, store.ErrNotFound
	}
	return r.approvalSvc.Get(ctx, id)
}

func (r *Runtime) ApproveToolApproval(ctx context.Context, id, note string) (domain.ToolApproval, error) {
	if r.approvalSvc == nil {
		return domain.ToolApproval{}, tools.ErrApprovalNotConfigured
	}
	return r.approvalSvc.Approve(ctx, id, note)
}

func (r *Runtime) RejectToolApproval(ctx context.Context, id, note string) (domain.ToolApproval, error) {
	if r.approvalSvc == nil {
		return domain.ToolApproval{}, tools.ErrApprovalNotConfigured
	}
	return r.approvalSvc.Reject(ctx, id, note)
}

// SetClock overrides the runtime clock (useful for deterministic cron/scheduler tests).
func (r *Runtime) SetClock(fn func() time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if fn != nil {
		r.nowFunc = fn
	}
}

func (r *Runtime) now() time.Time {
	r.mu.RLock()
	fn := r.nowFunc
	r.mu.RUnlock()
	if fn == nil {
		return time.Now().UTC()
	}
	return fn().UTC()
}

// SetProviderFactory overrides how provider clients are created (useful for deterministic tests).
func (r *Runtime) SetProviderFactory(fn ProviderFactory) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if fn != nil {
		r.providerFactory = fn
	}
}

func (r *Runtime) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return nil
	}
	r.rootCtx, r.rootCancel = context.WithCancel(ctx)
	r.started = true
	r.mu.Unlock()

	resumedIDs, _, err := r.store.ReconcileOnStartup(ctx)
	if err != nil {
		return fmt.Errorf("startup reconcile: %w", err)
	}

	schedTaskIDs, err := r.ReconcileSchedules(ctx)
	if err != nil {
		return fmt.Errorf("reconcile schedules: %w", err)
	}

	if r.cfg.SkillsDir != "" {
		_, _ = r.store.SyncSkillsFromDir(ctx, r.cfg.SkillsDir)
	}

	if cfgs, cerr := r.ListMCPServerConfigs(ctx); cerr == nil {
		for _, mc := range cfgs {
			if mc.Enabled {
				_, _ = r.ConnectMCPServer(ctx, mc)
			}
		}
	}

	workers := r.cfg.MaxAgentTurns
	if workers <= 0 {
		workers = 2
	}
	for i := 0; i < workers; i++ {
		r.wg.Add(1)
		go r.workerLoop()
	}

	r.wg.Add(1)
	go r.schedulerLoop()

	for _, id := range resumedIDs {
		r.Enqueue(id)
	}
	for _, id := range schedTaskIDs {
		r.Enqueue(id)
	}
	return nil
}

func (r *Runtime) Stop() {
	r.mu.Lock()
	if !r.started {
		r.mu.Unlock()
		return
	}
	cancel := r.rootCancel
	cancels := make([]context.CancelFunc, 0, len(r.activeCancels))
	for _, fn := range r.activeCancels {
		cancels = append(cancels, fn)
	}
	r.started = false
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, fn := range cancels {
		fn()
	}
	r.wg.Wait()
	if r.mcpMgr != nil {
		_ = r.mcpMgr.Close()
	}
}

func (r *Runtime) MCPStatuses() []mcpclient.ServerStatus {
	if r.mcpMgr == nil {
		return []mcpclient.ServerStatus{}
	}
	return r.mcpMgr.Statuses()
}

func (r *Runtime) validateMCPConfig(cfg domain.MCPServerConfig) (domain.MCPServerConfig, error) {
	return mcpclient.ValidateServerConfig(cfg)
}

func (r *Runtime) Enqueue(taskID string) {
	if taskID == "" {
		return
	}
	r.mu.Lock()
	if _, ok := r.queued[taskID]; ok {
		r.mu.Unlock()
		return
	}
	r.queued[taskID] = struct{}{}
	rootCtx := r.rootCtx
	r.mu.Unlock()

	select {
	case r.queue <- taskID:
	default:
		go func() {
			if rootCtx == nil {
				r.queue <- taskID
				return
			}
			select {
			case r.queue <- taskID:
			case <-rootCtx.Done():
			}
		}()
	}
}

func (r *Runtime) SubmitGoal(ctx context.Context, in SubmitGoalInput) (domain.Task, bool, error) {
	goal := strings.TrimSpace(in.Goal)
	if goal == "" {
		return domain.Task{}, false, fmt.Errorf("goal is required")
	}
	if in.SessionID == "" {
		in.SessionID = "default"
	}
	task, dup, err := r.store.CreateTask(ctx, store.CreateTaskInput{
		SessionID:          in.SessionID,
		ParentTaskID:       in.ParentTaskID,
		Title:              strings.TrimSpace(in.Title),
		Goal:               goal,
		Constraints:        strings.TrimSpace(in.Constraints),
		AcceptanceCriteria: strings.TrimSpace(in.AcceptanceCriteria),
		Budget:             in.Budget,
		IdempotencyKey:     strings.TrimSpace(in.IdempotencyKey),
	})
	if err != nil {
		return domain.Task{}, false, err
	}
	if dup {
		return task, true, nil
	}

	if _, err := r.store.AppendMessage(ctx, task.SessionID, task.ID, "user", goal, "", "", ""); err != nil {
		return task, false, err
	}
	r.Enqueue(task.ID)
	return task, false, nil
}

func (r *Runtime) ControlTask(ctx context.Context, taskID, action, instruction string) (domain.Task, error) {
	action = strings.TrimSpace(strings.ToLower(action))
	instruction = strings.TrimSpace(instruction)

	if action == "pause" || action == "cancel" || action == "steer" {
		r.cancelActiveTask(taskID)
	}

	res, err := r.store.ApplyUserControlDetailed(ctx, taskID, action, instruction)
	if err != nil {
		return domain.Task{}, err
	}
	task := res.Task

	for _, cid := range res.CancelledChildIDs {
		r.cancelActiveTask(cid)
	}

	if (action == "steer" || action == "resume") && instruction != "" {
		_, _ = r.store.AppendMessage(ctx, task.SessionID, task.ID, "user", "[User control: "+action+"] "+instruction, "", "", "")
	}

	if res.WokenParentID != "" {
		r.Enqueue(res.WokenParentID)
	}
	if task.Status == domain.TaskQueued {
		r.Enqueue(task.ID)
	}
	return task, nil
}

func (r *Runtime) GetProviderConfig(ctx context.Context) (domain.ProviderConfig, error) {
	pc := domain.ProviderConfig{
		Name:    r.cfg.DefaultProvider,
		BaseURL: r.cfg.DefaultBaseURL,
		Model:   r.cfg.DefaultModel,
		APIKey:  r.cfg.DefaultAPIKey,
	}
	var stored domain.ProviderConfig
	ok, err := r.store.GetSetting(ctx, providerSettingKey, &stored)
	if err != nil {
		return domain.ProviderConfig{}, err
	}
	if ok {
		if stored.Name != "" {
			pc.Name = stored.Name
		}
		if stored.BaseURL != "" {
			pc.BaseURL = stored.BaseURL
		}
		if stored.Model != "" {
			pc.Model = stored.Model
		}
		if stored.APIKey != "" {
			pc.APIKey = stored.APIKey
		}
	}
	pc.HasKey = pc.APIKey != ""
	return pc, nil
}

func (r *Runtime) GetPublicProviderConfig(ctx context.Context) (domain.ProviderConfig, error) {
	pc, err := r.GetProviderConfig(ctx)
	if err != nil {
		return domain.ProviderConfig{}, err
	}
	pc.HasKey = pc.APIKey != ""
	pc.APIKey = ""
	return pc, nil
}

func (r *Runtime) UpdateProviderConfig(ctx context.Context, in domain.ProviderConfig, clearKey bool) (domain.ProviderConfig, error) {
	cur, err := r.GetProviderConfig(ctx)
	if err != nil {
		return domain.ProviderConfig{}, err
	}
	if strings.TrimSpace(in.Name) != "" {
		cur.Name = strings.TrimSpace(in.Name)
	}
	if strings.TrimSpace(in.BaseURL) != "" {
		cur.BaseURL = strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	}
	if strings.TrimSpace(in.Model) != "" {
		cur.Model = strings.TrimSpace(in.Model)
	}
	if clearKey {
		cur.APIKey = ""
	} else if strings.TrimSpace(in.APIKey) != "" {
		cur.APIKey = strings.TrimSpace(in.APIKey)
	}
	cur.HasKey = cur.APIKey != ""

	if err := r.store.SetSetting(ctx, providerSettingKey, cur); err != nil {
		return domain.ProviderConfig{}, err
	}
	cur.APIKey = ""
	return cur, nil
}

func (r *Runtime) workerLoop() {
	defer r.wg.Done()
	for {
		select {
		case <-r.rootCtx.Done():
			return
		case taskID := <-r.queue:
			r.mu.Lock()
			delete(r.queued, taskID)
			r.mu.Unlock()
			r.executeTask(taskID)
		}
	}
}

func (r *Runtime) sessionLock(sessionID string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.sessionLocks[sessionID]
	if !ok {
		m = &sync.Mutex{}
		r.sessionLocks[sessionID] = m
	}
	return m
}

func (r *Runtime) registerActiveCancel(taskID string, cancel context.CancelFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.activeCancels[taskID] = cancel
}

func (r *Runtime) clearActiveCancel(taskID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.activeCancels, taskID)
}

func (r *Runtime) cancelActiveTask(taskID string) {
	r.mu.Lock()
	fn, ok := r.activeCancels[taskID]
	r.mu.Unlock()
	if ok && fn != nil {
		fn()
	}
}

func (r *Runtime) executeTask(taskID string) {
	task, err := r.store.GetTask(r.rootCtx, taskID)
	if err != nil {
		return
	}
	if task.Status != domain.TaskQueued && task.Status != domain.TaskRunning {
		return
	}

	// Single active writer per session for top-level tasks; isolated lane per subtask so
	// parent/subtask trees and sibling subtasks never self-deadlock on the session lane.
	laneKey := "session:" + task.SessionID
	if task.ParentTaskID != "" {
		laneKey = "subtask:" + task.ID
	}
	sLock := r.sessionLock(laneKey)
	sLock.Lock()
	defer sLock.Unlock()

	if r.rootCtx.Err() != nil {
		return
	}

	// Re-read after acquiring session lock in case user paused/cancelled while waiting.
	task, err = r.store.GetTask(r.rootCtx, taskID)
	if err != nil || (task.Status != domain.TaskQueued && task.Status != domain.TaskRunning) {
		return
	}

	run, task, err := r.store.StartRun(r.rootCtx, task.ID, task.Revision)
	if err != nil {
		return
	}

	runCtx, runCancel := context.WithCancel(r.rootCtx)
	r.registerActiveCancel(task.ID, runCancel)
	defer func() {
		r.clearActiveCancel(task.ID)
		runCancel()
	}()

	usage := task.Usage
	baseDurationMs := task.Usage.DurationMs
	currentRev := task.Revision
	verificationNudged := false
	lastFailSig := ""
	repeatFailCount := 0
	startedAt := time.Now()

	for {
		if runCtx.Err() != nil {
			return
		}
		if usage.Steps >= task.Budget.MaxSteps || usage.ToolCalls >= task.Budget.MaxToolCalls || (usage.TokensIn+usage.TokensOut) >= task.Budget.MaxTokens {
			reason := fmt.Sprintf("budget exhausted (steps=%d/%d, tool_calls=%d/%d, tokens=%d/%d)",
				usage.Steps, task.Budget.MaxSteps,
				usage.ToolCalls, task.Budget.MaxToolCalls,
				usage.TokensIn+usage.TokensOut, task.Budget.MaxTokens,
			)
			_, _ = r.store.AddStep(context.Background(), task.ID, run.ID, "finalize", "Budget exhausted", "failed", reason, "")
			_, wokenParentID, _ := r.store.UpdateTaskFromRunWithWakeup(context.Background(), task.ID, run.ID, currentRev, domain.TaskFailed, "Review budget or resume task", reason, usage, nil)
			if wokenParentID != "" {
				r.Enqueue(wokenParentID)
			}
			return
		}

		// Refresh task snapshot so constraints/usage are up to date.
		latestTask, gerr := r.store.GetTask(runCtx, task.ID)
		if gerr != nil {
			return
		}
		if latestTask.Revision != currentRev {
			// Task was modified externally (e.g. pause/cancel/steer); stop stale run cleanly.
			return
		}
		task = latestTask

		msgs, err := r.ctxBuilder.Build(runCtx, task)
		if err != nil {
			r.failRun(task.ID, run.ID, currentRev, "Failed to build context", err.Error(), usage)
			return
		}

		pc, err := r.GetProviderConfig(runCtx)
		if err != nil {
			r.failRun(task.ID, run.ID, currentRev, "Failed to load provider config", err.Error(), usage)
			return
		}
		r.mu.RLock()
		factory := r.providerFactory
		r.mu.RUnlock()
		prov := factory(pc)

		req := provider.CompletionRequest{
			Model:    pc.Model,
			Messages: msgs,
			Tools:    r.tools.Definitions(),
		}

		resp, err := callProviderWithRetry(runCtx, prov, req)
		if err != nil {
			if errors.Is(err, context.Canceled) || runCtx.Err() != nil {
				return
			}
			r.failRun(task.ID, run.ID, currentRev, "Model call failed", err.Error(), usage)
			return
		}

		usage.Steps++
		usage.TokensIn += resp.Usage.PromptTokens
		usage.TokensOut += resp.Usage.CompletionTokens
		usage.CostUSD += resp.Usage.CostUSD
		usage.DurationMs = baseDurationMs + time.Since(startedAt).Milliseconds()

		// Branch A: Model requested tool calls.
		if len(resp.ToolCalls) > 0 {
			tcJSON, _ := json.Marshal(resp.ToolCalls)
			if _, err := r.store.AppendMessage(runCtx, task.SessionID, task.ID, "assistant", resp.Content, string(tcJSON), "", ""); err != nil {
				return
			}
			modelStep, err := r.store.AddStep(runCtx, task.ID, run.ID, "model", fmt.Sprintf("Model turn %d requested %d tool(s)", usage.Steps, len(resp.ToolCalls)), "completed", summarizeToolCalls(resp.ToolCalls), "Execute requested tools")
			if err != nil {
				return
			}

			var spawnedSubtaskIDs []string
			for i, tc := range resp.ToolCalls {
				if runCtx.Err() != nil {
					return
				}
				actionID := stableActionID(task.ID, usage.Steps, i, tc.Name, tc.Arguments)
				inv, toolRes, toolErr := r.tools.Run(runCtx, tools.ToolContext{
					SessionID:       task.SessionID,
					TaskID:          task.ID,
					RunID:           run.ID,
					StepID:          modelStep.ID,
					TaskTitle:       task.Title,
					TaskGoal:        task.Goal,
					TaskConstraints: task.Constraints,
				}, actionID, tc.Name, tc.Arguments)
				usage.ToolCalls++

				stepKind := "tool"
				if tc.Name == "verify_file" {
					stepKind = "verify"
				}

				if toolErr != nil {
					if errors.Is(toolErr, context.Canceled) || runCtx.Err() != nil {
						return
					}
					if inv.Status == domain.InvocationReconcilePending {
						_, _ = r.store.AddStep(context.Background(), task.ID, run.ID, stepKind, "Tool requires reconciliation: "+tc.Name, "failed", toolErr.Error(), "Reconcile external side effect")
						_, _, _ = r.store.UpdateTaskFromRunWithWakeup(context.Background(), task.ID, run.ID, currentRev, domain.TaskReconcilePending, "Reconcile interrupted tool invocation", toolErr.Error(), usage, &domain.WakeupCondition{Kind: "reconcile", RefID: inv.ActionID})
						return
					}

					sig := tc.Name + ":" + tc.Arguments
					if sig == lastFailSig {
						repeatFailCount++
					} else {
						lastFailSig = sig
						repeatFailCount = 1
					}

					_, _ = r.store.AddStep(runCtx, task.ID, run.ID, stepKind, "Tool failed: "+tc.Name, "failed", toolErr.Error(), "Adjust parameters or retry")
					errPayload := fmt.Sprintf("ERROR executing %s: %s", tc.Name, toolErr.Error())
					_, _ = r.store.AppendMessage(runCtx, task.SessionID, task.ID, "tool", errPayload, "", tc.ID, tc.Name)

					if repeatFailCount >= maxRepeatFailureCount {
						reason := fmt.Sprintf("tool %s failed %d consecutive times with identical arguments: %s", tc.Name, repeatFailCount, toolErr.Error())
						r.failRun(task.ID, run.ID, currentRev, "Stopped repeated failing action", reason, usage)
						return
					}
					continue
				}

				// Reset repetition guard on successful tool execution.
				lastFailSig = ""
				repeatFailCount = 0

				if toolRes.SubtaskID != "" {
					spawnedSubtaskIDs = append(spawnedSubtaskIDs, toolRes.SubtaskID)
				}

				_, _ = r.store.AddStep(runCtx, task.ID, run.ID, stepKind, "Executed "+tc.Name, "completed", toolRes.Output, "Continue with tool observation")
				_, _ = r.store.AppendMessage(runCtx, task.SessionID, task.ID, "tool", toolRes.Output, "", tc.ID, tc.Name)
			}

			if len(spawnedSubtaskIDs) > 0 {
				updated, parked, _, perr := r.store.ParkTaskForSubtasks(runCtx, task.ID, run.ID, currentRev, usage, spawnedSubtaskIDs)
				if perr != nil {
					return
				}
				for _, cid := range spawnedSubtaskIDs {
					r.Enqueue(cid)
				}
				if parked {
					// Release worker turn slot and lane lock while waiting on subtasks.
					return
				}
				currentRev = updated.Revision
				continue
			}

			updated, _, uerr := r.store.UpdateTaskFromRunWithWakeup(runCtx, task.ID, run.ID, currentRev, domain.TaskRunning, "Evaluate tool results and continue", "", usage, nil)
			if uerr != nil {
				return
			}
			currentRev = updated.Revision
			continue
		}

		// Branch B: Model produced a final text response without tool calls.
		if _, err := r.store.AppendMessage(runCtx, task.SessionID, task.ID, "assistant", resp.Content, "", "", ""); err != nil {
			return
		}

		if strings.TrimSpace(task.AcceptanceCriteria) != "" {
			hasVerified, verr := r.hasVerifiedArtifact(runCtx, task.ID)
			if verr != nil {
				r.failRun(task.ID, run.ID, currentRev, "Artifact verification query failed", verr.Error(), usage)
				return
			}
			if !hasVerified {
				if !verificationNudged && usage.Steps < task.Budget.MaxSteps {
					verificationNudged = true
					_, _ = r.store.AddStep(runCtx, task.ID, run.ID, "verify", "Verification evidence missing", "failed", "Acceptance criteria require at least one verified artifact before completion.", "Run verify_file or verification command")
					_, _ = r.store.AppendMessage(runCtx, task.SessionID, task.ID, "user", "Verification gate: acceptance criteria are set, but no verified artifact has been recorded yet. Please verify the deliverable with verify_file or exec_cmd before completing.", "", "", "")
					updated, uerr := r.store.UpdateTaskFromRun(runCtx, task.ID, run.ID, currentRev, domain.TaskRunning, "Verify deliverable artifact to satisfy acceptance criteria", "", usage, nil)
					if uerr != nil {
						return
					}
					currentRev = updated.Revision
					continue
				}
				reason := "acceptance criteria not verified: no verified artifact evidence recorded"
				_, _ = r.store.AddStep(context.Background(), task.ID, run.ID, "verify", "Acceptance verification failed", "failed", reason, "")
				_, wokenParentID, _ := r.store.UpdateTaskFromRunWithWakeup(context.Background(), task.ID, run.ID, currentRev, domain.TaskFailed, "Provide verified artifact or steer task", reason, usage, nil)
				if wokenParentID != "" {
					r.Enqueue(wokenParentID)
				}
				return
			}
		}

		_, _ = r.store.AddStep(runCtx, task.ID, run.ID, "finalize", "Task completed", "completed", resp.Content, "")
		_, wokenParentID, _ := r.store.UpdateTaskFromRunWithWakeup(runCtx, task.ID, run.ID, currentRev, domain.TaskCompleted, "Completed", "", usage, nil)
		if wokenParentID != "" {
			r.Enqueue(wokenParentID)
		}
		return
	}
}

func (r *Runtime) failRun(taskID, runID string, expectedRev int64, title, reason string, usage domain.TaskUsage) {
	_, _ = r.store.AddStep(context.Background(), taskID, runID, "finalize", title, "failed", reason, "Inspect error and resume or steer task")
	_, wokenParentID, _ := r.store.UpdateTaskFromRunWithWakeup(context.Background(), taskID, runID, expectedRev, domain.TaskFailed, "Inspect error and resume", reason, usage, nil)
	if wokenParentID != "" {
		r.Enqueue(wokenParentID)
	}
}

func (r *Runtime) hasVerifiedArtifact(ctx context.Context, taskID string) (bool, error) {
	arts, err := r.store.ListArtifacts(ctx, taskID)
	if err != nil {
		return false, err
	}
	for _, a := range arts {
		if a.Verified {
			return true, nil
		}
	}
	return false, nil
}

func callProviderWithRetry(ctx context.Context, prov provider.Provider, req provider.CompletionRequest) (provider.CompletionResponse, error) {
	var lastErr error
	for attempt := 1; attempt <= maxProviderRetryAttempts; attempt++ {
		resp, err := prov.Complete(ctx, req, nil)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return provider.CompletionResponse{}, err
		}
		var pe *provider.ProviderError
		if !errors.As(err, &pe) || !pe.Retryable || attempt == maxProviderRetryAttempts {
			return provider.CompletionResponse{}, err
		}
		backoff := time.Duration(attempt) * 250 * time.Millisecond
		select {
		case <-ctx.Done():
			return provider.CompletionResponse{}, ctx.Err()
		case <-time.After(backoff):
		}
	}
	return provider.CompletionResponse{}, lastErr
}

func stableActionID(taskID string, stepNum, callIdx int, toolName, argsJSON string) string {
	sum := sha256.Sum256([]byte(argsJSON))
	return fmt.Sprintf("%s:s%d:c%d:%s:%s", taskID, stepNum, callIdx, toolName, hex.EncodeToString(sum[:6]))
}

func summarizeToolCalls(calls []provider.ToolCall) string {
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		names = append(names, c.Name)
	}
	return strings.Join(names, ", ")
}
