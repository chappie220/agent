package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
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
	Mode               domain.TaskMode
	Title              string
	Goal               string
	Constraints        string
	AcceptanceCriteria string
	Budget             domain.TaskBudget
	IdempotencyKey     string
}

type Runtime struct {
	controlMu   sync.Mutex
	cfg         config.Config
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
	activeCancels    map[string]activeTaskRun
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
		ctxBuilder:       contextbuilder.NewWithMemoryPolicy(st, cfg.AppName, cfg.AllowSharedGlobalMemory),
		mcpMgr:           mcpclient.NewManager(st, cfg.MaxMCPServers),
		approvalSvc:      approvalSvc,
		reviewMode:       reviewMode,
		reviewModeErr:    reviewModeErr,
		reviewModelErr:   reviewer.ConfigError(),
		reviewConfigured: reviewer.Configured(),
		reviewModel:      reviewer.Model(),
		providerFactory: func(pc domain.ProviderConfig) provider.Provider {
			p, _, err := provider.NewFromConfig(pc)
			if err != nil {
				return &configErrorProvider{err: err}
			}
			return p
		},
		nowFunc:       func() time.Time { return time.Now().UTC() },
		sessionLocks:  make(map[string]*sync.Mutex),
		activeCancels: make(map[string]activeTaskRun),
		queued:        make(map[string]struct{}),
		queue:         make(chan string, 256),
		schedNotify:   make(chan struct{}, 1),
	}
	if tr != nil {
		tr.ConfigureReview(cfg.ToolReviewMode, reviewer, approvalSvc)
		tr.Register(&spawnSubtaskTool{store: st})
		tr.Register(&loadSkillTool{store: st})
		tr.Register(&memorySearchTool{store: st, allowSharedGlobal: cfg.AllowSharedGlobalMemory})
		tr.Register(&memorySaveTool{store: st, allowSharedGlobal: cfg.AllowSharedGlobalMemory})
		tr.Register(&memoryDeleteTool{store: st, allowSharedGlobal: cfg.AllowSharedGlobalMemory})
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
	if r.cfg.ModelPricingError != nil {
		return r.cfg.ModelPricingError
	}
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

	r.dispatchBudgetWaiters(ctx)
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
	for _, run := range r.activeCancels {
		cancels = append(cancels, run.cancel)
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
		return domain.Task{}, false, fmt.Errorf("%w: goal is required", store.ErrInvalidInput)
	}
	mode, err := domain.NormalizeTaskMode(string(in.Mode))
	if err != nil {
		return domain.Task{}, false, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	if in.SessionID == "" {
		in.SessionID = "default"
	}
	task, dup, err := r.store.CreateTask(ctx, store.CreateTaskInput{
		SessionID:          in.SessionID,
		ParentTaskID:       in.ParentTaskID,
		Mode:               mode,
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
	r.controlMu.Lock()
	defer r.controlMu.Unlock()

	action = strings.TrimSpace(strings.ToLower(action))
	instruction = strings.TrimSpace(instruction)

	res, err := r.store.ApplyUserControlDetailed(ctx, taskID, action, instruction)
	if err != nil {
		return domain.Task{}, err
	}
	task := res.Task

	if res.Unchanged {
		if task.Status == domain.TaskWaiting {
			r.dispatchBudgetWaiters(ctx)
		}
		return task, nil
	}
	if action == "pause" || action == "cancel" {
		r.cancelActiveTask(taskID, "")
	}
	for _, run := range res.InvalidatedRuns {
		r.cancelActiveTask(run.TaskID, run.ID)
	}
	for _, cid := range res.CancelledChildIDs {
		r.cancelActiveTask(cid, "")
	}

	for _, cid := range res.ResumedChildIDs {
		r.Enqueue(cid)
	}
	if res.WokenParentID != "" {
		r.Enqueue(res.WokenParentID)
	}
	if task.Status == domain.TaskQueued {
		r.Enqueue(task.ID)
	}
	if action == "resume" || action == "cancel" {
		r.dispatchBudgetWaiters(ctx)
	}
	return task, nil
}

type configErrorProvider struct {
	err error
}

func (p *configErrorProvider) Name() string { return "invalid-provider" }

func (p *configErrorProvider) Complete(_ context.Context, _ provider.CompletionRequest, _ func(string)) (provider.CompletionResponse, error) {
	return provider.CompletionResponse{}, &provider.ProviderError{
		StatusCode: 400,
		Retryable:  false,
		Message:    review.RedactSecrets(p.err.Error()),
	}
}

func (r *Runtime) GetProviderConfig(ctx context.Context) (domain.ProviderConfig, error) {
	pc := domain.ProviderConfig{
		Name:            r.cfg.DefaultProvider,
		Protocol:        r.cfg.DefaultProtocol,
		BaseURL:         r.cfg.DefaultBaseURL,
		Model:           r.cfg.DefaultModel,
		ReasoningEffort: r.cfg.DefaultReasoningEffort,
	}
	if strings.TrimSpace(pc.Name) == "" {
		pc.Name = "openai-compatible"
	}
	if strings.TrimSpace(pc.BaseURL) == "" {
		pc.BaseURL = "https://api.openai.com/v1"
	}

	_, envOrigin, envOriginErr := provider.NormalizeOrigin(pc.BaseURL)
	envAPIKey := strings.TrimSpace(r.cfg.DefaultAPIKey)

	var stored domain.ProviderConfig
	ok, err := r.store.GetSetting(ctx, providerSettingKey, &stored)
	if err != nil {
		return domain.ProviderConfig{}, err
	}

	fieldSources := map[string]string{
		"name":             "default",
		"protocol":         "default",
		"base_url":         "default",
		"model":            "default",
		"reasoning_effort": "default",
		"api_key":          "none",
	}
	var lockedFields []string

	if r.cfg.EnvProviderSet {
		fieldSources["name"] = "env"
		lockedFields = append(lockedFields, "name")
	} else if ok && strings.TrimSpace(stored.Name) != "" {
		pc.Name = strings.TrimSpace(stored.Name)
		fieldSources["name"] = "store"
	}
	if r.cfg.EnvProtocolSet {
		fieldSources["protocol"] = "env"
		lockedFields = append(lockedFields, "protocol")
	} else if ok && strings.TrimSpace(stored.Protocol) != "" {
		pc.Protocol = strings.TrimSpace(stored.Protocol)
		fieldSources["protocol"] = "store"
	}
	if r.cfg.EnvBaseURLSet {
		fieldSources["base_url"] = "env"
		lockedFields = append(lockedFields, "base_url")
	} else if ok && strings.TrimSpace(stored.BaseURL) != "" {
		pc.BaseURL = strings.TrimSpace(stored.BaseURL)
		fieldSources["base_url"] = "store"
	}
	if r.cfg.EnvModelSet {
		fieldSources["model"] = "env"
		lockedFields = append(lockedFields, "model")
	} else if ok && strings.TrimSpace(stored.Model) != "" {
		pc.Model = strings.TrimSpace(stored.Model)
		fieldSources["model"] = "store"
	}
	if r.cfg.EnvReasoningEffortSet {
		fieldSources["reasoning_effort"] = "env"
		lockedFields = append(lockedFields, "reasoning_effort")
	} else if ok && strings.TrimSpace(stored.ReasoningEffort) != "" {
		pc.ReasoningEffort = strings.TrimSpace(stored.ReasoningEffort)
		fieldSources["reasoning_effort"] = "store"
	}

	canonicalBase, activeOrigin, err := provider.NormalizeOrigin(pc.BaseURL)
	if err != nil {
		return domain.ProviderConfig{}, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	pc.BaseURL = canonicalBase
	pc.Origin = activeOrigin

	caps, err := provider.ResolveCapabilities(pc.Name, pc.Protocol, pc.BaseURL, pc.Model, pc.ReasoningEffort)
	if err != nil {
		return domain.ProviderConfig{}, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	pc.Name = caps.ProviderName
	pc.ResolvedProtocol = string(caps.Protocol)
	if pc.Protocol == "" {
		pc.Protocol = string(provider.ProtocolAuto)
	}
	if pc.ReasoningEffort == "" && caps.ReasoningEffort != "" {
		pc.ReasoningEffort = caps.ReasoningEffort
	}

	// Credential resolution with strict origin isolation:
	// - Env API key is strictly bound to envOrigin; it is NEVER sent to a different SQLite Base URL origin.
	// - When activeOrigin == envOrigin and envAPIKey is set, env takes precedence over SQLite and locks api_key.
	// - Otherwise, only the SQLite credential scoped to (provider, activeOrigin) is used.
	if envAPIKey != "" && envOriginErr == nil && activeOrigin == envOrigin {
		pc.APIKey = envAPIKey
		pc.CredentialSource = "env"
		fieldSources["api_key"] = "env"
		lockedFields = append(lockedFields, "api_key")
	} else {
		if envAPIKey != "" && (envOriginErr != nil || activeOrigin != envOrigin) {
			pc.EnvKeyConflict = true
		}
		if key, found, kerr := r.store.GetProviderOriginCredential(ctx, pc.Name, activeOrigin); kerr != nil {
			return domain.ProviderConfig{}, kerr
		} else if found {
			pc.APIKey = key
			pc.CredentialSource = "store"
			fieldSources["api_key"] = "store"
		}
		if pc.CredentialSource == "" {
			pc.CredentialSource = "none"
			fieldSources["api_key"] = "none"
		}
	}

	pc.HasKey = pc.APIKey != ""
	pc.FieldSources = fieldSources
	pc.LockedFields = lockedFields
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
		cur = domain.ProviderConfig{
			Name:            r.cfg.DefaultProvider,
			Protocol:        r.cfg.DefaultProtocol,
			BaseURL:         r.cfg.DefaultBaseURL,
			Model:           r.cfg.DefaultModel,
			ReasoningEffort: r.cfg.DefaultReasoningEffort,
		}
	}

	// Reject explicit edits to env-locked fields rather than silently ignoring them
	// and returning a misleading success response.
	var lockedViolations []string
	if r.cfg.EnvProviderSet && strings.TrimSpace(in.Name) != "" && !strings.EqualFold(strings.TrimSpace(in.Name), cur.Name) {
		lockedViolations = append(lockedViolations, "name (NEW_AGENT_PROVIDER)")
	}
	if r.cfg.EnvProtocolSet && strings.TrimSpace(in.Protocol) != "" && !strings.EqualFold(strings.TrimSpace(in.Protocol), cur.Protocol) {
		lockedViolations = append(lockedViolations, "protocol (NEW_AGENT_PROVIDER_PROTOCOL)")
	}
	if r.cfg.EnvBaseURLSet && strings.TrimSpace(in.BaseURL) != "" {
		inBase, _, berr := provider.NormalizeOrigin(in.BaseURL)
		if berr != nil {
			return domain.ProviderConfig{}, fmt.Errorf("%w: %v", store.ErrInvalidInput, berr)
		}
		if inBase != cur.BaseURL {
			lockedViolations = append(lockedViolations, "base_url (NEW_AGENT_BASE_URL)")
		}
	}
	if r.cfg.EnvModelSet && strings.TrimSpace(in.Model) != "" && strings.TrimSpace(in.Model) != cur.Model {
		lockedViolations = append(lockedViolations, "model (NEW_AGENT_MODEL)")
	}
	if r.cfg.EnvReasoningEffortSet && strings.TrimSpace(in.ReasoningEffort) != "" && !strings.EqualFold(strings.TrimSpace(in.ReasoningEffort), cur.ReasoningEffort) {
		lockedViolations = append(lockedViolations, "reasoning_effort (NEW_AGENT_REASONING_EFFORT)")
	}
	if len(lockedViolations) > 0 {
		return domain.ProviderConfig{}, fmt.Errorf("%w: cannot modify environment-locked provider settings: %s", store.ErrInvalidTransition, strings.Join(lockedViolations, ", "))
	}

	next := domain.ProviderConfig{
		Name:            cur.Name,
		Protocol:        cur.Protocol,
		BaseURL:         cur.BaseURL,
		Model:           cur.Model,
		ReasoningEffort: cur.ReasoningEffort,
	}
	if strings.TrimSpace(in.Name) != "" {
		next.Name = strings.TrimSpace(in.Name)
	}
	if strings.TrimSpace(in.Protocol) != "" {
		next.Protocol = strings.TrimSpace(in.Protocol)
	}
	if strings.TrimSpace(in.BaseURL) != "" {
		next.BaseURL = strings.TrimSpace(in.BaseURL)
	}
	if strings.TrimSpace(in.Model) != "" {
		next.Model = strings.TrimSpace(in.Model)
	}
	if strings.TrimSpace(in.ReasoningEffort) != "" {
		next.ReasoningEffort = strings.TrimSpace(in.ReasoningEffort)
	}

	canonicalBase, newOrigin, err := provider.NormalizeOrigin(next.BaseURL)
	if err != nil {
		return domain.ProviderConfig{}, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	next.BaseURL = canonicalBase

	// Check whether api_key is locked by environment for the target origin.
	_, envOrigin, envOriginErr := provider.NormalizeOrigin(r.cfg.DefaultBaseURL)
	if strings.TrimSpace(r.cfg.DefaultAPIKey) != "" && envOriginErr == nil && newOrigin == envOrigin {
		if clearKey || strings.TrimSpace(in.APIKey) != "" {
			return domain.ProviderConfig{}, fmt.Errorf("%w: cannot modify environment-locked provider setting: api_key (NEW_AGENT_API_KEY) for origin %s", store.ErrInvalidTransition, newOrigin)
		}
	}

	caps, err := provider.ResolveCapabilities(next.Name, next.Protocol, next.BaseURL, next.Model, next.ReasoningEffort)
	if err != nil {
		return domain.ProviderConfig{}, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	next.Name = caps.ProviderName

	// Persist ONLY non-secret active provider metadata in settings["provider.config"].
	// API keys are stored strictly in provider_credentials scoped by (provider_name, origin),
	// so switching Base URL NEVER copies or reuses the previous origin's API key.
	toStore := domain.ProviderConfig{
		Name:            next.Name,
		Protocol:        next.Protocol,
		BaseURL:         next.BaseURL,
		Model:           next.Model,
		ReasoningEffort: next.ReasoningEffort,
	}
	if err := r.store.SetSetting(ctx, providerSettingKey, toStore); err != nil {
		return domain.ProviderConfig{}, err
	}

	if clearKey {
		if err := r.store.DeleteProviderOriginCredential(ctx, next.Name, newOrigin); err != nil {
			return domain.ProviderConfig{}, err
		}
	} else if key := strings.TrimSpace(in.APIKey); key != "" {
		if err := r.store.SetProviderOriginCredential(ctx, next.Name, newOrigin, key); err != nil {
			return domain.ProviderConfig{}, err
		}
	}

	return r.GetPublicProviderConfig(ctx)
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
			r.dispatchBudgetWaiters(r.rootCtx)
		}
	}
}

func (r *Runtime) dispatchBudgetWaiters(ctx context.Context) {
	ids, err := r.store.DispatchBudgetWaiters(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("dispatch shared budget waiters", "error", err)
		}
		return
	}
	for _, id := range ids {
		r.Enqueue(id)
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

type activeTaskRun struct {
	id     string
	cancel context.CancelFunc
}

func (r *Runtime) registerActiveCancel(taskID, runID string, cancel context.CancelFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.activeCancels[taskID] = activeTaskRun{id: runID, cancel: cancel}
}

func (r *Runtime) clearActiveCancel(taskID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.activeCancels, taskID)
}

func (r *Runtime) cancelActiveTask(taskID, runID string) {
	r.mu.Lock()
	active := r.activeCancels[taskID]
	r.mu.Unlock()
	if active.cancel != nil && (runID == "" || active.id == runID) {
		active.cancel()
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
	r.registerActiveCancel(task.ID, run.ID, runCancel)
	defer func() {
		r.clearActiveCancel(task.ID)
		runCancel()
	}()

	usage := task.Usage
	// Recovery budget floor: if a previous run crashed or was interrupted mid-turn before
	// flushing task.Usage, durable tool_invocations and model steps still count against budget.
	if durableTools, derr := r.store.CountTaskToolInvocations(runCtx, task.ID); derr == nil && durableTools > usage.ToolCalls {
		usage.ToolCalls = durableTools
	}
	if durableSteps, serr := r.store.CountTaskModelSteps(runCtx, task.ID); serr == nil && durableSteps > usage.Steps {
		usage.Steps = durableSteps
	}
	baseDurationMs := task.Usage.DurationMs
	currentRev := task.Revision
	lastVerificationBlocker := ""
	lastFailSig := ""
	repeatFailCount := 0
	startedAt := time.Now()
	var pendingRespDelta []json.RawMessage
	checkActive := func(ctx context.Context) error {
		return r.store.CheckRunActive(ctx, task.ID, run.ID, currentRev)
	}

	canContinue := func() bool {
		err := checkActive(runCtx)
		if err != nil && runCtx.Err() == nil && !errors.Is(err, store.ErrRevisionConflict) {
			slog.Error("check task run authorization", "task_id", task.ID, "error", err)
			r.failRun(task.ID, run.ID, currentRev, "Failed to verify task run authorization", err.Error(), usage)
		}
		return err == nil
	}

	for {
		if runCtx.Err() != nil {
			return
		}
		if isBudgetExhausted(usage, task.Budget) {
			r.failBudgetExhausted(task.ID, run.ID, currentRev, usage, task.Budget, lastVerificationBlocker)
			return
		}
		if treeExhausted, treeReason, _, berr := r.store.CheckTaskTreeBudget(runCtx, task.ID, false); berr != nil {
			r.failRun(task.ID, run.ID, currentRev, "Failed to verify shared task-tree budget", berr.Error(), usage)
			return
		} else if treeExhausted {
			blocker := lastVerificationBlocker
			if blocker == "" {
				blocker = treeReason
			} else {
				blocker = treeReason + "; " + blocker
			}
			r.failBudgetExhausted(task.ID, run.ID, currentRev, usage, task.Budget, blocker)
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

		isResponsesProto := pc.ResolvedProtocol == string(provider.ProtocolResponses)
		var provState store.TaskProviderState
		if isResponsesProto {
			req.Stateless = r.cfg.ResponsesStateless
			req.CompactThreshold = r.cfg.ResponsesCompactThreshold
			loaded, ok, serr := r.store.GetTaskProviderState(runCtx, task.ID)
			if serr != nil {
				r.failRun(task.ID, run.ID, currentRev, "Corrupt or unreadable Responses continuation state", serr.Error(), usage)
				return
			}
			if ok {
				if len(loaded.StateItems) == 0 && strings.TrimSpace(loaded.PreviousResponseID) == "" {
					r.failRun(task.ID, run.ID, currentRev, "Corrupt Responses continuation state", "persisted Responses continuation state is empty (neither state_items nor previous_response_id present)", usage)
					return
				}
				provState = loaded
				provState.StateItems = review.RedactResponsesItems(provState.StateItems)
				if loaded.RunID == "" {
					provState.StateItems = seedResponsesStateItems(msgs)
				} else if loaded.RunID != run.ID {
					provState.StateItems = recoverResponsesToolObservations(provState.StateItems, msgs)
					provState.PreviousResponseID = ""
				}
			} else if usage.Steps > 0 {
				r.failRun(task.ID, run.ID, currentRev, "Missing Responses continuation state", fmt.Sprintf("task has %d prior step(s) but persisted Responses continuation state is missing", usage.Steps), usage)
				return
			} else {
				provState.StateItems = seedResponsesStateItems(msgs)
			}
			// Perform stateless compaction via /responses/compact when configured threshold is exceeded
			// without mutating user-visible messages or exposing internal reasoning/compaction blobs.
			if r.cfg.ResponsesCompactThreshold > 0 && len(provState.StateItems) > 2 &&
				estimateRawItemsTokens(provState.StateItems) >= r.cfg.ResponsesCompactThreshold {
				if compactor, ok := prov.(provider.Compactor); ok {
					if !canContinue() {
						return
					}
					if compacted, cerr := compactor.Compact(runCtx, pc.Model, provider.ExtractSystemInstructions(msgs), provState.StateItems); cerr == nil && len(compacted) > 0 {
						provState.StateItems = review.RedactResponsesItems(compacted)
						provState.PreviousResponseID = ""
						pendingRespDelta = nil
						provState.TaskID = task.ID
						provState.RunID = run.ID
						provState.Protocol = pc.ResolvedProtocol
						provState.Stateless = req.Stateless
						if saveErr := r.store.SaveTaskProviderStateForRun(runCtx, provState, currentRev); saveErr != nil {
							r.failRun(task.ID, run.ID, currentRev, "Failed to persist compacted Responses state", saveErr.Error(), usage)
							return
						}
					}
				}
			}

			if items, changed := refreshResponsesInputs(provState.StateItems, msgs); changed {
				provState.StateItems = items
				provState.PreviousResponseID = ""
				pendingRespDelta = nil
			}

			if !req.Stateless && strings.TrimSpace(provState.PreviousResponseID) != "" && len(pendingRespDelta) > 0 {
				req.PreviousResponseID = strings.TrimSpace(provState.PreviousResponseID)
				req.ContinuationInput = pendingRespDelta
			} else if len(provState.StateItems) > 0 {
				req.ReplayInputItems = provState.StateItems
			}
		}

		if !canContinue() {
			return
		}
		resp, err := callProviderWithRetry(runCtx, prov, req)
		if err != nil && isResponsesProto && req.PreviousResponseID != "" && isPreviousResponseRecoveryError(err) {
			// Automatic recovery fallback: server rejected or expired previous_response_id;
			// replay exact persisted Responses output items (reasoning, compaction, function_call,
			// function_call_output) statelessly without failing the task.
			req.PreviousResponseID = ""
			req.ContinuationInput = nil
			req.ReplayInputItems = provState.StateItems
			provState.PreviousResponseID = ""
			if !canContinue() {
				return
			}
			resp, err = callProviderWithRetry(runCtx, prov, req)
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || runCtx.Err() != nil {
				return
			}
			r.failRun(task.ID, run.ID, currentRev, "Model call failed", err.Error(), usage)
			return
		}

		applyModelPricing(&resp.Usage, r.cfg.ModelPricing[pc.Model])
		delta := domain.TaskUsage{
			TokensIn: resp.Usage.PromptTokens, TokensOut: resp.Usage.CompletionTokens,
			DurationMs: baseDurationMs + time.Since(startedAt).Milliseconds(),
		}
		switch resp.Usage.CostStatus {
		case provider.CostEstimated:
			delta.EstimatedCostTurns = 1
		case provider.CostUnknown:
			delta.UnknownCostTurns = 1
		}
		usage.EstimatedCostTurns += delta.EstimatedCostTurns
		usage.UnknownCostTurns += delta.UnknownCostTurns
		usage.Steps++
		usage.TokensIn += resp.Usage.PromptTokens
		usage.TokensOut += resp.Usage.CompletionTokens
		usage.CostUSD += resp.Usage.CostUSD
		usage.DurationMs = delta.DurationMs

		// Durably deduct actual post-response model-turn usage in the shared task-tree ledger
		// BEFORE any tool execution or spawn_subtask runs.
		turnTokens := resp.Usage.PromptTokens + resp.Usage.CompletionTokens
		if turnTokens == 0 && resp.Usage.TotalTokens > 0 {
			turnTokens = resp.Usage.TotalTokens
			delta.TokensIn = turnTokens
			usage.TokensIn += turnTokens
		}
		modelLedgerKey := fmt.Sprintf("model:%s:%s:s%d", task.ID, run.ID, usage.Steps)
		if _, _, recErr := r.store.RecordModelBudgetUsage(context.Background(), task.ID, modelLedgerKey, turnTokens, resp.Usage.CostUSD, resp.Usage.CostStatus, delta); recErr != nil {
			r.failRun(task.ID, run.ID, currentRev, "Failed to persist shared task-tree model budget usage", recErr.Error(), usage)
			return
		}

		if !canContinue() {
			return
		}

		if isResponsesProto {
			if len(resp.RawOutputItems) > 0 {
				provState.StateItems = append(provState.StateItems, review.RedactResponsesItems(resp.RawOutputItems)...)
			}
			provState.TaskID = task.ID
			provState.RunID = run.ID
			provState.Protocol = pc.ResolvedProtocol
			provState.Stateless = req.Stateless
			if !req.Stateless && strings.TrimSpace(resp.ResponseID) != "" {
				provState.PreviousResponseID = strings.TrimSpace(resp.ResponseID)
			} else {
				provState.PreviousResponseID = ""
			}
			pendingRespDelta = nil
			if saveErr := r.store.SaveTaskProviderStateForRun(runCtx, provState, currentRev); saveErr != nil {
				r.failRun(task.ID, run.ID, currentRev, "Failed to persist Responses continuation state", saveErr.Error(), usage)
				return
			}
		}

		// Branch A: Model requested tool calls.
		if len(resp.ToolCalls) > 0 {
			tcJSON, _ := json.Marshal(redactToolCallsForStorage(resp.ToolCalls))
			safeAssistantContent := review.RedactSecrets(resp.Content)
			if err := r.store.AppendRunMessage(runCtx, task.ID, run.ID, currentRev, "assistant", safeAssistantContent, string(tcJSON), "", ""); err != nil {
				return
			}
			modelStep, err := r.store.AddStep(runCtx, task.ID, run.ID, "model", fmt.Sprintf("Model turn %d requested %d tool(s)", usage.Steps, len(resp.ToolCalls)), "completed", summarizeToolCalls(resp.ToolCalls), "Execute requested tools")
			if err != nil {
				return
			}

			var spawnedSubtaskIDs []string
			for i, tc := range resp.ToolCalls {
				if !canContinue() {
					return
				}
				// Re-check tool/token/cost budget (both local and shared task-tree ledger) before
				// every side effect; one provider turn can contain a batch.
				treeExhausted, treeReason, _, berr := r.store.CheckTaskTreeBudget(runCtx, task.ID, true)
				if berr != nil {
					r.failRun(task.ID, run.ID, currentRev, "Failed to verify shared task-tree tool budget", berr.Error(), usage)
					return
				}
				if isToolExecutionBudgetExhausted(usage, task.Budget) || treeExhausted {
					verificationBlocker := ""
					if completionCheck, checkErr := r.evaluateExecutionCompletion(runCtx, task); checkErr == nil && !completionCheck.Satisfied {
						verificationBlocker = completionCheck.Feedback
					}
					if treeReason != "" {
						if verificationBlocker == "" {
							verificationBlocker = treeReason
						} else {
							verificationBlocker = treeReason + "; " + verificationBlocker
						}
					}
					r.failBudgetExhausted(task.ID, run.ID, currentRev, usage, task.Budget, verificationBlocker)
					return
				}
				actionID := stableActionID(task.ID, usage.Steps, i, tc.Name, tc.Arguments)
				// Idempotently deduct this tool call in the shared task-tree ledger before execution
				// so spawn_subtask immediately sees the accurate post-call remaining budget.
				if _, _, recErr := r.store.RecordBudgetUsage(context.Background(), task.ID, "tool:"+actionID, "tool_call", 0, 1, 0, 0); recErr != nil {
					r.failRun(task.ID, run.ID, currentRev, "Failed to persist shared task-tree tool budget usage", recErr.Error(), usage)
					return
				}
				inv, toolRes, toolErr := r.tools.Run(runCtx, tools.ToolContext{
					SessionID:       task.SessionID,
					TaskID:          task.ID,
					RunID:           run.ID,
					StepID:          modelStep.ID,
					TaskTitle:       task.Title,
					TaskGoal:        task.Goal,
					TaskConstraints: task.Constraints,
					CheckActive:     checkActive,
					ToolCallID:      tc.ID,
				}, actionID, tc.Name, tc.Arguments)
				usage.ToolCalls++

				stepKind := "tool"
				if tc.Name == "verify_file" {
					stepKind = "verify"
				}

				if toolErr != nil {
					if errors.Is(toolErr, store.ErrRevisionConflict) || errors.Is(toolErr, context.Canceled) || runCtx.Err() != nil {
						return
					}
					safeToolErr := review.RedactSecrets(toolErr.Error())
					if inv.Status == domain.InvocationReconcilePending {
						_, _ = r.store.AddStep(context.Background(), task.ID, run.ID, stepKind, "Tool requires reconciliation: "+tc.Name, "failed", safeToolErr, "Reconcile external side effect")
						_, _, _ = r.store.UpdateTaskFromRunWithWakeup(context.Background(), task.ID, run.ID, currentRev, domain.TaskReconcilePending, "Reconcile interrupted tool invocation", safeToolErr, usage, &domain.WakeupCondition{Kind: "reconcile", RefID: inv.ActionID})
						return
					}

					sig := tc.Name + ":" + tc.Arguments
					if sig == lastFailSig {
						repeatFailCount++
					} else {
						lastFailSig = sig
						repeatFailCount = 1
					}

					_, _ = r.store.AddStep(runCtx, task.ID, run.ID, stepKind, "Tool failed: "+tc.Name, "failed", safeToolErr, "Adjust parameters or retry")
					errPayload := fmt.Sprintf("ERROR executing %s: %s", tc.Name, safeToolErr)
					_, _ = r.store.AppendMessage(runCtx, task.SessionID, task.ID, "tool", errPayload, "", tc.ID, tc.Name)
					if isResponsesProto {
						fco := provider.ResponsesFunctionCallOutputItem(tc.ID, errPayload)
						provState.StateItems = append(provState.StateItems, fco)
						pendingRespDelta = append(pendingRespDelta, fco)
					}

					if repeatFailCount >= maxRepeatFailureCount {
						reason := fmt.Sprintf("tool %s failed %d consecutive times with identical arguments: %s", tc.Name, repeatFailCount, safeToolErr)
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

				safeToolOutput := review.RedactSecrets(toolRes.Output)
				_, _ = r.store.AddStep(runCtx, task.ID, run.ID, stepKind, "Executed "+tc.Name, "completed", safeToolOutput, "Continue with tool observation")
				if !toolRes.ObservationSaved {
					_, _ = r.store.AppendMessage(runCtx, task.SessionID, task.ID, "tool", safeToolOutput, "", tc.ID, tc.Name)
				}
				if isResponsesProto {
					fco := provider.ResponsesFunctionCallOutputItem(tc.ID, safeToolOutput)
					provState.StateItems = append(provState.StateItems, fco)
					pendingRespDelta = append(pendingRespDelta, fco)
				}
			}

			if isResponsesProto && len(pendingRespDelta) > 0 {
				if saveErr := r.store.SaveTaskProviderStateForRun(runCtx, provState, currentRev); saveErr != nil {
					r.failRun(task.ID, run.ID, currentRev, "Failed to persist Responses tool-output continuation state", saveErr.Error(), usage)
					return
				}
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
		safeFinalContent := review.RedactSecrets(resp.Content)

		if domain.DefaultTaskMode(task.Mode) == domain.TaskModeExecution {
			evCheck, verr := r.evaluateExecutionCompletion(runCtx, task)
			if verr != nil {
				r.failRun(task.ID, run.ID, currentRev, "Completion evidence verification failed", verr.Error(), usage)
				return
			}
			if !evCheck.Satisfied {
				if err := r.store.AppendRunMessage(runCtx, task.ID, run.ID, currentRev, "assistant", safeFinalContent, "", "", ""); err != nil {
					return
				}
				lastVerificationBlocker = evCheck.Summary
				_, _ = r.store.AddStep(runCtx, task.ID, run.ID, "verify", "Verification evidence missing", "failed", evCheck.Summary, evCheck.NextStep)
				treeExhausted, treeReason, _, berr := r.store.CheckTaskTreeBudget(runCtx, task.ID, false)
				if berr != nil {
					r.failRun(task.ID, run.ID, currentRev, "Failed to verify shared task-tree budget", berr.Error(), usage)
					return
				}
				if isBudgetExhausted(usage, task.Budget) || treeExhausted {
					blocker := lastVerificationBlocker
					if treeReason != "" {
						blocker = treeReason + "; " + blocker
					}
					r.failBudgetExhausted(task.ID, run.ID, currentRev, usage, task.Budget, blocker)
					return
				}
				if _, err := r.store.AppendMessage(runCtx, task.SessionID, task.ID, "user", evCheck.Feedback, "", "", ""); err != nil {
					return
				}
				if isResponsesProto {
					fbItem := provider.ResponsesUserMessageItem(evCheck.Feedback)
					provState.StateItems = append(provState.StateItems, fbItem)
					pendingRespDelta = append(pendingRespDelta, fbItem)
					if saveErr := r.store.SaveTaskProviderStateForRun(runCtx, provState, currentRev); saveErr != nil {
						r.failRun(task.ID, run.ID, currentRev, "Failed to persist Responses feedback continuation state", saveErr.Error(), usage)
						return
					}
				}
				updated, uerr := r.store.UpdateTaskFromRun(runCtx, task.ID, run.ID, currentRev, domain.TaskRunning, evCheck.NextStep, "", usage, nil)
				if uerr != nil {
					return
				}
				currentRev = updated.Revision
				continue
			}
		}

		result, err := r.store.CompleteRun(runCtx, task.ID, run.ID, currentRev, usage, safeFinalContent)
		if err == nil && result.Task.Status == domain.TaskCompleted {
			_, _ = r.store.AddStep(runCtx, task.ID, run.ID, "finalize", "Task completed", "completed", safeFinalContent, "")
		}
		if result.WokenParentID != "" {
			r.Enqueue(result.WokenParentID)
		}
		return
	}
}

func isBudgetExhausted(usage domain.TaskUsage, budget domain.TaskBudget) bool {
	return (budget.MaxSteps > 0 && usage.Steps >= budget.MaxSteps) ||
		(budget.MaxToolCalls > 0 && usage.ToolCalls >= budget.MaxToolCalls) ||
		(budget.MaxTokens > 0 && (usage.TokensIn+usage.TokensOut) >= budget.MaxTokens) ||
		(budget.MaxCostUSD > 0 && usage.CostUSD >= budget.MaxCostUSD)
}

func isToolExecutionBudgetExhausted(usage domain.TaskUsage, budget domain.TaskBudget) bool {
	return (budget.MaxToolCalls > 0 && usage.ToolCalls >= budget.MaxToolCalls) ||
		(budget.MaxTokens > 0 && (usage.TokensIn+usage.TokensOut) >= budget.MaxTokens) ||
		(budget.MaxCostUSD > 0 && usage.CostUSD >= budget.MaxCostUSD)
}

func (r *Runtime) failBudgetExhausted(taskID, runID string, expectedRev int64, usage domain.TaskUsage, budget domain.TaskBudget, verificationBlocker string) {
	reason := fmt.Sprintf("budget exhausted (steps=%d/%d, tool_calls=%d/%d, tokens=%d/%d)",
		usage.Steps, budget.MaxSteps,
		usage.ToolCalls, budget.MaxToolCalls,
		usage.TokensIn+usage.TokensOut, budget.MaxTokens,
	)
	if strings.TrimSpace(verificationBlocker) != "" {
		reason += "; completion blocked by unsatisfied verification evidence: " + strings.TrimSpace(review.RedactSecrets(verificationBlocker))
	}
	_, _ = r.store.AddStep(context.Background(), taskID, runID, "finalize", "Budget exhausted", "failed", reason, "")
	upd, _ := r.store.UpdateTaskFromRunDetailed(context.Background(), taskID, runID, expectedRev, domain.TaskFailed, "Review budget or resume task", reason, usage, nil)
	for _, cid := range upd.StoppedChildIDs {
		r.cancelActiveTask(cid, "")
	}
	if upd.WokenParentID != "" {
		r.Enqueue(upd.WokenParentID)
	}
}

func (r *Runtime) failRun(taskID, runID string, expectedRev int64, title, reason string, usage domain.TaskUsage) {
	safeReason := review.RedactSecrets(reason)
	_, _ = r.store.AddStep(context.Background(), taskID, runID, "finalize", title, "failed", safeReason, "Inspect error and resume or steer task")
	upd, _ := r.store.UpdateTaskFromRunDetailed(context.Background(), taskID, runID, expectedRev, domain.TaskFailed, "Inspect error and resume", safeReason, usage, nil)
	for _, cid := range upd.StoppedChildIDs {
		r.cancelActiveTask(cid, "")
	}
	if upd.WokenParentID != "" {
		r.Enqueue(upd.WokenParentID)
	}
}

type executionCompletionCheck struct {
	Satisfied bool
	Summary   string
	NextStep  string
	Feedback  string
}

func (r *Runtime) evaluateExecutionCompletion(ctx context.Context, task domain.Task) (executionCompletionCheck, error) {
	artifacts, err := r.store.ListArtifacts(ctx, task.ID)
	if err != nil {
		return executionCompletionCheck{}, err
	}
	rules, err := r.store.ListAcceptanceRules(ctx, task.ID)
	if err != nil {
		return executionCompletionCheck{}, err
	}
	if len(rules) > 0 {
		evidences, err := r.store.ListCompletionEvidence(ctx, task.ID)
		if err != nil {
			return executionCompletionCheck{}, err
		}
		artByID := make(map[string]domain.Artifact, len(artifacts))
		for _, a := range artifacts {
			artByID[a.ID] = a
		}
		evByFP := make(map[string][]domain.CompletionEvidence, len(evidences))
		for _, ev := range evidences {
			evByFP[ev.CriterionFingerprint] = append(evByFP[ev.CriterionFingerprint], ev)
		}

		var unsatisfied []string
		for _, rule := range rules {
			if rule.Kind == domain.RuleUnknown {
				unsatisfied = append(unsatisfied, fmt.Sprintf("%d. %s [unknown/unverifiable rule: never auto-passes]", rule.Index, rule.RawText))
				continue
			}
			list := evByFP[rule.Fingerprint]
			satisfied := false
			lastFailure := ""
			if rule.Kind == domain.RuleTestResult {
				// For test_result rules, ONLY the latest recorded attempt is authoritative:
				// a newer PENDING or FAIL attempt supersedes any earlier PASS and blocks completion.
				if len(list) > 0 {
					ev := list[len(list)-1]
					if ev.EvidenceKind == store.EvidenceKindTestResultPending {
						lastFailure = "latest test_result attempt is incomplete/pending (did not finalize); re-run tests and record a passing test_result"
					} else if ev.EvidenceKind == store.EvidenceKindTestResultFailed {
						lastFailure = "latest test_result attempt failed; re-run tests and record a passing test_result"
					} else if ev.TaskID == task.ID && ev.CriterionFingerprint == rule.Fingerprint && domain.CriterionFingerprint(ev.CriterionText) == rule.Fingerprint {
						art, ok := artByID[ev.ArtifactID]
						if !ok || art.TaskID != task.ID || !art.Verified || art.Kind != "test_result" {
							lastFailure = "latest test_result artifact is missing or unverified"
						} else if art.Path == "" || art.SHA256 == "" || art.Path != ev.ArtifactPath || art.SHA256 != ev.ArtifactSHA256 {
							lastFailure = "latest test_result artifact hash/path mismatch"
						} else if verr := r.verifyRuleAgainstCurrentArtifact(task.ID, rule, art, ev); verr == nil {
							satisfied = true
						} else {
							lastFailure = verr.Error()
						}
					} else {
						lastFailure = "latest test_result evidence identity mismatch"
					}
				}
			} else {
				for i := len(list) - 1; i >= 0; i-- {
					ev := list[i]
					if ev.TaskID != task.ID || ev.CriterionFingerprint != rule.Fingerprint || domain.CriterionFingerprint(ev.CriterionText) != rule.Fingerprint {
						continue
					}
					art, ok := artByID[ev.ArtifactID]
					if !ok || art.TaskID != task.ID || !art.Verified || art.Kind == "command_log" {
						continue
					}
					if art.Path == "" || art.SHA256 == "" || art.Path != ev.ArtifactPath || art.SHA256 != ev.ArtifactSHA256 {
						continue
					}
					if verr := r.verifyRuleAgainstCurrentArtifact(task.ID, rule, art, ev); verr == nil {
						satisfied = true
						break
					} else {
						lastFailure = verr.Error()
					}
				}
			}
			if !satisfied {
				if lastFailure != "" {
					unsatisfied = append(unsatisfied, fmt.Sprintf("%d. %s [%s]", rule.Index, rule.RawText, lastFailure))
				} else if rule.Kind == domain.RuleTestResult {
					unsatisfied = append(unsatisfied, fmt.Sprintf("%d. %s [missing tightly bound test_result evidence for %q]", rule.Index, rule.RawText, rule.ExpectedValue))
				} else {
					unsatisfied = append(unsatisfied, fmt.Sprintf("%d. %s [missing: verify %q with exact criterion text]", rule.Index, rule.RawText, rule.TargetPath))
				}
			}
		}

		if len(unsatisfied) == 0 {
			return executionCompletionCheck{Satisfied: true}, nil
		}

		summary := fmt.Sprintf("%d of %d acceptance criteria lack valid current evidence: %s",
			len(unsatisfied), len(rules), strings.Join(unsatisfied, "; "))
		nextStep := "Record valid verified evidence matching each server-side acceptance rule"
		feedback := strings.Join([]string{
			"Verification gate: execution task cannot complete until every immutable server-side acceptance rule is satisfied by current verified on-disk evidence.",
			"Unsatisfied rules:",
			strings.Join(unsatisfied, "\n"),
			"Call verify_file on the exact required workspace-relative file with the exact criterion text in 'criterion' for file rules, or exec_cmd with the exact required command and criterion text in 'criterion' for test_result rules. Tool arguments are claims only and cannot redefine server rules. Command logs from exec_cmd are never completion evidence solely because exit status is 0. Unknown or unsupported rules never auto-pass; explain any blocker truthfully.",
		}, "\n")
		return executionCompletionCheck{
			Satisfied: false,
			Summary:   summary,
			NextStep:  nextStep,
			Feedback:  feedback,
		}, nil
	}

	// Execution task with no explicit acceptance criteria: still cannot complete from prose alone.
	sawCommandLog := false
	sawStaleVerified := false
	for i := len(artifacts) - 1; i >= 0; i-- {
		a := artifacts[i]
		if a.Kind == "command_log" {
			sawCommandLog = true
			continue
		}
		if !a.Verified || a.Path == "" || a.SHA256 == "" {
			continue
		}
		if r.artifactFileMatchesSHA256(a.Path, a.SHA256) {
			return executionCompletionCheck{Satisfied: true}, nil
		}
		sawStaleVerified = true
	}

	var summary string
	switch {
	case sawStaleVerified:
		summary = "execution task requires current verified non-command-log artifact evidence; previously verified file changed or is missing on disk"
	case sawCommandLog:
		summary = "execution task cannot complete from prose or exec_cmd command_log artifacts alone; no explicit verified non-command-log artifact recorded"
	default:
		summary = "execution task cannot complete from prose alone; at least one explicit verified non-command-log artifact is required"
	}
	nextStep := "Verify deliverable artifact with verify_file before completing"
	feedback := "Verification gate: " + summary + ". Run verify_file on your workspace deliverable to record explicit verified artifact evidence before completing. Never claim unsupported test/external-action evidence; if verification is unsupported, explain the blocker truthfully."
	return executionCompletionCheck{
		Satisfied: false,
		Summary:   summary,
		NextStep:  nextStep,
		Feedback:  feedback,
	}, nil
}

func (r *Runtime) allowedArtifactRoots() []string {
	candidates := []string{r.cfg.WorkspaceDir, r.cfg.ArtifactsDir}
	if r.store != nil {
		candidates = append(candidates, r.store.ArtifactsDir())
	}
	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, root := range candidates {
		trimmed := strings.TrimSpace(root)
		if trimmed == "" {
			continue
		}
		absRoot, err := filepath.Abs(trimmed)
		if err != nil {
			continue
		}
		if _, dup := seen[absRoot]; dup {
			continue
		}
		seen[absRoot] = struct{}{}
		out = append(out, absRoot)
	}
	return out
}

// verifyRuleAgainstCurrentArtifact re-opens the artifact strictly inside its allowed root
// via os.Root, verifies its SHA-256 matches the ledger entry, and re-evaluates the immutable
// server-side acceptance rule directly against the current on-disk file path and bytes.
func (r *Runtime) verifyRuleAgainstCurrentArtifact(taskID string, rule domain.AcceptanceRule, art domain.Artifact, ev domain.CompletionEvidence) error {
	if rule.Kind == domain.RuleTestResult {
		if ev.EvidenceKind != store.EvidenceKindTestResult || art.Kind != "test_result" {
			return fmt.Errorf("test_result rule requires tightly bound passing test_result evidence")
		}
		data, digest, err := r.readConfinedArtifactBytes(art.Path, 2<<20)
		if err != nil {
			return fmt.Errorf("stale: test_result artifact missing or outside allowed roots")
		}
		if digest != ev.ArtifactSHA256 {
			return fmt.Errorf("stale: test_result artifact hash changed on disk")
		}
		var tr store.TestResultPayload
		if err := json.Unmarshal(data, &tr); err != nil {
			return fmt.Errorf("invalid test_result artifact payload")
		}
		if tr.TaskID != taskID || !tr.Passed || tr.ExitCode != 0 {
			return fmt.Errorf("test_result identity or pass status mismatch")
		}
		if strings.TrimSpace(tr.Target) != rule.ExpectedValue {
			return fmt.Errorf("test_result target mismatch: expected %q, got %q", rule.ExpectedValue, tr.Target)
		}
		if strings.TrimSpace(tr.WorkspaceFingerprint) == "" {
			return fmt.Errorf("test_result missing workspace/input fingerprint")
		}
		if len(tr.InputPaths) > 0 {
			return fmt.Errorf("test_result evidence must bind whole-workspace fingerprint; narrowed input_paths are not allowed")
		}
		curFP, fperr := store.ComputeWorkspaceFingerprint(r.cfg.WorkspaceDir, nil)
		if fperr != nil {
			return fmt.Errorf("stale: unable to compute workspace/input fingerprint: %v", fperr)
		}
		if curFP != tr.WorkspaceFingerprint {
			return fmt.Errorf("stale: workspace/input files changed after test_result pass; re-run tests")
		}
		return nil
	}

	// File rules MUST resolve inside the workspace directory and match rule.TargetPath exactly.
	wsAbs, err := filepath.Abs(strings.TrimSpace(r.cfg.WorkspaceDir))
	if err != nil || wsAbs == "" {
		return fmt.Errorf("workspace directory unavailable")
	}
	artAbs, err := filepath.Abs(strings.TrimSpace(art.Path))
	if err != nil {
		return fmt.Errorf("invalid artifact path")
	}
	rel, ok := relPathInsideRoot(wsAbs, artAbs)
	if !ok {
		return fmt.Errorf("file path outside workspace")
	}
	root, err := os.OpenRoot(wsAbs)
	if err != nil {
		return fmt.Errorf("open workspace root failed")
	}
	defer root.Close()

	f, err := root.Open(rel)
	if err != nil {
		return fmt.Errorf("stale: verified file missing or escapes workspace")
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("verified artifact is not a regular file")
	}

	const maxRuleCheckBytes = 10 << 20
	if rule.Kind == domain.RuleFileContains {
		if info.Size() > maxRuleCheckBytes {
			return fmt.Errorf("verified file exceeds maximum size for content verification (%d bytes)", maxRuleCheckBytes)
		}
		data, rerr := io.ReadAll(io.LimitReader(f, maxRuleCheckBytes+1))
		if rerr != nil || int64(len(data)) > maxRuleCheckBytes {
			return fmt.Errorf("failed to read verified file for content check")
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		if digest != ev.ArtifactSHA256 {
			return fmt.Errorf("stale: verified file changed on disk; re-run verify_file")
		}
		return domain.EvaluateFileRule(rule, filepath.ToSlash(rel), data, digest)
	}

	h := sha256.New()
	n, cerr := io.Copy(h, f)
	if cerr != nil {
		return fmt.Errorf("failed to hash verified file")
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if digest != ev.ArtifactSHA256 {
		return fmt.Errorf("stale: verified file changed on disk; re-run verify_file")
	}
	if n == 0 {
		return fmt.Errorf("verified file is empty")
	}
	if rule.Kind == domain.RuleFileSHA256 {
		return domain.EvaluateFileRule(rule, filepath.ToSlash(rel), nil, digest)
	}
	if rule.Kind == domain.RuleFileExists {
		return domain.EvaluateFileRule(rule, filepath.ToSlash(rel), []byte{1}, digest)
	}
	return fmt.Errorf("unsupported acceptance rule kind for streamed verification")
}

func (r *Runtime) readConfinedArtifactBytes(rawPath string, maxBytes int64) ([]byte, string, error) {
	absPath, err := filepath.Abs(strings.TrimSpace(rawPath))
	if err != nil {
		return nil, "", err
	}
	for _, absRoot := range r.allowedArtifactRoots() {
		rel, ok := relPathInsideRoot(absRoot, absPath)
		if !ok {
			continue
		}
		root, rerr := os.OpenRoot(absRoot)
		if rerr != nil {
			return nil, "", rerr
		}
		f, oerr := root.Open(rel)
		_ = root.Close()
		if oerr != nil {
			return nil, "", oerr
		}
		info, serr := f.Stat()
		if serr != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
			_ = f.Close()
			return nil, "", fmt.Errorf("invalid artifact file")
		}
		data, rerr2 := io.ReadAll(io.LimitReader(f, maxBytes+1))
		_ = f.Close()
		if rerr2 != nil || int64(len(data)) > maxBytes {
			return nil, "", fmt.Errorf("artifact exceeds read cap")
		}
		sum := sha256.Sum256(data)
		return data, hex.EncodeToString(sum[:]), nil
	}
	return nil, "", fmt.Errorf("artifact path outside allowed roots")
}

// artifactFileMatchesSHA256 opens rawPath strictly through os.Root confined to the
// workspace or artifacts directories, verifies it is a regular file, and streams
// its bytes through SHA-256 without loading the entire file into memory.
func (r *Runtime) artifactFileMatchesSHA256(rawPath, expectedSHA string) bool {
	if strings.TrimSpace(rawPath) == "" || strings.TrimSpace(expectedSHA) == "" {
		return false
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return false
	}
	for _, absRoot := range r.allowedArtifactRoots() {
		rel, ok := relPathInsideRoot(absRoot, absPath)
		if !ok {
			continue
		}
		root, rerr := os.OpenRoot(absRoot)
		if rerr != nil {
			return false
		}
		f, oerr := root.Open(rel)
		_ = root.Close()
		if oerr != nil {
			return false
		}
		info, serr := f.Stat()
		if serr != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			return false
		}
		h := sha256.New()
		_, cerr := io.Copy(h, f)
		_ = f.Close()
		if cerr != nil {
			return false
		}
		return hex.EncodeToString(h.Sum(nil)) == expectedSHA
	}
	return false
}

func relPathInsideRoot(absRoot, absTarget string) (string, bool) {
	rel, err := filepath.Rel(absRoot, absTarget)
	if err == nil && rel != "" && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return rel, true
	}
	if realRoot, rerr := filepath.EvalSymlinks(absRoot); rerr == nil {
		relReal, rerr2 := filepath.Rel(realRoot, absTarget)
		if rerr2 == nil && relReal != "" && relReal != "." && relReal != ".." && !strings.HasPrefix(relReal, ".."+string(filepath.Separator)) {
			return relReal, true
		}
	}
	return "", false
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

func redactToolCallsForStorage(calls []provider.ToolCall) []provider.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]provider.ToolCall, len(calls))
	for i, c := range calls {
		out[i] = provider.ToolCall{
			ID:        c.ID,
			Name:      c.Name,
			Arguments: review.RedactJSON(c.Arguments),
		}
	}
	return out
}

func seedResponsesStateItems(msgs []provider.ChatMessage) []json.RawMessage {
	items := make([]json.RawMessage, 0, len(msgs))
	for _, m := range msgs {
		switch strings.ToLower(strings.TrimSpace(m.Role)) {
		case "system":
			continue
		case "user":
			items = append(items, provider.ResponsesUserMessageItem(review.RedactSecrets(m.Content)))
		case "assistant":
			if m.Content != "" {
				raw, _ := json.Marshal(map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{
						{"type": "output_text", "text": review.RedactSecrets(m.Content)},
					},
				})
				items = append(items, raw)
			}
			for _, tc := range m.ToolCalls {
				args := review.RedactJSON(tc.Arguments)
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				raw, _ := json.Marshal(map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Name,
					"arguments": args,
				})
				items = append(items, raw)
			}
		case "tool":
			if strings.TrimSpace(m.ToolCallID) != "" {
				items = append(items, provider.ResponsesFunctionCallOutputItem(m.ToolCallID, review.RedactSecrets(m.Content)))
			}
		}
	}
	return items
}

func estimateRawItemsTokens(items []json.RawMessage) int {
	totalChars := 0
	for _, item := range items {
		totalChars += len(item)
	}
	return totalChars / 4
}

func isPreviousResponseRecoveryError(err error) bool {
	var pe *provider.ProviderError
	if !errors.As(err, &pe) {
		return false
	}
	if pe.PreviousResponseInvalid {
		return true
	}
	if pe.StatusCode != 400 && pe.StatusCode != 404 {
		return false
	}
	msg := strings.ToLower(pe.Message)
	return strings.Contains(msg, "previous_response") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "expired") ||
		strings.Contains(msg, "unknown response")
}
