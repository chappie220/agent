package store

import (
	"database/sql"
	"fmt"
)

type migration struct {
	version  int
	name     string
	sql      string
	postHook func(*sql.Tx) error
}

var migrations = []migration{
	{
		version: 1,
		name:    "initial_core_schema",
		sql: `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS tasks (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	parent_task_id TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL,
	goal TEXT NOT NULL,
	constraints TEXT NOT NULL DEFAULT '',
	acceptance_criteria TEXT NOT NULL DEFAULT '',
	next_step TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	revision INTEGER NOT NULL DEFAULT 1,
	active_run_id TEXT NOT NULL DEFAULT '',
	error_reason TEXT NOT NULL DEFAULT '',
	budget_json TEXT NOT NULL,
	usage_json TEXT NOT NULL,
	wakeup_json TEXT NOT NULL DEFAULT '',
	idempotency_key TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_tasks_idempotency
	ON tasks(session_id, idempotency_key) WHERE idempotency_key != '';
CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status, updated_at);
CREATE INDEX IF NOT EXISTS idx_tasks_session ON tasks(session_id, created_at);

CREATE TABLE IF NOT EXISTS runs (
	id TEXT PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	session_id TEXT NOT NULL,
	attempt_no INTEGER NOT NULL,
	revision INTEGER NOT NULL,
	status TEXT NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	started_at TEXT NOT NULL,
	finished_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_runs_task ON runs(task_id, attempt_no);

CREATE TABLE IF NOT EXISTS steps (
	id TEXT PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	kind TEXT NOT NULL,
	title TEXT NOT NULL,
	status TEXT NOT NULL,
	summary TEXT NOT NULL DEFAULT '',
	next_step TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_steps_task ON steps(task_id, seq);

CREATE TABLE IF NOT EXISTS tool_invocations (
	id TEXT PRIMARY KEY,
	action_id TEXT NOT NULL,
	attempt_id TEXT NOT NULL,
	task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
	step_id TEXT NOT NULL DEFAULT '',
	tool_name TEXT NOT NULL,
	args_json TEXT NOT NULL,
	status TEXT NOT NULL,
	result_json TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	artifact_ids_json TEXT NOT NULL DEFAULT '[]',
	reconcile_key TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_invocations_action_attempt
	ON tool_invocations(action_id, attempt_id);
CREATE INDEX IF NOT EXISTS idx_invocations_task ON tool_invocations(task_id, created_at);

CREATE TABLE IF NOT EXISTS artifacts (
	id TEXT PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	run_id TEXT NOT NULL,
	name TEXT NOT NULL,
	kind TEXT NOT NULL,
	path TEXT NOT NULL,
	sha256 TEXT NOT NULL,
	size_bytes INTEGER NOT NULL,
	mime_type TEXT NOT NULL,
	verified INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_artifacts_task ON artifacts(task_id, created_at);

CREATE TABLE IF NOT EXISTS events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL DEFAULT '',
	task_id TEXT NOT NULL DEFAULT '',
	run_id TEXT NOT NULL DEFAULT '',
	type TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_events_session ON events(session_id, seq);
CREATE INDEX IF NOT EXISTS idx_events_task ON events(task_id, seq);

CREATE TABLE IF NOT EXISTS messages (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	task_id TEXT NOT NULL DEFAULT '',
	role TEXT NOT NULL,
	content TEXT NOT NULL,
	tool_calls_json TEXT NOT NULL DEFAULT '',
	tool_call_id TEXT NOT NULL DEFAULT '',
	tool_name TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id, created_at);

CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value_json TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
`,
	},
	{
		version: 2,
		name:    "persona_memory_skills_schedules",
		sql: `
CREATE TABLE IF NOT EXISTS personas (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	identity TEXT NOT NULL DEFAULT '',
	background TEXT NOT NULL DEFAULT '',
	speaking_style TEXT NOT NULL DEFAULT '',
	relationship TEXT NOT NULL DEFAULT '',
	current_scene TEXT NOT NULL DEFAULT '',
	preferences TEXT NOT NULL DEFAULT '',
	example_dialogue TEXT NOT NULL DEFAULT '',
	active INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS memories (
	id TEXT PRIMARY KEY,
	category TEXT NOT NULL,
	scope TEXT NOT NULL DEFAULT 'global',
	key_name TEXT NOT NULL DEFAULT '',
	content TEXT NOT NULL,
	source TEXT NOT NULL DEFAULT '',
	version INTEGER NOT NULL DEFAULT 1,
	superseded_by TEXT NOT NULL DEFAULT '',
	deleted INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_memories_active ON memories(deleted, category, updated_at);

CREATE TABLE IF NOT EXISTS skills (
	name TEXT PRIMARY KEY,
	description TEXT NOT NULL,
	version INTEGER NOT NULL DEFAULT 1,
	enabled INTEGER NOT NULL DEFAULT 1,
	failure_count INTEGER NOT NULL DEFAULT 0,
	source_path TEXT NOT NULL DEFAULT '',
	body_markdown TEXT NOT NULL DEFAULT '',
	previous_body TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS schedules (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	title TEXT NOT NULL,
	cron_expr TEXT NOT NULL,
	goal TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	catchup_policy TEXT NOT NULL DEFAULT 'skip',
	last_run_at TEXT NOT NULL DEFAULT '',
	next_run_at TEXT NOT NULL DEFAULT '',
	last_task_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
`,
	},
	{
		version: 3,
		name:    "m2_subtask_and_schedule_indexes",
		sql: `
ALTER TABLE schedules ADD COLUMN constraints TEXT NOT NULL DEFAULT '';
ALTER TABLE schedules ADD COLUMN acceptance_criteria TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_tasks_parent ON tasks(parent_task_id, created_at);
CREATE INDEX IF NOT EXISTS idx_schedules_enabled_next ON schedules(enabled, next_run_at);
`,
	},
	{
		version: 4,
		name:    "m3_persona_memory_skills_indexes",
		sql: `
CREATE UNIQUE INDEX IF NOT EXISTS idx_personas_single_active
	ON personas(active) WHERE active = 1;
CREATE INDEX IF NOT EXISTS idx_memories_scope_key
	ON memories(scope, key_name, deleted, superseded_by);
CREATE INDEX IF NOT EXISTS idx_skills_enabled
	ON skills(enabled, name);
`,
	},
	{
		version: 5,
		name:    "m4_tool_approvals",
		sql: `
CREATE TABLE IF NOT EXISTS tool_approvals (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL DEFAULT '',
	task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	run_id TEXT NOT NULL DEFAULT '',
	step_id TEXT NOT NULL DEFAULT '',
	action_id TEXT NOT NULL,
	tool_name TEXT NOT NULL,
	args_sha256 TEXT NOT NULL,
	args_summary TEXT NOT NULL DEFAULT '',
	task_title TEXT NOT NULL DEFAULT '',
	risk_score INTEGER NOT NULL,
	review_reason TEXT NOT NULL DEFAULT '',
	review_model TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	decision_note TEXT NOT NULL DEFAULT '',
	expires_at TEXT NOT NULL,
	decided_at TEXT NOT NULL DEFAULT '',
	consumed_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tool_approvals_status_expires
	ON tool_approvals(status, expires_at);
CREATE INDEX IF NOT EXISTS idx_tool_approvals_task
	ON tool_approvals(task_id, created_at);
CREATE INDEX IF NOT EXISTS idx_tool_approvals_binding
	ON tool_approvals(task_id, action_id, tool_name, args_sha256, status);
`,
	},
	{
		version: 6,
		name:    "completion_mode_and_evidence_ledger",
		sql: `
ALTER TABLE tasks ADD COLUMN mode TEXT NOT NULL DEFAULT 'execution';

CREATE TABLE IF NOT EXISTS completion_evidence (
	id TEXT PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	run_id TEXT NOT NULL DEFAULT '',
	criterion_fingerprint TEXT NOT NULL,
	criterion_text TEXT NOT NULL,
	artifact_id TEXT NOT NULL REFERENCES artifacts(id) ON DELETE CASCADE,
	artifact_path TEXT NOT NULL,
	artifact_sha256 TEXT NOT NULL,
	evidence_kind TEXT NOT NULL DEFAULT 'verify_file',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_completion_evidence_task
	ON completion_evidence(task_id, created_at);
CREATE INDEX IF NOT EXISTS idx_completion_evidence_task_fp
	ON completion_evidence(task_id, criterion_fingerprint, created_at);
`,
	},
	{
		version: 7,
		name:    "provider_origin_credentials_and_acceptance_rules",
		sql: `
CREATE TABLE IF NOT EXISTS provider_credentials (
	provider_name TEXT NOT NULL,
	origin TEXT NOT NULL,
	api_key TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (provider_name, origin)
);

CREATE TABLE IF NOT EXISTS task_acceptance_rules (
	id TEXT PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	rule_index INTEGER NOT NULL,
	fingerprint TEXT NOT NULL,
	raw_text TEXT NOT NULL,
	kind TEXT NOT NULL,
	target_path TEXT NOT NULL DEFAULT '',
	expected_value TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_task_acceptance_rules_task_fp
	ON task_acceptance_rules(task_id, fingerprint);
CREATE INDEX IF NOT EXISTS idx_task_acceptance_rules_task
	ON task_acceptance_rules(task_id, rule_index);
`,
		postHook: migrateLegacyProviderCredentialsTx,
	},
	{
		version: 8,
		name:    "provider_state_and_legacy_credential_migration",
		sql: `
CREATE TABLE IF NOT EXISTS task_provider_state (
	task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
	run_id TEXT NOT NULL DEFAULT '',
	protocol TEXT NOT NULL DEFAULT '',
	previous_response_id TEXT NOT NULL DEFAULT '',
	stateless INTEGER NOT NULL DEFAULT 0,
	state_items_json TEXT NOT NULL DEFAULT '[]',
	updated_at TEXT NOT NULL
);
`,
		postHook: migrateLegacyProviderCredentialsTx,
	},
	{
		version: 9,
		name:    "quarantine_ambiguous_legacy_memory_scopes",
		sql: `
-- Because pre-v9 memories lacked an owner session_id column and legacy ACLs allowed both
-- "session:<sid>" and raw "<sid>", ownership of legacy non-global scopes (e.g. "session:alpha"
-- vs session literally named "session:alpha") cannot be inferred reliably from schema.
-- Fail closed by quarantining all legacy non-global, non-v2 rows under "quarantine:legacy:"
-- so data is preserved for explicit owner review and can never be injected into a wrong session.
UPDATE memories
SET scope = 'quarantine:legacy:' || TRIM(scope)
WHERE TRIM(scope) != ''
  AND TRIM(scope) != 'global'
  AND TRIM(scope) NOT LIKE 'sess:v2:%'
  AND TRIM(scope) NOT LIKE 'quarantine:legacy:%';
`,
	},
	{
		version: 10,
		name:    "task_tree_budget_ledger_memory_migrations_and_message_index",
		sql: `
CREATE TABLE IF NOT EXISTS task_budget_ledgers (
	root_task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
	max_steps INTEGER NOT NULL,
	max_tool_calls INTEGER NOT NULL,
	max_tokens INTEGER NOT NULL,
	max_cost_usd REAL NOT NULL,
	used_steps INTEGER NOT NULL DEFAULT 0,
	used_tool_calls INTEGER NOT NULL DEFAULT 0,
	used_tokens INTEGER NOT NULL DEFAULT 0,
	used_cost_usd REAL NOT NULL DEFAULT 0,
	reserved_steps INTEGER NOT NULL DEFAULT 0,
	reserved_tool_calls INTEGER NOT NULL DEFAULT 0,
	reserved_tokens INTEGER NOT NULL DEFAULT 0,
	reserved_cost_usd REAL NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS task_budget_entries (
	idempotency_key TEXT PRIMARY KEY,
	root_task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	parent_task_id TEXT NOT NULL DEFAULT '',
	entry_kind TEXT NOT NULL,
	steps INTEGER NOT NULL DEFAULT 0,
	tool_calls INTEGER NOT NULL DEFAULT 0,
	tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0,
	rem_steps INTEGER NOT NULL DEFAULT 0,
	rem_tool_calls INTEGER NOT NULL DEFAULT 0,
	rem_tokens INTEGER NOT NULL DEFAULT 0,
	rem_cost_usd REAL NOT NULL DEFAULT 0,
	settled INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_budget_entries_root_kind ON task_budget_entries(root_task_id, entry_kind, settled);
CREATE INDEX IF NOT EXISTS idx_budget_entries_task_kind ON task_budget_entries(task_id, entry_kind, settled);

CREATE TABLE IF NOT EXISTS memory_migrations (
	id TEXT PRIMARY KEY,
	source_memory_id TEXT NOT NULL,
	source_scope TEXT NOT NULL,
	source_key TEXT NOT NULL DEFAULT '',
	source_category TEXT NOT NULL DEFAULT 'fact',
	source_content TEXT NOT NULL,
	original_source TEXT NOT NULL DEFAULT '',
	target_memory_id TEXT NOT NULL,
	target_session_id TEXT NOT NULL,
	target_scope TEXT NOT NULL,
	conflict_resolution TEXT NOT NULL DEFAULT 'none',
	superseded_memory_ids_json TEXT NOT NULL DEFAULT '[]',
	reverted_by_migration_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_memory_migrations_created ON memory_migrations(created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_memory_migrations_source ON memory_migrations(source_memory_id);

CREATE INDEX IF NOT EXISTS idx_messages_session_created_id ON messages(session_id, created_at DESC, id DESC);

UPDATE messages
SET created_at = CASE
	WHEN instr(created_at, '.') = 0 THEN substr(created_at, 1, 19) || '.000000000Z'
	ELSE substr(substr(created_at, 1, length(created_at) - 1) || '000000000', 1, 29) || 'Z'
END
WHERE length(created_at) != 30
  AND created_at LIKE '____-__-__T__:__:__%Z';

CREATE TRIGGER IF NOT EXISTS trg_messages_normalize_created_at
AFTER INSERT ON messages
WHEN length(NEW.created_at) != 30 AND NEW.created_at LIKE '____-__-__T__:__:__%Z'
BEGIN
	UPDATE messages
	SET created_at = CASE
		WHEN instr(NEW.created_at, '.') = 0 THEN substr(NEW.created_at, 1, 19) || '.000000000Z'
		ELSE substr(substr(NEW.created_at, 1, length(NEW.created_at) - 1) || '000000000', 1, 29) || 'Z'
	END
	WHERE id = NEW.id;
END;
`,
		postHook: normalizeLegacyMessageTimestampsTx,
	},
	{
		version: 11,
		name:    "memory_migration_target_revision",
		sql:     `ALTER TABLE memory_migrations ADD COLUMN target_updated_at TEXT NOT NULL DEFAULT '';`,
	},
	{
		version: 12,
		name:    "reconcile_historical_task_tree_budgets",
		sql: `ALTER TABLE task_budget_entries ADD COLUMN cost_status TEXT NOT NULL DEFAULT '';
UPDATE task_budget_entries SET cost_status = CASE WHEN cost_usd > 0 THEN 'confirmed' ELSE 'unknown' END WHERE entry_kind = 'model_usage';`,
		postHook: backfillHistoricalBudgets,
	},
}

// normalizeLegacyMessageTimestampsTx converts any remaining non-30-char or timezone-offset
// RFC3339/RFC3339Nano timestamps (e.g. "+08:00") in messages.created_at into fixed-width UTC
// 2006-01-02T15:04:05.000000000Z so SQLite B-tree ordering is exact across all legacy rows.
func normalizeLegacyMessageTimestampsTx(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id, created_at FROM messages WHERE length(created_at) != 30 OR created_at NOT LIKE '%Z'`)
	if err != nil {
		return err
	}
	type pair struct {
		id  string
		raw string
	}
	var toFix []pair
	for rows.Next() {
		var p pair
		if serr := rows.Scan(&p.id, &p.raw); serr != nil {
			_ = rows.Close()
			return serr
		}
		toFix = append(toFix, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, p := range toFix {
		norm, nerr := normalizeTimestampCursor(p.raw)
		if nerr != nil || norm == "" || norm == p.raw {
			continue
		}
		if _, err := tx.Exec(`UPDATE messages SET created_at = ? WHERE id = ?`, norm, p.id); err != nil {
			return err
		}
	}
	return nil
}

func applyMigrations(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TEXT NOT NULL
		);
	`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	for _, m := range migrations {
		var exists int
		if err := db.QueryRow(`SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, m.version).Scan(&exists); err != nil {
			return fmt.Errorf("check migration %d: %w", m.version, err)
		}
		if exists > 0 {
			continue
		}
		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", m.version, err)
		}
		if _, err := tx.Exec(m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("exec migration %d (%s): %w", m.version, m.name, err)
		}
		if m.postHook != nil {
			if err := m.postHook(tx); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("post-hook migration %d (%s): %w", m.version, m.name, err)
			}
		}
		if _, err := tx.Exec(
			`INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, datetime('now'))`,
			m.version, m.name,
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", m.version, err)
		}
	}
	return nil
}
