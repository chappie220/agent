package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/review"
	"github.com/local/new-agent/internal/runtime"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

type apiTestReviewer struct {
	mu       sync.Mutex
	calls    int
	lastReq  review.ReviewRequest
	decision review.ReviewDecision
	err      error
}

func (r *apiTestReviewer) Review(_ context.Context, req review.ReviewRequest) (review.ReviewDecision, error) {
	r.mu.Lock()
	r.calls++
	r.lastReq = req
	dec := r.decision
	err := r.err
	r.mu.Unlock()
	return dec, err
}

func (r *apiTestReviewer) CallCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *apiTestReviewer) LastReq() review.ReviewRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastReq
}

func TestAPIToolApprovalFlowSecretRedactionAndReplayProtection(t *testing.T) {
	const reviewSecretKey = "sk-review-top-secret-never-expose-12345"

	var turn atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := turn.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"tool_calls": []map[string]any{{
							"id": "call_exec_1",
							"function": map[string]any{
								"name":      "exec_cmd",
								"arguments": `{"command":"sh","args":["-c","echo approved-ok"]}`,
							},
						}},
					},
				}},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"tool_calls": []map[string]any{{
							"id": "call_write_after_apr",
							"function": map[string]any{
								"name":      "file_write",
								"arguments": `{"path":"approved.txt","content":"approved-ok\n"}`,
							},
						}},
					},
				}},
			})
		case 3:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"tool_calls": []map[string]any{{
							"id": "call_verify_after_apr",
							"function": map[string]any{
								"name":      "verify_file",
								"arguments": `{"path":"approved.txt","contains":"approved-ok"}`,
							},
						}},
					},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"message":       map[string]any{"content": "Completed after user approval."},
				}},
			})
		}
	}))
	defer mockLLM.Close()

	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	artDir := filepath.Join(dir, "artifacts")
	st, err := store.Open(filepath.Join(dir, "agent.db"), artDir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	tr, err := tools.NewRunner(st, wsDir, 1)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	cfg := config.Config{
		AppName:         "new-agent",
		DataDir:         dir,
		WorkspaceDir:    wsDir,
		ArtifactsDir:    artDir,
		MaxAgentTurns:   2,
		MaxHeavyTools:   1,
		PairingCode:     "m4-pair-code",
		AuthSecret:      "m4-secret-key",
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  mockLLM.URL,
		DefaultModel:    "fixture-model",
		ToolReviewMode:  review.ModeReview,
		ReviewAPIKey:    reviewSecretKey,
		ReviewModel:     review.SupportedDecisionModel,
	}
	rt := runtime.New(cfg, st, tr)
	rev := &apiTestReviewer{
		decision: review.ReviewDecision{
			RiskScore:  78,
			Reason:     "Decisions risk estimate 78.0/100 (score 3.90/5); category: destructive_or_irreversible",
			Model:      review.SupportedDecisionModel,
			ReviewedAt: time.Now().UTC(),
		},
	}
	rt.SetToolReviewer(rev)
	rt.SetApprovalTimeout(10 * time.Second)

	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	defer rt.Stop()

	srv, err := NewServer(cfg, st, rt, fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<!doctype html><html><body>ok</body></html>")},
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Unauthenticated /api/approvals must return 401.
	unauth, err := http.Get(ts.URL + "/api/approvals")
	if err != nil {
		t.Fatalf("unauth approvals: %v", err)
	}
	_ = unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /api/approvals, got %d", unauth.StatusCode)
	}

	// Pair to obtain token.
	pairResp, err := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"m4-pair-code"}`))
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	var pairBody struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&pairBody)
	_ = pairResp.Body.Close()

	doReq := func(method, path, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, bytes.NewBufferString(body))
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+pairBody.Token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do req %s %s: %v", method, path, err)
		}
		return resp
	}

	// 2. Snapshot exposes non-secret tool_review status and never leaks ReviewAPIKey.
	snapResp := doReq(http.MethodGet, "/api/snapshot?session_id=default", "")
	snapRaw, _ := io.ReadAll(snapResp.Body)
	_ = snapResp.Body.Close()
	if snapResp.StatusCode != http.StatusOK {
		t.Fatalf("snapshot failed: %d", snapResp.StatusCode)
	}
	if strings.Contains(string(snapRaw), reviewSecretKey) {
		t.Fatalf("snapshot leaked review API key")
	}
	var snap struct {
		ToolReview domain.ToolReviewStatus `json:"tool_review"`
	}
	_ = json.Unmarshal(snapRaw, &snap)
	if snap.ToolReview.Mode != review.ModeReview || snap.ToolReview.Endpoint != review.OpenAIDecisionsEndpoint || snap.ToolReview.Model != review.SupportedDecisionModel || snap.ToolReview.Bypass {
		t.Fatalf("unexpected tool_review status: %+v", snap.ToolReview)
	}

	// 3. Submit a task that triggers high-risk exec_cmd -> pending approval appears.
	createResp := doReq(http.MethodPost, "/api/tasks", `{"session_id":"default","title":"Run Echo","goal":"Run echo command after approval"}`)
	var created struct {
		Task domain.Task `json:"task"`
	}
	_ = json.NewDecoder(createResp.Body).Decode(&created)
	_ = createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create task failed: %d", createResp.StatusCode)
	}

	var pending domain.ToolApproval
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r := doReq(http.MethodGet, "/api/approvals?status=pending&task_id="+created.Task.ID, "")
		var body struct {
			Approvals []domain.ToolApproval `json:"approvals"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = r.Body.Close()
		if len(body.Approvals) > 0 {
			pending = body.Approvals[0]
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pending.ID == "" || pending.RiskScore != 78 || pending.ToolName != "exec_cmd" {
		t.Fatalf("expected pending approval for task %s, got %+v", created.Task.ID, pending)
	}

	// Verify task title & goal arrived at the reviewer from runtime.
	seen := rev.LastReq()
	if seen.TaskTitle != "Run Echo" || seen.TaskGoal != "Run echo command after approval" {
		t.Fatalf("expected task context at reviewer, got %+v", seen)
	}

	// 4. Approve via authenticated endpoint -> unblocks exact execution without a second review.
	aprResp := doReq(http.MethodPost, "/api/approvals/"+pending.ID+"/approve", `{"note":"ok to run"}`)
	_ = aprResp.Body.Close()
	if aprResp.StatusCode != http.StatusOK {
		t.Fatalf("approve endpoint failed: status=%d", aprResp.StatusCode)
	}

	// Wait for task completion.
	var detail struct {
		Task      domain.Task           `json:"task"`
		Approvals []domain.ToolApproval `json:"approvals"`
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rd := doReq(http.MethodGet, "/api/tasks/"+created.Task.ID, "")
		_ = json.NewDecoder(rd.Body).Decode(&detail)
		_ = rd.Body.Close()
		if detail.Task.Status == domain.TaskCompleted || detail.Task.Status == domain.TaskFailed {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if detail.Task.Status != domain.TaskCompleted {
		t.Fatalf("expected task completed after user approval, got %s (err=%s)", detail.Task.Status, detail.Task.ErrorReason)
	}
	if rev.CallCount() != 1 {
		t.Fatalf("expected exactly 1 model review call (no second review after approve), got %d", rev.CallCount())
	}
	if len(detail.Approvals) != 1 || detail.Approvals[0].Status != domain.ToolApprovalConsumed {
		t.Fatalf("expected consumed approval in task detail, got %+v", detail.Approvals)
	}

	// 5. Replaying approve on already-consumed approval must return 409 Conflict.
	replayResp := doReq(http.MethodPost, "/api/approvals/"+pending.ID+"/approve", `{}`)
	_ = replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on replay approve, got %d", replayResp.StatusCode)
	}

	// 6. Audit events (tool.review) must never contain raw secrets or review API key.
	evs, err := st.ListEventsSince(context.Background(), 0, 500)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	sawReviewEvent := false
	for _, ev := range evs {
		if strings.Contains(string(ev.PayloadJSON), reviewSecretKey) {
			t.Fatalf("event %s leaked review API key", ev.Type)
		}
		if ev.Type == "tool.review" {
			sawReviewEvent = true
			if strings.Contains(string(ev.PayloadJSON), "approved-ok") {
				t.Fatalf("tool.review audit event must not log raw args: %s", string(ev.PayloadJSON))
			}
		}
	}
	if !sawReviewEvent {
		t.Fatalf("expected tool.review audit event to be recorded")
	}
}

func TestAPIToolApprovalRejectEndpoint(t *testing.T) {
	const (
		blockedCmdSecret = "sk-api-blocked-cmd-secret-12345678"
		titleSecret      = "sk-api-title-secret-987654321012"
	)
	var turn atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := turn.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"tool_calls": []map[string]any{{
							"id": "call_exec_rej",
							"function": map[string]any{
								"name":      "exec_cmd",
								"arguments": `{"command":"sh","args":["-c","echo ` + blockedCmdSecret + `"]}`,
							},
						}},
					},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"message":       map[string]any{"content": "Understood; command was rejected by user."},
				}},
			})
		}
	}))
	defer mockLLM.Close()

	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	artDir := filepath.Join(dir, "artifacts")
	st, err := store.Open(filepath.Join(dir, "agent.db"), artDir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	tr, err := tools.NewRunner(st, wsDir, 1)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	cfg := config.Config{
		AppName:         "new-agent",
		DataDir:         dir,
		WorkspaceDir:    wsDir,
		ArtifactsDir:    artDir,
		MaxAgentTurns:   2,
		MaxHeavyTools:   1,
		PairingCode:     "m4-rej-pair",
		AuthSecret:      "m4-rej-secret",
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  mockLLM.URL,
		DefaultModel:    "fixture-model",
		ToolReviewMode:  review.ModeReview,
	}
	rt := runtime.New(cfg, st, tr)
	rt.SetToolReviewer(&apiTestReviewer{
		decision: review.ReviewDecision{
			RiskScore:  92,
			Reason:     "Decisions risk estimate 92.0/100 (score 4.60/5); category: credential_or_secret_access",
			Model:      review.SupportedDecisionModel,
			ReviewedAt: time.Now().UTC(),
		},
	})
	rt.SetApprovalTimeout(10 * time.Second)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	defer rt.Stop()

	srv, err := NewServer(cfg, st, rt, fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<!doctype html><html><body>ok</body></html>")},
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	pairResp, err := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"m4-rej-pair"}`))
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	var pairBody struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&pairBody)
	_ = pairResp.Body.Close()

	doReq := func(method, path, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, bytes.NewBufferString(body))
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+pairBody.Token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do req %s %s: %v", method, path, err)
		}
		return resp
	}

	createResp := doReq(http.MethodPost, "/api/tasks", `{"session_id":"default","title":"Run with `+titleSecret+`","goal":"Try high risk shell command","budget":{"max_steps":2}}`)
	var created struct {
		Task domain.Task `json:"task"`
	}
	_ = json.NewDecoder(createResp.Body).Decode(&created)
	_ = createResp.Body.Close()

	var pending domain.ToolApproval
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r := doReq(http.MethodGet, "/api/approvals?status=pending&task_id="+created.Task.ID, "")
		var body struct {
			Approvals []domain.ToolApproval `json:"approvals"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = r.Body.Close()
		if len(body.Approvals) > 0 {
			pending = body.Approvals[0]
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pending.ID == "" {
		t.Fatalf("expected pending approval for rejected task")
	}

	rejResp := doReq(http.MethodPost, "/api/approvals/"+pending.ID+"/reject", `{"note":"nope"}`)
	_ = rejResp.Body.Close()
	if rejResp.StatusCode != http.StatusOK {
		t.Fatalf("reject endpoint failed: %d", rejResp.StatusCode)
	}

	var detail struct {
		Task        domain.Task             `json:"task"`
		Invocations []domain.ToolInvocation `json:"invocations"`
		Approvals   []domain.ToolApproval   `json:"approvals"`
	}
	var detailRaw []byte
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rd := doReq(http.MethodGet, "/api/tasks/"+created.Task.ID, "")
		detailRaw, _ = io.ReadAll(rd.Body)
		_ = rd.Body.Close()
		_ = json.Unmarshal(detailRaw, &detail)
		if detail.Task.Status == domain.TaskCompleted || detail.Task.Status == domain.TaskFailed {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(detail.Invocations) != 1 || detail.Invocations[0].Status != domain.InvocationFailed {
		t.Fatalf("expected rejected invocation recorded as failed, got %+v", detail.Invocations)
	}
	if len(detail.Approvals) != 1 || detail.Approvals[0].Status != domain.ToolApprovalRejected {
		t.Fatalf("expected rejected approval status, got %+v", detail.Approvals)
	}
	if strings.Contains(string(detailRaw), blockedCmdSecret) {
		t.Fatalf("GET /api/tasks/{id} leaked blocked raw secret: %s", string(detailRaw))
	}
	if strings.Contains(detail.Approvals[0].TaskTitle, titleSecret) {
		t.Fatalf("approval TaskTitle leaked secret: %q", detail.Approvals[0].TaskTitle)
	}

	aprListResp := doReq(http.MethodGet, "/api/approvals?task_id="+created.Task.ID, "")
	aprListRaw, _ := io.ReadAll(aprListResp.Body)
	_ = aprListResp.Body.Close()
	if strings.Contains(string(aprListRaw), blockedCmdSecret) || strings.Contains(string(aprListRaw), titleSecret) {
		t.Fatalf("GET /api/approvals leaked secret: %s", string(aprListRaw))
	}

	evs, err := st.ListEventsSince(context.Background(), 0, 500)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	for _, ev := range evs {
		if strings.HasPrefix(ev.Type, "tool.") && strings.Contains(string(ev.PayloadJSON), blockedCmdSecret) {
			t.Fatalf("event %s leaked blocked raw secret", ev.Type)
		}
		if strings.HasPrefix(ev.Type, "tool.approval.") && strings.Contains(string(ev.PayloadJSON), titleSecret) {
			t.Fatalf("approval event %s leaked TaskTitle secret", ev.Type)
		}
	}
}
