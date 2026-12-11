package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func TestAPI401EchoRedactionQuarantineMigrationAndMessagePagination(t *testing.T) {
	const secret = "sk-e2e-401-secret-token"
	const echoed = "Bearer sk-e2e-401-secret-token Authorization: Bearer sk-e2e-401-secret-token"

	upstream401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprintf(w, `{"error":{"message":%q}}`, echoed)
	}))
	defer upstream401.Close()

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
		AppName:         "redaction-quarantine-pages-test",
		DataDir:         dir,
		WorkspaceDir:    wsDir,
		MaxAgentTurns:   1,
		MaxHeavyTools:   1,
		PairingCode:     "valid-pair-code-8888",
		AuthSecret:      "valid-auth-secret-fedcba9876543210",
		DefaultProvider: "openai-compatible",
		DefaultProtocol: "chat_completions",
		DefaultBaseURL:  upstream401.URL + "/v1",
		DefaultModel:    "test-model",
		DefaultAPIKey:   secret,
	}
	rt := runtime.New(cfg, st, tr)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	defer rt.Stop()

	fakeWeb := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("ok")}}
	srv, err := NewServer(cfg, st, rt, fakeWeb)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	pairResp, err := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"valid-pair-code-8888"}`))
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	var pairData struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&pairData)
	_ = pairResp.Body.Close()

	doReq := func(method, path, body string) (*http.Response, string) {
		t.Helper()
		var rdr *bytes.Buffer
		if body != "" {
			rdr = bytes.NewBufferString(body)
		} else {
			rdr = bytes.NewBuffer(nil)
		}
		req, err := http.NewRequest(method, ts.URL+path, rdr)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+pairData.Token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp, out.String()
	}

	// 1. 401 echo redaction across Chat Completions and Responses API into SQLite, events, and REST APIs.
	for _, proto := range []struct {
		name     string
		provider string
		protocol string
	}{
		{name: "chat", provider: "openai-compatible", protocol: "chat_completions"},
		{name: "responses", provider: "openai", protocol: "responses"},
	} {
		putResp, putBody := doReq(http.MethodPut, "/api/settings/provider", fmt.Sprintf(
			`{"name":%q,"protocol":%q,"base_url":%q,"model":"gpt-6-luna"}`,
			proto.provider, proto.protocol, upstream401.URL+"/v1",
		))
		if putResp.StatusCode != http.StatusOK {
			t.Fatalf("update provider %s failed: %d %s", proto.name, putResp.StatusCode, putBody)
		}
		createResp, createBody := doReq(http.MethodPost, "/api/tasks", fmt.Sprintf(
			`{"session_id":"err-%s","mode":"conversation","goal":"trigger 401 echo"}`, proto.name,
		))
		if createResp.StatusCode != http.StatusCreated {
			t.Fatalf("create task %s failed: %d %s", proto.name, createResp.StatusCode, createBody)
		}
		var created struct {
			Task domain.Task `json:"task"`
		}
		_ = json.Unmarshal([]byte(createBody), &created)
		deadline := time.Now().Add(5 * time.Second)
		var detailBody string
		for time.Now().Before(deadline) {
			_, detailBody = doReq(http.MethodGet, "/api/tasks/"+created.Task.ID, "")
			var det struct {
				Task domain.Task `json:"task"`
			}
			_ = json.Unmarshal([]byte(detailBody), &det)
			if det.Task.Status == domain.TaskFailed {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		_, snapBody := doReq(http.MethodGet, "/api/snapshot?session_id=err-"+proto.name, "")
		events, err := st.ListEventsSince(context.Background(), 0, 500)
		if err != nil {
			t.Fatalf("list events: %v", err)
		}
		evRaw, _ := json.Marshal(events)
		for _, surface := range []struct {
			label string
			text  string
		}{
			{"task_detail", detailBody},
			{"snapshot", snapBody},
			{"events", string(evRaw)},
		} {
			for _, forbidden := range []string{secret, "Authorization", "Bearer", echoed} {
				if strings.Contains(surface.text, forbidden) {
					t.Fatalf("%s (%s) leaked %q: %s", surface.label, proto.name, forbidden, surface.text)
				}
			}
		}
	}

	// 2. Quarantined legacy memory review + explicit migration without inferred ownership.
	quar, err := st.CreateMemory(context.Background(), store.CreateMemoryInput{
		Category: "fact",
		Scope:    "quarantine:legacy:session:alpha",
		Key:      "legacy_pref",
		Content:  "AMBIGUOUS_LEGACY_OWNER_FACT",
		Source:   "legacy_migration",
	})
	if err != nil {
		t.Fatalf("seed quarantined memory: %v", err)
	}
	if resp, _ := doReq(http.MethodGet, "/api/memories?include_quarantined=true&session_id=alpha", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when combining include_quarantined with session_id, got %d", resp.StatusCode)
	}
	qResp, qBody := doReq(http.MethodGet, "/api/memories?include_quarantined=true", "")
	if qResp.StatusCode != http.StatusOK || !strings.Contains(qBody, "AMBIGUOUS_LEGACY_OWNER_FACT") {
		t.Fatalf("expected quarantined memory in owner review list, got %d %s", qResp.StatusCode, qBody)
	}
	// Migration without confirm=true, without explicit target_session_id, or to a non-existent session MUST fail closed.
	if resp, _ := doReq(http.MethodPost, "/api/memories/"+quar.ID+"/migrate", `{"target_session_id":"alpha","confirm":false}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when confirm=false, got %d", resp.StatusCode)
	}
	if resp, _ := doReq(http.MethodPost, "/api/memories/"+quar.ID+"/migrate", `{"target_session_id":"","confirm":true}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when target_session_id empty, got %d", resp.StatusCode)
	}
	if resp, body := doReq(http.MethodPost, "/api/memories/"+quar.ID+"/migrate", `{"target_session_id":"session-does-not-exist","confirm":true}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 when target session does not exist, got %d %s", resp.StatusCode, body)
	}
	if _, err := st.EnsureSession(context.Background(), "alpha", "Alpha Session"); err != nil {
		t.Fatalf("ensure alpha session: %v", err)
	}
	migResp, migBody := doReq(http.MethodPost, "/api/memories/"+quar.ID+"/migrate", `{"target_session_id":"alpha","confirm":true}`)
	if migResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for confirmed explicit migration, got %d %s", migResp.StatusCode, migBody)
	}
	var migOut struct {
		Memory domain.Memory `json:"memory"`
	}
	_ = json.Unmarshal([]byte(migBody), &migOut)
	if migOut.Memory.Scope != store.CanonicalSessionMemoryScope("alpha") {
		t.Fatalf("expected migrated scope %q, got %q", store.CanonicalSessionMemoryScope("alpha"), migOut.Memory.Scope)
	}
	// Quarantined list must no longer include the superseded legacy row; alpha sees it, session:alpha does not.
	_, qAfter := doReq(http.MethodGet, "/api/memories?include_quarantined=true", "")
	if strings.Contains(qAfter, quar.ID) {
		t.Fatalf("superseded quarantined row %s still returned in include_quarantined: %s", quar.ID, qAfter)
	}
	_, alphaList := doReq(http.MethodGet, "/api/memories?session_id=alpha", "")
	if !strings.Contains(alphaList, "AMBIGUOUS_LEGACY_OWNER_FACT") {
		t.Fatalf("migrated memory missing from alpha session: %s", alphaList)
	}
	_, prefixedList := doReq(http.MethodGet, "/api/memories?session_id=session:alpha", "")
	if strings.Contains(prefixedList, "AMBIGUOUS_LEGACY_OWNER_FACT") {
		t.Fatalf("migrated alpha memory leaked into session:alpha: %s", prefixedList)
	}

	// 3. Stable newest-first GET /api/messages pagination across >1000 messages with identical timestamps.
	const pageSession = "api-history-1050"
	const totalMsgs = 1050
	if _, err := st.EnsureSession(context.Background(), pageSession, ""); err != nil {
		t.Fatalf("ensure pageSession: %v", err)
	}
	tx, err := st.DB().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	tsStr := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	for i := 0; i < totalMsgs; i++ {
		id := fmt.Sprintf("apimsg-%04d", i)
		role := "tool"
		content := fmt.Sprintf("hist-%04d", i)
		if i == totalMsgs-2 {
			role, content = "user", "api-latest-user"
		}
		if i == totalMsgs-1 {
			role, content = "assistant", "api-latest-assistant"
		}
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO messages(id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at) VALUES (?, ?, '', ?, ?, '', '', '', ?)`, id, pageSession, role, content, tsStr); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert message %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit messages: %v", err)
	}

	// Partial cursor or out-of-range limit must fail with 400.
	if resp, _ := doReq(http.MethodGet, "/api/messages?session_id="+pageSession+"&before_id=apimsg-0500", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for partial cursor, got %d", resp.StatusCode)
	}
	if resp, _ := doReq(http.MethodGet, "/api/messages?session_id="+pageSession+"&limit=500", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for out-of-range limit, got %d", resp.StatusCode)
	}

	seenIDs := make(map[string]bool, totalMsgs)
	beforeAt, beforeID := "", ""
	for pageNum := 0; pageNum < 25; pageNum++ {
		q := url.Values{"session_id": {pageSession}, "limit": {"100"}}
		if beforeAt != "" {
			q.Set("before_created_at", beforeAt)
			q.Set("before_id", beforeID)
		}
		resp, body := doReq(http.MethodGet, "/api/messages?"+q.Encode(), "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/messages page %d failed: %d %s", pageNum, resp.StatusCode, body)
		}
		var page struct {
			Messages   []domain.Message `json:"messages"`
			HasMore    bool             `json:"has_more"`
			NextBefore *struct {
				CreatedAt string `json:"created_at"`
				ID        string `json:"id"`
			} `json:"next_before"`
		}
		if err := json.Unmarshal([]byte(body), &page); err != nil {
			t.Fatalf("decode page %d: %v", pageNum, err)
		}
		if pageNum == 0 {
			n := len(page.Messages)
			if n != 100 || page.Messages[n-2].Content != "api-latest-user" || page.Messages[n-1].Content != "api-latest-assistant" {
				t.Fatalf("first page did not keep newest turn in chronological order: len=%d tail=%+v", n, page.Messages[max(0, n-2):])
			}
		}
		for i, m := range page.Messages {
			if seenIDs[m.ID] {
				t.Fatalf("duplicate message %s on page %d", m.ID, pageNum)
			}
			seenIDs[m.ID] = true
			if i > 0 && page.Messages[i-1].ID >= m.ID {
				t.Fatalf("non-chronological page %d: %s >= %s", pageNum, page.Messages[i-1].ID, m.ID)
			}
		}
		if !page.HasMore {
			break
		}
		if page.NextBefore == nil || page.NextBefore.CreatedAt == "" || page.NextBefore.ID == "" {
			t.Fatalf("missing next_before cursor when has_more=true on page %d", pageNum)
		}
		beforeAt = page.NextBefore.CreatedAt
		beforeID = page.NextBefore.ID
	}
	if len(seenIDs) != totalMsgs {
		t.Fatalf("expected %d unique paged messages via API, got %d", totalMsgs, len(seenIDs))
	}
}

func TestLegacyMemoryMigrationConflictsPaginationHistoryAndCorrection(t *testing.T) {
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
		AppName:        "new-agent-migrate-test",
		DataDir:        dir,
		WorkspaceDir:   wsDir,
		MaxAgentTurns:  1,
		MaxHeavyTools:  1,
		PairingCode:    "MIGRATE-TEST-CODE",
		AuthSecret:     "MIGRATE-TEST-SECRET-32BYTES-LONG!",
		ToolReviewMode: "full_access",
	}
	rt := runtime.New(cfg, st, tr)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	defer rt.Stop()

	fakeWeb := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("ok")}}
	srv, err := NewServer(cfg, st, rt, fakeWeb)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	pairResp, err := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"MIGRATE-TEST-CODE"}`))
	if err != nil || pairResp.StatusCode != http.StatusOK {
		t.Fatalf("pair failed: err=%v resp=%v", err, pairResp)
	}
	var pairData struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&pairData)
	_ = pairResp.Body.Close()

	doReq := func(method, targetPath, body string) (*http.Response, string) {
		t.Helper()
		var rdr *bytes.Buffer
		if body != "" {
			rdr = bytes.NewBufferString(body)
		} else {
			rdr = bytes.NewBuffer(nil)
		}
		req, err := http.NewRequest(method, ts.URL+targetPath, rdr)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+pairData.Token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, targetPath, err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp, out.String()
	}

	ctx := context.Background()
	for _, sid := range []string{"sess-a", "sess-b"} {
		if _, err := st.EnsureSession(ctx, sid, sid); err != nil {
			t.Fatalf("ensure session %s: %v", sid, err)
		}
	}

	// Seed 5 quarantined legacy rows (for pagination + keep/replace/merge/undo/reassign).
	qKeep, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "preference",
		Scope:    "quarantine:legacy:old-a",
		Key:      "theme",
		Content:  "LEGACY_THEME_LIGHT",
		Source:   "legacy_import_keep",
	})
	if err != nil {
		t.Fatalf("seed qKeep: %v", err)
	}
	qReplace, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "preference",
		Scope:    "quarantine:legacy:old-a",
		Key:      "editor",
		Content:  "LEGACY_EDITOR_NEOVIM",
		Source:   "legacy_import_replace",
	})
	if err != nil {
		t.Fatalf("seed qReplace: %v", err)
	}
	qMerge, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "preference",
		Scope:    "quarantine:legacy:old-a",
		Key:      "notes_style",
		Content:  "LEGACY_BULLETS",
		Source:   "legacy_import_merge",
	})
	if err != nil {
		t.Fatalf("seed qMerge: %v", err)
	}
	qMistake, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "fact",
		Scope:    "quarantine:legacy:old-mistake",
		Key:      "owner_host",
		Content:  "BELONGS_TO_SESS_B",
		Source:   "legacy_import_mistake",
	})
	if err != nil {
		t.Fatalf("seed qMistake: %v", err)
	}
	if _, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "fact",
		Scope:    "quarantine:legacy:old-extra",
		Key:      "extra_5",
		Content:  "EXTRA_PAGE_ROW",
		Source:   "legacy_import_extra",
	}); err != nil {
		t.Fatalf("seed extra: %v", err)
	}

	// Seed existing active conflicting memories in sess-a for keys: theme, editor, notes_style.
	scopeA := store.CanonicalSessionMemoryScope("sess-a")
	for _, kv := range [][2]string{
		{"theme", "ACTIVE_THEME_DARK"},
		{"editor", "ACTIVE_EDITOR_VSCODE"},
		{"notes_style", "ACTIVE_CONCISE"},
	} {
		if _, err := st.CreateMemory(ctx, store.CreateMemoryInput{
			Category: "preference",
			Scope:    scopeA,
			Key:      kv[0],
			Content:  kv[1],
			Source:   "current_user",
		}); err != nil {
			t.Fatalf("seed active %s: %v", kv[0], err)
		}
	}

	// 1. Paginated quarantine API returns total=5, limit=2 pages with zero overlap.
	resp1, body1 := doReq(http.MethodGet, "/api/memories?include_quarantined=true&limit=2&offset=0", "")
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("quarantine page 0 failed: %d %s", resp1.StatusCode, body1)
	}
	var p1 struct {
		Memories []domain.Memory `json:"memories"`
		Total    int             `json:"total"`
		HasMore  bool            `json:"has_more"`
	}
	_ = json.Unmarshal([]byte(body1), &p1)
	if p1.Total != 5 || len(p1.Memories) != 2 || !p1.HasMore {
		t.Fatalf("unexpected quarantine page 0: total=%d len=%d has_more=%v", p1.Total, len(p1.Memories), p1.HasMore)
	}
	resp2, body2 := doReq(http.MethodGet, "/api/memories?include_quarantined=true&limit=2&offset=2", "")
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("quarantine page 1 failed: %d %s", resp2.StatusCode, body2)
	}
	var p2 struct {
		Memories []domain.Memory `json:"memories"`
		HasMore  bool            `json:"has_more"`
	}
	_ = json.Unmarshal([]byte(body2), &p2)
	if len(p2.Memories) != 2 || !p2.HasMore || p2.Memories[0].ID == p1.Memories[0].ID || p2.Memories[0].ID == p1.Memories[1].ID {
		t.Fatalf("unexpected quarantine page 1 overlap/shape: p1=%+v p2=%+v", p1.Memories, p2.Memories)
	}

	// 2. Preview rejects non-existent session and detects active conflict on existing session.
	if resp, _ := doReq(http.MethodGet, "/api/memories/"+qKeep.ID+"/migrate/preview?target_session_id=missing-sess", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 preview for missing session, got %d", resp.StatusCode)
	}
	prevResp, prevBody := doReq(http.MethodGet, "/api/memories/"+qKeep.ID+"/migrate/preview?target_session_id=sess-a", "")
	if prevResp.StatusCode != http.StatusOK || !strings.Contains(prevBody, `"has_conflict":true`) || !strings.Contains(prevBody, "ACTIVE_THEME_DARK") {
		t.Fatalf("expected active conflict preview, got %d %s", prevResp.StatusCode, prevBody)
	}

	// 3. Migrating with conflict and no resolution MUST fail closed with 409 Conflict.
	confResp, confBody := doReq(http.MethodPost, "/api/memories/"+qKeep.ID+"/migrate", `{"target_session_id":"sess-a","confirm":true}`)
	if confResp.StatusCode != http.StatusConflict || !strings.Contains(confBody, "ACTIVE_THEME_DARK") {
		t.Fatalf("expected 409 memory_conflict without conflict_resolution, got %d %s", confResp.StatusCode, confBody)
	}

	// 4. Resolution = keep: keeps ACTIVE_THEME_DARK unchanged, supersedes quarantined row, no duplicate active row.
	keepResp, keepBody := doReq(http.MethodPost, "/api/memories/"+qKeep.ID+"/migrate", `{"target_session_id":"sess-a","confirm":true,"conflict_resolution":"keep"}`)
	if keepResp.StatusCode != http.StatusOK || !strings.Contains(keepBody, "ACTIVE_THEME_DARK") {
		t.Fatalf("expected 200 keep resolution, got %d %s", keepResp.StatusCode, keepBody)
	}
	activeThemes, err := st.ListMemories(ctx, store.MemoryFilter{Scope: scopeA, Category: "preference"})
	if err != nil {
		t.Fatalf("list active sess-a prefs: %v", err)
	}
	themeCount := 0
	for _, m := range activeThemes {
		if m.Key == "theme" {
			themeCount++
			if m.Content != "ACTIVE_THEME_DARK" {
				t.Fatalf("keep resolution unexpectedly changed active theme to %q", m.Content)
			}
		}
	}
	if themeCount != 1 {
		t.Fatalf("expected exactly 1 active theme preference after keep, got %d", themeCount)
	}

	// 5. Resolution = replace: supersedes ACTIVE_EDITOR_VSCODE, activates LEGACY_EDITOR_NEOVIM preserving original source.
	repResp, repBody := doReq(http.MethodPost, "/api/memories/"+qReplace.ID+"/migrate", `{"target_session_id":"sess-a","confirm":true,"conflict_resolution":"replace"}`)
	if repResp.StatusCode != http.StatusOK || !strings.Contains(repBody, "LEGACY_EDITOR_NEOVIM") || !strings.Contains(repBody, "legacy_import_replace") {
		t.Fatalf("expected 200 replace resolution preserving source, got %d %s", repResp.StatusCode, repBody)
	}

	// 6. Resolution = merge: requires merged_content, supersedes ACTIVE_CONCISE, activates merged value preserving original source.
	if resp, _ := doReq(http.MethodPost, "/api/memories/"+qMerge.ID+"/migrate", `{"target_session_id":"sess-a","confirm":true,"conflict_resolution":"merge"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when merge omits merged_content, got %d", resp.StatusCode)
	}
	mergeResp, mergeBody := doReq(http.MethodPost, "/api/memories/"+qMerge.ID+"/migrate", `{"target_session_id":"sess-a","confirm":true,"conflict_resolution":"merge","merged_content":"MERGED_CONCISE_BULLETS"}`)
	if mergeResp.StatusCode != http.StatusOK || !strings.Contains(mergeBody, "MERGED_CONCISE_BULLETS") || !strings.Contains(mergeBody, "legacy_import_merge") {
		t.Fatalf("expected 200 merge resolution, got %d %s", mergeResp.StatusCode, mergeBody)
	}

	// 7. Mistaken migration into sess-a -> inspect history -> undo -> verify back in quarantine -> reassign to sess-b!
	mistResp, mistBody := doReq(http.MethodPost, "/api/memories/"+qMistake.ID+"/migrate", `{"target_session_id":"sess-a","confirm":true}`)
	if mistResp.StatusCode != http.StatusOK {
		t.Fatalf("mistaken migration failed: %d %s", mistResp.StatusCode, mistBody)
	}
	var mistOut struct {
		Migration domain.MemoryMigrationRecord `json:"migration"`
	}
	_ = json.Unmarshal([]byte(mistBody), &mistOut)
	if mistOut.Migration.ID == "" || mistOut.Migration.OriginalSource != "legacy_import_mistake" {
		t.Fatalf("expected migration record retaining original_source, got %+v", mistOut.Migration)
	}

	// History API returns all 4 migrations with original_source preserved.
	histResp, histBody := doReq(http.MethodGet, "/api/memories/migrations?limit=10&offset=0", "")
	if histResp.StatusCode != http.StatusOK || !strings.Contains(histBody, "legacy_import_mistake") || !strings.Contains(histBody, "legacy_import_replace") {
		t.Fatalf("expected migration history with original sources, got %d %s", histResp.StatusCode, histBody)
	}

	// Undo mistaken migration: removes from sess-a and restores qMistake to quarantine!
	undoResp, undoBody := doReq(http.MethodPost, "/api/memories/migrations/"+mistOut.Migration.ID+"/correct", `{"action":"undo","confirm":true}`)
	if undoResp.StatusCode != http.StatusOK {
		t.Fatalf("undo migration failed: %d %s", undoResp.StatusCode, undoBody)
	}
	_, sessAList := doReq(http.MethodGet, "/api/memories?session_id=sess-a", "")
	if strings.Contains(sessAList, "BELONGS_TO_SESS_B") {
		t.Fatalf("undone mistaken memory still active in sess-a: %s", sessAList)
	}
	_, quarAfterUndo := doReq(http.MethodGet, "/api/memories?include_quarantined=true&limit=20", "")
	if !strings.Contains(quarAfterUndo, "BELONGS_TO_SESS_B") {
		t.Fatalf("undone memory was not restored to quarantine: %s", quarAfterUndo)
	}

	// Re-migrate qMistake into sess-a, then use action=reassign directly to sess-b!
	mist2Resp, mist2Body := doReq(http.MethodPost, "/api/memories/"+qMistake.ID+"/migrate", `{"target_session_id":"sess-a","confirm":true}`)
	if mist2Resp.StatusCode != http.StatusOK {
		t.Fatalf("second mistaken migration failed: %d %s", mist2Resp.StatusCode, mist2Body)
	}
	var mist2Out struct {
		Migration domain.MemoryMigrationRecord `json:"migration"`
	}
	_ = json.Unmarshal([]byte(mist2Body), &mist2Out)
	reassignResp, reassignBody := doReq(http.MethodPost, "/api/memories/migrations/"+mist2Out.Migration.ID+"/correct", `{"action":"reassign","target_session_id":"sess-b","confirm":true}`)
	if reassignResp.StatusCode != http.StatusOK || !strings.Contains(reassignBody, store.CanonicalSessionMemoryScope("sess-b")) {
		t.Fatalf("reassign migration failed: %d %s", reassignResp.StatusCode, reassignBody)
	}
	_, sessAAfterReassign := doReq(http.MethodGet, "/api/memories?session_id=sess-a", "")
	if strings.Contains(sessAAfterReassign, "BELONGS_TO_SESS_B") {
		t.Fatalf("reassigned memory still active in sess-a: %s", sessAAfterReassign)
	}
	_, sessBAfterReassign := doReq(http.MethodGet, "/api/memories?session_id=sess-b", "")
	if !strings.Contains(sessBAfterReassign, "BELONGS_TO_SESS_B") {
		t.Fatalf("reassigned memory missing from sess-b: %s", sessBAfterReassign)
	}

	// Undo the "replace" migration on editor -> verify ACTIVE_EDITOR_VSCODE is restored!
	var repOut struct {
		Migration domain.MemoryMigrationRecord `json:"migration"`
	}
	_ = json.Unmarshal([]byte(repBody), &repOut)
	undoRepResp, undoRepBody := doReq(http.MethodPost, "/api/memories/migrations/"+repOut.Migration.ID+"/correct", `{"action":"undo","confirm":true}`)
	if undoRepResp.StatusCode != http.StatusOK {
		t.Fatalf("undo replace migration failed: %d %s", undoRepResp.StatusCode, undoRepBody)
	}
	_, sessAAfterUndoRep := doReq(http.MethodGet, "/api/memories?session_id=sess-a", "")
	if !strings.Contains(sessAAfterUndoRep, "ACTIVE_EDITOR_VSCODE") || strings.Contains(sessAAfterUndoRep, "LEGACY_EDITOR_NEOVIM") {
		t.Fatalf("undoing replace migration did not restore superseded active target memory: %s", sessAAfterUndoRep)
	}

	// Adversarial check: if a migrated target memory is later superseded by a newer edit,
	// undoing the old migration MUST fail closed rather than resurrecting a duplicate active key.
	var mergeOut struct {
		Memory    domain.Memory                `json:"memory"`
		Migration domain.MemoryMigrationRecord `json:"migration"`
	}
	_ = json.Unmarshal([]byte(mergeBody), &mergeOut)
	corrResp, corrBody := doReq(http.MethodPost, "/api/memories/"+mergeOut.Memory.ID+"/correct", `{"content":"LATER_USER_EDIT_NOTES_STYLE","source":"user"}`)
	if corrResp.StatusCode != http.StatusOK {
		t.Fatalf("correct merged memory failed: %d %s", corrResp.StatusCode, corrBody)
	}
	staleUndoResp, staleUndoBody := doReq(http.MethodPost, "/api/memories/migrations/"+mergeOut.Migration.ID+"/correct", `{"action":"undo","confirm":true}`)
	if staleUndoResp.StatusCode == http.StatusOK {
		t.Fatalf("expected stale undo after newer edit to fail closed, got 200 %s", staleUndoBody)
	}
	activeNotes, err := st.ListMemories(ctx, store.MemoryFilter{Scope: scopeA, Category: "preference"})
	if err != nil {
		t.Fatalf("list active sess-a notes: %v", err)
	}
	notesCount := 0
	for _, m := range activeNotes {
		if m.Key == "notes_style" {
			notesCount++
			if m.Content != "LATER_USER_EDIT_NOTES_STYLE" {
				t.Fatalf("unexpected active notes_style content after refused stale undo: %q", m.Content)
			}
		}
	}
	if notesCount != 1 {
		t.Fatalf("expected exactly 1 active notes_style preference after refused stale undo, got %d", notesCount)
	}

	staleSource, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "preference", Scope: "quarantine:legacy:stale-preview", Key: "theme",
		Content: "PENDING_THEME", Source: "legacy",
	})
	if err != nil {
		t.Fatal(err)
	}
	previewPath := "/api/memories/" + staleSource.ID + "/migrate/preview?target_session_id=sess-a"
	previewResp, previewBody := doReq(http.MethodGet, previewPath, "")
	var preview struct {
		Version string `json:"preview_version"`
	}
	if err := json.Unmarshal([]byte(previewBody), &preview); err != nil || preview.Version == "" || previewResp.StatusCode != http.StatusOK {
		t.Fatalf("invalid preview: status=%d body=%s err=%v", previewResp.StatusCode, previewBody, err)
	}
	if _, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "preference", Scope: scopeA, Key: "theme", Content: "OTHER_DEVICE_THEME", Source: "user",
	}); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"target_session_id":"sess-a","confirm":true,"conflict_resolution":"replace","preview_version":%q}`, preview.Version)
	resp, responseBody := doReq(http.MethodPost, "/api/memories/"+staleSource.ID+"/migrate", body)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(responseBody, "fetch the latest preview") {
		t.Fatalf("stale preview result: status=%d body=%s", resp.StatusCode, responseBody)
	}
	for index := 0; index < 23; index++ {
		mem, err := st.CreateMemory(ctx, store.CreateMemoryInput{
			Category: "preference", Scope: "quarantine:legacy:history", Key: fmt.Sprintf("key_%d", index),
			Content: "fixture", Source: "legacy",
		})
		if err != nil {
			t.Fatal(err)
		}
		migration, err := st.MigrateQuarantinedMemoryDetailed(ctx, store.MigrateMemoryInput{MemoryID: mem.ID, TargetSessionID: "sess-a"})
		if err != nil {
			t.Fatal(err)
		}
		if index == 0 {
			if err := st.DeleteMemory(ctx, migration.Memory.ID); err != nil {
				t.Fatal(err)
			}
			resp, body := doReq(http.MethodPost, "/api/memories/migrations/"+migration.Migration.ID+"/correct", `{"action":"undo","confirm":true}`)
			if resp.StatusCode != http.StatusConflict {
				t.Fatalf("undo after deletion got %d: %s", resp.StatusCode, body)
			}
		}
	}
	ids := make(map[string]bool)
	for _, offset := range []int{0, 20} {
		resp, body := doReq(http.MethodGet, fmt.Sprintf("/api/memories/migrations?limit=20&offset=%d", offset), "")
		var page struct {
			Migrations []domain.MemoryMigrationRecord `json:"migrations"`
			HasMore    bool                           `json:"has_more"`
		}
		if err := json.Unmarshal([]byte(body), &page); err != nil || resp.StatusCode != http.StatusOK ||
			len(page.Migrations) == 0 || (offset == 0 && (len(page.Migrations) != 20 || !page.HasMore)) {
			t.Fatalf("history page %d: status=%d body=%s err=%v", offset, resp.StatusCode, body, err)
		}
		for _, migration := range page.Migrations {
			if ids[migration.ID] {
				t.Fatalf("duplicate migration %s across pages", migration.ID)
			}
			ids[migration.ID] = true
		}
	}

}

func TestUnifiedSensitiveDataRedactionEndToEndAcrossDBAPISSEAndModelTurn(t *testing.T) {
	const sentinelToken = "SENTINEL_E2E_TOKEN_4242"
	const sentinelPass = "SENTINEL_E2E_PASS_9988"

	var mu sync.Mutex
	var reqBodies []string
	var turn int
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		mu.Lock()
		reqBodies = append(reqBodies, buf.String())
		turn++
		curTurn := turn
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if curTurn == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":    "assistant",
						"content": "",
						"tool_calls": []map[string]any{{
							"id":   "call_bad_fetch_1",
							"type": "function",
							"function": map[string]any{
								"name":      "http_fetch",
								"arguments": fmt.Sprintf(`{"url":"http://[::1:bad?token=%s&password=%s"}`, sentinelToken, sentinelPass),
							},
						}},
					},
				}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 12, "total_tokens": 22},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": "Fetch failed due to invalid URL; no secret echoed.",
				},
			}},
			"usage": map[string]any{"prompt_tokens": 14, "completion_tokens": 8, "total_tokens": 22},
		})
	}))
	defer mockLLM.Close()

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
		AppName:         "redaction-e2e-test",
		DataDir:         dir,
		WorkspaceDir:    wsDir,
		MaxAgentTurns:   1,
		MaxHeavyTools:   1,
		PairingCode:     "REDACT-E2E-CODE",
		AuthSecret:      "REDACT-E2E-SECRET-32BYTES-LONG!!",
		ToolReviewMode:  "full_access",
		DefaultProvider: "openai-compatible",
		DefaultProtocol: "chat_completions",
		DefaultBaseURL:  mockLLM.URL + "/v1",
		DefaultModel:    "test-model",
		DefaultAPIKey:   "sk-test-redaction-e2e-key-123456",
	}
	rt := runtime.New(cfg, st, tr)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	defer rt.Stop()

	fakeWeb := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("ok")}}
	srv, err := NewServer(cfg, st, rt, fakeWeb)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	pairResp, err := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"REDACT-E2E-CODE"}`))
	if err != nil || pairResp.StatusCode != http.StatusOK {
		t.Fatalf("pair failed: err=%v resp=%v", err, pairResp)
	}
	var pairData struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&pairData)
	_ = pairResp.Body.Close()

	doReq := func(method, targetPath, body string) (*http.Response, string) {
		t.Helper()
		var rdr *bytes.Buffer
		if body != "" {
			rdr = bytes.NewBufferString(body)
		} else {
			rdr = bytes.NewBuffer(nil)
		}
		req, err := http.NewRequest(method, ts.URL+targetPath, rdr)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+pairData.Token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, targetPath, err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp, out.String()
	}

	createResp, createBody := doReq(http.MethodPost, "/api/tasks", `{"session_id":"redact-e2e","mode":"conversation","goal":"Run invalid fetch tool call"}`)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create task failed: %d %s", createResp.StatusCode, createBody)
	}
	var created struct {
		Task domain.Task `json:"task"`
	}
	_ = json.Unmarshal([]byte(createBody), &created)

	deadline := time.Now().Add(5 * time.Second)
	var detailBody string
	for time.Now().Before(deadline) {
		_, detailBody = doReq(http.MethodGet, "/api/tasks/"+created.Task.ID, "")
		var det struct {
			Task domain.Task `json:"task"`
		}
		_ = json.Unmarshal([]byte(detailBody), &det)
		if det.Task.Status == domain.TaskCompleted || det.Task.Status == domain.TaskFailed {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	mu.Lock()
	capturedReqs := append([]string(nil), reqBodies...)
	mu.Unlock()
	if len(capturedReqs) < 2 {
		t.Fatalf("expected at least 2 model turns, got %d", len(capturedReqs))
	}

	_, snapBody := doReq(http.MethodGet, "/api/snapshot?session_id=redact-e2e", "")

	// Read live SSE catch-up stream from /api/events?after_seq=0 with a short timeout.
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/events?after_seq=0", nil)
	sseReq.Header.Set("Authorization", "Bearer "+pairData.Token)
	sseResp, sseErr := http.DefaultClient.Do(sseReq)
	var sseBuf bytes.Buffer
	if sseErr == nil {
		_, _ = sseBuf.ReadFrom(sseResp.Body)
		_ = sseResp.Body.Close()
	}

	// Inspect raw SQLite tables directly too!
	invs, _ := st.ListInvocations(context.Background(), created.Task.ID)
	msgs, _ := st.ListMessages(context.Background(), "redact-e2e", 50)
	steps, _ := st.ListSteps(context.Background(), created.Task.ID)
	events, _ := st.ListEventsSince(context.Background(), 0, 500)
	invsJSON, _ := json.Marshal(invs)
	msgsJSON, _ := json.Marshal(msgs)
	stepsJSON, _ := json.Marshal(steps)
	eventsJSON, _ := json.Marshal(events)

	surfaces := []struct {
		name string
		data string
	}{
		{"sqlite_tool_invocations", string(invsJSON)},
		{"sqlite_messages", string(msgsJSON)},
		{"sqlite_steps", string(stepsJSON)},
		{"sqlite_events", string(eventsJSON)},
		{"api_task_detail", detailBody},
		{"api_snapshot", snapBody},
		{"api_sse_events", sseBuf.String()},
		{"provider_turn2_request", capturedReqs[1]},
	}
	for _, sf := range surfaces {
		for _, secret := range []string{sentinelToken, sentinelPass} {
			if strings.Contains(sf.data, secret) {
				t.Fatalf("surface %s leaked secret %q: %s", sf.name, secret, sf.data)
			}
		}
	}
}
