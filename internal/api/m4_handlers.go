package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
)

func (s *Server) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	approvals, err := s.runtime.ListToolApprovals(r.Context(), store.ToolApprovalFilter{
		Status: status,
		TaskID: taskID,
		Limit:  limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if approvals == nil {
		approvals = []domain.ToolApproval{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"approvals":   approvals,
		"tool_review": s.runtime.ToolReviewStatus(),
	})
}

func (s *Server) handleGetApproval(w http.ResponseWriter, r *http.Request) {
	approval, err := s.runtime.GetToolApproval(r.Context(), r.PathValue("id"))
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approval": approval})
}

func (s *Server) handleApproveApproval(w http.ResponseWriter, r *http.Request) {
	s.handleDecideApproval(w, r, true)
}

func (s *Server) handleRejectApproval(w http.ResponseWriter, r *http.Request) {
	s.handleDecideApproval(w, r, false)
}

func (s *Server) handleDecideApproval(w http.ResponseWriter, r *http.Request, approve bool) {
	var req struct {
		Note string `json:"note"`
	}
	if r.Body != nil {
		defer r.Body.Close()
		dec := json.NewDecoder(io.LimitReader(r.Body, maxRequestBodySize))
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body: "+err.Error())
			return
		}
	}

	id := r.PathValue("id")
	var (
		approval domain.ToolApproval
		err      error
	)
	if approve {
		approval, err = s.runtime.ApproveToolApproval(r.Context(), id, req.Note)
	} else {
		approval, err = s.runtime.RejectToolApproval(r.Context(), id, req.Note)
	}
	if err != nil {
		writeMappedError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approval": approval})
}
