package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

func TestProviderCredentialOriginIsolationAndEnvPrecedence(t *testing.T) {
	var mu sync.Mutex
	authByServer := map[string][]string{}

	makeMockOrigin := func(label string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			authByServer[label] = append(authByServer[label], r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"message":       map[string]any{"content": "ok from " + label},
				}},
				"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
			})
		}))
	}

	originA := makeMockOrigin("originA")
	defer originA.Close()
	originB := makeMockOrigin("originB")
	defer originB.Close()

	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tr, err := tools.NewRunner(st, wsDir, 1)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}

	cfg := config.Config{
		AppName:         "test-agent",
		WorkspaceDir:    wsDir,
		MaxAgentTurns:   1,
		MaxHeavyTools:   1,
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  "https://api.openai.com/v1",
		DefaultModel:    "gpt-6-luna",
		// Simulate an OpenAI env key bound to https://api.openai.com:443 (EnvBaseURLSet=false).
		DefaultAPIKey: "sk-env-openai-secret",
		EnvAPIKeySet:  true,
	}
	rt := New(cfg, st, tr)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	t.Cleanup(rt.Stop)
	ctx := context.Background()

	// 1. Initial config matches env origin -> env key applies, never exposed publicly.
	pub0, err := rt.GetPublicProviderConfig(ctx)
	if err != nil {
		t.Fatalf("GetPublicProviderConfig initial: %v", err)
	}
	if !pub0.HasKey || pub0.APIKey != "" || pub0.CredentialSource != "env" || pub0.EnvKeyConflict {
		t.Fatalf("unexpected initial public config: %+v", pub0)
	}

	// 2. Switch Base URL to local mock originA with originA-specific key.
	// The OpenAI env key MUST NOT be applied to originA; originA gets only sk-origin-a.
	pubA, err := rt.UpdateProviderConfig(ctx, domain.ProviderConfig{
		Name:    "openai-compatible",
		BaseURL: originA.URL + "/v1",
		Model:   "mock-a",
		APIKey:  "sk-origin-a",
	}, false)
	if err != nil {
		t.Fatalf("update originA: %v", err)
	}
	if !pubA.HasKey || pubA.APIKey != "" || pubA.CredentialSource != "store" || !pubA.EnvKeyConflict {
		t.Fatalf("expected sanitized store credential with env conflict flag on originA: %+v", pubA)
	}

	taskA, _, err := rt.SubmitGoal(ctx, SubmitGoalInput{
		SessionID: "iso-sess",
		Mode:      domain.TaskModeConversation,
		Goal:      "Ping origin A",
	})
	if err != nil {
		t.Fatalf("submit taskA: %v", err)
	}
	if finalA := waitForTaskTerminal(t, st, taskA.ID, 5*time.Second); finalA.Status != domain.TaskCompleted {
		t.Fatalf("taskA failed: %s (%s)", finalA.Status, finalA.ErrorReason)
	}

	// 3. Switch Base URL to originB WITHOUT providing an API key.
	// Must NEVER reuse sk-origin-a OR sk-env-openai-secret!
	pubB, err := rt.UpdateProviderConfig(ctx, domain.ProviderConfig{
		Name:    "openai-compatible",
		BaseURL: originB.URL + "/v1",
		Model:   "mock-b",
	}, false)
	if err != nil {
		t.Fatalf("update originB: %v", err)
	}
	if pubB.HasKey || pubB.APIKey != "" || pubB.CredentialSource != "none" || !pubB.EnvKeyConflict {
		t.Fatalf("expected no credential on originB after base URL switch: %+v", pubB)
	}

	taskB, _, err := rt.SubmitGoal(ctx, SubmitGoalInput{
		SessionID: "iso-sess",
		Mode:      domain.TaskModeConversation,
		Goal:      "Ping origin B",
	})
	if err != nil {
		t.Fatalf("submit taskB: %v", err)
	}
	if finalB := waitForTaskTerminal(t, st, taskB.ID, 5*time.Second); finalB.Status != domain.TaskCompleted {
		t.Fatalf("taskB failed: %s (%s)", finalB.Status, finalB.ErrorReason)
	}

	// 4. Switch back to originA without re-entering key -> originA's isolated key still exists.
	pubABack, err := rt.UpdateProviderConfig(ctx, domain.ProviderConfig{
		Name:    "openai-compatible",
		BaseURL: originA.URL + "/v1",
		Model:   "mock-a",
	}, false)
	if err != nil {
		t.Fatalf("switch back to originA: %v", err)
	}
	if !pubABack.HasKey || pubABack.APIKey != "" || pubABack.CredentialSource != "store" {
		t.Fatalf("expected originA credential preserved on return: %+v", pubABack)
	}

	// 5. Reject unsafe Base URLs (userinfo / non-http / metadata).
	for _, badURL := range []string{
		"https://user:pass@example.com/v1",
		"file:///etc/passwd",
		"http://169.254.169.254/latest",
	} {
		if _, err := rt.UpdateProviderConfig(ctx, domain.ProviderConfig{BaseURL: badURL}, false); err == nil {
			t.Fatalf("expected UpdateProviderConfig to reject unsafe URL %q", badURL)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(authByServer["originA"]) != 1 || authByServer["originA"][0] != "Bearer sk-origin-a" {
		t.Fatalf("originA expected Bearer sk-origin-a, got %v", authByServer["originA"])
	}
	if len(authByServer["originB"]) != 1 || authByServer["originB"][0] != "" {
		t.Fatalf("originB must NOT receive originA or env API key, got %v", authByServer["originB"])
	}
}
