package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
								"arguments": `{"path":"hello.txt","contains":"hello from api e2e","criterion":"hello.txt verified"}`,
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
	if created1.Task.Mode != domain.TaskModeExecution {
		t.Fatalf("expected omitted mode to default to execution, got %q", created1.Task.Mode)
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
		Task      domain.Task                 `json:"task"`
		Artifacts []domain.Artifact           `json:"artifacts"`
		Evidence  []domain.CompletionEvidence `json:"evidence"`
		Steps     []domain.Step               `json:"steps"`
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
	if len(detail.Artifacts) == 0 || len(detail.Evidence) != 1 {
		t.Fatalf("expected artifacts and 1 completion evidence record on completed task, got artifacts=%d evidence=%d", len(detail.Artifacts), len(detail.Evidence))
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

func TestAPISchedulesCRUDAndStructuredErrors(t *testing.T) {
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"content": "ok"},
			}},
		})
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
		PairingCode:     "sched-pair-code",
		AuthSecret:      "sched-secret-key",
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  mockLLM.URL,
		DefaultModel:    "fixture-model",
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

	pairResp, err := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"sched-pair-code"}`))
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

	// 1. Invalid cron expression returns structured 400 error.
	badCron := doReq(http.MethodPost, "/api/schedules", `{"cron_expr":"invalid cron","goal":"Check"}`)
	var errResp struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	_ = json.NewDecoder(badCron.Body).Decode(&errResp)
	_ = badCron.Body.Close()
	if badCron.StatusCode != http.StatusBadRequest || errResp.Code != "invalid_input" || errResp.Error == "" {
		t.Fatalf("expected structured 400 invalid_input, got status=%d body=%+v", badCron.StatusCode, errResp)
	}

	// 2. Invalid catchup policy returns structured 400 error.
	badPol := doReq(http.MethodPost, "/api/schedules", `{"cron_expr":"*/5 * * * *","goal":"Check","catchup_policy":"bogus"}`)
	errResp = struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}{}
	_ = json.NewDecoder(badPol.Body).Decode(&errResp)
	_ = badPol.Body.Close()
	if badPol.StatusCode != http.StatusBadRequest || errResp.Code != "invalid_input" {
		t.Fatalf("expected structured 400 invalid_input for bad policy, got status=%d body=%+v", badPol.StatusCode, errResp)
	}

	// 3. Create valid schedule.
	createResp := doReq(http.MethodPost, "/api/schedules", `{"session_id":"default","title":"Periodic Audit","cron_expr":"*/10 * * * *","goal":"Audit workspace","catchup_policy":"run_once"}`)
	var created struct {
		Schedule domain.Schedule `json:"schedule"`
	}
	_ = json.NewDecoder(createResp.Body).Decode(&created)
	_ = createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated || created.Schedule.ID == "" || !created.Schedule.Enabled || created.Schedule.NextRunAt == nil || created.Schedule.CatchupPolicy != domain.CatchupRunOnce {
		t.Fatalf("unexpected create schedule response: status=%d body=%+v", createResp.StatusCode, created)
	}

	// 4. List schedules and check snapshot includes schedules.
	listResp := doReq(http.MethodGet, "/api/schedules?session_id=default", "")
	var listed struct {
		Schedules []domain.Schedule `json:"schedules"`
	}
	_ = json.NewDecoder(listResp.Body).Decode(&listed)
	_ = listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK || len(listed.Schedules) != 1 || listed.Schedules[0].ID != created.Schedule.ID {
		t.Fatalf("unexpected list schedules: status=%d body=%+v", listResp.StatusCode, listed)
	}

	snapResp := doReq(http.MethodGet, "/api/snapshot?session_id=default", "")
	var snap struct {
		Schedules []domain.Schedule `json:"schedules"`
	}
	_ = json.NewDecoder(snapResp.Body).Decode(&snap)
	_ = snapResp.Body.Close()
	if snapResp.StatusCode != http.StatusOK || len(snap.Schedules) != 1 {
		t.Fatalf("expected snapshot to include 1 schedule, got status=%d len=%d", snapResp.StatusCode, len(snap.Schedules))
	}

	// 5. Disable then re-enable schedule via PATCH.
	disResp := doReq(http.MethodPatch, "/api/schedules/"+created.Schedule.ID, `{"enabled":false}`)
	var disBody struct {
		Schedule domain.Schedule `json:"schedule"`
	}
	_ = json.NewDecoder(disResp.Body).Decode(&disBody)
	_ = disResp.Body.Close()
	if disResp.StatusCode != http.StatusOK || disBody.Schedule.Enabled || disBody.Schedule.NextRunAt != nil {
		t.Fatalf("expected disabled schedule with cleared next_run_at, got status=%d body=%+v", disResp.StatusCode, disBody)
	}

	enResp := doReq(http.MethodPatch, "/api/schedules/"+created.Schedule.ID, `{"enabled":true}`)
	var enBody struct {
		Schedule domain.Schedule `json:"schedule"`
	}
	_ = json.NewDecoder(enResp.Body).Decode(&enBody)
	_ = enResp.Body.Close()
	if enResp.StatusCode != http.StatusOK || !enBody.Schedule.Enabled || enBody.Schedule.NextRunAt == nil {
		t.Fatalf("expected re-enabled schedule with recomputed next_run_at, got status=%d body=%+v", enResp.StatusCode, enBody)
	}

	// 6. Delete schedule and verify 404 structured error on subsequent GET.
	delResp := doReq(http.MethodDelete, "/api/schedules/"+created.Schedule.ID, "")
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on delete schedule, got %d", delResp.StatusCode)
	}
	getDeleted := doReq(http.MethodGet, "/api/schedules/"+created.Schedule.ID, "")
	errResp = struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}{}
	_ = json.NewDecoder(getDeleted.Body).Decode(&errResp)
	_ = getDeleted.Body.Close()
	if getDeleted.StatusCode != http.StatusNotFound || errResp.Code != "not_found" {
		t.Fatalf("expected structured 404 not_found, got status=%d body=%+v", getDeleted.StatusCode, errResp)
	}

	// 7. Boundary check: steering a cancelled task returns structured 409 invalid_transition.
	tTask, _, err := st.CreateTask(context.Background(), store.CreateTaskInput{SessionID: "default", Goal: "Cancel then steer"})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := rt.ControlTask(context.Background(), tTask.ID, "cancel", ""); err != nil {
		t.Fatalf("cancel task: %v", err)
	}
	steerResp := doReq(http.MethodPost, "/api/tasks/"+tTask.ID+"/control", `{"action":"steer","instruction":"override"}`)
	errResp = struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}{}
	_ = json.NewDecoder(steerResp.Body).Decode(&errResp)
	_ = steerResp.Body.Close()
	if steerResp.StatusCode != http.StatusConflict || errResp.Code != "invalid_transition" {
		t.Fatalf("expected structured 409 invalid_transition, got status=%d body=%+v", steerResp.StatusCode, errResp)
	}
}

func TestAPITaskModeValidationAndConversationCompletion(t *testing.T) {
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"content": "Direct conversational answer."},
			}},
		})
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
		PairingCode:     "mode-pair-code",
		AuthSecret:      "mode-secret-key",
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  mockLLM.URL,
		DefaultModel:    "fixture-model",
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

	pairResp, err := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"mode-pair-code"}`))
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

	// 1. Invalid mode returns 400 invalid_input.
	badMode := doReq(http.MethodPost, "/api/tasks", `{"session_id":"default","mode":"bogus","goal":"hello"}`)
	var errResp struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(badMode.Body).Decode(&errResp)
	_ = badMode.Body.Close()
	if badMode.StatusCode != http.StatusBadRequest || errResp.Code != "invalid_input" {
		t.Fatalf("expected 400 invalid_input for bad mode, got status=%d code=%q", badMode.StatusCode, errResp.Code)
	}

	// 2. Explicit conversation mode persists and completes on direct assistant text.
	convResp := doReq(http.MethodPost, "/api/tasks", `{"session_id":"default","mode":"conversation","goal":"Say hello"}`)
	var created struct {
		Task domain.Task `json:"task"`
	}
	_ = json.NewDecoder(convResp.Body).Decode(&created)
	_ = convResp.Body.Close()
	if convResp.StatusCode != http.StatusCreated || created.Task.Mode != domain.TaskModeConversation {
		t.Fatalf("expected conversation task created, got status=%d task=%+v", convResp.StatusCode, created.Task)
	}

	deadline := time.Now().Add(5 * time.Second)
	var detail struct {
		Task     domain.Task                 `json:"task"`
		Evidence []domain.CompletionEvidence `json:"evidence"`
	}
	for time.Now().Before(deadline) {
		rd := doReq(http.MethodGet, "/api/tasks/"+created.Task.ID, "")
		_ = json.NewDecoder(rd.Body).Decode(&detail)
		_ = rd.Body.Close()
		if detail.Task.Status == domain.TaskCompleted || detail.Task.Status == domain.TaskFailed {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if detail.Task.Status != domain.TaskCompleted || detail.Task.Mode != domain.TaskModeConversation {
		t.Fatalf("expected conversation task completed, got status=%s mode=%s err=%s", detail.Task.Status, detail.Task.Mode, detail.Task.ErrorReason)
	}
}

func TestAPIArtifactContentRejectsSymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	artDir := filepath.Join(dir, "artifacts")
	outsideDir := filepath.Join(dir, "outside")
	if err := os.MkdirAll(wsDir, 0o750); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o750); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	outsideSecret := filepath.Join(outsideDir, "secret.env")
	if err := os.WriteFile(outsideSecret, []byte("TOP_SECRET_API_KEY=sk-never-serve"), 0o640); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}
	normalFile := filepath.Join(wsDir, "report.txt")
	if err := os.WriteFile(normalFile, []byte("safe workspace content"), 0o640); err != nil {
		t.Fatalf("write normal file: %v", err)
	}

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
		AppName:      "new-agent",
		DataDir:      dir,
		WorkspaceDir: wsDir,
		ArtifactsDir: artDir,
		PairingCode:  "art-pair-code",
		AuthSecret:   "art-secret-key",
	}
	rt := runtime.New(cfg, st, tr)
	srv, err := NewServer(cfg, st, rt, fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<!doctype html><html><body>ok</body></html>")},
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	pairResp, err := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"art-pair-code"}`))
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	var pairBody struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&pairBody)
	_ = pairResp.Body.Close()

	ctx := context.Background()
	task, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "default", Goal: "Artifact download test"})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	art, err := st.RegisterExistingArtifact(ctx, task.ID, "run_1", "", "report.txt", "file", normalFile, "", 0, "text/plain", false)
	if err != nil {
		t.Fatalf("register normal artifact: %v", err)
	}

	getArt := func(artID string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/artifacts/"+artID+"/content", nil)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+pairBody.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do req: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(b)
	}

	// 1. Valid workspace artifact downloads normally.
	code, body := getArt(art.ID)
	if code != http.StatusOK || body != "safe workspace content" {
		t.Fatalf("expected 200 safe workspace content, got status=%d body=%q", code, body)
	}

	// 2. Replace registered workspace file with a symlink pointing outside workspace -> must return 403 and never leak secret.
	if err := os.Remove(normalFile); err != nil {
		t.Fatalf("remove normal file: %v", err)
	}
	if err := os.Symlink(outsideSecret, normalFile); err != nil {
		t.Fatalf("create escaping symlink: %v", err)
	}
	code, body = getArt(art.ID)
	if code != http.StatusForbidden || strings.Contains(body, "TOP_SECRET_API_KEY") {
		t.Fatalf("expected 403 Forbidden without leaking secret, got status=%d body=%q", code, body)
	}
}
