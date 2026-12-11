#!/bin/sh
# Crash-safe, WAL-aware SQLite backup, verify, recover, and restore helper for new-agent.
#
# Crash-safety & transactional restore design:
# - Uses sqlite3 online ".backup" API + PRAGMA integrity_check + strict SHA256SUMS manifest
#   explicitly verifying agent.db (rejecting missing/duplicate/malformed/traversal entries).
# - All candidate files (DB, artifacts, skills) are staged and validated inside
#   ${DATA_DIR}/.restore-state/stage (same filesystem as DATA_DIR) BEFORE any live file is touched.
# - Persists a phase journal (administrator-only restore control directory) across PREPARE -> SWAPPING ->
#   VERIFYING -> COMMITTED so sudden crashes (SIGKILL) or signals (SIGINT/SIGTERM) recover
#   deterministically from journal + actual files on disk, even when BACKUP_ROOT / PRE_DIR is on
#   a different filesystem.
# - Traps SIGINT/SIGTERM so no later replacement stage executes after a signal arrives.
# - Fails closed on ambiguity (never invokes sqlite3 on a missing DB path to avoid creating an
#   empty database); if rollback cannot complete safely, keeps .maintenance.lock, .restore-state,
#   and the safety backup directory with explicit operator instructions.
#
# UNTESTED ON LIVE HARDWARE — validate in a staging directory before production use.

set -eu

RESTORE_SOURCE=generic
SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
. "$SCRIPT_DIR/restore-common.sh"

DRY_RUN=0
ACTION=""
DATA_DIR="${NEW_AGENT_DATA_DIR:-/var/lib/new-agent/data}"
BACKUP_ROOT="${NEW_AGENT_BACKUP_DIR:-/var/backups/new-agent}"
RESTORE_SRC=""

usage() {
	cat <<'EOF'
Usage:
  backup-restore.sh [--dry-run] [--data-dir DIR] [--backup-dir DIR] backup
  backup-restore.sh [--dry-run] [--data-dir DIR] verify <backup-snapshot-dir>
  backup-restore.sh [--dry-run] [--data-dir DIR] restore <backup-snapshot-dir>
  backup-restore.sh [--dry-run] [--data-dir DIR] recover

Notes:
  - Uses sqlite3 online ".backup" API + PRAGMA integrity_check (WAL-aware, safe while running).
  - Never copies an active SQLite WAL main DB file with plain cp.
  - verify and restore require both agent.db and a valid SHA256SUMS manifest explicitly containing agent.db.
  - restore uses a persistent phase journal (administrator-only restore control directory), same-FS atomic
    staging/preservation, exclusive ${DATA_DIR}/.maintenance.lock, and idempotent crash recovery.
EOF
}

require_tools() {
	if ! command -v sqlite3 >/dev/null 2>&1; then
		echo "error: sqlite3 is required for WAL-safe backup, integrity verification, and restore (install sqlite)" >&2
		exit 1
	fi
	if ! command -v sha256sum >/dev/null 2>&1; then
		echo "error: sha256sum is required for backup checksum verification" >&2
		exit 1
	fi
}

get_file_owner() {
	path="$1"
	stat -c '%u:%g' "$path" 2>/dev/null || stat -f '%u:%g' "$path" 2>/dev/null || printf ''
}

apply_mode_owner() {
	target="$1"
	mode="$2"
	owner="$3"
	[ -e "$target" ] || return 0
	if [ -n "$mode" ]; then
		chmod "$mode" "$target" || return 1
	fi
	if [ -n "$owner" ] && [ "$(id -u)" -eq 0 ]; then
		chown "$owner" "$target" || return 1
	fi
}

while [ $# -gt 0 ]; do
	case "$1" in
		--dry-run)
			DRY_RUN=1
			shift
			;;
		--data-dir)
			DATA_DIR="$2"
			shift 2
			;;
		--backup-dir)
			BACKUP_ROOT="$2"
			shift 2
			;;
		-h|--help)
			usage
			exit 0
			;;
		backup|verify|restore|recover)
			ACTION="$1"
			shift
			if [ "$ACTION" = "verify" ] || [ "$ACTION" = "restore" ]; then
				if [ $# -lt 1 ]; then
					echo "error: $ACTION requires <backup-snapshot-dir>" >&2
					exit 2
				fi
				RESTORE_SRC="$1"
				shift
			fi
			;;
		*)
			echo "error: unknown argument: $1" >&2
			usage >&2
			exit 2
			;;
	esac
done

if [ -z "$ACTION" ]; then
	usage >&2
	exit 2
fi

require_tools

initialize_restore_control
if [ "$DRY_RUN" -eq 0 ] && { [ "$ACTION" = restore ] || [ "$ACTION" = recover ]; }; then
	acquire_restore_control
fi
PRE_DIR=""

case "$ACTION" in
	backup)
		STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
		SNAP_DIR="${BACKUP_ROOT}/new-agent-${STAMP}"
		if [ ! -f "$DB_PATH" ]; then
			echo "error: database not found at $DB_PATH" >&2
			exit 1
		fi
		if [ "$DRY_RUN" -eq 1 ]; then
			echo "[dry-run] backup-restore.sh backup plan"
			echo "  source_db: ${DB_PATH} (present)"
			echo "  dest_dir:  ${SNAP_DIR} (sqlite3 online .backup + PRAGMA integrity_check + SHA256SUMS)"
			exit 0
		fi
		mkdir -p "$SNAP_DIR"
		chmod 0700 "$SNAP_DIR"
		sqlite3 "$DB_PATH" ".timeout 10000" ".backup '${SNAP_DIR}/agent.db'"
		check_integrity "${SNAP_DIR}/agent.db" snapshot
		if [ -d "$ARTIFACTS_DIR" ]; then
			tar -C "$DATA_DIR" -czf "${SNAP_DIR}/artifacts.tar.gz" artifacts
		fi
		if [ -d "$SKILLS_DIR" ]; then
			tar -C "$DATA_DIR" -czf "${SNAP_DIR}/skills.tar.gz" skills
		fi
		(
			cd "$SNAP_DIR"
			sha256sum agent.db > .SHA256SUMS.tmp
			[ -f artifacts.tar.gz ] && sha256sum artifacts.tar.gz >> .SHA256SUMS.tmp
			[ -f skills.tar.gz ] && sha256sum skills.tar.gz >> .SHA256SUMS.tmp
			mv .SHA256SUMS.tmp SHA256SUMS
		)
		echo "Backup completed: ${SNAP_DIR}"
		;;

	verify)
		verify_snapshot "$RESTORE_SRC"
		if [ "$DRY_RUN" -eq 1 ]; then
			echo "[dry-run] Verification passed: ${RESTORE_SRC} (strict SHA256SUMS + agent.db + PRAGMA integrity_check ok)"
			exit 0
		fi
		echo "Verification passed: ${RESTORE_SRC}"
		;;

	recover)
		rc=0
		check_stale_or_active_lock || rc=$?
		if [ "$rc" -eq 1 ]; then
			exit 1
		fi
		if [ "$DRY_RUN" -eq 1 ]; then
			if [ "$rc" -eq 2 ]; then
				echo "[dry-run] backup-restore.sh recover plan: interrupted restore journal detected at ${JOURNAL_FILE}"
			else
				echo "[dry-run] backup-restore.sh recover plan: clean (no interrupted restore)"
			fi
			exit 0
		fi
		if [ "$rc" -eq 2 ]; then
			recover_from_journal
		else
			echo "No interrupted restore to recover in ${DATA_DIR}"
		fi
		;;

	restore)
		verify_snapshot "$RESTORE_SRC"
		MANIFEST_SHA256="$(restore_hash "$RESTORE_SRC/SHA256SUMS")"
		rc=0
		check_stale_or_active_lock || rc=$?
		if [ "$rc" -eq 1 ]; then
			exit 1
		fi
		if [ "$DRY_RUN" -eq 1 ]; then
			if [ "$rc" -eq 2 ]; then
				echo "error: interrupted restore journal present at ${JOURNAL_FILE}; run recover before restore" >&2
				exit 1
			fi
			check_no_active_db_process "$DB_PATH"
			echo "[dry-run] backup-restore.sh restore plan"
			echo "  snapshot:  ${RESTORE_SRC} (strict SHA256SUMS + agent.db + PRAGMA integrity_check ok)"
			echo "  target_db: ${DB_PATH} (no active DB process detected; maintenance lock checked)"
			echo "  method:    phase journal + same-FS staging/validation + drift recheck + atomic swap + crash recovery"
			exit 0
		fi

		if [ "$rc" -eq 2 ]; then
			echo "Detected crashed previous restore; recovering before starting new restore..." >&2
			recover_from_journal
		fi

		check_no_active_db_process "$DB_PATH"
		if [ -L "$DATA_DIR" ] || [ -L "$DB_PATH" ] || [ -L "$ARTIFACTS_DIR" ] || [ -L "$SKILLS_DIR" ]; then
			echo "error: refusing restore when data dir, database, artifacts, or skills path is a symlink" >&2
			exit 1
		fi
		mkdir -p "$DATA_DIR"
		DATA_DIR_MODE="$(get_file_mode "$DATA_DIR" "750")"
		if ! (set -C; printf 'pid=%s\nstarted=%s\n' "$$" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$MAINT_LOCK") 2>/dev/null; then
			echo "error: failed to acquire exclusive maintenance lock at ${MAINT_LOCK}" >&2
			exit 1
		fi

		PRE_DIR="${DATA_DIR}.pre-restore-$(date -u +%Y%m%dT%H%M%SZ)-$$"
		HAD_DB=0
		HAD_WAL=0
		HAD_SHM=0
		HAD_ARTIFACTS=0
		HAD_SKILLS=0
		HAS_STAGE_ARTIFACTS=0
		HAS_STAGE_SKILLS=0
		DB_MODE="640"
		DB_OWNER=""
		ART_MODE="750"
		ART_OWNER=""
		SKILLS_MODE="750"
		SKILLS_OWNER=""

		if [ -f "$DB_PATH" ]; then
			HAD_DB=1
			DB_MODE="$(get_file_mode "$DB_PATH" "640")"
			DB_OWNER="$(get_file_owner "$DB_PATH")"
		fi
		[ -e "${DB_PATH}-wal" ] && HAD_WAL=1
		[ -e "${DB_PATH}-shm" ] && HAD_SHM=1
		if [ -d "$ARTIFACTS_DIR" ]; then
			HAD_ARTIFACTS=1
			ART_MODE="$(get_file_mode "$ARTIFACTS_DIR" "750")"
			ART_OWNER="$(get_file_owner "$ARTIFACTS_DIR")"
		fi
		if [ -d "$SKILLS_DIR" ]; then
			HAD_SKILLS=1
			SKILLS_MODE="$(get_file_mode "$SKILLS_DIR" "750")"
			SKILLS_OWNER="$(get_file_owner "$SKILLS_DIR")"
		fi
		[ -f "${RESTORE_SRC}/artifacts.tar.gz" ] && HAS_STAGE_ARTIFACTS=1
		[ -f "${RESTORE_SRC}/skills.tar.gz" ] && HAS_STAGE_SKILLS=1

		RESTORE_COMPLETED=0
		SIGNAL_ABORT=0
		on_signal() {
			SIGNAL_ABORT=1
			exit 143
		}
		cleanup_on_exit() {
			trap - EXIT INT TERM
			if [ "$RESTORE_COMPLETED" -ne 1 ]; then
				if [ -e "$JOURNAL_FILE" ]; then
					recover_from_journal || true
				else
					rm -rf "$STATE_DIR"
					rm -f "$MAINT_LOCK"
				fi
			fi
		}
		trap on_signal INT TERM
		trap cleanup_on_exit EXIT

		# Phase 1: PREPARE — snapshot live DB, stage & validate EVERY candidate on the same FS,
		# and verify live DB did not drift before touching any formal file.
		(umask 077; mkdir "$STATE_DIR" && mkdir -p "${STATE_DIR}/stage/database" "${STATE_DIR}/orig" "$PRE_DIR")
		chmod 0700 "$STATE_DIR" "${STATE_DIR}/stage" "${STATE_DIR}/orig" "$PRE_DIR"
		capture_restore_originals
		write_journal "PREPARE"
		copy_restore_snapshot "$RESTORE_SRC" "${STATE_DIR}/stage/source"
		RESTORE_SRC="${STATE_DIR}/stage/source"

		if [ "$HAD_DB" -eq 1 ]; then
			sqlite3 "$DB_PATH" ".timeout 10000" ".backup '${PRE_DIR}/agent.db'"
			check_integrity "${PRE_DIR}/agent.db"
		fi
		inject_fault "stage_db_copy"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		sqlite3 -readonly "$(sqlite_snapshot_uri "${RESTORE_SRC}/agent.db")" ".timeout 10000" ".backup '${STATE_DIR}/stage/database/agent.db'"
		check_integrity "${STATE_DIR}/stage/database/agent.db" snapshot
		apply_mode_owner "${STATE_DIR}/stage/database/agent.db" "$DB_MODE" "$DB_OWNER"

		if [ "$HAS_STAGE_ARTIFACTS" -eq 1 ]; then
			inject_fault "stage_artifacts_extract"
			[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
			extract_restore_tree "${RESTORE_SRC}/artifacts.tar.gz" artifacts "${STATE_DIR}/stage/artifacts"
			if [ ! -d "${STATE_DIR}/stage/artifacts/artifacts" ]; then
				echo "error: staged artifacts.tar.gz did not extract an artifacts/ directory" >&2
				exit 1
			fi
			apply_mode_owner "${STATE_DIR}/stage/artifacts/artifacts" "$ART_MODE" "$ART_OWNER"
		fi
		if [ "$HAS_STAGE_SKILLS" -eq 1 ]; then
			inject_fault "stage_skills_extract"
			[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
			extract_restore_tree "${RESTORE_SRC}/skills.tar.gz" skills "${STATE_DIR}/stage/skills"
			if [ ! -d "${STATE_DIR}/stage/skills/skills" ]; then
				echo "error: staged skills.tar.gz did not extract a skills/ directory" >&2
				exit 1
			fi
			apply_mode_owner "${STATE_DIR}/stage/skills/skills" "$SKILLS_MODE" "$SKILLS_OWNER"
		fi

		inject_fault "after_prepare_stage"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

		check_no_active_db_process "$DB_PATH"
		if [ "$HAD_DB" -eq 1 ]; then
			if [ ! -f "$DB_PATH" ]; then
				echo "error: live database disappeared after safety snapshot; refusing restore" >&2
				exit 1
			fi
			sqlite3 "$DB_PATH" ".timeout 10000" ".backup '${PRE_DIR}/agent.db.recheck'"
			if ! cmp -s "${PRE_DIR}/agent.db" "${PRE_DIR}/agent.db.recheck"; then
				echo "error: live database changed after safety snapshot; refusing restore" >&2
				exit 1
			fi
		else
			if [ -e "$DB_PATH" ]; then
				echo "error: live database appeared after safety snapshot; refusing restore" >&2
				exit 1
			fi
		fi

		# Phase 2: SWAPPING — record journal BEFORE touching any formal path;
		# refresh HAD_WAL/HAD_SHM after PREPARE sqlite3 .backup (which may checkpoint & remove -wal/-shm).
		check_no_active_db_process "$DB_PATH"
		inject_fault "before_swap_db"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		HAD_WAL=0
		HAD_SHM=0
		[ -e "${DB_PATH}-wal" ] && HAD_WAL=1
		[ -e "${DB_PATH}-shm" ] && HAD_SHM=1
		capture_restore_originals
		write_journal "SWAPPING"

		if [ -e "$DB_PATH" ]; then mv "$DB_PATH" "${STATE_DIR}/orig/agent.db"; fi
		inject_fault "between_db_and_wal_move"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		if [ -e "${DB_PATH}-wal" ]; then mv "${DB_PATH}-wal" "${STATE_DIR}/orig/agent.db-wal"; fi
		if [ -e "${DB_PATH}-shm" ]; then mv "${DB_PATH}-shm" "${STATE_DIR}/orig/agent.db-shm"; fi
		mv "${STATE_DIR}/stage/database/agent.db" "$DB_PATH"
		apply_mode_owner "$DB_PATH" "$DB_MODE" "$DB_OWNER"

		inject_fault "after_swap_db"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

		if [ "$HAS_STAGE_ARTIFACTS" -eq 1 ]; then
			if [ -e "$ARTIFACTS_DIR" ]; then mv "$ARTIFACTS_DIR" "${STATE_DIR}/orig/artifacts"; fi
			mv "${STATE_DIR}/stage/artifacts/artifacts" "$ARTIFACTS_DIR"
			apply_mode_owner "$ARTIFACTS_DIR" "$ART_MODE" "$ART_OWNER"
		fi

		inject_fault "after_swap_artifacts"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

		if [ "$HAS_STAGE_SKILLS" -eq 1 ]; then
			if [ -e "$SKILLS_DIR" ]; then mv "$SKILLS_DIR" "${STATE_DIR}/orig/skills"; fi
			mv "${STATE_DIR}/stage/skills/skills" "$SKILLS_DIR"
			apply_mode_owner "$SKILLS_DIR" "$SKILLS_MODE" "$SKILLS_OWNER"
		fi

		inject_fault "after_swap_skills"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

		# Phase 3: VERIFYING
		write_journal "VERIFYING"
		inject_fault "before_verify"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		check_integrity "$DB_PATH"
		chmod "$DATA_DIR_MODE" "$DATA_DIR"

		# Phase 4: COMMITTED
		write_journal "COMMITTED"
		persist_recovery_cleanup
		restore_finish_cleanup
		RESTORE_COMPLETED=1
		echo "Restore completed into ${DATA_DIR} (pre-restore backup at ${PRE_DIR}). Start new-agent and check /api/health."
		;;
esac
