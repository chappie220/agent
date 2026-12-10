package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func seedDatabaseThroughVersion(t *testing.T, dbPath string, maxVersion int) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TEXT NOT NULL
		);
	`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, m := range migrations {
		if m.version > maxVersion {
			continue
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatalf("begin v%d: %v", m.version, err)
		}
		if _, err := tx.Exec(m.sql); err != nil {
			_ = tx.Rollback()
			t.Fatalf("exec v%d: %v", m.version, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, datetime('now'))`, m.version, m.name); err != nil {
			_ = tx.Rollback()
			t.Fatalf("record v%d: %v", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit v%d: %v", m.version, err)
		}
	}
	return db
}

func TestMigrationV6ToV7AndV8LegacyProviderCredentialIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("v6_to_v7_migrates_legacy_key_before_scrubbing_and_is_idempotent", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "legacy-v6.db")
		rawDB := seedDatabaseThroughVersion(t, dbPath, 6)

		legacyPayload := `{"name":"openai-compatible","base_url":"https://proxy-a.example/v1/","model":"m-a","api_key":"sk-legacy-origin-a","has_key":true}`
		if _, err := rawDB.Exec(`INSERT INTO settings(key, value_json, updated_at) VALUES ('provider.config', ?, datetime('now'))`, legacyPayload); err != nil {
			t.Fatalf("insert legacy provider.config: %v", err)
		}
		_ = rawDB.Close()

		// Opening Store runs v7 (and v8) migrations transactionally.
		st, err := Open(dbPath, filepath.Join(dir, "artifacts"))
		if err != nil {
			t.Fatalf("store.Open v6->v8: %v", err)
		}
		defer st.Close()

		// 1. Origin-bound credential must exist for proxy-a.example:443.
		gotKey, ok, err := st.GetProviderOriginCredential(ctx, "openai-compatible", "https://proxy-a.example:443")
		if err != nil || !ok || gotKey != "sk-legacy-origin-a" {
			t.Fatalf("expected migrated origin-bound key for proxy-a, got key=%q ok=%v err=%v", gotKey, ok, err)
		}

		// 2. Different origin must NOT have the migrated key.
		if otherKey, otherOK, err := st.GetProviderOriginCredential(ctx, "openai-compatible", "https://proxy-b.example:443"); err != nil || otherOK || otherKey != "" {
			t.Fatalf("migrated key must never appear for another origin: key=%q ok=%v err=%v", otherKey, otherOK, err)
		}

		// 3. Legacy settings["provider.config"] must have api_key removed while preserving non-secret fields.
		var rawSetting string
		if err := st.DB().QueryRow(`SELECT value_json FROM settings WHERE key = 'provider.config'`).Scan(&rawSetting); err != nil {
			t.Fatalf("query provider.config: %v", err)
		}
		if strings.Contains(rawSetting, "sk-legacy-origin-a") {
			t.Fatalf("legacy api_key was not scrubbed from settings: %s", rawSetting)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(rawSetting), &parsed); err != nil {
			t.Fatalf("unmarshal scrubbed provider.config: %v", err)
		}
		if parsed["base_url"] != "https://proxy-a.example/v1/" || parsed["model"] != "m-a" {
			t.Fatalf("expected non-secret fields preserved, got %+v", parsed)
		}

		// 4. Re-running migration hook is strictly idempotent.
		tx, err := st.DB().Begin()
		if err != nil {
			t.Fatalf("begin idempotency tx: %v", err)
		}
		if err := migrateLegacyProviderCredentialsTx(tx); err != nil {
			_ = tx.Rollback()
			t.Fatalf("idempotent re-run failed: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit idempotency tx: %v", err)
		}
	})

	t.Run("v7_to_v8_conflict_with_different_preexisting_origin_key_rolls_back_and_preserves_both", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "existing-v7-conflict.db")
		// Simulate a DB at v7 that already has a DIFFERENT origin-bound key AND a legacy api_key
		// in settings["provider.config"] for the same (provider_name, origin).
		rawDB := seedDatabaseThroughVersion(t, dbPath, 7)

		if _, err := rawDB.Exec(`
			INSERT INTO provider_credentials(provider_name, origin, api_key, updated_at)
			VALUES ('openai-compatible', 'https://proxy-a.example:443', 'sk-newer-origin-key', datetime('now'))`); err != nil {
			t.Fatalf("seed newer origin key: %v", err)
		}
		staleLegacy := `{"name":"openai-compatible","base_url":"https://proxy-a.example/v1","model":"m-a","api_key":"sk-different-legacy-key"}`
		if _, err := rawDB.Exec(`INSERT INTO settings(key, value_json, updated_at) VALUES ('provider.config', ?, datetime('now'))`, staleLegacy); err != nil {
			t.Fatalf("seed conflicting legacy setting: %v", err)
		}
		_ = rawDB.Close()

		// Opening Store MUST fail closed and roll back rather than overwriting OR silently deleting either key.
		if st, err := Open(dbPath, filepath.Join(dir, "artifacts")); err == nil {
			_ = st.Close()
			t.Fatal("expected v7->v8 migration to fail closed when legacy api_key conflicts with preexisting different origin key")
		}

		// Inspect raw DB: BOTH credentials must remain intact and unchanged.
		checkDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("reopen raw sqlite: %v", err)
		}
		var originKey, rawSetting string
		if err := checkDB.QueryRow(`SELECT api_key FROM provider_credentials WHERE provider_name = 'openai-compatible' AND origin = 'https://proxy-a.example:443'`).Scan(&originKey); err != nil {
			_ = checkDB.Close()
			t.Fatalf("query preexisting origin key: %v", err)
		}
		if originKey != "sk-newer-origin-key" {
			_ = checkDB.Close()
			t.Fatalf("preexisting origin key was modified: got %q", originKey)
		}
		if err := checkDB.QueryRow(`SELECT value_json FROM settings WHERE key = 'provider.config'`).Scan(&rawSetting); err != nil {
			_ = checkDB.Close()
			t.Fatalf("query legacy provider.config: %v", err)
		}
		if !strings.Contains(rawSetting, "sk-different-legacy-key") {
			_ = checkDB.Close()
			t.Fatalf("conflicting legacy api_key was lost instead of preserved: %s", rawSetting)
		}

		// When both hold the IDENTICAL key, migration succeeds idempotently and scrubs the redundant legacy copy.
		sameLegacy := `{"name":"openai-compatible","base_url":"https://proxy-a.example/v1","model":"m-a","api_key":"sk-newer-origin-key"}`
		if _, err := checkDB.Exec(`UPDATE settings SET value_json = ? WHERE key = 'provider.config'`, sameLegacy); err != nil {
			_ = checkDB.Close()
			t.Fatalf("align legacy setting: %v", err)
		}
		_ = checkDB.Close()

		st, err := Open(dbPath, filepath.Join(dir, "artifacts"))
		if err != nil {
			t.Fatalf("store.Open with matching preexisting key: %v", err)
		}
		defer st.Close()

		gotKey, ok, err := st.GetProviderOriginCredential(ctx, "openai-compatible", "https://proxy-a.example:443")
		if err != nil || !ok || gotKey != "sk-newer-origin-key" {
			t.Fatalf("expected origin credential preserved, got key=%q ok=%v err=%v", gotKey, ok, err)
		}
		if err := st.DB().QueryRow(`SELECT value_json FROM settings WHERE key = 'provider.config'`).Scan(&rawSetting); err != nil {
			t.Fatalf("query scrubbed provider.config: %v", err)
		}
		if strings.Contains(rawSetting, "sk-newer-origin-key") {
			t.Fatalf("redundant matching legacy api_key should be scrubbed after verification: %s", rawSetting)
		}
	})

	t.Run("v6_to_v7_invalid_origin_rolls_back_without_deleting_legacy_api_key", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "invalid-origin-v6.db")
		rawDB := seedDatabaseThroughVersion(t, dbPath, 6)

		unsafePayload := `{"name":"openai-compatible","base_url":"https://user:pass@evil.example/v1","model":"m-unsafe","api_key":"sk-must-not-be-lost","has_key":true}`
		if _, err := rawDB.Exec(`INSERT INTO settings(key, value_json, updated_at) VALUES ('provider.config', ?, datetime('now'))`, unsafePayload); err != nil {
			t.Fatalf("insert unsafe legacy provider.config: %v", err)
		}
		_ = rawDB.Close()

		// Opening Store MUST fail closed and roll back rather than deleting api_key.
		if st, err := Open(dbPath, filepath.Join(dir, "artifacts")); err == nil {
			_ = st.Close()
			t.Fatal("expected migration to fail closed on invalid/unsafe legacy base_url")
		}

		// Inspect raw DB: legacy api_key must still be intact (no secret loss on rollback).
		checkDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("reopen raw sqlite: %v", err)
		}
		var preserved string
		if err := checkDB.QueryRow(`SELECT value_json FROM settings WHERE key = 'provider.config'`).Scan(&preserved); err != nil {
			_ = checkDB.Close()
			t.Fatalf("query preserved provider.config: %v", err)
		}
		if !strings.Contains(preserved, "sk-must-not-be-lost") {
			_ = checkDB.Close()
			t.Fatalf("legacy api_key was lost during failed migration: %s", preserved)
		}

		// Fix base_url to a valid origin, then re-open: migration must succeed cleanly, isolate origin, and remain idempotent.
		fixedPayload := `{"name":"openai-compatible","base_url":"https://proxy-safe.example/v1","model":"m-safe","api_key":"sk-must-not-be-lost","has_key":true}`
		if _, err := checkDB.Exec(`UPDATE settings SET value_json = ? WHERE key = 'provider.config'`, fixedPayload); err != nil {
			_ = checkDB.Close()
			t.Fatalf("update fixed base_url: %v", err)
		}
		_ = checkDB.Close()

		st, err := Open(dbPath, filepath.Join(dir, "artifacts"))
		if err != nil {
			t.Fatalf("store.Open after fixing base_url: %v", err)
		}
		defer st.Close()

		gotKey, ok, err := st.GetProviderOriginCredential(ctx, "openai-compatible", "https://proxy-safe.example:443")
		if err != nil || !ok || gotKey != "sk-must-not-be-lost" {
			t.Fatalf("expected migrated key on fixed origin, got key=%q ok=%v err=%v", gotKey, ok, err)
		}
		if otherKey, otherOK, err := st.GetProviderOriginCredential(ctx, "openai-compatible", "https://other.example:443"); err != nil || otherOK || otherKey != "" {
			t.Fatalf("migrated key leaked to unrelated origin: key=%q ok=%v err=%v", otherKey, otherOK, err)
		}
		// Re-running migration hook is idempotent.
		tx, err := st.DB().Begin()
		if err != nil {
			t.Fatalf("begin idempotency tx: %v", err)
		}
		if err := migrateLegacyProviderCredentialsTx(tx); err != nil {
			_ = tx.Rollback()
			t.Fatalf("idempotent re-run failed: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit idempotency tx: %v", err)
		}
	})

	t.Run("v8_to_v9_quarantines_ambiguous_legacy_memory_scopes_for_alpha_and_session_alpha", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "legacy-mem-v8.db")
		rawDB := seedDatabaseThroughVersion(t, dbPath, 8)
		// Seed conflicting pre-v9 scopes where ownership between session "alpha" and session
		// literally named "session:alpha" cannot be proven from schema.
		for _, row := range []struct{ id, scope, content string }{
			{"mem_raw_alpha", "alpha", "LEGACY_RAW_ALPHA_MEM"},
			{"mem_ambig_sess_alpha", "session:alpha", "AMBIGUOUS_LEGACY_SESSION_ALPHA_MEM"},
			{"mem_sess_sess_alpha", "session:session:alpha", "LEGACY_DOUBLE_PREFIX_MEM"},
			{"mem_global", "global", "SHARED_GLOBAL_MEM"},
		} {
			if _, err := rawDB.Exec(`
				INSERT INTO memories(id, category, scope, key_name, content, source, version, superseded_by, deleted, created_at, updated_at)
				VALUES (?, 'fact', ?, '', ?, 'seed', 1, '', 0, datetime('now'), datetime('now'))`,
				row.id, row.scope, row.content,
			); err != nil {
				t.Fatalf("seed memory %s: %v", row.id, err)
			}
		}
		_ = rawDB.Close()

		st, err := Open(dbPath, filepath.Join(dir, "artifacts"))
		if err != nil {
			t.Fatalf("store.Open v8->v9: %v", err)
		}
		defer st.Close()

		// All legacy non-global scopes must be fail-closed quarantined (preserving data without misattribution).
		for _, tc := range []struct {
			id        string
			wantScope string
			wantBody  string
		}{
			{"mem_raw_alpha", "quarantine:legacy:alpha", "LEGACY_RAW_ALPHA_MEM"},
			{"mem_ambig_sess_alpha", "quarantine:legacy:session:alpha", "AMBIGUOUS_LEGACY_SESSION_ALPHA_MEM"},
			{"mem_sess_sess_alpha", "quarantine:legacy:session:session:alpha", "LEGACY_DOUBLE_PREFIX_MEM"},
			{"mem_global", "global", "SHARED_GLOBAL_MEM"},
		} {
			m, err := st.GetMemory(ctx, tc.id)
			if err != nil || m.Scope != tc.wantScope || m.Content != tc.wantBody {
				t.Fatalf("row %s: want scope=%q content=%q, got %+v err=%v", tc.id, tc.wantScope, tc.wantBody, m, err)
			}
		}

		// Neither "alpha" nor "session:alpha" may retrieve ANY quarantined legacy row via AllowedMemoryScopesForSession.
		for _, sid := range []string{"alpha", "session:alpha"} {
			scopes := AllowedMemoryScopesForSession(sid, false)
			mems, err := st.ListMemories(ctx, MemoryFilter{Scopes: scopes})
			if err != nil || len(mems) != 0 {
				t.Fatalf("session %q must NOT receive quarantined legacy rows, got %+v err=%v", sid, mems, err)
			}
		}
	})
}
