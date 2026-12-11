#!/bin/sh
# Crash-safe Alpine Linux ARM64 restore script for new-agent (OpenRC).
# Validates architecture, root, strict SHA256SUMS manifest (requiring agent.db),
# stages & validates all candidates (DB, artifacts, skills, optional env) on the same
# filesystem before touching any live file, persists a phase journal across
# PREPARE -> SWAPPING -> VERIFYING -> COMMITTED for SIGINT/SIGTERM/SIGKILL crash recovery,
# and fails closed on ambiguity (never creating an empty DB).
#
# UNTESTED ON PHYSICAL RASPBERRY PI 5 HARDWARE.

set -eu

RESTORE_SOURCE=alpine
SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
. "$SCRIPT_DIR/restore-common.sh"

BACKUP_DIR=""
DATA_DIR="${NEW_AGENT_DATA_DIR:-/var/lib/new-agent/data}"
ENV_FILE="${NEW_AGENT_ENV_FILE:-/etc/new-agent/new-agent.env}"
SERVICE_USER="${NEW_AGENT_SERVICE_USER:-newagent}"
SERVICE_GROUP="${NEW_AGENT_SERVICE_GROUP:-newagent}"
SAFETY_ROOT="${NEW_AGENT_SAFETY_ROOT:-/var/backups/new-agent}"
RESTORE_ENV=0
RECOVER_ONLY=0
DRY_RUN=0
ALLOW_NON_ARM64=0

usage() {
	cat <<'EOF'
Usage:
  restore-alpine-arm64.sh --backup-dir DIR [options]
  restore-alpine-arm64.sh --recover [options]

Options:
  --backup-dir DIR      Backup directory containing agent.db and SHA256SUMS (plus optional new-agent.env, artifacts/, artifacts.tar.gz, skills/, skills.tar.gz)
  --restore-env         Also restore new-agent.env from backup (enforces mode 0600 root:root)
  --recover             Recover an interrupted/crashed restore from administrator-only restore control directory (idempotent)
  --allow-non-arm64     Allow dry-run/testing on non-aarch64 hosts
  --dry-run             Validate backup and print planned restore steps without modifying host state
  -h, --help            Show this help
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
		--backup-dir) BACKUP_DIR="$2"; shift 2 ;;
		--restore-env) RESTORE_ENV=1; shift ;;
		--recover) RECOVER_ONLY=1; shift ;;
		--allow-non-arm64) ALLOW_NON_ARM64=1; shift ;;
		--dry-run) DRY_RUN=1; shift ;;
		-h|--help) usage; exit 0 ;;
		*) echo "error: unknown option: $1" >&2; usage >&2; exit 2 ;;
	esac
done

ARCH="$(uname -m)"
if [ "$ARCH" != "aarch64" ] && [ "$ALLOW_NON_ARM64" -ne 1 ]; then
	echo "error: expected aarch64 architecture, found ${ARCH}" >&2
	exit 1
fi
if [ "$RECOVER_ONLY" -ne 1 ] && [ -z "$BACKUP_DIR" ]; then
	echo "error: --backup-dir is required (or use --recover)" >&2
	usage >&2
	exit 2
fi
if [ "$DRY_RUN" -ne 1 ] && [ "$(id -u)" -ne 0 ]; then
	echo "error: restore-alpine-arm64.sh must be run as root" >&2
	exit 1
fi

if ! command -v sqlite3 >/dev/null 2>&1; then
	echo "error: sqlite3 is required for WAL-safe backup, integrity verification, and restore (apk add sqlite)" >&2
	exit 1
fi
if ! command -v sha256sum >/dev/null 2>&1; then
	echo "error: sha256sum is required for backup checksum verification" >&2
	exit 1
fi

initialize_restore_control
if [ "$DRY_RUN" -eq 0 ]; then
	acquire_restore_control
fi
ENV_STAGE_DIR="${ENV_FILE}.restore-stage"

ensure_env_stage() {
	if ! restore_exists "$ENV_STAGE_DIR"; then
		(umask 077; mkdir "$ENV_STAGE_DIR") || return 1
	fi
	[ -d "$ENV_STAGE_DIR" ] && [ ! -L "$ENV_STAGE_DIR" ] &&
		[ "$(stat -c '%u:%a' "$ENV_STAGE_DIR")" = "0:700" ]
}
SAFETY_DIR=""

if [ "$RECOVER_ONLY" -eq 1 ]; then
	rc=0
	check_stale_or_active_lock || rc=$?
	if [ "$rc" -eq 1 ]; then
		exit 1
	fi
	if [ "$DRY_RUN" -eq 1 ]; then
		if [ "$rc" -eq 2 ]; then
			echo "[dry-run] restore-alpine-arm64.sh --recover: interrupted restore journal found at ${JOURNAL_FILE}"
		else
			echo "[dry-run] restore-alpine-arm64.sh --recover: clean (no interrupted restore)"
		fi
		exit 0
	fi
	if [ "$rc" -eq 2 ]; then
		recover_from_journal
	else
		echo "No interrupted Alpine restore to recover in ${DATA_DIR}"
	fi
	exit 0
fi

verify_snapshot "$BACKUP_DIR"
MANIFEST_SHA256="$(restore_hash "$BACKUP_DIR/SHA256SUMS")"

rc=0
check_stale_or_active_lock || rc=$?
if [ "$rc" -eq 1 ]; then
	exit 1
fi

if [ "$DRY_RUN" -eq 1 ]; then
	if [ "$rc" -eq 2 ]; then
		echo "error: interrupted restore journal present at ${JOURNAL_FILE}; run --recover before restore" >&2
		exit 1
	fi
	if [ -f "$DB_PATH" ]; then
		check_no_active_db_process "$DB_PATH"
	fi
	cat <<EOF
[dry-run] restore-alpine-arm64.sh plan
  arch:        $ARCH
  backup_dir:  $BACKUP_DIR (strict SHA256SUMS + agent.db + PRAGMA integrity_check ok)
  target_db:   ${DB_PATH}
  restore_env: $RESTORE_ENV (target: $ENV_FILE mode 0600 root:root)
  locking:     exclusive ${MAINT_LOCK} + persistent phase journal (${JOURNAL_FILE}) + same-FS atomic staging/swap
  safety_dir:  ${SAFETY_ROOT}/pre-restore-<timestamp> (WAL-safe sqlite3 .backup snapshot; cross-FS safe)
EOF
	exit 0
fi

if [ "$rc" -eq 2 ]; then
	echo "Detected crashed previous restore; recovering before starting new restore..." >&2
	recover_from_journal
fi

STAMP="$(date -u +%Y%m%dT%H%M%SZ)-$$"
SAFETY_DIR="${SAFETY_ROOT}/pre-restore-${STAMP}"
if [ -L "$DATA_DIR" ] || [ -L "$DB_PATH" ] || [ -L "$ARTIFACTS_DIR" ] || [ -L "$SKILLS_DIR" ]; then
	echo "error: refusing restore when data dir, database, artifacts, or skills path is a symlink" >&2
	exit 1
fi
mkdir -p "$SAFETY_DIR" "$DATA_DIR"
chmod 0700 "$SAFETY_DIR"
DATA_DIR_MODE="$(get_file_mode "$DATA_DIR" "750")"

# Acquire exclusive maintenance lock BEFORE stopping service so OpenRC start_pre() refuses restart.
if ! (set -C; printf 'pid=%s\nstarted=%s\n' "$$" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$MAINT_LOCK") 2>/dev/null; then
	echo "error: failed to acquire exclusive maintenance lock at ${MAINT_LOCK}" >&2
	exit 1
fi

HAD_DB=0
HAD_WAL=0
HAD_SHM=0
HAD_ARTIFACTS=0
HAD_SKILLS=0
HAD_ENV=0
HAS_STAGE_ARTIFACTS=0
HAS_STAGE_SKILLS=0
HAS_STAGE_ENV=0
DB_MODE="640"
ART_MODE="750"
SKILLS_MODE="750"

if [ -f "$DB_PATH" ]; then
	HAD_DB=1
	DB_MODE="$(get_file_mode "$DB_PATH" "640")"
fi
[ -e "${DB_PATH}-wal" ] && HAD_WAL=1
[ -e "${DB_PATH}-shm" ] && HAD_SHM=1
if [ -d "$ARTIFACTS_DIR" ]; then
	HAD_ARTIFACTS=1
	ART_MODE="$(get_file_mode "$ARTIFACTS_DIR" "750")"
fi
if [ -d "$SKILLS_DIR" ]; then
	HAD_SKILLS=1
	SKILLS_MODE="$(get_file_mode "$SKILLS_DIR" "750")"
fi
if [ -f "$ENV_FILE" ] && [ ! -L "$ENV_FILE" ]; then
	HAD_ENV=1
fi
if [ -d "${BACKUP_DIR}/artifacts" ] || [ -f "${BACKUP_DIR}/artifacts.tar.gz" ]; then
	HAS_STAGE_ARTIFACTS=1
fi
if [ -d "${BACKUP_DIR}/skills" ] || [ -f "${BACKUP_DIR}/skills.tar.gz" ]; then
	HAS_STAGE_SKILLS=1
fi
if [ "$RESTORE_ENV" -eq 1 ] && [ -f "${BACKUP_DIR}/new-agent.env" ]; then
	if [ -L "$ENV_FILE" ]; then
		rm -f "$MAINT_LOCK"
		echo "error: refusing to restore over symlinked env file $ENV_FILE" >&2
		exit 1
	fi
	HAS_STAGE_ENV=1
fi

SERVICE_WAS_RUNNING=0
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
			if recover_from_journal; then
				if [ "$SERVICE_WAS_RUNNING" -eq 1 ] && command -v rc-service >/dev/null 2>&1; then
					SERVICE_WAS_RUNNING=0
					rc-service new-agent start >/dev/null 2>&1 || true
				fi
			fi
		else
			rm -rf "$STATE_DIR"
			rm -f "$MAINT_LOCK"
			if [ "$SERVICE_WAS_RUNNING" -eq 1 ] && command -v rc-service >/dev/null 2>&1; then
				SERVICE_WAS_RUNNING=0
				rc-service new-agent start >/dev/null 2>&1 || true
			fi
		fi
	fi
}
trap on_signal INT TERM
trap cleanup_on_exit EXIT

if command -v rc-service >/dev/null 2>&1 && rc-service new-agent status >/dev/null 2>&1; then
	SERVICE_WAS_RUNNING=1
	rc-service new-agent stop
fi

# Phase 1: PREPARE — snapshot live DB & env to SAFETY_DIR (may be another FS),
# stage & validate ALL candidates on the target FS, and check live DB drift.
check_no_active_db_process "$DB_PATH"
(umask 077; mkdir "$STATE_DIR" && mkdir -p "${STATE_DIR}/stage/database" "${STATE_DIR}/orig")
chmod 0700 "$STATE_DIR" "${STATE_DIR}/stage" "${STATE_DIR}/orig"
capture_restore_originals
write_journal "PREPARE"
copy_restore_snapshot "$BACKUP_DIR" "${STATE_DIR}/stage/source"
BACKUP_DIR="${STATE_DIR}/stage/source"

if [ "$HAD_DB" -eq 1 ]; then
	sqlite3 "$DB_PATH" ".timeout 10000" ".backup '${SAFETY_DIR}/agent.db'"
	check_integrity "${SAFETY_DIR}/agent.db"
fi
if [ "$HAD_ENV" -eq 1 ]; then
	cp -p "$ENV_FILE" "${SAFETY_DIR}/new-agent.env"
	chmod 0600 "${SAFETY_DIR}/new-agent.env"
	cp -p "$ENV_FILE" "${STATE_DIR}/orig/new-agent.env"
	chmod 0600 "${STATE_DIR}/orig/new-agent.env"
fi

inject_fault "stage_db_copy"
[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
sqlite3 -readonly "$(sqlite_snapshot_uri "${BACKUP_DIR}/agent.db")" ".timeout 10000" ".backup '${STATE_DIR}/stage/database/agent.db'"
check_integrity "${STATE_DIR}/stage/database/agent.db" snapshot
chown "${SERVICE_USER}:${SERVICE_GROUP}" "${STATE_DIR}/stage/database/agent.db"
chmod "$DB_MODE" "${STATE_DIR}/stage/database/agent.db"

if [ "$HAS_STAGE_ARTIFACTS" -eq 1 ]; then
	if [ -f "${BACKUP_DIR}/artifacts.tar.gz" ]; then
		inject_fault "stage_artifacts_extract"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		extract_restore_tree "${BACKUP_DIR}/artifacts.tar.gz" artifacts "${STATE_DIR}/stage/artifacts"
		if [ ! -d "${STATE_DIR}/stage/artifacts/artifacts" ]; then
			echo "error: staged artifacts.tar.gz did not extract an artifacts/ directory" >&2
			exit 1
		fi
	else
		inject_fault "stage_artifacts_copy"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		mkdir -p "${STATE_DIR}/stage/artifacts/artifacts"
		cp -R "${BACKUP_DIR}/artifacts/." "${STATE_DIR}/stage/artifacts/artifacts/"
	fi
	chown -R "${SERVICE_USER}:${SERVICE_GROUP}" "${STATE_DIR}/stage/artifacts/artifacts"
	chmod "$ART_MODE" "${STATE_DIR}/stage/artifacts/artifacts"
fi

if [ "$HAS_STAGE_SKILLS" -eq 1 ]; then
	if [ -f "${BACKUP_DIR}/skills.tar.gz" ]; then
		inject_fault "stage_skills_extract"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		extract_restore_tree "${BACKUP_DIR}/skills.tar.gz" skills "${STATE_DIR}/stage/skills"
		if [ ! -d "${STATE_DIR}/stage/skills/skills" ]; then
			echo "error: staged skills.tar.gz did not extract a skills/ directory" >&2
			exit 1
		fi
	else
		inject_fault "stage_skills_copy"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		mkdir -p "${STATE_DIR}/stage/skills/skills"
		cp -R "${BACKUP_DIR}/skills/." "${STATE_DIR}/stage/skills/skills/"
	fi
	chown -R "${SERVICE_USER}:${SERVICE_GROUP}" "${STATE_DIR}/stage/skills/skills"
	chmod "$SKILLS_MODE" "${STATE_DIR}/stage/skills/skills"
fi

if [ "$HAS_STAGE_ENV" -eq 1 ]; then
	inject_fault "stage_env_copy"
	[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
	mkdir -p "$(dirname "$ENV_FILE")"
	ensure_env_stage
	install -m 0600 -o root -g root "${BACKUP_DIR}/new-agent.env" "$ENV_STAGE_DIR/new-agent.env"
fi

inject_fault "after_prepare_stage"
[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

check_no_active_db_process "$DB_PATH"
if [ "$HAD_DB" -eq 1 ]; then
	if [ ! -f "$DB_PATH" ]; then
		echo "error: live database disappeared after safety snapshot; refusing restore" >&2
		exit 1
	fi
	sqlite3 "$DB_PATH" ".timeout 10000" ".backup '${SAFETY_DIR}/agent.db.recheck'"
	if ! cmp -s "${SAFETY_DIR}/agent.db" "${SAFETY_DIR}/agent.db.recheck"; then
		echo "error: live database changed after safety snapshot; refusing restore" >&2
		exit 1
	fi
else
	if [ -e "$DB_PATH" ]; then
		echo "error: live database appeared after safety snapshot; refusing restore" >&2
		exit 1
	fi
fi

# Phase 2: SWAPPING — atomic same-FS renames; preserve originals & WAL/SHM.
# Refresh HAD_WAL/HAD_SHM after PREPARE sqlite3 .backup (which may checkpoint & remove -wal/-shm).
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

inject_fault "after_swap_db"
[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

if [ "$HAS_STAGE_ARTIFACTS" -eq 1 ]; then
	if [ -e "$ARTIFACTS_DIR" ]; then mv "$ARTIFACTS_DIR" "${STATE_DIR}/orig/artifacts"; fi
	mv "${STATE_DIR}/stage/artifacts/artifacts" "$ARTIFACTS_DIR"
fi

inject_fault "after_swap_artifacts"
[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

if [ "$HAS_STAGE_SKILLS" -eq 1 ]; then
	if [ -e "$SKILLS_DIR" ]; then mv "$SKILLS_DIR" "${STATE_DIR}/orig/skills"; fi
	mv "${STATE_DIR}/stage/skills/skills" "$SKILLS_DIR"
fi

inject_fault "after_swap_skills"
[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

if [ "$HAS_STAGE_ENV" -eq 1 ]; then
	mv -f "$ENV_STAGE_DIR/new-agent.env" "$ENV_FILE"
	chown root:root "$ENV_FILE"
	chmod 0600 "$ENV_FILE"
fi

inject_fault "after_swap_env"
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
if [ "$SERVICE_WAS_RUNNING" -eq 1 ] && command -v rc-service >/dev/null 2>&1; then
	SERVICE_WAS_RUNNING=0
	rc-service new-agent start
fi
echo "restore completed successfully (pre-restore snapshot saved in $SAFETY_DIR)"
