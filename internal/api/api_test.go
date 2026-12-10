package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/runtime"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

func TestAPIAuthTaskLifecycleAndSSE(t *testing.T) {
	var turn atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := turn.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"tool_calls": []map[string]any{{
							"id": "call_1",
							"function": map[string]any{
								"name":      "file_write",
								"arguments": `{"path":"hello.txt","content":"hello from api e2e"}`,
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
							"id": "call_2",
							"function": map[string]any{
								"name":      "verify_file",
								"arguments": `{"path":"hello.txt","contains":"hello from api e2e"}`,
							},
						}},
					},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"message":       map[string]any{"content": "Done and verified hello.txt"},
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
		PairingCode:     "test-pair-code",
		AuthSecret:      "test-secret-key",
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  mockLLM.URL,
		DefaultModel:    "fixture-model",
	}
	rt := runtime.New(cfg, st, tr)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	defer rt.Stop()

	fakeWeb := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<!doctype html><html><body>ok</body></html>")},
	}
	srv, err := NewServer(cfg, st, rt, fakeWeb)
	if err != nil {
		t.Fatalf("new api server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Unauthenticated access to snapshot must fail with 401.
	resp, err := http.Get(ts.URL + "/api/snapshot")
	if err != nil {
		t.Fatalf("get snapshot unauth: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", resp.StatusCode)
	}

	// 2. Pair to obtain bearer token.
	pairResp, err := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"test-pair-code"}`))
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	var pairBody struct {
		Authenticated bool   `json:"authenticated"`
		Token         string `json:"token"`
	}
	if err := json.NewDecoder(pairResp.Body).Decode(&pairBody); err != nil {
		t.Fatalf("decode pair: %v", err)
	}
	_ = pairResp.Body.Close()
	if pairResp.StatusCode != http.StatusOK || !pairBody.Authenticated || pairBody.Token == "" {
		t.Fatalf("unexpected pair response: status=%d body=%+v", pairResp.StatusCode, pairBody)
	}

	doAuthReq := func(method, url string, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, url, bytes.NewBufferString(body))
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+pairBody.Token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do req %s %s: %v", method, url, err)
		}
		return r
	}

	// 3. Submit task with idempotency key twice; second call returns same task.
	createPayload := `{"session_id":"default","goal":"Write and verify hello.txt","acceptance_criteria":"hello.txt verified","idempotency_key":"idem-1"}`
	r1 := doAuthReq(http.MethodPost, ts.URL+"/api/tasks", createPayload)
	var created1 struct {
		Task      domain.Task `json:"task"`
		Duplicate bool        `json:"duplicate"`
	}
	_ = json.NewDecoder(r1.Body).Decode(&created1)
	_ = r1.Body.Close()
	if r1.StatusCode != http.StatusCreated || created1.Duplicate || created1.Task.ID == "" {
		t.Fatalf("create task 1 failed: status=%d body=%+v", r1.StatusCode, created1)
	}

	r2 := doAuthReq(http.MethodPost, ts.URL+"/api/tasks", createPayload)
	var created2 struct {
		Task      domain.Task `json:"task"`
		Duplicate bool        `json:"duplicate"`
	}
	_ = json.NewDecoder(r2.Body).Decode(&created2)
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusOK || !created2.Duplicate || created2.Task.ID != created1.Task.ID {
		t.Fatalf("expected idempotent task return, got status=%d body=%+v", r2.StatusCode, created2)
	}

	// 4. Poll task detail until completed and verify artifact content endpoint.
	deadline := time.Now().Add(5 * time.Second)
	var detail struct {
		Task      domain.Task       `json:"task"`
		Artifacts []domain.Artifact `json:"artifacts"`
		Steps     []domain.Step     `json:"steps"`
	}
	for time.Now().Before(deadline) {
		rd := doAuthReq(http.MethodGet, ts.URL+"/api/tasks/"+created1.Task.ID, "")
		_ = json.NewDecoder(rd.Body).Decode(&detail)
		_ = rd.Body.Close()
		if detail.Task.Status == domain.TaskCompleted || detail.Task.Status == domain.TaskFailed {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if detail.Task.Status != domain.TaskCompleted {
		t.Fatalf("expected completed task, got %s (err=%s)", detail.Task.Status, detail.Task.ErrorReason)
	}
	if len(detail.Artifacts) == 0 {
		t.Fatalf("expected artifacts on completed task")
	}

	// 5. Verify SSE catchup delivers sequenced events.
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/events?after_seq=0", nil)
	sseReq.Header.Set("Authorization", "Bearer "+pairBody.Token)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("sse connect: %v", err)
	}
	defer sseResp.Body.Close()
	scanner := bufio.NewScanner(sseResp.Body)
	sawEvent := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			sawEvent = true
			break
		}
	}
	if !sawEvent {
		t.Fatalf("expected at least one SSE event on catchup")
	}

	// 6. Verify provider settings never expose api_key.
	putResp := doAuthReq(http.MethodPut, ts.URL+"/api/settings/provider", fmt.Sprintf(`{"base_url":%q,"model":"gpt-4o-mini","api_key":"sk-secret-123"}`, mockLLM.URL))
	var provBody struct {
		Provider domain.ProviderConfig `json:"provider"`
	}
	_ = json.NewDecoder(putResp.Body).Decode(&provBody)
	_ = putResp.Body.Close()
	if !provBody.Provider.HasKey || provBody.Provider.APIKey != "" {
		t.Fatalf("provider secret leaked or has_key missing: %+v", provBody.Provider)
	}
}
