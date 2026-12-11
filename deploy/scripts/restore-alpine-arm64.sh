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
  --recover             Recover an interrupted/crashed restore from ${DATA_DIR}/.restore-state/journal (idempotent)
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

check_integrity() {
	db_target="$1"
	if [ ! -f "$db_target" ] || [ -L "$db_target" ] || [ ! -s "$db_target" ]; then
		echo "error: SQLite database missing, symlinked, or empty at ${db_target}; refusing to create empty DB" >&2
		return 1
	fi
	chk="$(sqlite3 "$db_target" "PRAGMA integrity_check;" | head -n 1)"
	if [ "$chk" != "ok" ]; then
		echo "error: SQLite integrity check failed for ${db_target} (${chk:-empty})" >&2
		return 1
	fi
	return 0
}

get_file_mode() {
	path="$1"
	fallback="$2"
	m="$(stat -c '%a' "$path" 2>/dev/null || stat -f '%Lp' "$path" 2>/dev/null || printf '%s' "$fallback")"
	case "$m" in
		[0-7][0-7][0-7]|[0-7][0-7][0-7][0-7]) printf '%s' "$m" ;;
		*) printf '%s' "$fallback" ;;
	esac
}

pid_is_alive() {
	p="$1"
	case "$p" in
		''|*[!0-9]*) return 1 ;;
	esac
	if [ -d "/proc/${p}" ]; then
		return 0
	fi
	kill -0 "$p" 2>/dev/null
}

check_no_active_db_process() {
	db_file="$1"
	checked=0
	if command -v rc-service >/dev/null 2>&1 && rc-service new-agent status >/dev/null 2>&1; then
		echo "error: OpenRC service new-agent is still running" >&2
		return 1
	fi
	db_real="$(readlink -f "$db_file" 2>/dev/null || printf '%s' "$db_file")"
	self_pid="$$"
	if [ -d /proc ] && [ -r /proc/self/fd ]; then
		checked=1
		for fd_link in /proc/[0-9]*/fd/*; do
			[ -L "$fd_link" ] || continue
			pid="${fd_link#/proc/}"
			pid="${pid%%/*}"
			[ "$pid" = "$self_pid" ] && continue
			target="$(readlink "$fd_link" 2>/dev/null || true)"
			case "$target" in
				"$db_real"|"$db_real-wal"|"$db_real-shm"|"$db_file"|"$db_file-wal"|"$db_file-shm")
					echo "error: active process (pid=${pid}) still has ${target} open; stop all DB processes first" >&2
					return 1
					;;
			esac
		done
	fi
	if command -v fuser >/dev/null 2>&1; then
		checked=1
		for f in "$db_file" "${db_file}-wal" "${db_file}-shm"; do
			if [ -e "$f" ] && fuser "$f" >/dev/null 2>&1; then
				echo "error: active process detected on ${f}; stop all DB processes first" >&2
				return 1
			fi
		done
	fi
	if [ "$checked" -ne 1 ]; then
		echo "error: cannot verify absence of active DB processes (/proc and fuser unavailable); failing closed" >&2
		return 1
	fi
	return 0
}

verify_backup_manifest() {
	src_dir="$1"
	if [ ! -f "${src_dir}/agent.db" ] || [ -L "${src_dir}/agent.db" ]; then
		echo "error: backup database missing or symlinked at ${src_dir}/agent.db" >&2
		return 1
	fi
	if [ ! -f "${src_dir}/SHA256SUMS" ] || [ -L "${src_dir}/SHA256SUMS" ]; then
		echo "error: backup checksum file missing or symlinked at ${src_dir}/SHA256SUMS" >&2
		return 1
	fi
	expected_db_sum="$(awk '
		/^[ \t]*$/ { next }
		{
			hash = tolower(substr($0, 1, 64))
			sep = substr($0, 65, 2)
			name = substr($0, 67)
			if (length(hash) != 64 || hash !~ /^[0-9a-f]+$/ || sep != "  " || name == "" || name ~ /[ \t\r\n]/) {
				printf("malformed manifest line %d\n", NR) > "/dev/stderr"
				exit 2
			}
			sub(/^\.\//, "", name)
			if (name == "" || name == "." || name == ".." || name == "SHA256SUMS" || index(name, "/") > 0 || index(name, "\\") > 0) {
				printf("unsafe manifest filename %s on line %d\n", name, NR) > "/dev/stderr"
				exit 2
			}
			if (seen[name]++) {
				printf("duplicate manifest entry %s on line %d\n", name, NR) > "/dev/stderr"
				exit 2
			}
			if (name == "agent.db") {
				db_hash = hash
			}
		}
		END {
			if (db_hash == "") {
				print "manifest SHA256SUMS omits required agent.db entry" > "/dev/stderr"
				exit 3
			}
			print db_hash
		}
	' "${src_dir}/SHA256SUMS")" || return 1

	actual_db_sum="$(sha256sum "${src_dir}/agent.db" | awk '{print tolower($1)}')"
	if [ "$actual_db_sum" != "$expected_db_sum" ]; then
		echo "error: backup agent.db SHA-256 mismatch (expected ${expected_db_sum}, got ${actual_db_sum})" >&2
		return 1
	fi
	(cd "$src_dir" && sha256sum -c SHA256SUMS >/dev/null)
	check_integrity "${src_dir}/agent.db"
}

inject_fault() {
	point="$1"
	inj="${NEW_AGENT_RESTORE_INJECT_FAIL:-}"
	[ -n "$inj" ] || return 0
	if [ "$inj" = "$point" ]; then
		echo "injected fault at ${point}" >&2
		return 1
	fi
	if [ "$inj" = "term:${point}" ]; then
		echo "injected SIGTERM at ${point}" >&2
		kill -TERM "$$"
		return 143
	fi
	if [ "$inj" = "kill:${point}" ]; then
		echo "injected SIGKILL at ${point}" >&2
		kill -KILL "$$"
	fi
	return 0
}

if ! command -v sqlite3 >/dev/null 2>&1; then
	echo "error: sqlite3 is required for WAL-safe backup, integrity verification, and restore (apk add sqlite)" >&2
	exit 1
fi
if ! command -v sha256sum >/dev/null 2>&1; then
	echo "error: sha256sum is required for backup checksum verification" >&2
	exit 1
fi

DB_PATH="${DATA_DIR}/agent.db"
ARTIFACTS_DIR="${DATA_DIR}/artifacts"
SKILLS_DIR="${DATA_DIR}/skills"
MAINT_LOCK="${DATA_DIR}/.maintenance.lock"
STATE_DIR="${DATA_DIR}/.restore-state"
JOURNAL_FILE="${STATE_DIR}/journal"
SAFETY_DIR=""

inject_rollback_fault() {
	point="$1"
	inj="${NEW_AGENT_ROLLBACK_INJECT_FAIL:-}"
	[ -n "$inj" ] || return 0
	if [ "$inj" = "$point" ]; then
		echo "injected rollback fault at ${point} (simulated ENOSPC/disk write error)" >&2
		return 1
	fi
	return 0
}

write_journal() {
	j_phase="$1"
	mkdir -p "$STATE_DIR"
	chmod 0700 "$STATE_DIR"
	tmp_j="${JOURNAL_FILE}.tmp.$$"
	if ! inject_fault "journal_write:${j_phase}"; then
		rm -f "$tmp_j"
		echo "error: failed writing Alpine restore journal for phase ${j_phase} (disk write error)" >&2
		return 1
	fi
	if ! cat > "$tmp_j" <<EOF
PHASE=${j_phase}
PID=$$
HAD_DB=${HAD_DB}
HAD_WAL=${HAD_WAL}
HAD_SHM=${HAD_SHM}
HAD_ARTIFACTS=${HAD_ARTIFACTS}
HAD_SKILLS=${HAD_SKILLS}
HAD_ENV=${HAD_ENV}
HAS_STAGE_ARTIFACTS=${HAS_STAGE_ARTIFACTS}
HAS_STAGE_SKILLS=${HAS_STAGE_SKILLS}
HAS_STAGE_ENV=${HAS_STAGE_ENV}
DATA_DIR_MODE=${DATA_DIR_MODE}
DB_MODE=${DB_MODE}
ART_MODE=${ART_MODE}
SKILLS_MODE=${SKILLS_MODE}
SERVICE_USER=${SERVICE_USER}
SERVICE_GROUP=${SERVICE_GROUP}
ENV_FILE=${ENV_FILE}
SAFETY_DIR=${SAFETY_DIR}
EOF
	then
		rm -f "$tmp_j"
		echo "error: failed writing Alpine restore journal temp file for phase ${j_phase}" >&2
		return 1
	fi
	chmod 0600 "$tmp_j"
	mv -f "$tmp_j" "$JOURNAL_FILE"
}

read_journal_val() {
	key="$1"
	awk -F= -v k="$key" '$1 == k { sub(/^[^=]*=/, ""); print; exit }' "$JOURNAL_FILE" 2>/dev/null || true
}

print_manual_recovery_instructions() {
	reason="$1"
	cat >&2 <<EOF
error: Alpine restore rollback/recovery halted fail-closed: ${reason}
Preserved state has NOT been deleted:
  - Maintenance lock:  ${MAINT_LOCK} (prevents OpenRC from restarting new-agent)
  - Restore state dir: ${STATE_DIR} (journal, orig/, stage/, failed/)
  - Safety snapshot:   ${SAFETY_DIR:-<see journal SAFETY_DIR>}
Operator recovery steps:
  1. Ensure new-agent and all external DB processes are stopped.
  2. Inspect ${STATE_DIR}/journal and ${STATE_DIR}/orig/.
  3. Re-run: doas sh restore-alpine-arm64.sh --recover
  4. Only after recovery succeeds and PRAGMA integrity_check returns 'ok', start new-agent.
EOF
}

recover_from_journal() {
	if [ ! -e "$JOURNAL_FILE" ]; then
		if [ -d "$STATE_DIR" ]; then
			if [ -e "${STATE_DIR}/orig/agent.db" ] || [ -e "${STATE_DIR}/orig/artifacts" ] || [ -e "${STATE_DIR}/orig/skills" ] || [ -e "${STATE_DIR}/orig/new-agent.env" ]; then
				print_manual_recovery_instructions "restore orig/ files exist without a phase journal"
				return 1
			fi
			rm -rf "$STATE_DIR"
		fi
		return 0
	fi
	if [ -L "$JOURNAL_FILE" ] || [ ! -f "$JOURNAL_FILE" ]; then
		print_manual_recovery_instructions "journal path is not a regular file"
		return 1
	fi

	j_phase="$(read_journal_val PHASE)"
	j_had_db="$(read_journal_val HAD_DB)"
	j_had_wal="$(read_journal_val HAD_WAL)"
	j_had_shm="$(read_journal_val HAD_SHM)"
	j_had_art="$(read_journal_val HAD_ARTIFACTS)"
	j_had_skills="$(read_journal_val HAD_SKILLS)"
	j_had_env="$(read_journal_val HAD_ENV)"
	j_stage_art="$(read_journal_val HAS_STAGE_ARTIFACTS)"
	j_stage_skills="$(read_journal_val HAS_STAGE_SKILLS)"
	j_stage_env="$(read_journal_val HAS_STAGE_ENV)"
	j_data_mode="$(read_journal_val DATA_DIR_MODE)"
	j_db_mode="$(read_journal_val DB_MODE)"
	j_art_mode="$(read_journal_val ART_MODE)"
	j_skills_mode="$(read_journal_val SKILLS_MODE)"
	j_svc_user="$(read_journal_val SERVICE_USER)"
	j_svc_group="$(read_journal_val SERVICE_GROUP)"
	j_env_file="$(read_journal_val ENV_FILE)"
	j_safety_dir="$(read_journal_val SAFETY_DIR)"
	[ -n "$j_svc_user" ] && SERVICE_USER="$j_svc_user"
	[ -n "$j_svc_group" ] && SERVICE_GROUP="$j_svc_group"
	[ -n "$j_env_file" ] && ENV_FILE="$j_env_file"
	[ -n "$j_safety_dir" ] && SAFETY_DIR="$j_safety_dir"

	case "$j_phase" in
		PREPARE)
			if [ "$j_had_db" = "1" ] && [ ! -f "$DB_PATH" ]; then
				print_manual_recovery_instructions "journal indicates PREPARE with live DB present, but ${DB_PATH} is missing"
				return 1
			fi
			if [ "$j_had_env" = "1" ] && [ ! -f "$ENV_FILE" ]; then
				print_manual_recovery_instructions "journal indicates PREPARE with live env present, but ${ENV_FILE} is missing"
				return 1
			fi
			rm -f "${ENV_FILE}.restoring" "${STATE_DIR}/orig/new-agent.env"
			rm -rf "${STATE_DIR}/stage" "$JOURNAL_FILE"
			rmdir "${STATE_DIR}/orig" 2>/dev/null || true
			rmdir "$STATE_DIR" 2>/dev/null || true
			rm -f "$MAINT_LOCK"
			return 0
			;;
		COMMITTED)
			if [ ! -f "$DB_PATH" ] || ! check_integrity "$DB_PATH"; then
				print_manual_recovery_instructions "journal indicates COMMITTED, but ${DB_PATH} failed verification"
				return 1
			fi
			rm -f "${ENV_FILE}.restoring"
			rm -rf "$STATE_DIR"
			rm -f "$MAINT_LOCK"
			return 0
			;;
		SWAPPING|VERIFYING)
			if ! check_no_active_db_process "$DB_PATH"; then
				print_manual_recovery_instructions "active DB process prevents safe rollback"
				return 1
			fi
			if ! inject_rollback_fault "rollback_write"; then
				print_manual_recovery_instructions "rollback disk/write failure while preparing recovery state"
				return 1
			fi
			mkdir -p "${STATE_DIR}/failed"
			chmod 0700 "${STATE_DIR}/failed"
			rm -f "${ENV_FILE}.restoring"

			if [ "$j_had_db" = "1" ]; then
				if [ ! -f "${STATE_DIR}/orig/agent.db" ] && [ ! -f "$DB_PATH" ]; then
					print_manual_recovery_instructions "ambiguous DB state: neither live agent.db nor orig/agent.db exists"
					return 1
				fi
				if [ "$j_had_wal" = "1" ] && [ ! -e "${STATE_DIR}/orig/agent.db-wal" ] && [ ! -e "${DB_PATH}-wal" ]; then
					print_manual_recovery_instructions "ambiguous WAL state: journal recorded HAD_WAL=1 but neither live agent.db-wal nor orig/agent.db-wal exists"
					return 1
				fi
				if [ -f "${STATE_DIR}/orig/agent.db" ]; then
					[ ! -e "$DB_PATH" ] || mv "$DB_PATH" "${STATE_DIR}/failed/agent.db"
					if [ -e "${DB_PATH}-wal" ] && { [ -e "${STATE_DIR}/orig/agent.db-wal" ] || [ ! -e "${STATE_DIR}/stage/agent.db" ]; }; then
						mv "${DB_PATH}-wal" "${STATE_DIR}/failed/agent.db-wal"
					fi
					if [ -e "${DB_PATH}-shm" ] && { [ -e "${STATE_DIR}/orig/agent.db-shm" ] || [ ! -e "${STATE_DIR}/stage/agent.db" ]; }; then
						mv "${DB_PATH}-shm" "${STATE_DIR}/failed/agent.db-shm"
					fi
					mv "${STATE_DIR}/orig/agent.db" "$DB_PATH"
					chown "${SERVICE_USER}:${SERVICE_GROUP}" "$DB_PATH"
					chmod "${j_db_mode:-640}" "$DB_PATH"
					if [ -e "${STATE_DIR}/orig/agent.db-wal" ]; then
						mv "${STATE_DIR}/orig/agent.db-wal" "${DB_PATH}-wal"
						chown "${SERVICE_USER}:${SERVICE_GROUP}" "${DB_PATH}-wal"
					fi
					if [ -e "${STATE_DIR}/orig/agent.db-shm" ]; then
						mv "${STATE_DIR}/orig/agent.db-shm" "${DB_PATH}-shm"
						chown "${SERVICE_USER}:${SERVICE_GROUP}" "${DB_PATH}-shm"
					fi
				else
					if [ "$j_had_wal" = "1" ] && [ ! -e "${DB_PATH}-wal" ] && [ -e "${STATE_DIR}/orig/agent.db-wal" ]; then
						mv "${STATE_DIR}/orig/agent.db-wal" "${DB_PATH}-wal"
					fi
					if [ "$j_had_shm" = "1" ] && [ ! -e "${DB_PATH}-shm" ] && [ -e "${STATE_DIR}/orig/agent.db-shm" ]; then
						mv "${STATE_DIR}/orig/agent.db-shm" "${DB_PATH}-shm"
					fi
				fi
				if ! check_integrity "$DB_PATH"; then
					print_manual_recovery_instructions "rolled-back ${DB_PATH} failed PRAGMA integrity_check"
					return 1
				fi
			else
				[ ! -e "$DB_PATH" ] || mv "$DB_PATH" "${STATE_DIR}/failed/agent.db"
				[ ! -e "${DB_PATH}-wal" ] || mv "${DB_PATH}-wal" "${STATE_DIR}/failed/agent.db-wal"
				[ ! -e "${DB_PATH}-shm" ] || mv "${DB_PATH}-shm" "${STATE_DIR}/failed/agent.db-shm"
			fi

			if [ "$j_stage_art" = "1" ]; then
				if [ "$j_had_art" = "1" ]; then
					if [ -d "${STATE_DIR}/orig/artifacts" ]; then
						rm -rf "${STATE_DIR}/failed/artifacts"
						[ ! -e "$ARTIFACTS_DIR" ] || mv "$ARTIFACTS_DIR" "${STATE_DIR}/failed/artifacts"
						mv "${STATE_DIR}/orig/artifacts" "$ARTIFACTS_DIR"
						chown -R "${SERVICE_USER}:${SERVICE_GROUP}" "$ARTIFACTS_DIR"
						chmod "${j_art_mode:-750}" "$ARTIFACTS_DIR"
					elif [ ! -d "$ARTIFACTS_DIR" ]; then
						print_manual_recovery_instructions "ambiguous artifacts state: neither live artifacts/ nor orig/artifacts/ exists"
						return 1
					fi
				else
					rm -rf "${STATE_DIR}/failed/artifacts"
					[ ! -e "$ARTIFACTS_DIR" ] || mv "$ARTIFACTS_DIR" "${STATE_DIR}/failed/artifacts"
				fi
			fi

			if [ "$j_stage_skills" = "1" ]; then
				if [ "$j_had_skills" = "1" ]; then
					if [ -d "${STATE_DIR}/orig/skills" ]; then
						rm -rf "${STATE_DIR}/failed/skills"
						[ ! -e "$SKILLS_DIR" ] || mv "$SKILLS_DIR" "${STATE_DIR}/failed/skills"
						mv "${STATE_DIR}/orig/skills" "$SKILLS_DIR"
						chown -R "${SERVICE_USER}:${SERVICE_GROUP}" "$SKILLS_DIR"
						chmod "${j_skills_mode:-750}" "$SKILLS_DIR"
					elif [ ! -d "$SKILLS_DIR" ]; then
						print_manual_recovery_instructions "ambiguous skills state: neither live skills/ nor orig/skills/ exists"
						return 1
					fi
				else
					rm -rf "${STATE_DIR}/failed/skills"
					[ ! -e "$SKILLS_DIR" ] || mv "$SKILLS_DIR" "${STATE_DIR}/failed/skills"
				fi
			fi

			if [ "$j_stage_env" = "1" ]; then
				if [ "$j_had_env" = "1" ]; then
					if [ -f "${STATE_DIR}/orig/new-agent.env" ]; then
						install -m 0600 -o root -g root "${STATE_DIR}/orig/new-agent.env" "${ENV_FILE}.rollback.$$"
						mv -f "${ENV_FILE}.rollback.$$" "$ENV_FILE"
					elif [ ! -f "$ENV_FILE" ]; then
						print_manual_recovery_instructions "ambiguous env state: neither live ${ENV_FILE} nor orig/new-agent.env exists"
						return 1
					fi
				else
					rm -f "$ENV_FILE"
				fi
			fi

			[ -n "$j_data_mode" ] && chmod "$j_data_mode" "$DATA_DIR" 2>/dev/null || true
			rm -rf "$STATE_DIR"
			rm -f "$MAINT_LOCK"
			echo "Recovered interrupted Alpine restore cleanly in ${DATA_DIR}" >&2
			return 0
			;;
		*)
			print_manual_recovery_instructions "unknown or corrupt journal phase '${j_phase}'"
			return 1
			;;
	esac
}

check_stale_or_active_lock() {
	if [ -e "$MAINT_LOCK" ]; then
		lock_pid="$(awk -F= '$1 == "pid" { print $2; exit }' "$MAINT_LOCK" 2>/dev/null || true)"
		if [ -n "$lock_pid" ] && pid_is_alive "$lock_pid"; then
			echo "error: maintenance lock is held by active process pid=${lock_pid} at ${MAINT_LOCK}" >&2
			return 1
		fi
		if [ ! -e "$JOURNAL_FILE" ]; then
			echo "error: maintenance lock exists at ${MAINT_LOCK} without restore journal; manual inspection required" >&2
			return 1
		fi
		return 2
	fi
	if [ -e "$JOURNAL_FILE" ]; then
		return 2
	fi
	return 0
}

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

verify_backup_manifest "$BACKUP_DIR"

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
			rm -f "${ENV_FILE}.restoring"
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
mkdir -p "${STATE_DIR}/stage" "${STATE_DIR}/orig"
chmod 0700 "$STATE_DIR" "${STATE_DIR}/stage" "${STATE_DIR}/orig"
write_journal "PREPARE"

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
sqlite3 "${BACKUP_DIR}/agent.db" ".timeout 10000" ".backup '${STATE_DIR}/stage/agent.db'"
check_integrity "${STATE_DIR}/stage/agent.db"
chown "${SERVICE_USER}:${SERVICE_GROUP}" "${STATE_DIR}/stage/agent.db"
chmod "$DB_MODE" "${STATE_DIR}/stage/agent.db"

if [ "$HAS_STAGE_ARTIFACTS" -eq 1 ]; then
	if [ -f "${BACKUP_DIR}/artifacts.tar.gz" ]; then
		inject_fault "stage_artifacts_extract"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		tar -C "${STATE_DIR}/stage" -xzf "${BACKUP_DIR}/artifacts.tar.gz"
		if [ ! -d "${STATE_DIR}/stage/artifacts" ]; then
			echo "error: staged artifacts.tar.gz did not extract an artifacts/ directory" >&2
			exit 1
		fi
	else
		inject_fault "stage_artifacts_copy"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		mkdir -p "${STATE_DIR}/stage/artifacts"
		cp -R "${BACKUP_DIR}/artifacts/." "${STATE_DIR}/stage/artifacts/"
	fi
	chown -R "${SERVICE_USER}:${SERVICE_GROUP}" "${STATE_DIR}/stage/artifacts"
	chmod "$ART_MODE" "${STATE_DIR}/stage/artifacts"
fi

if [ "$HAS_STAGE_SKILLS" -eq 1 ]; then
	if [ -f "${BACKUP_DIR}/skills.tar.gz" ]; then
		inject_fault "stage_skills_extract"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		tar -C "${STATE_DIR}/stage" -xzf "${BACKUP_DIR}/skills.tar.gz"
		if [ ! -d "${STATE_DIR}/stage/skills" ]; then
			echo "error: staged skills.tar.gz did not extract a skills/ directory" >&2
			exit 1
		fi
	else
		inject_fault "stage_skills_copy"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		mkdir -p "${STATE_DIR}/stage/skills"
		cp -R "${BACKUP_DIR}/skills/." "${STATE_DIR}/stage/skills/"
	fi
	chown -R "${SERVICE_USER}:${SERVICE_GROUP}" "${STATE_DIR}/stage/skills"
	chmod "$SKILLS_MODE" "${STATE_DIR}/stage/skills"
fi

if [ "$HAS_STAGE_ENV" -eq 1 ]; then
	inject_fault "stage_env_copy"
	[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
	mkdir -p "$(dirname "$ENV_FILE")"
	install -m 0600 -o root -g root "${BACKUP_DIR}/new-agent.env" "${ENV_FILE}.restoring"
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
write_journal "SWAPPING"

if [ -e "$DB_PATH" ]; then mv "$DB_PATH" "${STATE_DIR}/orig/agent.db"; fi
inject_fault "between_db_and_wal_move"
[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
if [ -e "${DB_PATH}-wal" ]; then mv "${DB_PATH}-wal" "${STATE_DIR}/orig/agent.db-wal"; fi
if [ -e "${DB_PATH}-shm" ]; then mv "${DB_PATH}-shm" "${STATE_DIR}/orig/agent.db-shm"; fi
mv "${STATE_DIR}/stage/agent.db" "$DB_PATH"

inject_fault "after_swap_db"
[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

if [ "$HAS_STAGE_ARTIFACTS" -eq 1 ]; then
	if [ -e "$ARTIFACTS_DIR" ]; then mv "$ARTIFACTS_DIR" "${STATE_DIR}/orig/artifacts"; fi
	mv "${STATE_DIR}/stage/artifacts" "$ARTIFACTS_DIR"
fi

inject_fault "after_swap_artifacts"
[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

if [ "$HAS_STAGE_SKILLS" -eq 1 ]; then
	if [ -e "$SKILLS_DIR" ]; then mv "$SKILLS_DIR" "${STATE_DIR}/orig/skills"; fi
	mv "${STATE_DIR}/stage/skills" "$SKILLS_DIR"
fi

inject_fault "after_swap_skills"
[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

if [ "$HAS_STAGE_ENV" -eq 1 ]; then
	mv -f "${ENV_FILE}.restoring" "$ENV_FILE"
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
chmod "$DATA_DIR_MODE" "$DATA_DIR" 2>/dev/null || true

# Phase 4: COMMITTED
write_journal "COMMITTED"
rm -f "${ENV_FILE}.restoring"
rm -rf "$STATE_DIR"
rm -f "$MAINT_LOCK"
RESTORE_COMPLETED=1
if [ "$SERVICE_WAS_RUNNING" -eq 1 ] && command -v rc-service >/dev/null 2>&1; then
	SERVICE_WAS_RUNNING=0
	rc-service new-agent start
fi
echo "restore completed successfully (pre-restore snapshot saved in $SAFETY_DIR)"
