package store

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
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

func TestVariableWidthRFC3339NanoOrderingAndReconnectGapFill(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// 1. Mixed variable-width RFC3339Nano strings (where naive ASCII sorts '.5Z' BEFORE '00Z'
	// and '.123456001Z' BEFORE '.123456Z') must sort strictly by exact nanosecond timestamp.
	const tsSession = "ts-order"
	if _, err := st.EnsureSession(ctx, tsSession, ""); err != nil {
		t.Fatalf("ensure tsSession: %v", err)
	}
	samples := []struct {
		id  string
		raw string
	}{
		{"m0", "2026-12-10T12:00:00Z"},
		{"m1", "2026-12-10T12:00:00.05Z"},
		{"m2", "2026-12-10T12:00:00.1Z"},
		{"m3", "2026-12-10T12:00:00.123456Z"},
		{"m4", "2026-12-10T12:00:00.123456001Z"},
		{"m5", "2026-12-10T12:00:00.5Z"},
		{"m6", "2026-12-10T12:00:00.999999999Z"},
	}
	// Insert out of order via raw SQL to verify the normalization trigger + index ordering.
	for i := len(samples) - 1; i >= 0; i-- {
		s := samples[i]
		if _, err := st.db.ExecContext(ctx,
			`INSERT INTO messages(id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at)
			 VALUES (?, ?, '', 'user', ?, '', '', '', ?)`,
			s.id, tsSession, s.id, s.raw,
		); err != nil {
			t.Fatalf("insert %s: %v", s.id, err)
		}
	}

	got, err := st.ListMessages(ctx, tsSession, 20)
	if err != nil {
		t.Fatalf("list messages: %v", err)
	}
	if len(got) != len(samples) {
		t.Fatalf("got %d messages, want %d", len(got), len(samples))
	}
	for i, s := range samples {
		if got[i].ID != s.id {
			t.Fatalf("timestamp order mismatch at index %d: got %s (%s), want %s (%s)", i, got[i].ID, got[i].CreatedAt.Format(time.RFC3339Nano), s.id, s.raw)
		}
	}

	// Verify variable-width cursor passed to ListMessagesAfter works cleanly.
	afterM2, hasMore, err := st.ListMessagesAfter(ctx, tsSession, 10, "2026-12-10T12:00:00.1Z", "m2")
	if err != nil {
		t.Fatalf("ListMessagesAfter m2: %v", err)
	}
	if hasMore || len(afterM2) != 4 || afterM2[0].ID != "m3" || afterM2[3].ID != "m6" {
		t.Fatalf("unexpected forward page after m2: hasMore=%v len=%d got=%+v", hasMore, len(afterM2), afterM2)
	}

	// Verify timezone-offset RFC3339 legacy rows (e.g. +08:00) normalize cleanly via migration postHook.
	const tzSession = "tz-offset-norm"
	if _, err := st.EnsureSession(ctx, tzSession, ""); err != nil {
		t.Fatalf("ensure tzSession: %v", err)
	}
	// 20:00:00.2+08:00 == 12:00:00.200000000Z (MUST sort before 12:00:00.5Z!)
	if _, err := st.db.ExecContext(ctx,
		`INSERT INTO messages(id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at)
		 VALUES ('tz1', ?, '', 'user', 'offset-first', '', '', '', '2026-12-10T20:00:00.2+08:00'),
		        ('tz2', ?, '', 'assistant', 'utc-second', '', '', '', '2026-12-10T12:00:00.5Z')`,
		tzSession, tzSession,
	); err != nil {
		t.Fatalf("insert offset rows: %v", err)
	}
	txNorm, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin norm tx: %v", err)
	}
	if err := normalizeLegacyMessageTimestampsTx(txNorm); err != nil {
		_ = txNorm.Rollback()
		t.Fatalf("normalizeLegacyMessageTimestampsTx: %v", err)
	}
	if err := txNorm.Commit(); err != nil {
		t.Fatalf("commit norm tx: %v", err)
	}
	tzGot, err := st.ListMessages(ctx, tzSession, 10)
	if err != nil || len(tzGot) != 2 || tzGot[0].ID != "tz1" || tzGot[1].ID != "tz2" {
		t.Fatalf("expected offset timestamp tz1 before tz2 after normalization, got %+v err=%v", tzGot, err)
	}

	// 2. Reconnect gap regression: 200 messages loaded, 150 arrive during disconnect ->
	// forward cursor gap-fill yields all 350 with zero omissions and zero duplicates.
	const gapSession = "reconnect-gap-350"
	if _, err := st.EnsureSession(ctx, gapSession, ""); err != nil {
		t.Fatalf("ensure gapSession: %v", err)
	}
	base := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)
	insertBatch := func(start, count int) {
		tx, err := st.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin batch: %v", err)
		}
		for i := start; i < start+count; i++ {
			id := fmt.Sprintf("gap-%04d", i)
			ts := base.Add(time.Duration(i) * time.Millisecond).Format(time.RFC3339Nano)
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO messages(id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at)
				 VALUES (?, ?, '', 'assistant', ?, '', '', '', ?)`,
				id, gapSession, fmt.Sprintf("msg-%04d", i), ts,
			); err != nil {
				_ = tx.Rollback()
				t.Fatalf("insert %s: %v", id, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit batch: %v", err)
		}
	}

	insertBatch(0, 200)
	// Load initial 200 across two 100-message backward pages.
	pNewest, more1, err := st.ListMessagesPage(ctx, gapSession, 100, "", "")
	if err != nil || !more1 || len(pNewest) != 100 {
		t.Fatalf("initial page 1: len=%d more=%v err=%v", len(pNewest), more1, err)
	}
	pOlder, more2, err := st.ListMessagesPage(ctx, gapSession, 100, pNewest[0].CreatedAt.Format(time.RFC3339Nano), pNewest[0].ID)
	if err != nil || more2 || len(pOlder) != 100 {
		t.Fatalf("initial page 2: len=%d more=%v err=%v", len(pOlder), more2, err)
	}
	loaded := append(pOlder, pNewest...)
	if len(loaded) != 200 {
		t.Fatalf("expected 200 initially loaded messages, got %d", len(loaded))
	}

	// 150 new messages arrive while client is disconnected.
	insertBatch(200, 150)

	// Reconnect fills forward from the last loaded cursor in 100-message pages.
	anchor := loaded[len(loaded)-1]
	afterAt := anchor.CreatedAt.Format(time.RFC3339Nano)
	afterID := anchor.ID
	for {
		chunk, more, err := st.ListMessagesAfter(ctx, gapSession, 100, afterAt, afterID)
		if err != nil {
			t.Fatalf("gap fill after %s: %v", afterID, err)
		}
		loaded = append(loaded, chunk...)
		if !more || len(chunk) == 0 {
			break
		}
		last := chunk[len(chunk)-1]
		afterAt = last.CreatedAt.Format(time.RFC3339Nano)
		afterID = last.ID
	}
	if len(loaded) != 350 {
		t.Fatalf("expected 350 messages after reconnect gap fill, got %d", len(loaded))
	}
	for i, m := range loaded {
		wantID := fmt.Sprintf("gap-%04d", i)
		if m.ID != wantID {
			t.Fatalf("message mismatch at index %d: got %s, want %s", i, m.ID, wantID)
		}
	}
}

func TestTenThousandMessagePaginationBoundedMemory(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	const sessionID = "history-10000"
	const total = 10000
	if _, err := st.EnsureSession(ctx, sessionID, ""); err != nil {
		t.Fatalf("ensure session: %v", err)
	}

	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin 10k fixture: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO messages(id, session_id, task_id, role, content, tool_calls_json, tool_call_id, tool_name, created_at)
		VALUES (?, ?, '', 'assistant', ?, '', '', '', ?)`)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("prepare 10k insert: %v", err)
	}
	base := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("m10k-%05d", i)
		// Mix exact-second and fractional timestamps across 10,000 rows.
		ts := base.Add(time.Duration(i) * 10 * time.Millisecond).Format(canonicalTimeFormat)
		if _, err := stmt.ExecContext(ctx, id, sessionID, fmt.Sprintf("payload-%05d", i), ts); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit 10k fixture: %v", err)
	}

	runtime.GC()
	var memBefore runtime.MemStats
	runtime.ReadMemStats(&memBefore)

	const pageSize = 100
	beforeAt, beforeID := "", ""
	collected := 0
	pages := 0
	var prevPageOldestID string
	for {
		page, hasMore, err := st.ListMessagesPage(ctx, sessionID, pageSize, beforeAt, beforeID)
		if err != nil {
			t.Fatalf("10k page %d failed: %v", pages, err)
		}
		if len(page) == 0 || len(page) > pageSize {
			t.Fatalf("unexpected page %d size=%d", pages, len(page))
		}
		for i := 1; i < len(page); i++ {
			if page[i-1].CreatedAt.After(page[i].CreatedAt) || (page[i-1].CreatedAt.Equal(page[i].CreatedAt) && page[i-1].ID >= page[i].ID) {
				t.Fatalf("out-of-order page %d at %d: %s >= %s", pages, i, page[i-1].ID, page[i].ID)
			}
		}
		if prevPageOldestID != "" && page[len(page)-1].ID >= prevPageOldestID {
			t.Fatalf("page boundary overlap/inversion on page %d: newest=%s prevOldest=%s", pages, page[len(page)-1].ID, prevPageOldestID)
		}
		prevPageOldestID = page[0].ID
		collected += len(page)
		pages++
		if !hasMore {
			break
		}
		beforeAt = page[0].CreatedAt.Format(canonicalTimeFormat)
		beforeID = page[0].ID
		if pages > 150 {
			t.Fatal("10k pagination did not terminate")
		}
	}

	runtime.GC()
	var memAfter runtime.MemStats
	runtime.ReadMemStats(&memAfter)

	if collected != total || pages != total/pageSize {
		t.Fatalf("10k pagination mismatch: collected=%d pages=%d want=%d/%d", collected, pages, total, total/pageSize)
	}
	if prevPageOldestID != "m10k-00000" {
		t.Fatalf("expected oldest message m10k-00000, got %s", prevPageOldestID)
	}
	// Live heap delta after streaming all 10,000 messages page-by-page must stay bounded (< 32 MiB).
	if memAfter.HeapAlloc > memBefore.HeapAlloc+32*1024*1024 {
		t.Fatalf("unexpectedly high live heap retention after 10k pagination: before=%d after=%d", memBefore.HeapAlloc, memAfter.HeapAlloc)
	}
}
