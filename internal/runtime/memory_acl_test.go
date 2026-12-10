package runtime

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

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
	if savedA.Memory.Scope != "session:sess-a" {
		t.Fatalf("expected default scope session:sess-a, got %q", savedA.Memory.Scope)
	}

	// 2. Session A cannot write into session:sess-b or global.
	if _, _, err := tr.Run(ctx, tcA, "mem-save-cross", "memory_save", `{"scope":"session:sess-b","content":"CROSS_WRITE"}`); err == nil {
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
	if _, _, err := tr.Run(ctx, tcB, "mem-search-b-cross", "memory_search", `{"query":"SECRET","scope":"session:sess-a"}`); err == nil {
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
	if _, _, err := trShared.Run(ctx, tcB, "mem-search-shared-cross", "memory_search", `{"query":"SECRET","scope":"session:sess-a"}`); err == nil {
		t.Fatalf("cross-session scope must stay denied even with global shared policy enabled")
	}
}
