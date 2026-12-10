package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPersonaCRUDActiveUniquenessValidationAndImportExport(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	// Length validation: empty name and oversized field rejected with ErrInvalidInput.
	if _, err := st.CreatePersona(ctx, CreatePersonaInput{Name: "   "}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty persona name, got %v", err)
	}
	if _, err := st.CreatePersona(ctx, CreatePersonaInput{
		Name:     "TooLong",
		Identity: strings.Repeat("a", maxPersonaFieldRunes+1),
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for oversized identity, got %v", err)
	}

	p1, err := st.CreatePersona(ctx, CreatePersonaInput{
		Name:            "Engineer",
		Identity:        "Pragmatic systems helper",
		Background:      "Linux and embedded Go",
		SpeakingStyle:   "Concise and factual",
		Relationship:    "Peer",
		CurrentScene:    "Workspace",
		Preferences:     "Prefer Chinese summaries",
		ExampleDialogue: "User: 状态如何？\nAssistant: 一切正常。",
		Active:          true,
	})
	if err != nil || !p1.Active {
		t.Fatalf("create p1: %+v err=%v", p1, err)
	}

	// Creating a second active persona must atomically clear active on the first.
	p2, err := st.CreatePersona(ctx, CreatePersonaInput{
		Name:          "Researcher",
		SpeakingStyle: "Detailed",
		Active:        true,
	})
	if err != nil || !p2.Active {
		t.Fatalf("create p2: %+v err=%v", p2, err)
	}

	got1, err := st.GetPersona(ctx, p1.ID)
	if err != nil || got1.Active {
		t.Fatalf("expected p1 to be deactivated, got %+v err=%v", got1, err)
	}
	active, ok, err := st.GetActivePersona(ctx)
	if err != nil || !ok || active.ID != p2.ID {
		t.Fatalf("expected p2 active, got ok=%v active=%+v err=%v", ok, active, err)
	}

	// Activate p1 again and verify uniqueness.
	if _, err := st.ActivatePersona(ctx, p1.ID); err != nil {
		t.Fatalf("activate p1: %v", err)
	}
	active, ok, err = st.GetActivePersona(ctx)
	if err != nil || !ok || active.ID != p1.ID {
		t.Fatalf("expected p1 active after switch, got ok=%v active=%+v err=%v", ok, active, err)
	}

	// Export JSON, delete p2, re-import JSON, and verify restoration.
	exported, err := st.ExportPersonasJSON(ctx)
	if err != nil {
		t.Fatalf("export personas: %v", err)
	}
	if err := st.DeletePersona(ctx, p2.ID); err != nil {
		t.Fatalf("delete p2: %v", err)
	}
	if _, err := st.ImportPersonasJSON(ctx, exported); err != nil {
		t.Fatalf("import personas: %v", err)
	}
	list, err := st.ListPersonas(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("expected 2 personas after re-import, got %d err=%v", len(list), err)
	}

	// Reject import payload declaring more than one active persona.
	badImport, _ := json.Marshal([]map[string]any{
		{"id": "p_a", "name": "A", "active": true},
		{"id": "p_b", "name": "B", "active": true},
	})
	if _, err := st.ImportPersonasJSON(ctx, badImport); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for multiple active personas in import, got %v", err)
	}
}

func TestMemoryCRUDChineseSearchCorrectionDeletionAndBounds(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	m1, err := st.CreateMemory(ctx, CreateMemoryInput{
		Category: "preference",
		Scope:    "global",
		Key:      "coffee_pref",
		Content:  "用户早晨喜欢无糖美式咖啡，不加牛奶",
		Source:   "user",
	})
	if err != nil || m1.Version != 1 {
		t.Fatalf("create m1: %+v err=%v", m1, err)
	}
	m2, err := st.CreateMemory(ctx, CreateMemoryInput{
		Category: "fact",
		Scope:    "session:s1",
		Key:      "deploy_host",
		Content:  "树莓派5生产节点运行 Alpine Linux 与 OpenRC 服务",
		Source:   "ops",
	})
	if err != nil {
		t.Fatalf("create m2: %v", err)
	}

	// Chinese substring search.
	res, err := st.SearchMemories(ctx, MemorySearchInput{Query: "树莓派5", Limit: 5})
	if err != nil || len(res) != 1 || res[0].ID != m2.ID {
		t.Fatalf("expected Chinese substring search to match m2, got %+v err=%v", res, err)
	}

	// Correction creates version 2 and hides superseded version 1 from search/list.
	m1v2, err := st.CorrectMemory(ctx, m1.ID, "用户早晨改为偏好燕麦拿铁", "user_correction")
	if err != nil || m1v2.Version != 2 || m1v2.Key != "coffee_pref" {
		t.Fatalf("correct m1: %+v err=%v", m1v2, err)
	}
	oldCheck, err := st.GetMemory(ctx, m1.ID)
	if err != nil || oldCheck.SupersededBy != m1v2.ID {
		t.Fatalf("expected old memory superseded_by=%s, got %+v err=%v", m1v2.ID, oldCheck, err)
	}
	oldSearch, err := st.SearchMemories(ctx, MemorySearchInput{Query: "美式咖啡", Limit: 5})
	if err != nil || len(oldSearch) != 0 {
		t.Fatalf("superseded memory must not appear in search, got %+v err=%v", oldSearch, err)
	}
	newSearch, err := st.SearchMemories(ctx, MemorySearchInput{Query: "燕麦拿铁", Limit: 5})
	if err != nil || len(newSearch) != 1 || newSearch[0].ID != m1v2.ID {
		t.Fatalf("expected corrected v2 memory in search, got %+v err=%v", newSearch, err)
	}

	// Deletion hides memory from search and default list.
	if err := st.DeleteMemory(ctx, m2.ID); err != nil {
		t.Fatalf("delete m2: %v", err)
	}
	delSearch, err := st.SearchMemories(ctx, MemorySearchInput{Query: "树莓派5", Limit: 5})
	if err != nil || len(delSearch) != 0 {
		t.Fatalf("deleted memory must not appear in search, got %+v err=%v", delSearch, err)
	}

	// Bounded search limit check.
	for i := 0; i < 15; i++ {
		if _, err := st.CreateMemory(ctx, CreateMemoryInput{
			Category: "fact",
			Scope:    "global",
			Content:  fmt.Sprintf("部署规范第 %d 条：记录检查项", i),
			Source:   "doc",
		}); err != nil {
			t.Fatalf("seed memory %d: %v", i, err)
		}
	}
	bounded, err := st.SearchMemories(ctx, MemorySearchInput{Query: "部署规范", Limit: 4})
	if err != nil || len(bounded) != 4 {
		t.Fatalf("expected strictly bounded 4 results, got %d err=%v", len(bounded), err)
	}
}

func TestSkillsProgressiveMetadataVersioningFailureRollbackAndDirSync(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	sk, err := st.CreateSkill(ctx, CreateSkillInput{
		Name:         "backup-check",
		Description:  "Verify SQLite WAL backup integrity",
		BodyMarkdown: "# v1\nRun integrity_check.",
	})
	if err != nil || sk.Version != 1 || !sk.Enabled {
		t.Fatalf("create skill: %+v err=%v", sk, err)
	}

	// Progressive summaries exclude body_markdown by schema/type.
	summaries, err := st.ListSkillSummaries(ctx, true)
	if err != nil || len(summaries) != 1 || summaries[0].Name != "backup-check" {
		t.Fatalf("list summaries: %+v err=%v", summaries, err)
	}

	// Updating body increments version and saves previous_body.
	v2Body := "# v2\nRun wal_checkpoint then integrity_check."
	sk2, err := st.UpdateSkill(ctx, "backup-check", UpdateSkillInput{BodyMarkdown: &v2Body})
	if err != nil || sk2.Version != 2 || sk2.PreviousBody != "# v1\nRun integrity_check." {
		t.Fatalf("update skill v2: %+v err=%v", sk2, err)
	}

	// Recording failures increments failure_count and auto-disables at threshold 2.
	if _, err := st.RecordSkillFailure(ctx, "backup-check", "bad flag", 2); err != nil {
		t.Fatalf("record failure 1: %v", err)
	}
	skFail, err := st.RecordSkillFailure(ctx, "backup-check", "timeout", 2)
	if err != nil || skFail.FailureCount != 2 || skFail.Enabled {
		t.Fatalf("expected auto-disable after 2 failures, got %+v err=%v", skFail, err)
	}

	// Rollback restores previous body and resets failure count.
	skRB, err := st.RollbackSkill(ctx, "backup-check")
	if err != nil || skRB.BodyMarkdown != "# v1\nRun integrity_check." || skRB.Version != 3 || skRB.FailureCount != 0 {
		t.Fatalf("rollback skill: %+v err=%v", skRB, err)
	}

	// SyncSkillsFromDir parses YAML frontmatter SKILL.md cleanly.
	skillsDir := filepath.Join(dir, "skills")
	if err := os.MkdirAll(filepath.Join(skillsDir, "alpine-ops"), 0o750); err != nil {
		t.Fatalf("mkdir skills dir: %v", err)
	}
	md := "---\nname: alpine-ops\ndescription: Alpine OpenRC service checklist\n---\n# Steps\n1. Check rc-status.\n"
	if err := os.WriteFile(filepath.Join(skillsDir, "alpine-ops", "SKILL.md"), []byte(md), 0o640); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	synced, err := st.SyncSkillsFromDir(ctx, skillsDir)
	if err != nil || len(synced) != 2 {
		t.Fatalf("sync skills dir: got %d err=%v", len(synced), err)
	}
	loaded, err := st.GetSkill(ctx, "alpine-ops")
	if err != nil || loaded.Description != "Alpine OpenRC service checklist" || !strings.Contains(loaded.BodyMarkdown, "Check rc-status.") {
		t.Fatalf("loaded synced skill unexpected: %+v err=%v", loaded, err)
	}
}
