package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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

	// 5. Owner-level REST memory routes + explicit session_id filter/precondition + collision-free v2 scopes + quarantine.
	respMemA, bodyMemA := doReq(http.MethodPost, "/api/memories", `{"session_id":"alpha","content":"ALPHA_ONLY_NOTE"}`)
	if respMemA.StatusCode != http.StatusCreated {
		t.Fatalf("create alpha memory failed: %d %s", respMemA.StatusCode, bodyMemA)
	}
	var memA struct {
		Memory domain.Memory `json:"memory"`
	}
	_ = json.Unmarshal([]byte(bodyMemA), &memA)
	if memA.Memory.Scope != "sess:v2:alpha" {
		t.Fatalf("expected sess:v2:alpha scope, got %q", memA.Memory.Scope)
	}
	respMemPrefixed, bodyMemPrefixed := doReq(http.MethodPost, "/api/memories", `{"session_id":"session:alpha","content":"PREFIXED_SESSION_ALPHA_NOTE"}`)
	if respMemPrefixed.StatusCode != http.StatusCreated {
		t.Fatalf("create session:alpha memory failed: %d %s", respMemPrefixed.StatusCode, bodyMemPrefixed)
	}
	var memPrefixed struct {
		Memory domain.Memory `json:"memory"`
	}
	_ = json.Unmarshal([]byte(bodyMemPrefixed), &memPrefixed)
	if memPrefixed.Memory.Scope != store.CanonicalSessionMemoryScope("session:alpha") {
		t.Fatalf("expected canonical session:alpha scope %q, got %q", store.CanonicalSessionMemoryScope("session:alpha"), memPrefixed.Memory.Scope)
	}

	// Non-canonical raw, legacy "session:*", "quarantine:legacy:*", and non-round-trip v2 encodings must be rejected on create with 400.
	for _, badScope := range []string{
		"alpha",
		"session:alpha",
		"quarantine:legacy:session:alpha",
		"sess:v2:%61lpha",
		"sess:v2:session%3Aalpha",
		"sess:v2:session%3aalpha",
	} {
		respBadScope, _ := doReq(http.MethodPost, "/api/memories", `{"scope":"`+badScope+`","content":"not writable"}`)
		if respBadScope.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for non-canonical writable scope %q, got %d", badScope, respBadScope.StatusCode)
		}
	}

	// Seed a quarantined legacy ambiguous row: MUST NOT leak to either "alpha" or "session:alpha" session views.
	quarMem, _ := st.CreateMemory(context.Background(), store.CreateMemoryInput{
		Category: "fact",
		Scope:    "quarantine:legacy:session:alpha",
		Content:  "QUARANTINED_AMBIGUOUS_REST_NOTE",
	})

	// Collision prevention: session "session:alpha" view/filter MUST NOT see or match "alpha" or quarantined rows.
	respCrossGet, _ := doReq(http.MethodGet, "/api/memories/"+memA.Memory.ID+"?session_id=session:alpha", "")
	if respCrossGet.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when explicit session_id=session:alpha does not match scope sess:v2:alpha, got %d", respCrossGet.StatusCode)
	}
	respQuarGetWithSess, _ := doReq(http.MethodGet, "/api/memories/"+quarMem.ID+"?session_id=alpha", "")
	if respQuarGetWithSess.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when session_id=alpha requests quarantined legacy memory, got %d", respQuarGetWithSess.StatusCode)
	}
	respCrossCorrect, _ := doReq(http.MethodPost, "/api/memories/"+memA.Memory.ID+"/correct", `{"session_id":"session:alpha","content":"hijack"}`)
	if respCrossCorrect.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for mismatched explicit session_id correct memory, got %d", respCrossCorrect.StatusCode)
	}
	respCrossDel, _ := doReq(http.MethodDelete, "/api/memories/"+memA.Memory.ID+"?session_id=session:alpha", "")
	if respCrossDel.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for mismatched explicit session_id DELETE memory, got %d", respCrossDel.StatusCode)
	}
	respPrefixedList, bodyPrefixedList := doReq(http.MethodGet, "/api/memories?session_id=session:alpha&q=NOTE", "")
	if respPrefixedList.StatusCode != http.StatusOK || strings.Contains(bodyPrefixedList, "ALPHA_ONLY_NOTE") || strings.Contains(bodyPrefixedList, "QUARANTINED_AMBIGUOUS_REST_NOTE") {
		t.Fatalf("session:alpha search leaked alpha or quarantined memory: status=%d body=%s", respPrefixedList.StatusCode, bodyPrefixedList)
	}
	respCrossScope, _ := doReq(http.MethodGet, "/api/memories?session_id=session:alpha&scope=sess:v2:alpha", "")
	if respCrossScope.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for session_id=session:alpha requesting scope=sess:v2:alpha, got %d", respCrossScope.StatusCode)
	}
	respSnapPrefixed, bodySnapPrefixed := doReq(http.MethodGet, "/api/snapshot?session_id=session:alpha", "")
	if respSnapPrefixed.StatusCode != http.StatusOK || strings.Contains(bodySnapPrefixed, "ALPHA_ONLY_NOTE") || strings.Contains(bodySnapPrefixed, "QUARANTINED_AMBIGUOUS_REST_NOTE") || !strings.Contains(bodySnapPrefixed, "PREFIXED_SESSION_ALPHA_NOTE") {
		t.Fatalf("snapshot for session:alpha leaked alpha/quarantined or missed own memory: %s", bodySnapPrefixed)
	}

	// Owner-level access (omitting session_id filter) works honestly on non-global session & quarantined memories.
	respOwnerGet, bodyOwnerGet := doReq(http.MethodGet, "/api/memories/"+memA.Memory.ID, "")
	if respOwnerGet.StatusCode != http.StatusOK || !strings.Contains(bodyOwnerGet, "ALPHA_ONLY_NOTE") {
		t.Fatalf("expected owner-level GET memory without session_id filter to succeed, got %d %s", respOwnerGet.StatusCode, bodyOwnerGet)
	}
	respOwnerQuarGet, bodyOwnerQuarGet := doReq(http.MethodGet, "/api/memories/"+quarMem.ID, "")
	if respOwnerQuarGet.StatusCode != http.StatusOK || !strings.Contains(bodyOwnerQuarGet, "QUARANTINED_AMBIGUOUS_REST_NOTE") {
		t.Fatalf("expected owner-level GET quarantined memory without session_id to succeed, got %d %s", respOwnerQuarGet.StatusCode, bodyOwnerQuarGet)
	}

	// 6. Unified AllowSharedGlobalMemory=false policy across REST + snapshot + search (even for owner).
	globalMem, _ := st.CreateMemory(context.Background(), store.CreateMemoryInput{
		Category: "fact",
		Scope:    "global",
		Content:  "GLOBAL_BLOCKED_SECRET_MEM",
	})
	respGlobalCreate, _ := doReq(http.MethodPost, "/api/memories", `{"scope":"global","content":"attempt global write"}`)
	if respGlobalCreate.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for global memory create when AllowSharedGlobalMemory=false, got %d", respGlobalCreate.StatusCode)
	}
	respGlobalGet, _ := doReq(http.MethodGet, "/api/memories/"+globalMem.ID, "")
	if respGlobalGet.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for global memory GET when AllowSharedGlobalMemory=false, got %d", respGlobalGet.StatusCode)
	}
	respDefaultList, bodyDefaultList := doReq(http.MethodGet, "/api/memories", "")
	if respDefaultList.StatusCode != http.StatusOK || strings.Contains(bodyDefaultList, "GLOBAL_BLOCKED_SECRET_MEM") || strings.Contains(bodyDefaultList, "ALPHA_ONLY_NOTE") {
		t.Fatalf("default /api/memories leaked global or other-session memory: %s", bodyDefaultList)
	}
	respSnapBeta, bodySnapBeta := doReq(http.MethodGet, "/api/snapshot?session_id=sess-beta", "")
	if respSnapBeta.StatusCode != http.StatusOK || strings.Contains(bodySnapBeta, "GLOBAL_BLOCKED_SECRET_MEM") || strings.Contains(bodySnapBeta, "ALPHA_ONLY_NOTE") {
		t.Fatalf("snapshot leaked global or cross-session memory: %s", bodySnapBeta)
	}
}

func TestAPIRejectsPlaceholderSecretsReportsPairingWriteErrorAndEnvLockedProvider(t *testing.T) {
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
	fakeWeb := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("ok")}}

	// 1. Known placeholder pairing codes and auth secrets MUST fail closed in NewServer.
	for _, badCode := range []string{"replace-with-strong-pairing-code", "changeme", "placeholder-123", "short"} {
		badCfg := config.Config{AppName: "test", WorkspaceDir: wsDir, PairingCode: badCode}
		if _, err := NewServer(badCfg, st, runtime.New(badCfg, st, tr), fakeWeb); err == nil {
			t.Fatalf("expected NewServer to reject placeholder pairing code %q", badCode)
		}
	}
	for _, badAuth := range []string{"replace-with-64-hex-char-secret", "changeme-please-secret", "short"} {
		badCfg := config.Config{AppName: "test", WorkspaceDir: wsDir, PairingCode: "valid-pair-code-99", AuthSecret: badAuth}
		if _, err := NewServer(badCfg, st, runtime.New(badCfg, st, tr), fakeWeb); err == nil {
			t.Fatalf("expected NewServer to reject placeholder auth secret %q", badAuth)
		}
	}

	// 2. WritePairingCodeFile writes atomically with 0600, tightens pre-existing loose files,
	// rejects symlink/hardlink targets, and reports errors cleanly without leaving temp files.
	okDataDir := filepath.Join(dir, "ok-data")
	pPath, err := WritePairingCodeFile(okDataDir, "abc123def456")
	if err != nil {
		t.Fatalf("WritePairingCodeFile valid: %v", err)
	}
	info, err := os.Stat(pPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 pairing.code, got mode=%v err=%v", info.Mode().Perm(), err)
	}

	// Pre-existing loose 0644 pairing.code must be atomically replaced with 0600.
	looseDir := filepath.Join(dir, "loose-data")
	if err := os.MkdirAll(looseDir, 0o750); err != nil {
		t.Fatalf("mkdir looseDir: %v", err)
	}
	loosePath := filepath.Join(looseDir, "pairing.code")
	if err := os.WriteFile(loosePath, []byte("old-loose\n"), 0o644); err != nil {
		t.Fatalf("seed loose pairing.code: %v", err)
	}
	if err := os.Chmod(loosePath, 0o644); err != nil {
		t.Fatalf("chmod loose pairing.code: %v", err)
	}
	if _, err := WritePairingCodeFile(looseDir, "tight-secret-999"); err != nil {
		t.Fatalf("replace loose pairing.code: %v", err)
	}
	if linfo, err := os.Lstat(loosePath); err != nil || linfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected replaced pairing.code mode 0600, got mode=%v err=%v", linfo.Mode().Perm(), err)
	}

	// Symlink at pairing.code MUST be rejected without touching symlink target.
	symDir := filepath.Join(dir, "sym-data")
	if err := os.MkdirAll(symDir, 0o750); err != nil {
		t.Fatalf("mkdir symDir: %v", err)
	}
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("untouched\n"), 0o600); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	if err := os.Symlink(victim, filepath.Join(symDir, "pairing.code")); err != nil {
		t.Fatalf("symlink pairing.code: %v", err)
	}
	if _, err := WritePairingCodeFile(symDir, "secret-sym-999"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink target rejection, got err=%v", err)
	}
	if rawVictim, _ := os.ReadFile(victim); string(rawVictim) != "untouched\n" {
		t.Fatalf("symlink victim was modified: %q", string(rawVictim))
	}

	// Hardlink at pairing.code MUST be rejected without modifying linked file.
	hlDir := filepath.Join(dir, "hl-data")
	if err := os.MkdirAll(hlDir, 0o750); err != nil {
		t.Fatalf("mkdir hlDir: %v", err)
	}
	hlOrigin := filepath.Join(dir, "hardlink-origin.txt")
	if err := os.WriteFile(hlOrigin, []byte("hl-untouched\n"), 0o600); err != nil {
		t.Fatalf("write hlOrigin: %v", err)
	}
	if err := os.Link(hlOrigin, filepath.Join(hlDir, "pairing.code")); err != nil {
		t.Fatalf("hardlink pairing.code: %v", err)
	}
	if _, err := WritePairingCodeFile(hlDir, "secret-hl-999"); err == nil || !strings.Contains(err.Error(), "hardlink") {
		t.Fatalf("expected hardlink target rejection, got err=%v", err)
	}
	if rawHL, _ := os.ReadFile(hlOrigin); string(rawHL) != "hl-untouched\n" {
		t.Fatalf("hardlink origin was modified: %q", string(rawHL))
	}

	blockerFile := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blockerFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if _, err := WritePairingCodeFile(blockerFile, "abc123def456"); err == nil {
		t.Fatalf("expected WritePairingCodeFile to report error when dataDir is a file")
	}

	// Symlinked dataDir MUST be rejected.
	realTargetDir := filepath.Join(dir, "real-data-dir")
	if err := os.MkdirAll(realTargetDir, 0o750); err != nil {
		t.Fatalf("mkdir realTargetDir: %v", err)
	}
	symDataDir := filepath.Join(dir, "sym-data-dir")
	if err := os.Symlink(realTargetDir, symDataDir); err != nil {
		t.Fatalf("symlink dataDir: %v", err)
	}
	if _, err := WritePairingCodeFile(symDataDir, "secret-sym-dir-999"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlinked dataDir rejection, got err=%v", err)
	}

	// Service directory mode 0750 MUST be accepted.
	svcDir := filepath.Join(dir, "svc-0750-dir")
	if err := os.MkdirAll(svcDir, 0o750); err != nil {
		t.Fatalf("mkdir svcDir: %v", err)
	}
	if err := os.Chmod(svcDir, 0o750); err != nil {
		t.Fatalf("chmod svcDir: %v", err)
	}
	if _, err := WritePairingCodeFile(svcDir, "svc-mode-0750-ok"); err != nil {
		t.Fatalf("expected 0750 dataDir to be accepted, got err=%v", err)
	}

	// Group-writable dataDir (0770) MUST be rejected.
	gwDir := filepath.Join(dir, "gw-data-dir")
	if err := os.MkdirAll(gwDir, 0o750); err != nil {
		t.Fatalf("mkdir gwDir: %v", err)
	}
	if err := os.Chmod(gwDir, 0o770); err != nil {
		t.Fatalf("chmod gwDir: %v", err)
	}
	if _, err := WritePairingCodeFile(gwDir, "secret-gw-dir-999"); err == nil || !strings.Contains(err.Error(), "group- or world-writable") {
		t.Fatalf("expected group-writable dataDir rejection, got err=%v", err)
	}

	// World-writable dataDir (0777) MUST be rejected.
	wwDir := filepath.Join(dir, "ww-data-dir")
	if err := os.MkdirAll(wwDir, 0o750); err != nil {
		t.Fatalf("mkdir wwDir: %v", err)
	}
	if err := os.Chmod(wwDir, 0o777); err != nil {
		t.Fatalf("chmod wwDir: %v", err)
	}
	if _, err := WritePairingCodeFile(wwDir, "secret-ww-dir-999"); err == nil || !strings.Contains(err.Error(), "group- or world-writable") {
		t.Fatalf("expected world-writable dataDir rejection, got err=%v", err)
	}

	// 3. Env-locked provider fields expose field_sources/locked_fields and reject edits with 409 (never false save success).
	lockedCfg := config.Config{
		AppName:        "locked-test",
		WorkspaceDir:   wsDir,
		PairingCode:    "valid-pair-code-99",
		AuthSecret:     "valid-auth-secret-0123456789abcdef",
		DefaultBaseURL: "https://api.openai.com/v1",
		DefaultModel:   "gpt-6-luna",
		DefaultAPIKey:  "sk-env-locked-key",
		EnvBaseURLSet:  true,
		EnvModelSet:    true,
		EnvAPIKeySet:   true,
	}
	rt := runtime.New(lockedCfg, st, tr)
	srv, err := NewServer(lockedCfg, st, rt, fakeWeb)
	if err != nil {
		t.Fatalf("new locked server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	pairResp, _ := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"valid-pair-code-99"}`))
	var pairBody struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&pairBody)
	_ = pairResp.Body.Close()

	reqGet, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/settings/provider", nil)
	reqGet.Header.Set("Authorization", "Bearer "+pairBody.Token)
	respGet, err := http.DefaultClient.Do(reqGet)
	if err != nil {
		t.Fatalf("get provider: %v", err)
	}
	var gotProv struct {
		Provider domain.ProviderConfig `json:"provider"`
	}
	_ = json.NewDecoder(respGet.Body).Decode(&gotProv)
	_ = respGet.Body.Close()
	if gotProv.Provider.FieldSources["base_url"] != "env" || gotProv.Provider.FieldSources["model"] != "env" || gotProv.Provider.FieldSources["api_key"] != "env" {
		t.Fatalf("expected env field_sources, got %+v", gotProv.Provider.FieldSources)
	}
	if len(gotProv.Provider.LockedFields) < 3 {
		t.Fatalf("expected locked_fields to include base_url, model, api_key, got %v", gotProv.Provider.LockedFields)
	}

	// Attempt to change env-locked model MUST return 409 Conflict (never 200 false save success).
	reqPut, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/settings/provider", bytes.NewBufferString(`{"base_url":"https://api.openai.com/v1","model":"other-model"}`))
	reqPut.Header.Set("Authorization", "Bearer "+pairBody.Token)
	reqPut.Header.Set("Content-Type", "application/json")
	respPut, err := http.DefaultClient.Do(reqPut)
	if err != nil {
		t.Fatalf("put locked provider: %v", err)
	}
	_ = respPut.Body.Close()
	if respPut.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when modifying env-locked model, got %d", respPut.StatusCode)
	}
}
