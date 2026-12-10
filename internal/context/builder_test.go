package contextbuilder

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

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

	// 2. Seed 12 unrelated memories + 2 memories matching task goal ("树莓派部署").
	for i := 0; i < 12; i++ {
		if _, err := st.CreateMemory(ctx, store.CreateMemoryInput{
			Category: "fact",
			Scope:    "global",
			Content:  fmt.Sprintf("UNRELATED_FACT_%02d about gardening and recipes", i),
			Source:   "seed",
		}); err != nil {
			t.Fatalf("seed unrelated memory: %v", err)
		}
	}
	if _, err := st.CreateMemory(ctx, store.CreateMemoryInput{
		Category: "rule",
		Scope:    "global",
		Key:      "rpi_deploy",
		Content:  "树莓派部署必须启用 SQLite WAL 备份与 OpenRC 监督",
		Source:   "ops",
	}); err != nil {
		t.Fatalf("seed matching memory: %v", err)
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

	// Matching Chinese memory injected; unrelated database rows NOT dumped.
	if !strings.Contains(sys, "树莓派部署必须启用") {
		t.Fatalf("expected relevant Chinese memory in system prompt:\n%s", sys)
	}
	if strings.Contains(sys, "UNRELATED_FACT_00") {
		t.Fatalf("unrelated memories should not be dumped into system prompt:\n%s", sys)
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
