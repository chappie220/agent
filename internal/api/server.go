package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/review"
	"github.com/local/new-agent/internal/runtime"
	"github.com/local/new-agent/internal/store"
)

const (
	sessionCookieName  = "na_session"
	sessionTTL         = 7 * 24 * time.Hour
	pairRateLimitMax   = 10
	pairRateLimitWin   = time.Minute
	maxRequestBodySize = 1 << 20
)

type Server struct {
	cfg         config.Config
	store       *store.Store
	runtime     *runtime.Runtime
	webFS       fs.FS
	mux         *http.ServeMux
	pairingCode string
	authSecret  []byte

	rateMu    sync.Mutex
	pairRates map[string][]time.Time
}

func NewServer(cfg config.Config, st *store.Store, rt *runtime.Runtime, webFS fs.FS) (*Server, error) {
	ctx := context.Background()
	if strings.TrimSpace(cfg.PairingCode) != "" {
		if err := ValidateNonPlaceholderSecret("NEW_AGENT_PAIRING_CODE", cfg.PairingCode, 8); err != nil {
			return nil, fmt.Errorf("init pairing code: %w", err)
		}
	}
	if strings.TrimSpace(cfg.AuthSecret) != "" {
		if err := ValidateNonPlaceholderSecret("NEW_AGENT_AUTH_SECRET", cfg.AuthSecret, 12); err != nil {
			return nil, fmt.Errorf("init auth secret: %w", err)
		}
	}
	pairingCode, err := ensureSettingSecret(ctx, st, "auth.pairing_code", cfg.PairingCode, 12)
	if err != nil {
		return nil, fmt.Errorf("init pairing code: %w", err)
	}
	if err := ValidateNonPlaceholderSecret("NEW_AGENT_PAIRING_CODE", pairingCode, 8); err != nil {
		return nil, fmt.Errorf("init pairing code: %w", err)
	}
	authSecretHex, err := ensureSettingSecret(ctx, st, "auth.secret", cfg.AuthSecret, 32)
	if err != nil {
		return nil, fmt.Errorf("init auth secret: %w", err)
	}
	if err := ValidateNonPlaceholderSecret("NEW_AGENT_AUTH_SECRET", authSecretHex, 12); err != nil {
		return nil, fmt.Errorf("init auth secret: %w", err)
	}

	s := &Server{
		cfg:         cfg,
		store:       st,
		runtime:     rt,
		webFS:       webFS,
		mux:         http.NewServeMux(),
		pairingCode: pairingCode,
		authSecret:  []byte(authSecretHex),
		pairRates:   make(map[string][]time.Time),
	}
	s.registerRoutes()
	return s, nil
}

func (s *Server) PairingCode() string {
	return s.pairingCode
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) registerRoutes() {
	// Public endpoints (no auth required)
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/auth/status", s.handleAuthStatus)
	s.mux.HandleFunc("POST /api/auth/pair", s.handlePair)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleLogout)

	// Authenticated API endpoints
	s.mux.HandleFunc("GET /api/snapshot", s.requireAuth(s.handleSnapshot))
	s.mux.HandleFunc("GET /api/messages", s.requireAuth(s.handleListMessageHistory))
	s.mux.HandleFunc("GET /api/sessions", s.requireAuth(s.handleListSessions))
	s.mux.HandleFunc("POST /api/sessions", s.requireAuth(s.handleCreateSession))
	s.mux.HandleFunc("GET /api/tasks", s.requireAuth(s.handleListTasks))
	s.mux.HandleFunc("POST /api/tasks", s.requireAuth(s.handleCreateTask))
	s.mux.HandleFunc("GET /api/tasks/{id}", s.requireAuth(s.handleGetTask))
	s.mux.HandleFunc("POST /api/tasks/{id}/control", s.requireAuth(s.handleControlTask))
	s.mux.HandleFunc("GET /api/schedules", s.requireAuth(s.handleListSchedules))
	s.mux.HandleFunc("POST /api/schedules", s.requireAuth(s.handleCreateSchedule))
	s.mux.HandleFunc("GET /api/schedules/{id}", s.requireAuth(s.handleGetSchedule))
	s.mux.HandleFunc("PATCH /api/schedules/{id}", s.requireAuth(s.handleUpdateSchedule))
	s.mux.HandleFunc("DELETE /api/schedules/{id}", s.requireAuth(s.handleDeleteSchedule))
	s.mux.HandleFunc("GET /api/personas", s.requireAuth(s.handleListPersonas))
	s.mux.HandleFunc("POST /api/personas", s.requireAuth(s.handleCreatePersona))
	s.mux.HandleFunc("GET /api/personas/export", s.requireAuth(s.handleExportPersonas))
	s.mux.HandleFunc("POST /api/personas/import", s.requireAuth(s.handleImportPersonas))
	s.mux.HandleFunc("GET /api/personas/{id}", s.requireAuth(s.handleGetPersona))
	s.mux.HandleFunc("PUT /api/personas/{id}", s.requireAuth(s.handleUpdatePersona))
	s.mux.HandleFunc("PATCH /api/personas/{id}", s.requireAuth(s.handleUpdatePersona))
	s.mux.HandleFunc("POST /api/personas/{id}/activate", s.requireAuth(s.handleActivatePersona))
	s.mux.HandleFunc("DELETE /api/personas/{id}", s.requireAuth(s.handleDeletePersona))
	s.mux.HandleFunc("GET /api/memories", s.requireAuth(s.handleListOrSearchMemories))
	s.mux.HandleFunc("POST /api/memories", s.requireAuth(s.handleCreateMemory))
	s.mux.HandleFunc("GET /api/memories/migrations", s.requireAuth(s.handleListMemoryMigrations))
	s.mux.HandleFunc("POST /api/memories/migrations/{id}/correct", s.requireAuth(s.handleCorrectMemoryMigration))
	s.mux.HandleFunc("GET /api/memories/{id}", s.requireAuth(s.handleGetMemory))
	s.mux.HandleFunc("GET /api/memories/{id}/migrate/preview", s.requireAuth(s.handlePreviewMigrateQuarantinedMemory))
	s.mux.HandleFunc("POST /api/memories/{id}/correct", s.requireAuth(s.handleCorrectMemory))
	s.mux.HandleFunc("POST /api/memories/{id}/migrate", s.requireAuth(s.handleMigrateQuarantinedMemory))
	s.mux.HandleFunc("DELETE /api/memories/{id}", s.requireAuth(s.handleDeleteMemory))
	s.mux.HandleFunc("GET /api/skills", s.requireAuth(s.handleListSkills))
	s.mux.HandleFunc("POST /api/skills", s.requireAuth(s.handleCreateSkill))
	s.mux.HandleFunc("POST /api/skills/sync", s.requireAuth(s.handleSyncSkills))
	s.mux.HandleFunc("GET /api/skills/{name}", s.requireAuth(s.handleGetSkill))
	s.mux.HandleFunc("PATCH /api/skills/{name}", s.requireAuth(s.handleUpdateSkill))
	s.mux.HandleFunc("POST /api/skills/{name}/rollback", s.requireAuth(s.handleRollbackSkill))
	s.mux.HandleFunc("POST /api/skills/{name}/failure", s.requireAuth(s.handleRecordSkillFailure))
	s.mux.HandleFunc("DELETE /api/skills/{name}", s.requireAuth(s.handleDeleteSkill))
	s.mux.HandleFunc("GET /api/mcp/servers", s.requireAuth(s.handleListMCPServers))
	s.mux.HandleFunc("POST /api/mcp/servers", s.requireAuth(s.handleUpsertMCPServer))
	s.mux.HandleFunc("DELETE /api/mcp/servers/{name}", s.requireAuth(s.handleDeleteMCPServer))
	s.mux.HandleFunc("GET /api/approvals", s.requireAuth(s.handleListApprovals))
	s.mux.HandleFunc("GET /api/approvals/{id}", s.requireAuth(s.handleGetApproval))
	s.mux.HandleFunc("POST /api/approvals/{id}/approve", s.requireAuth(s.handleApproveApproval))
	s.mux.HandleFunc("POST /api/approvals/{id}/reject", s.requireAuth(s.handleRejectApproval))
	s.mux.HandleFunc("GET /api/artifacts/{id}", s.requireAuth(s.handleGetArtifact))
	s.mux.HandleFunc("GET /api/artifacts/{id}/content", s.requireAuth(s.handleGetArtifactContent))
	s.mux.HandleFunc("GET /api/settings/provider", s.requireAuth(s.handleGetProvider))
	s.mux.HandleFunc("PUT /api/settings/provider", s.requireAuth(s.handleUpdateProvider))
	s.mux.HandleFunc("GET /api/events", s.requireAuth(s.handleEvents))

	// Static SPA frontend fallback
	s.mux.HandleFunc("/", s.handleStatic)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"app_name": s.cfg.AppName,
	})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": s.isAuthenticated(r),
		"app_name":      s.cfg.AppName,
	})
}

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	if !s.allowPairAttempt(clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "too many pairing attempts; try again later")
		return
	}
	var req struct {
		PairingCode string `json:"pairing_code"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	provided := strings.TrimSpace(req.PairingCode)
	if len(provided) == 0 || subtle.ConstantTimeCompare([]byte(provided), []byte(s.pairingCode)) != 1 {
		writeError(w, http.StatusUnauthorized, "invalid pairing code")
		return
	}

	token := s.issueToken(time.Now().UTC().Add(sessionTTL))
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"token":         token,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": false})
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if sessionID == "" {
		sessionID = "default"
	}
	if _, err := s.store.EnsureSession(ctx, sessionID, ""); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sessions, err := s.store.ListSessions(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	tasks, err := s.store.ListTasks(ctx, sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	messages, err := s.store.ListMessages(ctx, sessionID, 200)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	schedules, err := s.store.ListSchedules(ctx, sessionID, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	personas, err := s.store.ListPersonas(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var activePersona *domain.AgentPersona
	for i := range personas {
		if personas[i].Active {
			p := personas[i]
			activePersona = &p
			break
		}
	}
	memScopes := store.AllowedMemoryScopesForSession(sessionID, s.cfg.AllowSharedGlobalMemory)
	var memories []domain.Memory
	if len(memScopes) > 0 {
		memories, err = s.store.ListMemories(ctx, store.MemoryFilter{
			Scopes: memScopes,
			Limit:  20,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	skills, err := s.store.ListSkillSummaries(ctx, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	latestSeq, err := s.store.LatestEventSeq(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	provCfg, err := s.runtime.GetPublicProviderConfig(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	pendingApprovals, err := s.runtime.ListToolApprovals(ctx, store.ToolApprovalFilter{
		Status: string(domain.ToolApprovalPending),
		Limit:  50,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sessions == nil {
		sessions = []domain.Session{}
	}
	if tasks == nil {
		tasks = []domain.Task{}
	}
	if messages == nil {
		messages = []domain.Message{}
	}
	for i := range tasks {
		tasks[i] = sanitizeTaskForAPI(tasks[i])
	}
	for i := range messages {
		messages[i] = sanitizeMessageForAPI(messages[i])
	}
	if schedules == nil {
		schedules = []domain.Schedule{}
	}
	if personas == nil {
		personas = []domain.AgentPersona{}
	}
	if memories == nil {
		memories = []domain.Memory{}
	}
	if skills == nil {
		skills = []domain.SkillSummary{}
	}
	if pendingApprovals == nil {
		pendingApprovals = []domain.ToolApproval{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"app_name":          s.cfg.AppName,
		"session_id":        sessionID,
		"latest_seq":        latestSeq,
		"sessions":          sessions,
		"tasks":             tasks,
		"messages":          messages,
		"schedules":         schedules,
		"active_persona":    activePersona,
		"personas":          personas,
		"memories":          memories,
		"skills":            skills,
		"mcp_servers":       s.runtime.MCPStatuses(),
		"provider":          provCfg,
		"pending_approvals": pendingApprovals,
		"tool_review":       s.runtime.ToolReviewStatus(),
	})
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.store.ListSessions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sessions == nil {
		sessions = []domain.Session{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sess, err := s.store.EnsureSession(r.Context(), strings.TrimSpace(req.ID), strings.TrimSpace(req.Title))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"session": sess})
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	tasks, err := s.store.ListTasks(r.Context(), sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if tasks == nil {
		tasks = []domain.Task{}
	}
	for i := range tasks {
		tasks[i] = sanitizeTaskForAPI(tasks[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID          string            `json:"session_id"`
		ParentTaskID       string            `json:"parent_task_id"`
		Mode               string            `json:"mode"`
		Title              string            `json:"title"`
		Goal               string            `json:"goal"`
		Constraints        string            `json:"constraints"`
		AcceptanceCriteria string            `json:"acceptance_criteria"`
		Budget             domain.TaskBudget `json:"budget"`
		IdempotencyKey     string            `json:"idempotency_key"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Goal) == "" {
		writeError(w, http.StatusBadRequest, "goal is required")
		return
	}
	mode, err := domain.NormalizeTaskMode(req.Mode)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	task, dup, err := s.runtime.SubmitGoal(r.Context(), runtime.SubmitGoalInput{
		SessionID:          req.SessionID,
		ParentTaskID:       req.ParentTaskID,
		Mode:               mode,
		Title:              req.Title,
		Goal:               req.Goal,
		Constraints:        req.Constraints,
		AcceptanceCriteria: req.AcceptanceCriteria,
		Budget:             req.Budget,
		IdempotencyKey:     req.IdempotencyKey,
	})
	if err != nil {
		writeMappedError(w, err, http.StatusBadRequest)
		return
	}
	status := http.StatusCreated
	if dup {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{
		"task":      task,
		"duplicate": dup,
	})
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	task, err := s.store.GetTask(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	runs, err := s.store.ListRuns(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	steps, err := s.store.ListSteps(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	invocations, err := s.store.ListInvocations(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	artifacts, err := s.store.ListArtifacts(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	evidence, err := s.store.ListCompletionEvidence(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	subtasks, err := s.store.ListChildTasks(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	approvals, err := s.runtime.ListToolApprovals(ctx, store.ToolApprovalFilter{
		TaskID: id,
		Limit:  50,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if runs == nil {
		runs = []domain.Run{}
	}
	if steps == nil {
		steps = []domain.Step{}
	}
	if invocations == nil {
		invocations = []domain.ToolInvocation{}
	}
	if artifacts == nil {
		artifacts = []domain.Artifact{}
	}
	if evidence == nil {
		evidence = []domain.CompletionEvidence{}
	}
	if subtasks == nil {
		subtasks = []domain.Task{}
	}
	if approvals == nil {
		approvals = []domain.ToolApproval{}
	}
	task = sanitizeTaskForAPI(task)
	for i := range runs {
		runs[i].Error = review.RedactSecrets(runs[i].Error)
	}
	for i := range steps {
		steps[i] = sanitizeStepForAPI(steps[i])
	}
	for i := range invocations {
		invocations[i] = sanitizeInvocationForAPI(invocations[i])
	}
	for i := range subtasks {
		subtasks[i] = sanitizeTaskForAPI(subtasks[i])
	}
	var ledger *domain.TaskBudgetLedger
	if l, lerr := s.store.GetTaskBudgetLedger(ctx, id); lerr == nil {
		ledger = &l
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task":          task,
		"runs":          runs,
		"steps":         steps,
		"invocations":   invocations,
		"artifacts":     artifacts,
		"evidence":      evidence,
		"subtasks":      subtasks,
		"approvals":     approvals,
		"budget_ledger": ledger,
	})
}

func (s *Server) handleControlTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Action      string `json:"action"`
		Instruction string `json:"instruction"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	task, err := s.runtime.ControlTask(r.Context(), id, req.Action, req.Instruction)
	if err != nil {
		writeMappedError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	enabledOnly := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("enabled")), "true")
	schedules, err := s.store.ListSchedules(r.Context(), sessionID, enabledOnly)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if schedules == nil {
		schedules = []domain.Schedule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"schedules": schedules})
}

func (s *Server) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID          string `json:"session_id"`
		Title              string `json:"title"`
		CronExpr           string `json:"cron_expr"`
		Goal               string `json:"goal"`
		Constraints        string `json:"constraints"`
		AcceptanceCriteria string `json:"acceptance_criteria"`
		Enabled            *bool  `json:"enabled"`
		CatchupPolicy      string `json:"catchup_policy"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	sc, err := s.runtime.CreateSchedule(r.Context(), runtime.CreateScheduleInput{
		SessionID:          req.SessionID,
		Title:              req.Title,
		CronExpr:           req.CronExpr,
		Goal:               req.Goal,
		Constraints:        req.Constraints,
		AcceptanceCriteria: req.AcceptanceCriteria,
		Enabled:            req.Enabled,
		CatchupPolicy:      req.CatchupPolicy,
	})
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"schedule": sc})
}

func (s *Server) handleGetSchedule(w http.ResponseWriter, r *http.Request) {
	sc, err := s.store.GetSchedule(r.Context(), r.PathValue("id"))
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schedule": sc})
}

func (s *Server) handleUpdateSchedule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title              *string `json:"title"`
		CronExpr           *string `json:"cron_expr"`
		Goal               *string `json:"goal"`
		Constraints        *string `json:"constraints"`
		AcceptanceCriteria *string `json:"acceptance_criteria"`
		Enabled            *bool   `json:"enabled"`
		CatchupPolicy      *string `json:"catchup_policy"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	sc, err := s.runtime.UpdateSchedule(r.Context(), r.PathValue("id"), runtime.UpdateScheduleInput{
		Title:              req.Title,
		CronExpr:           req.CronExpr,
		Goal:               req.Goal,
		Constraints:        req.Constraints,
		AcceptanceCriteria: req.AcceptanceCriteria,
		Enabled:            req.Enabled,
		CatchupPolicy:      req.CatchupPolicy,
	})
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schedule": sc})
}

func (s *Server) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.runtime.DeleteSchedule(r.Context(), id); err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) handleGetArtifact(w http.ResponseWriter, r *http.Request) {
	art, err := s.store.GetArtifact(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "artifact not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifact": art})
}

func (s *Server) handleGetArtifactContent(w http.ResponseWriter, r *http.Request) {
	art, err := s.store.GetArtifact(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "artifact not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	f, err := s.openArtifactFile(art.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeError(w, http.StatusNotFound, "artifact file missing on disk")
			return
		}
		writeError(w, http.StatusForbidden, "artifact path outside allowed directories")
		return
	}
	defer f.Close()

	w.Header().Set("X-Content-Type-Options", "nosniff")
	if art.MimeType != "" {
		w.Header().Set("Content-Type", art.MimeType)
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", filepath.Base(review.RedactSecrets(art.Name))))
	body := io.LimitReader(f, 10<<20)
	if strings.HasPrefix(art.MimeType, "text/") || strings.Contains(art.MimeType, "json") {
		data, err := io.ReadAll(body)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_, _ = io.WriteString(w, review.RedactSecrets(string(data)))
		return
	}
	_, _ = io.Copy(w, body)
}

func (s *Server) handleGetProvider(w http.ResponseWriter, r *http.Request) {
	pc, err := s.runtime.GetPublicProviderConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": pc})
}

func (s *Server) handleUpdateProvider(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name            string `json:"name"`
		Protocol        string `json:"protocol"`
		BaseURL         string `json:"base_url"`
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoning_effort"`
		APIKey          string `json:"api_key"`
		ClearKey        bool   `json:"clear_key"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pc, err := s.runtime.UpdateProviderConfig(r.Context(), domain.ProviderConfig{
		Name:            req.Name,
		Protocol:        req.Protocol,
		BaseURL:         req.BaseURL,
		Model:           req.Model,
		ReasoningEffort: req.ReasoningEffort,
		APIKey:          req.APIKey,
	}, req.ClearKey)
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": pc})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	var afterSeq int64
	if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
			afterSeq = n
		}
	} else if raw := strings.TrimSpace(r.URL.Query().Get("after_seq")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
			afterSeq = n
		}
	}

	// Subscribe BEFORE listing persisted events so nothing is missed across the boundary.
	subID, subCh := s.store.Subscribe()
	defer s.store.Unsubscribe(subID)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	lastSent := afterSeq
	writeSSE := func(ev domain.Event) bool {
		if ev.Seq <= lastSent {
			return true
		}
		ev = sanitizeEventForAPI(ev)
		b, err := json.Marshal(ev)
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, b); err != nil {
			return false
		}
		flusher.Flush()
		lastSent = ev.Seq
		return true
	}

	catchup, err := s.store.ListEventsSince(r.Context(), afterSeq, 500)
	if err == nil {
		for _, ev := range catchup {
			if !writeSSE(ev) {
				return
			}
		}
	}
	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-subCh:
			if !open {
				return
			}
			if !writeSSE(ev) {
				return
			}
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, "api endpoint not found")
		return
	}
	if s.webFS == nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintln(w, "new-agent backend running (no web assets embedded)")
		return
	}

	cleanPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if cleanPath == "" {
		cleanPath = "index.html"
	}
	if f, err := s.webFS.Open(cleanPath); err == nil {
		stat, serr := f.Stat()
		_ = f.Close()
		if serr == nil && !stat.IsDir() {
			http.FileServer(http.FS(s.webFS)).ServeHTTP(w, r)
			return
		}
	}

	// SPA fallback to index.html
	b, err := fs.ReadFile(s.webFS, "index.html")
	if err != nil {
		writeError(w, http.StatusNotFound, "index.html not found")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b)
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAuthenticated(r) {
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		next(w, r)
	}
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	if c, err := r.Cookie(sessionCookieName); err == nil && s.verifyToken(c.Value) {
		return true
	}
	authz := r.Header.Get("Authorization")
	if strings.HasPrefix(authz, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
		if s.verifyToken(tok) {
			return true
		}
	}
	return false
}

func (s *Server) issueToken(exp time.Time) string {
	expStr := strconv.FormatInt(exp.Unix(), 10)
	mac := hmac.New(sha256.New, s.authSecret)
	_, _ = mac.Write([]byte(expStr))
	sig := hex.EncodeToString(mac.Sum(nil))
	return expStr + "." + sig
}

func (s *Server) verifyToken(tok string) bool {
	parts := strings.Split(tok, ".")
	if len(parts) != 2 {
		return false
	}
	expUnix, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().UTC().Unix() > expUnix {
		return false
	}
	mac := hmac.New(sha256.New, s.authSecret)
	_, _ = mac.Write([]byte(parts[0]))
	expectedSig := mac.Sum(nil)
	gotSig, err := hex.DecodeString(parts[1])
	if err != nil {
		return false
	}
	return hmac.Equal(expectedSig, gotSig)
}

func (s *Server) allowPairAttempt(ip string) bool {
	now := time.Now()
	cutoff := now.Add(-pairRateLimitWin)

	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	prev := s.pairRates[ip]
	kept := prev[:0]
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= pairRateLimitMax {
		s.pairRates[ip] = kept
		return false
	}
	s.pairRates[ip] = append(kept, now)
	return true
}

func (s *Server) allowedArtifactRoots() []string {
	candidates := []string{s.cfg.WorkspaceDir, s.cfg.ArtifactsDir}
	if s.store != nil {
		candidates = append(candidates, s.store.ArtifactsDir())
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

// openArtifactFile opens rawPath strictly through os.Root confined to configured
// workspace or artifacts directories so symlinks escaping allowed roots are rejected.
func (s *Server) openArtifactFile(rawPath string) (*os.File, error) {
	if strings.TrimSpace(rawPath) == "" {
		return nil, fs.ErrPermission
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return nil, fs.ErrPermission
	}
	for _, absRoot := range s.allowedArtifactRoots() {
		rel, ok := relPathInsideRoot(absRoot, absPath)
		if !ok {
			continue
		}
		root, rerr := os.OpenRoot(absRoot)
		if rerr != nil {
			if errors.Is(rerr, fs.ErrNotExist) {
				return nil, fs.ErrNotExist
			}
			return nil, fs.ErrPermission
		}
		f, oerr := root.Open(rel)
		_ = root.Close()
		if oerr != nil {
			if errors.Is(oerr, fs.ErrNotExist) {
				return nil, fs.ErrNotExist
			}
			return nil, fs.ErrPermission
		}
		info, serr := f.Stat()
		if serr != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			return nil, fs.ErrPermission
		}
		return f, nil
	}
	return nil, fs.ErrPermission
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

// ValidateNonPlaceholderSecret rejects known public template placeholders and
// weak trivial secrets so misconfigured deployments fail closed at startup.
func ValidateNonPlaceholderSecret(name, val string, minLen int) error {
	s := strings.TrimSpace(val)
	if len(s) < minLen {
		return fmt.Errorf("%s is too short (minimum %d characters)", name, minLen)
	}
	lower := strings.ToLower(s)
	blockedPrefixes := []string{
		"replace-with",
		"replace_with",
		"your-",
		"your_",
		"example-",
		"example_",
		"placeholder",
		"changeme",
		"change-me",
		"change_me",
		"todo",
		"insert-",
	}
	for _, pfx := range blockedPrefixes {
		if strings.HasPrefix(lower, pfx) {
			return fmt.Errorf("%s uses a forbidden placeholder value; generate a unique random secret", name)
		}
	}
	blockedExact := map[string]struct{}{
		"secret": {}, "password": {}, "default": {}, "admin": {}, "pairing": {},
		"123456": {}, "12345678": {}, "00000000": {}, "aaaaaaaa": {},
		"replace-with-strong-pairing-code": {}, "replace-with-64-hex-char-secret": {},
	}
	if _, bad := blockedExact[lower]; bad {
		return fmt.Errorf("%s uses a forbidden placeholder or trivial secret value", name)
	}
	return nil
}

func rejectUnsafePairingTarget(codePath string) error {
	info, err := os.Lstat(codePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("lstat pairing.code: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write pairing.code: target is a symlink")
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to write pairing.code: target is not a regular file")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
		return fmt.Errorf("refusing to write pairing.code: target has multiple hardlinks (nlink=%d)", st.Nlink)
	}
	return nil
}

func validatePairingDataDir(dir string) error {
	cleanDir := filepath.Clean(dir)
	if info, err := os.Lstat(cleanDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write pairing.code: data directory %q is a symlink", cleanDir)
		}
		if !info.IsDir() {
			return fmt.Errorf("refusing to write pairing.code: data directory %q is not a directory", cleanDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("lstat data directory for pairing.code: %w", err)
	}
	if err := os.MkdirAll(cleanDir, 0o750); err != nil {
		return fmt.Errorf("create data directory for pairing.code: %w", err)
	}
	info, err := os.Lstat(cleanDir)
	if err != nil {
		return fmt.Errorf("lstat data directory after create: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("refusing to write pairing.code: data directory %q is not a real directory", cleanDir)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("refusing to write pairing.code: data directory %q is group- or world-writable (mode %04o)", cleanDir, info.Mode().Perm())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("refusing to write pairing.code: data directory %q owner uid %d does not match process euid %d", cleanDir, st.Uid, os.Geteuid())
	}
	return nil
}

// WritePairingCodeFile atomically persists an auto-generated pairing code to <dataDir>/pairing.code
// with strict 0600 permissions before writing any secret bytes, fsyncs, validates dataDir ownership/
// permissions/non-symlink status, rejects symlink/hardlink targets, and replaces atomically via rename.
func WritePairingCodeFile(dataDir, code string) (string, error) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return "", fmt.Errorf("data directory is required to store pairing.code")
	}
	trimmedCode := strings.TrimSpace(code)
	if trimmedCode == "" {
		return "", fmt.Errorf("pairing code is required")
	}
	if err := validatePairingDataDir(dir); err != nil {
		return "", err
	}
	codePath := filepath.Join(filepath.Clean(dir), "pairing.code")
	if err := rejectUnsafePairingTarget(codePath); err != nil {
		return "", err
	}

	tmp, err := os.CreateTemp(dir, ".pairing.code.*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp pairing.code: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	// Enforce exact 0600 BEFORE writing any secret bytes (immune to permissive umask).
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod 0600 temp pairing.code: %w", err)
	}
	if st, err := tmp.Stat(); err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
		_ = tmp.Close()
		return "", fmt.Errorf("verify temp pairing.code mode 0600 failed")
	}
	if _, err := tmp.WriteString(trimmedCode + "\n"); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write pairing.code: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync pairing.code: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close pairing.code: %w", err)
	}
	if err := rejectUnsafePairingTarget(codePath); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, codePath); err != nil {
		return "", fmt.Errorf("rename pairing.code: %w", err)
	}
	cleanup = false
	return codePath, nil
}

func ensureSettingSecret(ctx context.Context, st *store.Store, key, override string, randBytes int) (string, error) {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override), nil
	}
	var existing string
	ok, err := st.GetSetting(ctx, key, &existing)
	if err != nil {
		return "", err
	}
	if ok && existing != "" {
		return existing, nil
	}
	buf := make([]byte, randBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	val := hex.EncodeToString(buf)
	if err := st.SetSetting(ctx, key, val); err != nil {
		return "", err
	}
	return val, nil
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequestBodySize))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func sanitizeTaskForAPI(t domain.Task) domain.Task {
	t.Title = review.RedactSecrets(t.Title)
	t.Goal = review.RedactSecrets(t.Goal)
	t.Constraints = review.RedactSecrets(t.Constraints)
	t.AcceptanceCriteria = review.RedactSecrets(t.AcceptanceCriteria)
	t.ErrorReason = review.RedactSecrets(t.ErrorReason)
	t.NextStep = review.RedactSecrets(t.NextStep)
	return t
}

func sanitizeStepForAPI(st domain.Step) domain.Step {
	st.Title = review.RedactSecrets(st.Title)
	st.Summary = review.RedactSecrets(st.Summary)
	st.NextStep = review.RedactSecrets(st.NextStep)
	return st
}

func sanitizeInvocationForAPI(inv domain.ToolInvocation) domain.ToolInvocation {
	inv.ArgsJSON = review.RedactJSON(inv.ArgsJSON)
	inv.ResultJSON = review.RedactJSON(inv.ResultJSON)
	inv.Error = review.RedactSecrets(inv.Error)
	return inv
}

func sanitizeMessageForAPI(m domain.Message) domain.Message {
	m.Content = review.RedactSecrets(m.Content)
	if strings.TrimSpace(m.ToolCallsJSON) != "" {
		m.ToolCallsJSON = review.RedactJSON(m.ToolCallsJSON)
	}
	return m
}

func sanitizeEventForAPI(ev domain.Event) domain.Event {
	if len(ev.PayloadJSON) > 0 {
		ev.PayloadJSON = json.RawMessage(review.RedactJSON(string(ev.PayloadJSON)))
	}
	return ev
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeAPIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"code":  code,
		"error": review.RedactSecrets(msg),
	})
}

func writeMappedError(w http.ResponseWriter, err error, fallbackStatus int) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, store.ErrInvalidInput):
		writeAPIError(w, http.StatusBadRequest, "invalid_input", err.Error())
	case errors.Is(err, store.ErrRevisionConflict):
		writeAPIError(w, http.StatusConflict, "revision_conflict", err.Error())
	case errors.Is(err, store.ErrInvalidTransition):
		writeAPIError(w, http.StatusConflict, "invalid_transition", err.Error())
	case errors.Is(err, store.ErrApprovalExpired):
		writeAPIError(w, http.StatusConflict, "approval_expired", err.Error())
	default:
		writeError(w, fallbackStatus, err.Error())
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	code := "error"
	switch status {
	case http.StatusBadRequest:
		code = "bad_request"
	case http.StatusUnauthorized:
		code = "unauthorized"
	case http.StatusForbidden:
		code = "forbidden"
	case http.StatusNotFound:
		code = "not_found"
	case http.StatusConflict:
		code = "conflict"
	case http.StatusTooManyRequests:
		code = "rate_limited"
	case http.StatusInternalServerError:
		code = "internal_error"
	}
	writeAPIError(w, status, code, msg)
}
