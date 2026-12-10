package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/runtime"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

func TestAPIPersonasMemoriesSkillsLifecycle(t *testing.T) {
	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	artDir := filepath.Join(dir, "artifacts")
	skillsDir := filepath.Join(dir, "skills")
	if err := os.MkdirAll(filepath.Join(skillsDir, "dir-skill"), 0o750); err != nil {
		t.Fatalf("mkdir skills dir: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(skillsDir, "dir-skill", "SKILL.md"),
		[]byte("---\nname: dir-skill\ndescription: Synced from disk\n---\n# Disk Body\n"),
		0o640,
	); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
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
		AppName:                 "new-agent",
		DataDir:                 dir,
		WorkspaceDir:            wsDir,
		ArtifactsDir:            artDir,
		SkillsDir:               skillsDir,
		MaxAgentTurns:           1,
		MaxHeavyTools:           1,
		MaxMCPServers:           2,
		PairingCode:             "m3-pair-code",
		AuthSecret:              "m3-secret-key",
		AllowSharedGlobalMemory: true,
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

	// Unauthenticated persona endpoint must return 401.
	unauth, err := http.Get(ts.URL + "/api/personas")
	if err != nil {
		t.Fatalf("unauth personas: %v", err)
	}
	_ = unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /api/personas, got %d", unauth.StatusCode)
	}

	pairResp, err := http.Post(ts.URL+"/api/auth/pair", "application/json", bytes.NewBufferString(`{"pairing_code":"m3-pair-code"}`))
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

	// 1. Persona CRUD + active uniqueness + export/import.
	p1Resp := doReq(http.MethodPost, "/api/personas", `{"name":"Alpha","identity":"Helper","speaking_style":"Direct","active":true}`)
	var p1Out struct {
		Persona domain.AgentPersona `json:"persona"`
	}
	_ = json.NewDecoder(p1Resp.Body).Decode(&p1Out)
	_ = p1Resp.Body.Close()
	if p1Resp.StatusCode != http.StatusCreated || !p1Out.Persona.Active {
		t.Fatalf("create persona 1: status=%d body=%+v", p1Resp.StatusCode, p1Out)
	}

	p2Resp := doReq(http.MethodPost, "/api/personas", `{"name":"Beta","current_scene":"Lab","active":true}`)
	var p2Out struct {
		Persona domain.AgentPersona `json:"persona"`
	}
	_ = json.NewDecoder(p2Resp.Body).Decode(&p2Out)
	_ = p2Resp.Body.Close()
	if p2Resp.StatusCode != http.StatusCreated || !p2Out.Persona.Active {
		t.Fatalf("create persona 2: status=%d body=%+v", p2Resp.StatusCode, p2Out)
	}

	expResp := doReq(http.MethodGet, "/api/personas/export", "")
	var expBuf bytes.Buffer
	_, _ = expBuf.ReadFrom(expResp.Body)
	_ = expResp.Body.Close()
	if expResp.StatusCode != http.StatusOK || !strings.Contains(expBuf.String(), "Alpha") {
		t.Fatalf("export personas failed: status=%d body=%s", expResp.StatusCode, expBuf.String())
	}

	actResp := doReq(http.MethodPost, "/api/personas/"+p1Out.Persona.ID+"/activate", "")
	_ = actResp.Body.Close()
	if actResp.StatusCode != http.StatusOK {
		t.Fatalf("activate persona 1 failed: %d", actResp.StatusCode)
	}

	// 2. Memory create, Chinese substring search, correction, deletion.
	memCreate := doReq(http.MethodPost, "/api/memories", `{"category":"fact","scope":"global","key":"ci_note","content":"树莓派使用只读核查与远程CI构建","source":"user"}`)
	var memOut struct {
		Memory domain.Memory `json:"memory"`
	}
	_ = json.NewDecoder(memCreate.Body).Decode(&memOut)
	_ = memCreate.Body.Close()
	if memCreate.StatusCode != http.StatusCreated || memOut.Memory.ID == "" {
		t.Fatalf("create memory: status=%d body=%+v", memCreate.StatusCode, memOut)
	}

	searchResp := doReq(http.MethodGet, "/api/memories?q="+url.QueryEscape("远程CI")+"&limit=5", "")
	var memList struct {
		Memories []domain.Memory `json:"memories"`
	}
	_ = json.NewDecoder(searchResp.Body).Decode(&memList)
	_ = searchResp.Body.Close()
	if searchResp.StatusCode != http.StatusOK || len(memList.Memories) != 1 || memList.Memories[0].ID != memOut.Memory.ID {
		t.Fatalf("Chinese memory search unexpected: status=%d body=%+v", searchResp.StatusCode, memList)
	}

	corrResp := doReq(http.MethodPost, "/api/memories/"+memOut.Memory.ID+"/correct", `{"content":"树莓派仅走远程GitHub Actions验证","source":"user"}`)
	var corrOut struct {
		Memory domain.Memory `json:"memory"`
	}
	_ = json.NewDecoder(corrResp.Body).Decode(&corrOut)
	_ = corrResp.Body.Close()
	if corrResp.StatusCode != http.StatusOK || corrOut.Memory.Version != 2 {
		t.Fatalf("correct memory failed: status=%d body=%+v", corrResp.StatusCode, corrOut)
	}

	delMem := doReq(http.MethodDelete, "/api/memories/"+corrOut.Memory.ID, "")
	_ = delMem.Body.Close()
	if delMem.StatusCode != http.StatusOK {
		t.Fatalf("delete memory failed: %d", delMem.StatusCode)
	}

	afterDel := doReq(http.MethodGet, "/api/memories?q="+url.QueryEscape("GitHub"), "")
	memList.Memories = nil
	_ = json.NewDecoder(afterDel.Body).Decode(&memList)
	_ = afterDel.Body.Close()
	if len(memList.Memories) != 0 {
		t.Fatalf("expected 0 memories after deletion, got %+v", memList.Memories)
	}

	// 3. Skills progressive list (no body_markdown), on-demand GET, update, rollback.
	skCreate := doReq(http.MethodPost, "/api/skills", `{"name":"ops-check","description":"Check service health","body_markdown":"BODY_V1_SECRET"}`)
	_ = skCreate.Body.Close()
	if skCreate.StatusCode != http.StatusCreated {
		t.Fatalf("create skill failed: %d", skCreate.StatusCode)
	}

	skListResp := doReq(http.MethodGet, "/api/skills", "")
	var skListBuf bytes.Buffer
	_, _ = skListBuf.ReadFrom(skListResp.Body)
	_ = skListResp.Body.Close()
	if skListResp.StatusCode != http.StatusOK || strings.Contains(skListBuf.String(), "BODY_V1_SECRET") {
		t.Fatalf("skills list must not leak body_markdown: status=%d body=%s", skListResp.StatusCode, skListBuf.String())
	}
	if !strings.Contains(skListBuf.String(), "dir-skill") || !strings.Contains(skListBuf.String(), "ops-check") {
		t.Fatalf("expected dir-skill and ops-check in skills list: %s", skListBuf.String())
	}

	skPatch := doReq(http.MethodPatch, "/api/skills/ops-check", `{"body_markdown":"BODY_V2"}`)
	_ = skPatch.Body.Close()
	if skPatch.StatusCode != http.StatusOK {
		t.Fatalf("patch skill failed: %d", skPatch.StatusCode)
	}

	skRB := doReq(http.MethodPost, "/api/skills/ops-check/rollback", "")
	var rbOut struct {
		Skill domain.Skill `json:"skill"`
	}
	_ = json.NewDecoder(skRB.Body).Decode(&rbOut)
	_ = skRB.Body.Close()
	if skRB.StatusCode != http.StatusOK || rbOut.Skill.BodyMarkdown != "BODY_V1_SECRET" {
		t.Fatalf("rollback skill unexpected: status=%d body=%+v", skRB.StatusCode, rbOut)
	}

	// 4. Snapshot exposes active_persona, personas, memories, skills.
	snapResp := doReq(http.MethodGet, "/api/snapshot?session_id=default", "")
	var snap struct {
		ActivePersona *domain.AgentPersona  `json:"active_persona"`
		Personas      []domain.AgentPersona `json:"personas"`
		Skills        []domain.SkillSummary `json:"skills"`
	}
	_ = json.NewDecoder(snapResp.Body).Decode(&snap)
	_ = snapResp.Body.Close()
	if snapResp.StatusCode != http.StatusOK || snap.ActivePersona == nil || snap.ActivePersona.ID != p1Out.Persona.ID || len(snap.Skills) < 2 {
		t.Fatalf("snapshot missing M3 state: status=%d snap=%+v", snapResp.StatusCode, snap)
	}
}
