package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/runtime"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

func TestAPIProviderOriginIsolationMemoryACLsAndTaskModes(t *testing.T) {
	mockA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"content": "conv reply auth=" + r.Header.Get("Authorization")},
			}},
			"usage": map[string]any{"prompt_tokens": 6, "completion_tokens": 4, "total_tokens": 10},
		})
	}))
	defer mockA.Close()

	mockB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"content": "originB auth=" + r.Header.Get("Authorization")},
			}},
			"usage": map[string]any{"prompt_tokens": 6, "completion_tokens": 4, "total_tokens": 10},
		})
	}))
	defer mockB.Close()

	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	tr, err := tools.NewRunner(st, wsDir, 1)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}

	cfg := config.Config{
		AppName:         "p0-test-agent",
		WorkspaceDir:    wsDir,
		ArtifactsDir:    filepath.Join(dir, "artifacts"),
		PairingCode:     "p0-pair-secret",
		AuthSecret:      "p0-auth-secret-0123456789abcdef0123456789abcdef",
		MaxAgentTurns:   1,
		MaxHeavyTools:   1,
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  "https://api.openai.com/v1",
		DefaultModel:    "gpt-6-luna",
		DefaultAPIKey:   "sk-env-openai-only",
		EnvAPIKeySet:    true,
	}
	rt := runtime.New(cfg, st, tr)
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

	// Pair to obtain auth token.
	pairResp, err := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"p0-pair-secret"}`))
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	var pairBody struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&pairBody)
	_ = pairResp.Body.Close()

	doReq := func(method, path, body string) (*http.Response, string) {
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
			t.Fatalf("do %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp, buf.String()
	}

	// 1. Unsafe provider URLs must fail closed with 400.
	respBad, _ := doReq(http.MethodPut, "/api/settings/provider", `{"base_url":"https://user:pass@evil.example/v1","model":"gpt-6-luna"}`)
	if respBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for userinfo base_url, got %d", respBad.StatusCode)
	}
	respFile, _ := doReq(http.MethodPut, "/api/settings/provider", `{"base_url":"file:///etc/passwd","model":"gpt-6-luna"}`)
	if respFile.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for file:// base_url, got %d", respFile.StatusCode)
	}

	// 2. Configure mockA with key; response must be sanitized (never echo api_key) and report env_key_conflict.
	respA, bodyA := doReq(http.MethodPut, "/api/settings/provider", `{"name":"openai-compatible","base_url":"`+mockA.URL+`/v1","model":"mock-a","api_key":"sk-only-a"}`)
	if respA.StatusCode != http.StatusOK {
		t.Fatalf("update mockA failed: status=%d body=%s", respA.StatusCode, bodyA)
	}
	if strings.Contains(bodyA, "sk-only-a") || strings.Contains(bodyA, "sk-env-openai-only") {
		t.Fatalf("provider config API leaked API key: %s", bodyA)
	}
	var provRespA struct {
		Provider domain.ProviderConfig `json:"provider"`
	}
	_ = json.Unmarshal([]byte(bodyA), &provRespA)
	if !provRespA.Provider.HasKey || provRespA.Provider.CredentialSource != "store" || !provRespA.Provider.EnvKeyConflict {
		t.Fatalf("unexpected sanitized mockA provider config: %+v", provRespA.Provider)
	}

	// 3. Switch to mockB without key -> has_key must be false (never leaks sk-only-a or env key).
	respB, bodyB := doReq(http.MethodPut, "/api/settings/provider", `{"name":"openai-compatible","base_url":"`+mockB.URL+`/v1","model":"mock-b"}`)
	if respB.StatusCode != http.StatusOK {
		t.Fatalf("update mockB failed: status=%d body=%s", respB.StatusCode, bodyB)
	}
	var provRespB struct {
		Provider domain.ProviderConfig `json:"provider"`
	}
	_ = json.Unmarshal([]byte(bodyB), &provRespB)
	if provRespB.Provider.HasKey || provRespB.Provider.CredentialSource != "none" || !provRespB.Provider.EnvKeyConflict {
		t.Fatalf("expected isolated empty credentials on mockB, got %+v", provRespB.Provider)
	}

	// 4. Verify conversation task runs against mockB with NO leaked Authorization header.
	respTask, bodyTask := doReq(http.MethodPost, "/api/tasks", `{"session_id":"web-conv","mode":"conversation","goal":"Hello from web"}`)
	if respTask.StatusCode != http.StatusCreated {
		t.Fatalf("create conversation task failed: status=%d body=%s", respTask.StatusCode, bodyTask)
	}
	var createdTask struct {
		Task domain.Task `json:"task"`
	}
	_ = json.Unmarshal([]byte(bodyTask), &createdTask)
	if createdTask.Task.Mode != domain.TaskModeConversation {
		t.Fatalf("expected conversation mode, got %q", createdTask.Task.Mode)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, detBody := doReq(http.MethodGet, "/api/tasks/"+createdTask.Task.ID, "")
		var det struct {
			Task domain.Task `json:"task"`
		}
		_ = json.Unmarshal([]byte(detBody), &det)
		if det.Task.Status == domain.TaskCompleted {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	msgs, err := st.ListMessagesByTask(context.Background(), createdTask.Task.ID, 10)
	if err != nil || len(msgs) < 2 {
		t.Fatalf("expected completed conversation messages, got len=%d err=%v", len(msgs), err)
	}
	if strings.Contains(msgs[len(msgs)-1].Content, "sk-only-a") || strings.Contains(msgs[len(msgs)-1].Content, "sk-env-openai-only") {
		t.Fatalf("originB received leaked credential: %q", msgs[len(msgs)-1].Content)
	}

	// 5. Memory session/owner authorization via HTTP API.
	respMemA, bodyMemA := doReq(http.MethodPost, "/api/memories", `{"session_id":"sess-alpha","content":"ALPHA_ONLY_NOTE"}`)
	if respMemA.StatusCode != http.StatusCreated {
		t.Fatalf("create sess-alpha memory failed: %d %s", respMemA.StatusCode, bodyMemA)
	}
	var memA struct {
		Memory domain.Memory `json:"memory"`
	}
	_ = json.Unmarshal([]byte(bodyMemA), &memA)
	if memA.Memory.Scope != "session:sess-alpha" {
		t.Fatalf("expected session:sess-alpha scope, got %q", memA.Memory.Scope)
	}

	// Cross-session read, search, correct, and delete MUST return 403 / empty.
	respCrossGet, _ := doReq(http.MethodGet, "/api/memories/"+memA.Memory.ID+"?session_id=sess-beta", "")
	if respCrossGet.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-session GET memory, got %d", respCrossGet.StatusCode)
	}
	respCrossCorrect, _ := doReq(http.MethodPost, "/api/memories/"+memA.Memory.ID+"/correct", `{"session_id":"sess-beta","content":"hijack"}`)
	if respCrossCorrect.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-session correct memory, got %d", respCrossCorrect.StatusCode)
	}
	respCrossDel, _ := doReq(http.MethodDelete, "/api/memories/"+memA.Memory.ID+"?session_id=sess-beta", "")
	if respCrossDel.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-session DELETE memory, got %d", respCrossDel.StatusCode)
	}
	respBetaList, bodyBetaList := doReq(http.MethodGet, "/api/memories?session_id=sess-beta&q=ALPHA_ONLY_NOTE", "")
	if respBetaList.StatusCode != http.StatusOK || strings.Contains(bodyBetaList, "ALPHA_ONLY_NOTE") {
		t.Fatalf("sess-beta search leaked sess-alpha memory: status=%d body=%s", respBetaList.StatusCode, bodyBetaList)
	}
	respCrossScope, _ := doReq(http.MethodGet, "/api/memories?session_id=sess-beta&scope=session:sess-alpha", "")
	if respCrossScope.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-session explicit scope search, got %d", respCrossScope.StatusCode)
	}
}
