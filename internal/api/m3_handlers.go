package api

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
)

// --- Personas ---

func (s *Server) handleListPersonas(w http.ResponseWriter, r *http.Request) {
	personas, err := s.store.ListPersonas(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if personas == nil {
		personas = []domain.AgentPersona{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"personas": personas})
}

func (s *Server) handleCreatePersona(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID              string `json:"id"`
		Name            string `json:"name"`
		Identity        string `json:"identity"`
		Background      string `json:"background"`
		SpeakingStyle   string `json:"speaking_style"`
		Relationship    string `json:"relationship"`
		CurrentScene    string `json:"current_scene"`
		Preferences     string `json:"preferences"`
		ExampleDialogue string `json:"example_dialogue"`
		Active          bool   `json:"active"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	p, err := s.store.CreatePersona(r.Context(), store.CreatePersonaInput{
		ID:              req.ID,
		Name:            req.Name,
		Identity:        req.Identity,
		Background:      req.Background,
		SpeakingStyle:   req.SpeakingStyle,
		Relationship:    req.Relationship,
		CurrentScene:    req.CurrentScene,
		Preferences:     req.Preferences,
		ExampleDialogue: req.ExampleDialogue,
		Active:          req.Active,
	})
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"persona": p})
}

func (s *Server) handleGetPersona(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.GetPersona(r.Context(), r.PathValue("id"))
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"persona": p})
}

func (s *Server) handleUpdatePersona(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name            *string `json:"name"`
		Identity        *string `json:"identity"`
		Background      *string `json:"background"`
		SpeakingStyle   *string `json:"speaking_style"`
		Relationship    *string `json:"relationship"`
		CurrentScene    *string `json:"current_scene"`
		Preferences     *string `json:"preferences"`
		ExampleDialogue *string `json:"example_dialogue"`
		Active          *bool   `json:"active"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	p, err := s.store.UpdatePersona(r.Context(), r.PathValue("id"), store.UpdatePersonaInput{
		Name:            req.Name,
		Identity:        req.Identity,
		Background:      req.Background,
		SpeakingStyle:   req.SpeakingStyle,
		Relationship:    req.Relationship,
		CurrentScene:    req.CurrentScene,
		Preferences:     req.Preferences,
		ExampleDialogue: req.ExampleDialogue,
		Active:          req.Active,
	})
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"persona": p})
}

func (s *Server) handleActivatePersona(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.ActivatePersona(r.Context(), r.PathValue("id"))
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"persona": p})
}

func (s *Server) handleDeletePersona(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.DeletePersona(r.Context(), id); err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) handleExportPersonas(w http.ResponseWriter, r *http.Request) {
	raw, err := s.store.ExportPersonasJSON(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="personas-export.json"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleImportPersonas(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodySize))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	imported, err := s.store.ImportPersonasJSON(r.Context(), raw)
	if err != nil {
		writeMappedError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"imported": len(imported),
		"personas": imported,
	})
}

// --- Memories (Owner-Level Management API) ---
//
// Security model: the pairing cookie / bearer token authenticates the single
// instance owner, NOT per-session multi-tenant identities. True server-bound
// session isolation is enforced in the agent runtime (context builder and
// memory_* tools, where session_id is bound by the runtime task context).
// On these owner-level REST routes:
//   - AllowSharedGlobalMemory is strictly enforced on all reads/writes/deletes of scope="global".
//   - Query/body session_id acts as an explicit view filter or optional scope precondition
//     using collision-free canonical "sess:v2:<escaped-sid>" scopes.
//   - Quarantined legacy rows ("quarantine:legacy:*") are NEVER returned in session-filtered views
//     and cannot be written as new scopes, but remain inspectable/deletable at owner level (when
//     session_id is omitted) so preserved legacy data is never lost or misattributed.
//   - Single-item GET/correct/DELETE without an explicit session_id operate at owner level
//     on non-global memories (matching the Web UI owner console).

func explicitRequestSessionID(r *http.Request, bodySessionID string) string {
	sid := strings.TrimSpace(bodySessionID)
	if sid == "" {
		sid = strings.TrimSpace(r.URL.Query().Get("session_id"))
	}
	return sid
}

func resolveRequestSessionID(r *http.Request, bodySessionID string) string {
	sid := explicitRequestSessionID(r, bodySessionID)
	if sid == "" {
		sid = "default"
	}
	return sid
}

func isValidWritableMemoryScope(scope string) bool {
	return scope == "global" || store.IsCanonicalSessionMemoryScope(scope)
}

func isValidQueryableMemoryScope(scope string) bool {
	return isValidWritableMemoryScope(scope) || store.IsQuarantinedMemoryScope(scope)
}

func (s *Server) handleListOrSearchMemories(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	category := strings.TrimSpace(r.URL.Query().Get("category"))
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	explicitSID := explicitRequestSessionID(r, "")
	sessionID := resolveRequestSessionID(r, "")
	includeDeleted := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_deleted")), "true")
	includeSuperseded := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_superseded")), "true")
	includeQuarantined := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_quarantined")), "true")
	if includeQuarantined && (explicitSID != "" || scope != "" || q != "" || category != "") {
		writeAPIError(w, http.StatusBadRequest, "invalid_input", "quarantined legacy review is owner-only and cannot be combined with session/scope filters")
		return
	}

	var allowedScopes []string
	if includeQuarantined {
		allowedScopes = nil
	} else if scope != "" {
		if !isValidQueryableMemoryScope(scope) {
			writeAPIError(w, http.StatusBadRequest, "invalid_input", "memory scope must be 'global', canonical 'sess:v2:<escaped-id>', or owner-only 'quarantine:legacy:*'")
			return
		}
		if scope == "global" && !s.cfg.AllowSharedGlobalMemory {
			writeAPIError(w, http.StatusForbidden, "forbidden", "shared global memory is disabled by server policy")
			return
		}
		if explicitSID != "" && !store.CanAccessMemoryScope(explicitSID, scope, s.cfg.AllowSharedGlobalMemory) {
			writeAPIError(w, http.StatusForbidden, "forbidden", "requested scope does not match session_id filter or shared-memory policy")
			return
		}
		allowedScopes = []string{scope}
	} else {
		allowedScopes = store.AllowedMemoryScopesForSession(sessionID, s.cfg.AllowSharedGlobalMemory)
	}

	limit := 0
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		if n, err := strconv.Atoi(rawLimit); err == nil && n > 0 {
			limit = n
		}
	}

	var mems []domain.Memory
	var err error
	if includeQuarantined {
		mems, err = s.store.ListQuarantinedMemories(r.Context(), limit)
	} else if len(allowedScopes) > 0 {
		if q != "" {
			mems, err = s.store.SearchMemories(r.Context(), store.MemorySearchInput{
				Query:    q,
				Scopes:   allowedScopes,
				Category: category,
				Limit:    limit,
			})
		} else {
			mems, err = s.store.ListMemories(r.Context(), store.MemoryFilter{
				Category:          category,
				Scopes:            allowedScopes,
				IncludeDeleted:    includeDeleted,
				IncludeSuperseded: includeSuperseded,
				Limit:             limit,
			})
		}
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if mems == nil {
		mems = []domain.Memory{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"memories": mems})
}

func (s *Server) handleCreateMemory(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID          string `json:"session_id"`
		Category           string `json:"category"`
		Scope              string `json:"scope"`
		Key                string `json:"key"`
		Content            string `json:"content"`
		Source             string `json:"source"`
		ReplaceExistingKey bool   `json:"replace_existing_key"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	explicitSID := explicitRequestSessionID(r, req.SessionID)
	sessionID := resolveRequestSessionID(r, req.SessionID)
	targetScope := strings.TrimSpace(req.Scope)
	if targetScope == "" {
		targetScope = store.CanonicalSessionMemoryScope(sessionID)
	}
	if !isValidWritableMemoryScope(targetScope) {
		writeAPIError(w, http.StatusBadRequest, "invalid_input", "memory scope must be 'global' or canonical 'sess:v2:<escaped-id>'")
		return
	}
	if targetScope == "global" && !s.cfg.AllowSharedGlobalMemory {
		writeAPIError(w, http.StatusForbidden, "forbidden", "shared global memory is disabled by server policy")
		return
	}
	if explicitSID != "" && !store.CanAccessMemoryScope(explicitSID, targetScope, s.cfg.AllowSharedGlobalMemory) {
		writeAPIError(w, http.StatusForbidden, "forbidden", "memory scope does not match explicit session_id")
		return
	}
	m, err := s.store.CreateMemory(r.Context(), store.CreateMemoryInput{
		Category:           req.Category,
		Scope:              targetScope,
		Key:                req.Key,
		Content:            req.Content,
		Source:             req.Source,
		ReplaceExistingKey: req.ReplaceExistingKey,
	})
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"memory": m})
}

func (s *Server) checkOwnerMemoryPolicy(r *http.Request, bodySessionID string, memScope string) (int, string) {
	if memScope == "global" && !s.cfg.AllowSharedGlobalMemory {
		return http.StatusForbidden, "shared global memory is disabled by server policy"
	}
	if explicitSID := explicitRequestSessionID(r, bodySessionID); explicitSID != "" {
		if !store.CanAccessMemoryScope(explicitSID, memScope, s.cfg.AllowSharedGlobalMemory) {
			return http.StatusForbidden, "memory scope does not match explicit session_id filter"
		}
	}
	return 0, ""
}

func (s *Server) handleListMessageHistory(w http.ResponseWriter, r *http.Request) {
	sessionID := resolveRequestSessionID(r, r.URL.Query().Get("session_id"))
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err != nil || n < 1 || n > 200 {
			writeAPIError(w, http.StatusBadRequest, "invalid_input", "limit must be between 1 and 200")
			return
		} else {
			limit = n
		}
	}
	beforeCreatedAt := strings.TrimSpace(r.URL.Query().Get("before_created_at"))
	beforeID := strings.TrimSpace(r.URL.Query().Get("before_id"))
	if (beforeCreatedAt == "") != (beforeID == "") {
		writeAPIError(w, http.StatusBadRequest, "invalid_input", "both before_created_at and before_id are required for pagination")
		return
	}
	if beforeCreatedAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, beforeCreatedAt); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_input", "before_created_at must be RFC3339Nano")
			return
		}
	}
	messages, hasMore, err := s.store.ListMessagesPage(r.Context(), sessionID, limit, beforeCreatedAt, beforeID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var nextBefore any
	if len(messages) > 0 {
		nextBefore = map[string]string{
			"created_at": messages[0].CreatedAt.UTC().Format(time.RFC3339Nano),
			"id":         messages[0].ID,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": sessionID, "messages": messages, "has_more": hasMore, "next_before": nextBefore})
}

func (s *Server) handleMigrateQuarantinedMemory(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TargetSessionID string `json:"target_session_id"`
		Confirm         bool   `json:"confirm"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if strings.TrimSpace(req.TargetSessionID) == "" || !req.Confirm {
		writeAPIError(w, http.StatusBadRequest, "confirmation_required", "explicit target_session_id and confirm=true are required; legacy ownership is never inferred")
		return
	}
	m, err := s.store.MigrateQuarantinedMemory(r.Context(), r.PathValue("id"), req.TargetSessionID)
	if err != nil {
		writeMappedError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"memory": m})
}

func (s *Server) handleGetMemory(w http.ResponseWriter, r *http.Request) {
	m, err := s.store.GetMemory(r.Context(), r.PathValue("id"))
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	if status, msg := s.checkOwnerMemoryPolicy(r, "", m.Scope); status != 0 {
		writeAPIError(w, status, "forbidden", msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"memory": m})
}

func (s *Server) handleCorrectMemory(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
		Content   string `json:"content"`
		Source    string `json:"source"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	id := r.PathValue("id")
	existing, gerr := s.store.GetMemory(r.Context(), id)
	if gerr != nil {
		writeMappedError(w, gerr, http.StatusInternalServerError)
		return
	}
	if status, msg := s.checkOwnerMemoryPolicy(r, req.SessionID, existing.Scope); status != 0 {
		writeAPIError(w, status, "forbidden", msg)
		return
	}
	m, err := s.store.CorrectMemory(r.Context(), id, req.Content, req.Source)
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"memory": m})
}

func (s *Server) handleDeleteMemory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, gerr := s.store.GetMemory(r.Context(), id)
	if gerr != nil {
		writeMappedError(w, gerr, http.StatusInternalServerError)
		return
	}
	if status, msg := s.checkOwnerMemoryPolicy(r, "", existing.Scope); status != 0 {
		writeAPIError(w, status, "forbidden", msg)
		return
	}
	if err := s.store.DeleteMemory(r.Context(), id); err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

// --- Skills ---

func (s *Server) handleListSkills(w http.ResponseWriter, r *http.Request) {
	enabledOnly := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("enabled")), "true")
	skills, err := s.store.ListSkillSummaries(r.Context(), enabledOnly)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if skills == nil {
		skills = []domain.SkillSummary{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": skills})
}

func (s *Server) handleCreateSkill(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name         string `json:"name"`
		Description  string `json:"description"`
		Enabled      *bool  `json:"enabled"`
		SourcePath   string `json:"source_path"`
		BodyMarkdown string `json:"body_markdown"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	sk, err := s.store.CreateSkill(r.Context(), store.CreateSkillInput{
		Name:         req.Name,
		Description:  req.Description,
		Enabled:      req.Enabled,
		SourcePath:   req.SourcePath,
		BodyMarkdown: req.BodyMarkdown,
	})
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"skill": sk})
}

func (s *Server) handleGetSkill(w http.ResponseWriter, r *http.Request) {
	sk, err := s.store.GetSkill(r.Context(), r.PathValue("name"))
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skill": sk})
}

func (s *Server) handleUpdateSkill(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Description   *string `json:"description"`
		Enabled       *bool   `json:"enabled"`
		SourcePath    *string `json:"source_path"`
		BodyMarkdown  *string `json:"body_markdown"`
		ResetFailures bool    `json:"reset_failures"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	sk, err := s.store.UpdateSkill(r.Context(), r.PathValue("name"), store.UpdateSkillInput{
		Description:   req.Description,
		Enabled:       req.Enabled,
		SourcePath:    req.SourcePath,
		BodyMarkdown:  req.BodyMarkdown,
		ResetFailures: req.ResetFailures,
	})
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skill": sk})
}

func (s *Server) handleRollbackSkill(w http.ResponseWriter, r *http.Request) {
	sk, err := s.store.RollbackSkill(r.Context(), r.PathValue("name"))
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skill": sk})
}

func (s *Server) handleRecordSkillFailure(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason           string `json:"reason"`
		DisableThreshold int    `json:"disable_threshold"`
	}
	_ = decodeJSON(r, &req)
	sk, err := s.store.RecordSkillFailure(r.Context(), r.PathValue("name"), req.Reason, req.DisableThreshold)
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skill": sk})
}

func (s *Server) handleDeleteSkill(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.store.DeleteSkill(r.Context(), name); err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "name": name})
}

func (s *Server) handleSyncSkills(w http.ResponseWriter, r *http.Request) {
	skills, err := s.store.SyncSkillsFromDir(r.Context(), s.cfg.SkillsDir)
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	if skills == nil {
		skills = []domain.SkillSummary{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": skills})
}

// --- MCP Servers ---

func (s *Server) handleListMCPServers(w http.ResponseWriter, r *http.Request) {
	cfgs, err := s.runtime.ListMCPServerConfigs(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configs":  cfgs,
		"statuses": s.runtime.MCPStatuses(),
	})
}

func (s *Server) handleUpsertMCPServer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Config     domain.MCPServerConfig `json:"config"`
		ConnectNow bool                   `json:"connect_now"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	cfg, toolsList, err := s.runtime.UpsertMCPServerConfig(r.Context(), req.Config, req.ConnectNow)
	if err != nil {
		writeMappedError(w, err, http.StatusBadRequest)
		return
	}
	if toolsList == nil {
		toolsList = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"config":     cfg,
		"tool_names": toolsList,
	})
}

func (s *Server) handleDeleteMCPServer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.runtime.DeleteMCPServerConfig(r.Context(), name); err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "name": name})
}
