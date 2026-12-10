package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/local/new-agent/internal/store"
)

func TestWorkspaceSymlinkConfinement(t *testing.T) {
	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	outsideDir := filepath.Join(dir, "outside")
	if err := os.MkdirAll(outsideDir, 0o750); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	outsideSecretPath := filepath.Join(outsideDir, "secret.txt")
	const outsideSecret = "OUTSIDE_SECRET_TOKEN_98765"
	if err := os.WriteFile(outsideSecretPath, []byte(outsideSecret), 0o640); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	tr, err := NewRunner(st, wsDir, 2)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}

	ctx := context.Background()
	task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "ws-sec",
		Goal:      "Test workspace symlink confinement",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	run, _, err := st.StartRun(ctx, task.ID, task.Revision)
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	tc := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}

	// Create symlinks inside workspace pointing outside (both absolute and relative targets).
	if err := os.Symlink(outsideSecretPath, filepath.Join(wsDir, "escape_abs.txt")); err != nil {
		t.Fatalf("symlink escape_abs: %v", err)
	}
	relOutside, err := filepath.Rel(wsDir, outsideSecretPath)
	if err != nil {
		t.Fatalf("rel outside: %v", err)
	}
	if err := os.Symlink(relOutside, filepath.Join(wsDir, "escape_rel.txt")); err != nil {
		t.Fatalf("symlink escape_rel: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(wsDir, "escape_dir")); err != nil {
		t.Fatalf("symlink escape_dir: %v", err)
	}
	relOutsideDir, err := filepath.Rel(wsDir, outsideDir)
	if err != nil {
		t.Fatalf("rel outside dir: %v", err)
	}
	if err := os.Symlink(relOutsideDir, filepath.Join(wsDir, "escape_rel_dir")); err != nil {
		t.Fatalf("symlink escape_rel_dir: %v", err)
	}

	// 1. Outside file symlinks must be rejected by file_read, file_write, and verify_file.
	for _, name := range []string{"escape_abs.txt", "escape_rel.txt"} {
		if _, _, err := tr.Run(ctx, tc, "act-read-"+name, "file_read", `{"path":"`+name+`"}`); err == nil {
			t.Fatalf("expected file_read(%q) to reject outside symlink", name)
		}
		if _, _, err := tr.Run(ctx, tc, "act-write-"+name, "file_write", `{"path":"`+name+`","content":"overwritten"}`); err == nil {
			t.Fatalf("expected file_write(%q) to reject outside symlink", name)
		}
		if _, _, err := tr.Run(ctx, tc, "act-verify-"+name, "verify_file", `{"path":"`+name+`","contains":"OUTSIDE"}`); err == nil {
			t.Fatalf("expected verify_file(%q) to reject outside symlink", name)
		}
	}
	gotSecret, err := os.ReadFile(outsideSecretPath)
	if err != nil || string(gotSecret) != outsideSecret {
		t.Fatalf("outside secret file was modified: content=%q err=%v", string(gotSecret), err)
	}

	// 2. Outside symlink parent directory for a new (non-existent) file must be rejected by file_write.
	for _, target := range []string{
		"escape_dir/new_file.txt",
		"escape_dir/nested/new_file.txt",
		"escape_rel_dir/new_rel.txt",
		"escape_rel_dir/nested/new_rel.txt",
	} {
		if _, _, err := tr.Run(ctx, tc, "act-write-"+target, "file_write", `{"path":"`+target+`","content":"escaped"}`); err == nil {
			t.Fatalf("expected file_write(%q) through outside symlink parent to fail", target)
		}
	}
	for _, probe := range []string{"new_file.txt", "new_rel.txt", "nested"} {
		if _, statErr := os.Stat(filepath.Join(outsideDir, probe)); !os.IsNotExist(statErr) {
			t.Fatalf("outside target %q should not have been created (err=%v)", probe, statErr)
		}
	}
	if _, _, err := tr.Run(ctx, tc, "act-read-parent-esc", "file_read", `{"path":"escape_dir/secret.txt"}`); err == nil {
		t.Fatalf("expected file_read through outside symlink parent to fail")
	}
	if _, _, err := tr.Run(ctx, tc, "act-verify-parent-esc", "verify_file", `{"path":"escape_rel_dir/secret.txt"}`); err == nil {
		t.Fatalf("expected verify_file through outside symlink parent to fail")
	}
	if arts, err := st.ListArtifacts(ctx, task.ID); err != nil || len(arts) != 0 {
		t.Fatalf("expected 0 artifacts from rejected escape attempts, got %+v err=%v", arts, err)
	}

	// 3. Safe relative in-workspace symlinks and ordinary nested paths remain supported.
	if _, _, err := tr.Run(ctx, tc, "act-write-real", "file_write", `{"path":"notes/real.txt","content":"IN_WORKSPACE_MARKER\n"}`); err != nil {
		t.Fatalf("file_write notes/real.txt failed: %v", err)
	}
	if err := os.Symlink(filepath.Join("notes", "real.txt"), filepath.Join(wsDir, "safe_link.txt")); err != nil {
		t.Fatalf("symlink safe_link: %v", err)
	}
	if err := os.Symlink("notes", filepath.Join(wsDir, "notes_link")); err != nil {
		t.Fatalf("symlink notes_link: %v", err)
	}

	_, readRes, err := tr.Run(ctx, tc, "act-read-safe-link", "file_read", `{"path":"safe_link.txt"}`)
	if err != nil || !strings.Contains(readRes.Output, "IN_WORKSPACE_MARKER") {
		t.Fatalf("expected safe in-workspace symlink read to succeed, got res=%+v err=%v", readRes, err)
	}
	_, verifyRes, err := tr.Run(ctx, tc, "act-verify-safe-link", "verify_file", `{"path":"safe_link.txt","contains":"IN_WORKSPACE_MARKER"}`)
	if err != nil || !verifyRes.Verified || len(verifyRes.ArtifactIDs) != 1 {
		t.Fatalf("expected safe in-workspace symlink verify_file to succeed, got res=%+v err=%v", verifyRes, err)
	}
	verArt, err := st.GetArtifact(ctx, verifyRes.ArtifactIDs[0])
	if err != nil {
		t.Fatalf("get verified artifact: %v", err)
	}
	relArt, err := filepath.Rel(wsDir, verArt.Path)
	if err != nil || relArt == ".." || strings.HasPrefix(relArt, ".."+string(filepath.Separator)) {
		t.Fatalf("expected verified artifact path inside workspace, got %q", verArt.Path)
	}

	if _, _, err := tr.Run(ctx, tc, "act-write-via-safe-dir", "file_write", `{"path":"notes_link/child.txt","content":"created-via-safe-dir\n"}`); err != nil {
		t.Fatalf("expected file_write through safe in-workspace dir symlink to succeed, got %v", err)
	}
	gotChild, err := os.ReadFile(filepath.Join(wsDir, "notes", "child.txt"))
	if err != nil || string(gotChild) != "created-via-safe-dir\n" {
		t.Fatalf("unexpected notes/child.txt content=%q err=%v", string(gotChild), err)
	}

	// 4. file_search must not read outside symlink targets or leak their content, while finding in-workspace files.
	_, searchSecret, err := tr.Run(ctx, tc, "act-search-secret", "file_search", `{"query":"`+outsideSecret+`"}`)
	if err != nil {
		t.Fatalf("file_search secret query failed: %v", err)
	}
	if searchSecret.Output != "no matches found" || strings.Contains(searchSecret.Output, "escape_") {
		t.Fatalf("file_search leaked outside symlink target: %q", searchSecret.Output)
	}
	_, searchEscName, err := tr.Run(ctx, tc, "act-search-esc-name", "file_search", `{"query":"escape_"}`)
	if err != nil {
		t.Fatalf("file_search escape name query failed: %v", err)
	}
	if searchEscName.Output != "no matches found" {
		t.Fatalf("expected escaping symlinks omitted from file_search, got %q", searchEscName.Output)
	}
	_, searchInWS, err := tr.Run(ctx, tc, "act-search-in-ws", "file_search", `{"query":"IN_WORKSPACE_MARKER"}`)
	if err != nil {
		t.Fatalf("file_search in-ws query failed: %v", err)
	}
	if !strings.Contains(searchInWS.Output, "notes/real.txt (content match)") && !strings.Contains(searchInWS.Output, filepath.Join("notes", "real.txt")+" (content match)") {
		t.Fatalf("expected in-workspace content match, got %q", searchInWS.Output)
	}
}
