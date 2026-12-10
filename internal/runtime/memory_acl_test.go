package runtime

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

func TestMemoryToolsSessionOwnerAuthorization(t *testing.T) {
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
		AppName:                 "test-agent",
		WorkspaceDir:            wsDir,
		AllowSharedGlobalMemory: false,
	}
	_ = New(cfg, st, tr)
	ctx := context.Background()

	taskA, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "sess-a", Goal: "Task A"})
	if err != nil {
		t.Fatalf("create taskA: %v", err)
	}
	runA, _, err := st.StartRun(ctx, taskA.ID, taskA.Revision)
	if err != nil {
		t.Fatalf("start runA: %v", err)
	}
	taskB, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "sess-b", Goal: "Task B"})
	if err != nil {
		t.Fatalf("create taskB: %v", err)
	}
	runB, _, err := st.StartRun(ctx, taskB.ID, taskB.Revision)
	if err != nil {
		t.Fatalf("start runB: %v", err)
	}

	tcA := tools.ToolContext{SessionID: "sess-a", TaskID: taskA.ID, RunID: runA.ID}
	tcB := tools.ToolContext{SessionID: "sess-b", TaskID: taskB.ID, RunID: runB.ID}

	// Seed a global memory directly in store; absent explicit shared policy, neither session may read/write/delete it via tools.
	globalMem, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "fact",
		Scope:    "global",
		Content:  "GLOBAL_SHARED_FACT_XYZ",
	})
	if err != nil {
		t.Fatalf("seed global memory: %v", err)
	}

	// 1. Session A saves a memory without specifying scope -> defaults to session:sess-a.
	_, saveARes, err := tr.Run(ctx, tcA, "mem-save-a", "memory_save", `{"content":"SECRET_FROM_SESSION_A","category":"fact"}`)
	if err != nil {
		t.Fatalf("sess-a memory_save failed: %v", err)
	}
	var savedA struct {
		Memory domain.Memory `json:"memory"`
	}
	if err := json.Unmarshal([]byte(saveARes.Output), &savedA); err != nil {
		t.Fatalf("decode saveA: %v", err)
	}
	if savedA.Memory.Scope != store.CanonicalSessionMemoryScope("sess-a") {
		t.Fatalf("expected default scope %q, got %q", store.CanonicalSessionMemoryScope("sess-a"), savedA.Memory.Scope)
	}

	// 2. Session A cannot write into sess-b or global.
	if _, _, err := tr.Run(ctx, tcA, "mem-save-cross", "memory_save", `{"scope":"`+store.CanonicalSessionMemoryScope("sess-b")+`","content":"CROSS_WRITE"}`); err == nil {
		t.Fatalf("expected cross-session memory_save to fail")
	}
	if _, _, err := tr.Run(ctx, tcA, "mem-save-global", "memory_save", `{"scope":"global","content":"GLOBAL_WRITE"}`); err == nil {
		t.Fatalf("expected global memory_save without shared policy to fail")
	}

	// 3. Session B search MUST NOT see Session A's memory OR global memory (shared policy disabled).
	_, searchBRes, err := tr.Run(ctx, tcB, "mem-search-b", "memory_search", `{"query":"SECRET_FROM_SESSION_A"}`)
	if err != nil {
		t.Fatalf("sess-b memory_search failed: %v", err)
	}
	if strings.Contains(searchBRes.Output, "SECRET_FROM_SESSION_A") {
		t.Fatalf("cross-session leakage in memory_search: %s", searchBRes.Output)
	}
	_, searchBGlobal, err := tr.Run(ctx, tcB, "mem-search-b-global-default", "memory_search", `{"query":"GLOBAL_SHARED_FACT_XYZ"}`)
	if err != nil {
		t.Fatalf("sess-b search global query failed: %v", err)
	}
	if strings.Contains(searchBGlobal.Output, "GLOBAL_SHARED_FACT_XYZ") {
		t.Fatalf("global memory leaked without explicit shared policy: %s", searchBGlobal.Output)
	}

	// 4. Session B explicitly requesting session:sess-a or global scope is denied.
	if _, _, err := tr.Run(ctx, tcB, "mem-search-b-cross", "memory_search", `{"query":"SECRET","scope":"`+store.CanonicalSessionMemoryScope("sess-a")+`"}`); err == nil {
		t.Fatalf("expected explicit cross-session memory_search to be denied")
	}
	if _, _, err := tr.Run(ctx, tcB, "mem-search-b-global", "memory_search", `{"query":"GLOBAL","scope":"global"}`); err == nil {
		t.Fatalf("expected explicit global memory_search to be denied without shared policy")
	}

	// 5. Session B cannot delete Session A's memory or global memory; Session A can delete its own.
	if _, _, err := tr.Run(ctx, tcB, "mem-del-cross", "memory_delete", `{"id":"`+savedA.Memory.ID+`"}`); err == nil {
		t.Fatalf("expected cross-session memory_delete to be denied")
	}
	if _, _, err := tr.Run(ctx, tcB, "mem-del-global", "memory_delete", `{"id":"`+globalMem.ID+`"}`); err == nil {
		t.Fatalf("expected global memory_delete without shared policy to be denied")
	}
	if _, _, err := tr.Run(ctx, tcA, "mem-del-own", "memory_delete", `{"id":"`+savedA.Memory.ID+`"}`); err != nil {
		t.Fatalf("expected session A to delete its own memory, got: %v", err)
	}

	// 6. When explicit shared policy is enabled, global reads succeed while cross-session remains isolated.
	trShared, err := tools.NewRunner(st, wsDir, 1)
	if err != nil {
		t.Fatalf("new runner shared: %v", err)
	}
	_ = New(config.Config{
		AppName:                 "test-agent",
		WorkspaceDir:            wsDir,
		AllowSharedGlobalMemory: true,
	}, st, trShared)
	_, sharedRes, err := trShared.Run(ctx, tcB, "mem-search-shared", "memory_search", `{"query":"GLOBAL_SHARED_FACT_XYZ"}`)
	if err != nil || !strings.Contains(sharedRes.Output, "GLOBAL_SHARED_FACT_XYZ") {
		t.Fatalf("expected global memory accessible when explicit shared policy enabled, got out=%q err=%v", sharedRes.Output, err)
	}
	if _, _, err := trShared.Run(ctx, tcB, "mem-search-shared-cross", "memory_search", `{"query":"SECRET","scope":"`+store.CanonicalSessionMemoryScope("sess-a")+`"}`); err == nil {
		t.Fatalf("cross-session scope must stay denied even with global shared policy enabled")
	}
}

func TestProviderPromptContextMemoryIsolation(t *testing.T) {
	var mu sync.Mutex
	var capturedBodies []string
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies = append(capturedBodies, string(raw))
		mu.Unlock()
		writeFinalJSON(w, "prompt check complete")
	}))
	defer mockLLM.Close()

	runWithPolicy := func(allowGlobal bool) string {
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
		ctx := context.Background()
		_, _ = st.CreateMemory(ctx, store.CreateMemoryInput{Category: "fact", Scope: store.CanonicalSessionMemoryScope("sess-owner"), Content: "OWNER_PROMPT_FACT alpha deploy token"})
		_, _ = st.CreateMemory(ctx, store.CreateMemoryInput{Category: "fact", Scope: store.CanonicalSessionMemoryScope("sess-other"), Content: "OTHER_SESSION_SECRET alpha deploy token"})
		_, _ = st.CreateMemory(ctx, store.CreateMemoryInput{Category: "fact", Scope: "global", Content: "GLOBAL_PROMPT_FACT alpha deploy token"})

		mu.Lock()
		capturedBodies = nil
		mu.Unlock()

		rt := New(config.Config{
			AppName:                 "prompt-acl-agent",
			WorkspaceDir:            wsDir,
			MaxAgentTurns:           1,
			MaxHeavyTools:           1,
			DefaultProvider:         "openai-compatible",
			DefaultBaseURL:          mockLLM.URL + "/v1",
			DefaultModel:            "mock-m",
			AllowSharedGlobalMemory: allowGlobal,
		}, st, tr)
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		defer rt.Stop()

		task, _, err := rt.SubmitGoal(ctx, SubmitGoalInput{
			SessionID: "sess-owner",
			Mode:      domain.TaskModeConversation,
			Title:     "alpha deploy check",
			Goal:      "Review alpha deploy token guidance",
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		if final := waitForTaskTerminal(t, st, task.ID, 5*time.Second); final.Status != domain.TaskCompleted {
			t.Fatalf("task failed: %s (%s)", final.Status, final.ErrorReason)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(capturedBodies) == 0 {
			t.Fatalf("provider received no request body")
		}
		return capturedBodies[0]
	}

	// Default policy (false): only session:sess-owner enters provider prompt.
	promptPrivate := runWithPolicy(false)
	if !strings.Contains(promptPrivate, "OWNER_PROMPT_FACT") {
		t.Fatalf("expected own session memory in provider prompt:\n%s", promptPrivate)
	}
	if strings.Contains(promptPrivate, "OTHER_SESSION_SECRET") {
		t.Fatalf("cross-session memory leaked into provider prompt:\n%s", promptPrivate)
	}
	if strings.Contains(promptPrivate, "GLOBAL_PROMPT_FACT") {
		t.Fatalf("global memory leaked into provider prompt when AllowSharedGlobalMemory=false:\n%s", promptPrivate)
	}

	// Shared policy (true): own + global enter provider prompt; other session STILL never leaks.
	promptShared := runWithPolicy(true)
	if !strings.Contains(promptShared, "OWNER_PROMPT_FACT") || !strings.Contains(promptShared, "GLOBAL_PROMPT_FACT") {
		t.Fatalf("expected own and global memory in provider prompt when AllowSharedGlobalMemory=true:\n%s", promptShared)
	}
	if strings.Contains(promptShared, "OTHER_SESSION_SECRET") {
		t.Fatalf("cross-session memory leaked into provider prompt even with shared policy:\n%s", promptShared)
	}
}

func TestMemoryScopeCollisionPreventionAlphaVsSessionAlpha(t *testing.T) {
	// Session "alpha" ("sess:v2:alpha") and a distinct session literally named "session:alpha"
	// (the PathEscape encoding, "sess:v2:session:alpha") MUST NEVER collide, and quarantined legacy rows
	// ("quarantine:legacy:session:alpha", "quarantine:legacy:alpha") MUST NEVER be accessible
	// to either session in scope helpers, memory_* tools, or runtime provider prompt context.
	alphaScope := store.CanonicalSessionMemoryScope("alpha")
	prefixedScope := store.CanonicalSessionMemoryScope("session:alpha")
	if alphaScope != "sess:v2:alpha" || prefixedScope != "sess:v2:session:alpha" || alphaScope == prefixedScope {
		t.Fatalf("unexpected canonical scopes: alpha=%q session:alpha=%q", alphaScope, prefixedScope)
	}
	if !store.IsCanonicalSessionMemoryScope(alphaScope) || !store.IsCanonicalSessionMemoryScope(prefixedScope) {
		t.Fatalf("expected canonical v2 scopes to pass exact round-trip validation")
	}
	for _, nonCanon := range []string{"sess:v2:%61lpha", "sess:v2:session%3Aalpha", "sess:v2:session%3aalpha", " sess:v2:alpha", "sess:v2:%20alpha%20"} {
		if store.IsCanonicalSessionMemoryScope(nonCanon) {
			t.Fatalf("non-round-trip scope %q MUST be rejected by IsCanonicalSessionMemoryScope", nonCanon)
		}
	}
	if store.CanAccessMemoryScope("session:alpha", alphaScope, false) ||
		store.CanAccessMemoryScope("session:alpha", "session:alpha", false) ||
		store.CanAccessMemoryScope("alpha", "session:alpha", false) ||
		store.CanAccessMemoryScope("alpha", "alpha", false) ||
		store.CanAccessMemoryScope("alpha", "quarantine:legacy:session:alpha", false) ||
		store.CanAccessMemoryScope("session:alpha", "quarantine:legacy:session:alpha", false) {
		t.Fatal("legacy, raw, cross-session, or quarantined scopes MUST be denied")
	}
	if store.CanAccessMemoryScope("global", "global", false) {
		t.Fatal("session literally named 'global' MUST NOT access shared 'global' scope when disabled")
	}
	if !store.CanAccessMemoryScope("session:alpha", prefixedScope, false) || !store.CanAccessMemoryScope("alpha", alphaScope, false) {
		t.Fatal("sessions must access their own canonical v2 scopes")
	}

	var mu sync.Mutex
	var lastBody string
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastBody = string(raw)
		mu.Unlock()
		writeFinalJSON(w, "ok")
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
	ctx := context.Background()

	// Seed quarantined legacy ambiguous memories for both "alpha" and "session:alpha".
	qLegacy1, _ := st.CreateMemory(ctx, store.CreateMemoryInput{Category: "fact", Scope: "quarantine:legacy:session:alpha", Content: "QUARANTINED_AMBIGUOUS_SESSION_ALPHA deploy key"})
	_, _ = st.CreateMemory(ctx, store.CreateMemoryInput{Category: "fact", Scope: "quarantine:legacy:alpha", Content: "QUARANTINED_RAW_ALPHA deploy key"})

	rt := New(config.Config{
		AppName:         "collision-acl-agent",
		WorkspaceDir:    wsDir,
		MaxAgentTurns:   1,
		MaxHeavyTools:   1,
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  mockLLM.URL + "/v1",
		DefaultModel:    "mock-m",
	}, st, tr)
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	defer rt.Stop()

	taskAlpha, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "alpha", Goal: "Memory ACL alpha"})
	if err != nil {
		t.Fatalf("create alpha task: %v", err)
	}
	runAlpha, _, err := st.StartRun(ctx, taskAlpha.ID, taskAlpha.Revision)
	if err != nil {
		t.Fatalf("start alpha run: %v", err)
	}
	taskPrefixed, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "session:alpha", Goal: "Memory ACL prefixed session"})
	if err != nil {
		t.Fatalf("create session:alpha task: %v", err)
	}
	runPrefixed, _, err := st.StartRun(ctx, taskPrefixed.ID, taskPrefixed.Revision)
	if err != nil {
		t.Fatalf("start session:alpha run: %v", err)
	}
	tcAlpha := tools.ToolContext{SessionID: "alpha", TaskID: taskAlpha.ID, RunID: runAlpha.ID}
	tcPrefixed := tools.ToolContext{SessionID: "session:alpha", TaskID: taskPrefixed.ID, RunID: runPrefixed.ID}

	_, resA, err := tr.Run(ctx, tcAlpha, "col-save-alpha", "memory_save", `{"content":"ALPHA_ONLY_COLLISION_TOKEN deploy key"}`)
	if err != nil {
		t.Fatalf("save alpha memory: %v", err)
	}
	var savedA struct {
		Memory domain.Memory `json:"memory"`
	}
	_ = json.Unmarshal([]byte(resA.Output), &savedA)
	if savedA.Memory.Scope != "sess:v2:alpha" {
		t.Fatalf("expected alpha canonical scope sess:v2:alpha, got %q", savedA.Memory.Scope)
	}

	_, resP, err := tr.Run(ctx, tcPrefixed, "col-save-prefixed", "memory_save", `{"content":"PREFIXED_SESSION_ALPHA_TOKEN deploy key"}`)
	if err != nil {
		t.Fatalf("save session:alpha memory: %v", err)
	}
	var savedP struct {
		Memory domain.Memory `json:"memory"`
	}
	_ = json.Unmarshal([]byte(resP.Output), &savedP)
	if savedP.Memory.Scope != prefixedScope {
		t.Fatalf("expected session:alpha canonical scope %q, got %q", prefixedScope, savedP.Memory.Scope)
	}

	// Tool isolation: neither session can access the other's v2 scope OR quarantined legacy rows!
	_, srchP, err := tr.Run(ctx, tcPrefixed, "col-search-prefixed", "memory_search", `{"query":"deploy"}`)
	if err != nil || strings.Contains(srchP.Output, "ALPHA_ONLY_COLLISION_TOKEN") || strings.Contains(srchP.Output, "QUARANTINED_") {
		t.Fatalf("session 'session:alpha' leaked 'alpha' or quarantined legacy memory: out=%q err=%v", srchP.Output, err)
	}
	_, srchA, err := tr.Run(ctx, tcAlpha, "col-search-alpha", "memory_search", `{"query":"deploy"}`)
	if err != nil || strings.Contains(srchA.Output, "PREFIXED_SESSION_ALPHA_TOKEN") || strings.Contains(srchA.Output, "QUARANTINED_") {
		t.Fatalf("session 'alpha' leaked 'session:alpha' or quarantined legacy memory: out=%q err=%v", srchA.Output, err)
	}
	if _, _, err := tr.Run(ctx, tcPrefixed, "col-search-explicit", "memory_search", `{"query":"deploy","scope":"sess:v2:alpha"}`); err == nil {
		t.Fatal("session 'session:alpha' must be denied explicit scope 'sess:v2:alpha'")
	}
	if _, _, err := tr.Run(ctx, tcAlpha, "col-search-quarantine", "memory_search", `{"query":"deploy","scope":"quarantine:legacy:session:alpha"}`); err == nil {
		t.Fatal("session 'alpha' must be denied quarantined legacy scope")
	}
	if _, _, err := tr.Run(ctx, tcPrefixed, "col-save-cross", "memory_save", `{"scope":"sess:v2:alpha","content":"hijack"}`); err == nil {
		t.Fatal("session 'session:alpha' must be denied write to scope 'sess:v2:alpha'")
	}
	if _, _, err := tr.Run(ctx, tcPrefixed, "col-del-cross", "memory_delete", `{"id":"`+savedA.Memory.ID+`"}`); err == nil {
		t.Fatal("session 'session:alpha' must be denied delete of 'alpha' memory")
	}
	if _, _, err := tr.Run(ctx, tcAlpha, "col-del-quarantine", "memory_delete", `{"id":"`+qLegacy1.ID+`"}`); err == nil {
		t.Fatal("session 'alpha' must be denied delete of quarantined legacy memory")
	}

	// Context/provider prompt isolation for both "session:alpha" and "alpha".
	for _, tc := range []struct {
		sid    string
		want   string
		forbid []string
	}{
		{"session:alpha", "PREFIXED_SESSION_ALPHA_TOKEN", []string{"ALPHA_ONLY_COLLISION_TOKEN", "QUARANTINED_AMBIGUOUS_SESSION_ALPHA", "QUARANTINED_RAW_ALPHA"}},
		{"alpha", "ALPHA_ONLY_COLLISION_TOKEN", []string{"PREFIXED_SESSION_ALPHA_TOKEN", "QUARANTINED_AMBIGUOUS_SESSION_ALPHA", "QUARANTINED_RAW_ALPHA"}},
	} {
		task, _, err := rt.SubmitGoal(ctx, SubmitGoalInput{
			SessionID: tc.sid,
			Mode:      domain.TaskModeConversation,
			Title:     "deploy key check",
			Goal:      "Check deploy key notes",
		})
		if err != nil {
			t.Fatalf("submit %s task: %v", tc.sid, err)
		}
		if final := waitForTaskTerminal(t, st, task.ID, 5*time.Second); final.Status != domain.TaskCompleted {
			t.Fatalf("%s task failed: %s (%s)", tc.sid, final.Status, final.ErrorReason)
		}
		mu.Lock()
		prompt := lastBody
		mu.Unlock()
		if !strings.Contains(prompt, tc.want) {
			t.Fatalf("expected %s own memory %q in prompt:\n%s", tc.sid, tc.want, prompt)
		}
		for _, bad := range tc.forbid {
			if strings.Contains(prompt, bad) {
				t.Fatalf("session %q prompt leaked forbidden memory %q:\n%s", tc.sid, bad, prompt)
			}
		}
	}
}
