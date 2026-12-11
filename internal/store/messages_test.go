package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestMessageHistoryUsesNewestStablePagesAndKeepsLatestTurn(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	const sessionID = "history-1000"
	if _, err := st.EnsureSession(ctx, sessionID, ""); err != nil {
		t.Fatalf("ensure session: %v", err)
	}

	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin fixture: %v", err)
	}
	const total = 1200
	createdAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("msg-%04d", i)
		role := "tool"
		content := fmt.Sprintf("historical-%04d", i)
		if i == total-2 {
			role, content = "user", "latest-user-turn"
		}
		if i == total-1 {
			role, content = "assistant", "latest-model-reply"
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO messages(id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at) VALUES (?, ?, '', ?, ?, '', '', '', ?)", id, sessionID, role, content, createdAt); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert message %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit fixture: %v", err)
	}

	latest, err := st.ListMessages(ctx, sessionID, 20)
	if err != nil {
		t.Fatalf("list newest messages: %v", err)
	}
	if len(latest) != 20 {
		t.Fatalf("latest page length=%d, want 20", len(latest))
	}
	if latest[len(latest)-2].Content != "latest-user-turn" || latest[len(latest)-1].Content != "latest-model-reply" {
		t.Fatalf("latest user/reply not visible in chronological order: tail=%+v", latest[len(latest)-2:])
	}
	for i := 1; i < len(latest); i++ {
		if latest[i-1].CreatedAt.After(latest[i].CreatedAt) || (latest[i-1].CreatedAt.Equal(latest[i].CreatedAt) && latest[i-1].ID >= latest[i].ID) {
			t.Fatalf("unstable ordering at %d: %s then %s", i, latest[i-1].ID, latest[i].ID)
		}
	}

	seen := make(map[string]bool, total)
	beforeAt, beforeID := "", ""
	pageCount := 0
	for {
		page, more, err := st.ListMessagesPage(ctx, sessionID, 113, beforeAt, beforeID)
		if err != nil {
			t.Fatalf("list page %d: %v", pageCount, err)
		}
		if len(page) == 0 {
			t.Fatalf("empty page before all messages were collected")
		}
		for _, msg := range page {
			if seen[msg.ID] {
				t.Fatalf("duplicate message across pages: %s", msg.ID)
			}
			seen[msg.ID] = true
		}
		if !more {
			break
		}
		beforeAt = page[0].CreatedAt.Format(time.RFC3339Nano)
		beforeID = page[0].ID
		pageCount++
		if pageCount > 20 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != total {
		t.Fatalf("paged %d unique messages, want %d", len(seen), total)
	}
	if !seen["msg-1198"] || !seen["msg-1199"] {
		t.Fatal("latest user/reply were lost during pagination")
	}
}
