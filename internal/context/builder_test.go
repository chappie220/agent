package contextbuilder

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
)

func TestContextBuilderPersonaMemoryBoundsAndProgressiveSkills(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	// 1. Seed active persona.
	if _, err := st.CreatePersona(ctx, store.CreatePersonaInput{
		Name:          "OpsCopilot",
		Identity:      "Steady ARM64 operator",
		SpeakingStyle: "Concise Chinese bullets",
		Active:        true,
	}); err != nil {
		t.Fatalf("create persona: %v", err)
	}

	// 2. Seed 12 unrelated memories + session-owned memory + global memory + other-session memory.
	for i := 0; i < 12; i++ {
		if _, err := st.CreateMemory(ctx, store.CreateMemoryInput{
			Category: "fact",
			Scope:    store.CanonicalSessionMemoryScope("sess-ctx"),
			Content:  fmt.Sprintf("UNRELATED_FACT_%02d about gardening and recipes", i),
			Source:   "seed",
		}); err != nil {
			t.Fatalf("seed unrelated memory: %v", err)
		}
	}
	if _, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "rule",
		Scope:    store.CanonicalSessionMemoryScope("sess-ctx"),
		Key:      "rpi_deploy",
		Content:  "树莓派部署必须启用 SQLite WAL 备份与 OpenRC 监督",
		Source:   "ops",
	}); err != nil {
		t.Fatalf("seed matching session memory: %v", err)
	}
	if _, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "rule",
		Scope:    "global",
		Key:      "global_rpi_note",
		Content:  "GLOBAL_SHARED_RPI_DEPLOY_POLICY 树莓派部署全局共享策略",
		Source:   "ops",
	}); err != nil {
		t.Fatalf("seed matching global memory: %v", err)
	}
	if _, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "rule",
		Scope:    store.CanonicalSessionMemoryScope("other-secret-session"),
		Key:      "other_rpi_secret",
		Content:  "CROSS_SESSION_RPI_SECRET 树莓派部署跨会话机密",
		Source:   "ops",
	}); err != nil {
		t.Fatalf("seed other-session memory: %v", err)
	}
	if _, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "rule",
		Scope:    "quarantine:legacy:session:sess-ctx",
		Key:      "quarantined_legacy_note",
		Content:  "QUARANTINED_LEGACY_RPI_SECRET 树莓派部署历史隔离记忆",
		Source:   "legacy",
	}); err != nil {
		t.Fatalf("seed quarantined legacy memory: %v", err)
	}

	// 3. Seed an enabled skill with a sentinel body and a disabled skill.
	if _, err := st.CreateSkill(ctx, store.CreateSkillInput{
		Name:         "deploy-audit",
		Description:  "Check ARM64 deployment scripts and health endpoint",
		BodyMarkdown: "SENTINEL_SKILL_BODY_DO_NOT_PRELOAD",
	}); err != nil {
		t.Fatalf("create enabled skill: %v", err)
	}
	disabled := false
	if _, err := st.CreateSkill(ctx, store.CreateSkillInput{
		Name:         "disabled-skill",
		Description:  "Should never be listed",
		Enabled:      &disabled,
		BodyMarkdown: "DISABLED_BODY",
	}); err != nil {
		t.Fatalf("create disabled skill: %v", err)
	}

	task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "sess-ctx",
		Title:     "树莓派部署检查",
		Goal:      "整理树莓派部署检查清单",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	b := New(st, "new-agent")
	msgs, err := b.Build(ctx, task)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("build context: len=%d err=%v", len(msgs), err)
	}
	sys := msgs[0].Content

	// Persona present with explicit non-privilege framing.
	if !strings.Contains(sys, "OpsCopilot") || !strings.Contains(sys, "Does Not Grant Tool Permissions") {
		t.Fatalf("expected persona framing with non-privilege rule in system prompt:\n%s", sys)
	}

	// Matching Chinese session memory injected; unrelated, global (when disabled), and other-session rows NOT injected.
	if !strings.Contains(sys, "树莓派部署必须启用") {
		t.Fatalf("expected relevant Chinese session memory in system prompt:\n%s", sys)
	}
	if strings.Contains(sys, "UNRELATED_FACT_00") {
		t.Fatalf("unrelated memories should not be dumped into system prompt:\n%s", sys)
	}
	if strings.Contains(sys, "GLOBAL_SHARED_RPI_DEPLOY_POLICY") {
		t.Fatalf("global memory must NOT leak into prompt when AllowSharedGlobalMemory is false:\n%s", sys)
	}
	if strings.Contains(sys, "CROSS_SESSION_RPI_SECRET") {
		t.Fatalf("cross-session memory must NEVER leak into system prompt:\n%s", sys)
	}
	if strings.Contains(sys, "QUARANTINED_LEGACY_RPI_SECRET") {
		t.Fatalf("quarantined legacy memory must NEVER leak into system prompt:\n%s", sys)
	}

	// Enabling shared global memory allows global scope while STILL blocking other-session and quarantined memories.
	b.SetAllowSharedGlobalMemory(true)
	msgsShared, err := b.Build(ctx, task)
	if err != nil || len(msgsShared) == 0 {
		t.Fatalf("build shared context: len=%d err=%v", len(msgsShared), err)
	}
	if !strings.Contains(msgsShared[0].Content, "GLOBAL_SHARED_RPI_DEPLOY_POLICY") {
		t.Fatalf("expected global memory when AllowSharedGlobalMemory=true:\n%s", msgsShared[0].Content)
	}
	if strings.Contains(msgsShared[0].Content, "CROSS_SESSION_RPI_SECRET") || strings.Contains(msgsShared[0].Content, "QUARANTINED_LEGACY_RPI_SECRET") {
		t.Fatalf("cross-session or quarantined legacy memory must NEVER leak even when AllowSharedGlobalMemory=true:\n%s", msgsShared[0].Content)
	}

	// Progressive skills: metadata included, body strictly NOT preloaded, disabled excluded.
	if !strings.Contains(sys, "deploy-audit") || !strings.Contains(sys, "Check ARM64 deployment scripts") {
		t.Fatalf("expected enabled skill metadata in system prompt:\n%s", sys)
	}
	if strings.Contains(sys, "SENTINEL_SKILL_BODY_DO_NOT_PRELOAD") {
		t.Fatalf("skill body must NOT be preloaded into system prompt:\n%s", sys)
	}
	if strings.Contains(sys, "disabled-skill") {
		t.Fatalf("disabled skill must NOT appear in system prompt:\n%s", sys)
	}
}

func TestContextBuilderEnumeratesCriteriaAndEvidenceInstructions(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	execTask, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID:          "ctx-ev",
		Mode:               domain.TaskModeExecution,
		Goal:               "Produce report and metrics",
		AcceptanceCriteria: "- report.md exists\n2. metrics.json exists",
	})
	if err != nil {
		t.Fatalf("create execTask: %v", err)
	}

	b := New(st, "new-agent")
	msgs, err := b.Build(ctx, execTask)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("build exec context: len=%d err=%v", len(msgs), err)
	}
	sys := msgs[0].Content
	for _, want := range []string{
		"mode execution",
		"1. [UNSATISFIED] report.md exists",
		"2. [UNSATISFIED] metrics.json exists",
		"verify_file",
		"criterion",
	} {
		if !strings.Contains(sys, want) {
			t.Fatalf("expected %q in execution system prompt:\n%s", want, sys)
		}
	}

	art, err := st.SaveArtifactBytes(ctx, execTask.ID, "run_1", "report.md", "verification", "text/plain", []byte("ok"), true)
	if err != nil {
		t.Fatalf("save artifact: %v", err)
	}
	if _, err := st.RecordCompletionEvidence(ctx, store.RecordCompletionEvidenceInput{
		TaskID:         execTask.ID,
		RunID:          "run_1",
		CriterionText:  "report.md exists",
		ArtifactID:     art.ID,
		ArtifactPath:   art.Path,
		ArtifactSHA256: art.SHA256,
	}); err != nil {
		t.Fatalf("record evidence: %v", err)
	}

	msgsAfter, err := b.Build(ctx, execTask)
	if err != nil || len(msgsAfter) == 0 {
		t.Fatalf("rebuild context: len=%d err=%v", len(msgsAfter), err)
	}
	sysAfter := msgsAfter[0].Content
	if !strings.Contains(sysAfter, "1. [EVIDENCE_RECORDED] report.md exists") ||
		!strings.Contains(sysAfter, "2. [UNSATISFIED] metrics.json exists") ||
		!strings.Contains(sysAfter, "## Completion Evidence Ledger") {
		t.Fatalf("expected updated evidence status in system prompt:\n%s", sysAfter)
	}

	convTask, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "ctx-ev",
		Mode:      domain.TaskModeConversation,
		Goal:      "Explain WAL mode",
	})
	if err != nil {
		t.Fatalf("create convTask: %v", err)
	}
	convMsgs, err := b.Build(ctx, convTask)
	if err != nil || len(convMsgs) == 0 || !strings.Contains(convMsgs[0].Content, "mode conversation") {
		t.Fatalf("expected conversation mode in prompt, got err=%v", err)
	}
}

func TestContextBuilderConversationSessionHistoryAndToolPairBoundaries(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	conv1, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "telegram:42",
		Mode:      domain.TaskModeConversation,
		Goal:      "Remember project Orion",
	})
	if err != nil {
		t.Fatalf("create conv1: %v", err)
	}
	execTask, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "telegram:42",
		Mode:      domain.TaskModeExecution,
		Goal:      "EXEC_ONLY_TASK_GOAL",
	})
	if err != nil {
		t.Fatalf("create execTask: %v", err)
	}
	otherSess, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "telegram:99",
		Mode:      domain.TaskModeConversation,
		Goal:      "OTHER_SESSION_SECRET",
	})
	if err != nil {
		t.Fatalf("create otherSess: %v", err)
	}
	conv2, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "telegram:42",
		Mode:      domain.TaskModeConversation,
		Goal:      "What project did I mention?",
	})
	if err != nil {
		t.Fatalf("create conv2: %v", err)
	}

	baseTime := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	seq := 0
	appendAt := func(sessID, taskID, role, content, toolCallsJSON, toolCallID, toolName string) {
		t.Helper()
		m, aerr := st.AppendMessage(ctx, sessID, taskID, role, content, toolCallsJSON, toolCallID, toolName)
		if aerr != nil {
			t.Fatalf("append message: %v", aerr)
		}
		ts := baseTime.Add(time.Duration(seq) * time.Second).UTC().Format(time.RFC3339Nano)
		seq++
		if _, uerr := st.DB().ExecContext(ctx, `UPDATE messages SET created_at = ? WHERE id = ?`, ts, m.ID); uerr != nil {
			t.Fatalf("update message timestamp: %v", uerr)
		}
	}

	appendAt("telegram:42", conv1.ID, "user", "Remember project Orion", "", "", "")
	appendAt("telegram:42", conv1.ID, "assistant", "", `[{"id":"call_mem_1","name":"memory_save","arguments":"{\"content\":\"Orion\"}"}]`, "", "")
	appendAt("telegram:42", conv1.ID, "tool", `{"ok":true}`, "", "call_mem_1", "memory_save")
	appendAt("telegram:42", conv1.ID, "assistant", "Noted project Orion.", "", "", "")
	appendAt("telegram:42", execTask.ID, "user", "EXEC_ONLY_TASK_GOAL", "", "", "")
	appendAt("telegram:42", execTask.ID, "assistant", "EXEC_ONLY_ASSISTANT_OUTPUT", "", "", "")
	appendAt("telegram:99", otherSess.ID, "user", "OTHER_SESSION_SECRET", "", "", "")
	appendAt("telegram:42", conv2.ID, "user", "What project did I mention?", "", "", "")

	b := New(st, "new-agent")

	// 1. Conversation task includes previous same-session conversation turns and excludes execution + other sessions.
	msgs, err := b.Build(ctx, conv2)
	if err != nil {
		t.Fatalf("build conv2 context: %v", err)
	}
	var joined strings.Builder
	for _, m := range msgs[1:] {
		joined.WriteString(m.Role + ":" + m.Content + "\n")
	}
	history := joined.String()
	for _, want := range []string{"Remember project Orion", "Noted project Orion.", "What project did I mention?"} {
		if !strings.Contains(history, want) {
			t.Fatalf("expected %q in conversation history:\n%s", want, history)
		}
	}
	for _, forbid := range []string{"EXEC_ONLY_TASK_GOAL", "EXEC_ONLY_ASSISTANT_OUTPUT", "OTHER_SESSION_SECRET"} {
		if strings.Contains(history, forbid) {
			t.Fatalf("conversation context leaked excluded message %q:\n%s", forbid, history)
		}
	}

	// 2. Execution task remains strictly task-isolated (does not pull conversation turns from the same session).
	execMsgs, err := b.Build(ctx, execTask)
	if err != nil {
		t.Fatalf("build execTask context: %v", err)
	}
	for _, m := range execMsgs[1:] {
		if strings.Contains(m.Content, "Remember project Orion") || strings.Contains(m.Content, "What project did I mention?") {
			t.Fatalf("execution task leaked conversation history: %+v", m)
		}
	}

	// 3. Tight fetch window cutoff splitting assistant(tool_calls)/tool keeps the pair complete.
	b.maxMessages = 3 // newest 3 would be [tool, assistant("Noted project Orion."), user("What project...")]
	splitMsgs, err := b.Build(ctx, conv2)
	if err != nil {
		t.Fatalf("build split-window context: %v", err)
	}
	sawTool := false
	for i := 1; i < len(splitMsgs); i++ {
		if splitMsgs[i].Role == "tool" {
			sawTool = true
			if i == 1 || splitMsgs[i-1].Role != "assistant" || len(splitMsgs[i-1].ToolCalls) == 0 {
				t.Fatalf("orphaned tool message at index %d: %+v", i, splitMsgs[1:])
			}
		}
	}
	if !sawTool {
		t.Fatalf("expected preserved tool-call/result pair in split-window context, got %+v", splitMsgs[1:])
	}
}

func TestContextBuilderNeverInjectsContradictorySameKeyActivePreferences(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	scope := store.CanonicalSessionMemoryScope("pref-dedup")
	// Seed two active preferences with the exact same (scope, category, key) and contradictory values
	// (e.g. from legacy import or non-replacing writes).
	if _, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category:           "preference",
		Scope:              scope,
		Key:                "response_language",
		Content:            "OLD_PREF_ENGLISH: always respond in English for deployment summary",
		Source:             "legacy_v1",
		ReplaceExistingKey: false,
	}); err != nil {
		t.Fatalf("seed old pref: %v", err)
	}
	// Insert a second active row at higher version directly to simulate contradictory active rows.
	now := time.Now().UTC().Add(time.Second).Format("2006-01-02T15:04:05.000000000Z")
	if _, err := st.DB().ExecContext(ctx, `
		INSERT INTO memories(id, category, scope, key_name, content, source, version, superseded_by, deleted, created_at, updated_at)
		VALUES ('mem_new_pref_v2', 'preference', ?, 'response_language', 'NEW_PREF_CHINESE: always respond in Chinese for deployment summary', 'user_update', 2, '', 0, ?, ?)`,
		scope, now, now,
	); err != nil {
		t.Fatalf("insert newer contradictory pref: %v", err)
	}

	task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "pref-dedup",
		Title:     "deployment summary",
		Goal:      "Write a deployment summary",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	b := New(st, "new-agent")
	msgs, err := b.Build(ctx, task)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("build context: len=%d err=%v", len(msgs), err)
	}
	sys := msgs[0].Content
	if !strings.Contains(sys, "NEW_PREF_CHINESE") {
		t.Fatalf("expected newest same-key active preference in system prompt:\n%s", sys)
	}
	if strings.Contains(sys, "OLD_PREF_ENGLISH") {
		t.Fatalf("contradictory older same-key active preference MUST NOT be injected alongside newer version:\n%s", sys)
	}
}
