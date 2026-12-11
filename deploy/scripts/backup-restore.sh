#!/bin/sh
# Crash-safe, WAL-aware SQLite backup, verify, recover, and restore helper for new-agent.
#
# Crash-safety & transactional restore design:
# - Uses sqlite3 online ".backup" API + PRAGMA integrity_check + strict SHA256SUMS manifest
#   explicitly verifying agent.db (rejecting missing/duplicate/malformed/traversal entries).
# - All candidate files (DB, artifacts, skills) are staged and validated inside
#   ${DATA_DIR}/.restore-state/stage (same filesystem as DATA_DIR) BEFORE any live file is touched.
# - Persists a phase journal (${DATA_DIR}/.restore-state/journal) across PREPARE -> SWAPPING ->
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
  - restore uses a persistent phase journal (${DATA_DIR}/.restore-state/journal), same-FS atomic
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

# check_integrity refuses to open a missing or empty file so sqlite3 never creates an empty DB.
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
		chmod "$mode" "$target" 2>/dev/null || true
	fi
	if [ -n "$owner" ] && [ "$(id -u)" -eq 0 ]; then
		chown "$owner" "$target" 2>/dev/null || true
	fi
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
		echo "error: OpenRC service new-agent is currently running; stop it before restore" >&2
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
					echo "error: active process (pid=${pid}) has ${target} open; stop all DB processes before restore" >&2
					return 1
					;;
			esac
		done
	fi
	if command -v fuser >/dev/null 2>&1; then
		checked=1
		for f in "$db_file" "${db_file}-wal" "${db_file}-shm"; do
			if [ -e "$f" ] && fuser "$f" >/dev/null 2>&1; then
				echo "error: active process detected on ${f}; stop all DB processes before restore" >&2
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

verify_snapshot() {
	src_dir="$1"
	if [ ! -f "${src_dir}/agent.db" ] || [ -L "${src_dir}/agent.db" ]; then
		echo "error: snapshot database missing or symlinked at ${src_dir}/agent.db" >&2
		return 1
	fi
	if [ ! -f "${src_dir}/SHA256SUMS" ] || [ -L "${src_dir}/SHA256SUMS" ]; then
		echo "error: snapshot checksum manifest missing or symlinked at ${src_dir}/SHA256SUMS" >&2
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
			if (name == "." || name == ".." || name == "SHA256SUMS" || index(name, "/") > 0 || index(name, "\\") > 0) {
				printf("unsafe manifest filename %s on line %d\n", name, NR) > "/dev/stderr"
				exit 2
			}
			if (name != "agent.db" && name != "artifacts.tar.gz" && name != "skills.tar.gz") {
				printf("unexpected backup manifest entry %s on line %d\n", name, NR) > "/dev/stderr"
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
		echo "error: agent.db SHA-256 mismatch (expected ${expected_db_sum}, got ${actual_db_sum})" >&2
		return 1
	fi
	if ! (cd "$src_dir" && sha256sum -c SHA256SUMS >/dev/null); then
		echo "error: snapshot checksum verification failed in ${src_dir}" >&2
		return 1
	fi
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
		echo "error: failed writing restore journal for phase ${j_phase} (disk write error)" >&2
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
HAS_STAGE_ARTIFACTS=${HAS_STAGE_ARTIFACTS}
HAS_STAGE_SKILLS=${HAS_STAGE_SKILLS}
DATA_DIR_MODE=${DATA_DIR_MODE}
DB_MODE=${DB_MODE}
DB_OWNER=${DB_OWNER}
ART_MODE=${ART_MODE}
ART_OWNER=${ART_OWNER}
SKILLS_MODE=${SKILLS_MODE}
SKILLS_OWNER=${SKILLS_OWNER}
PRE_DIR=${PRE_DIR}
EOF
	then
		rm -f "$tmp_j"
		echo "error: failed writing restore journal temp file for phase ${j_phase}" >&2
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
error: restore rollback/recovery halted fail-closed: ${reason}
Preserved state has NOT been deleted:
  - Maintenance lock:  ${MAINT_LOCK} (keeps OpenRC from restarting new-agent)
  - Restore state dir: ${STATE_DIR} (journal, orig/, stage/, failed/)
  - Safety snapshot:   ${PRE_DIR:-<see journal PRE_DIR>}
Operator recovery steps:
  1. Stop all processes accessing ${DATA_DIR}/agent.db (check OpenRC and fuser/lsof).
  2. Inspect ${STATE_DIR}/journal and ${STATE_DIR}/orig/.
  3. Re-run: sh backup-restore.sh --data-dir "${DATA_DIR}" recover
  4. Only after PRAGMA integrity_check returns 'ok', remove ${MAINT_LOCK} and start new-agent.
EOF
}

# recover_from_journal inspects ${STATE_DIR}/journal + actual files on disk and idempotently
# restores the pre-restore state (or finishes cleanup if PHASE=COMMITTED).
# Fails closed on ambiguity without ever creating an empty database.
recover_from_journal() {
	if [ ! -e "$JOURNAL_FILE" ]; then
		if [ -d "$STATE_DIR" ]; then
			# State dir without journal is ambiguous if orig/ has files.
			if [ -e "${STATE_DIR}/orig/agent.db" ] || [ -e "${STATE_DIR}/orig/artifacts" ] || [ -e "${STATE_DIR}/orig/skills" ]; then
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
	j_stage_art="$(read_journal_val HAS_STAGE_ARTIFACTS)"
	j_stage_skills="$(read_journal_val HAS_STAGE_SKILLS)"
	j_data_mode="$(read_journal_val DATA_DIR_MODE)"
	j_db_mode="$(read_journal_val DB_MODE)"
	j_db_owner="$(read_journal_val DB_OWNER)"
	j_art_mode="$(read_journal_val ART_MODE)"
	j_art_owner="$(read_journal_val ART_OWNER)"
	j_skills_mode="$(read_journal_val SKILLS_MODE)"
	j_skills_owner="$(read_journal_val SKILLS_OWNER)"
	j_pre_dir="$(read_journal_val PRE_DIR)"
	[ -n "$j_pre_dir" ] && PRE_DIR="$j_pre_dir"

	case "$j_phase" in
		PREPARE)
			if [ "$j_had_db" = "1" ] && [ ! -f "$DB_PATH" ]; then
				print_manual_recovery_instructions "journal indicates PREPARE with live DB present, but ${DB_PATH} is missing"
				return 1
			fi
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

			# Roll back DB + WAL + SHM without ever creating an empty DB or discarding an unmoved original WAL.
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
					# Only discard live -wal/-shm if the original sidecar is already saved in orig/ OR stage/agent.db was already placed.
					if [ -e "${DB_PATH}-wal" ] && { [ -e "${STATE_DIR}/orig/agent.db-wal" ] || [ ! -e "${STATE_DIR}/stage/agent.db" ]; }; then
						mv "${DB_PATH}-wal" "${STATE_DIR}/failed/agent.db-wal"
					fi
					if [ -e "${DB_PATH}-shm" ] && { [ -e "${STATE_DIR}/orig/agent.db-shm" ] || [ ! -e "${STATE_DIR}/stage/agent.db" ]; }; then
						mv "${DB_PATH}-shm" "${STATE_DIR}/failed/agent.db-shm"
					fi
					mv "${STATE_DIR}/orig/agent.db" "$DB_PATH"
					apply_mode_owner "$DB_PATH" "$j_db_mode" "$j_db_owner"
					if [ -e "${STATE_DIR}/orig/agent.db-wal" ]; then
						mv "${STATE_DIR}/orig/agent.db-wal" "${DB_PATH}-wal"
						apply_mode_owner "${DB_PATH}-wal" "$j_db_mode" "$j_db_owner"
					fi
					if [ -e "${STATE_DIR}/orig/agent.db-shm" ]; then
						mv "${STATE_DIR}/orig/agent.db-shm" "${DB_PATH}-shm"
						apply_mode_owner "${DB_PATH}-shm" "$j_db_mode" "$j_db_owner"
					fi
				else
					# orig/agent.db was not moved yet; still restore any moved sidecars if present.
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
				# Live DB did not exist originally; remove any newly placed DB files to failed/.
				[ ! -e "$DB_PATH" ] || mv "$DB_PATH" "${STATE_DIR}/failed/agent.db"
				[ ! -e "${DB_PATH}-wal" ] || mv "${DB_PATH}-wal" "${STATE_DIR}/failed/agent.db-wal"
				[ ! -e "${DB_PATH}-shm" ] || mv "${DB_PATH}-shm" "${STATE_DIR}/failed/agent.db-shm"
			fi

			# Roll back artifacts directory atomically.
			if [ "$j_stage_art" = "1" ]; then
				if [ "$j_had_art" = "1" ]; then
					if [ -d "${STATE_DIR}/orig/artifacts" ]; then
						rm -rf "${STATE_DIR}/failed/artifacts"
						[ ! -e "$ARTIFACTS_DIR" ] || mv "$ARTIFACTS_DIR" "${STATE_DIR}/failed/artifacts"
						mv "${STATE_DIR}/orig/artifacts" "$ARTIFACTS_DIR"
						apply_mode_owner "$ARTIFACTS_DIR" "$j_art_mode" "$j_art_owner"
					elif [ ! -d "$ARTIFACTS_DIR" ]; then
						print_manual_recovery_instructions "ambiguous artifacts state: neither live artifacts/ nor orig/artifacts/ exists"
						return 1
					fi
				else
					rm -rf "${STATE_DIR}/failed/artifacts"
					[ ! -e "$ARTIFACTS_DIR" ] || mv "$ARTIFACTS_DIR" "${STATE_DIR}/failed/artifacts"
				fi
			fi

			# Roll back skills directory atomically.
			if [ "$j_stage_skills" = "1" ]; then
				if [ "$j_had_skills" = "1" ]; then
					if [ -d "${STATE_DIR}/orig/skills" ]; then
						rm -rf "${STATE_DIR}/failed/skills"
						[ ! -e "$SKILLS_DIR" ] || mv "$SKILLS_DIR" "${STATE_DIR}/failed/skills"
						mv "${STATE_DIR}/orig/skills" "$SKILLS_DIR"
						apply_mode_owner "$SKILLS_DIR" "$j_skills_mode" "$j_skills_owner"
					elif [ ! -d "$SKILLS_DIR" ]; then
						print_manual_recovery_instructions "ambiguous skills state: neither live skills/ nor orig/skills/ exists"
						return 1
					fi
				else
					rm -rf "${STATE_DIR}/failed/skills"
					[ ! -e "$SKILLS_DIR" ] || mv "$SKILLS_DIR" "${STATE_DIR}/failed/skills"
				fi
			fi

			[ -n "$j_data_mode" ] && chmod "$j_data_mode" "$DATA_DIR" 2>/dev/null || true
			rm -rf "$STATE_DIR"
			rm -f "$MAINT_LOCK"
			echo "Recovered interrupted restore cleanly in ${DATA_DIR}" >&2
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
			echo "error: maintenance/restore lock is held by active process pid=${lock_pid} at ${MAINT_LOCK}" >&2
			return 1
		fi
		if [ ! -e "$JOURNAL_FILE" ]; then
			echo "error: maintenance lock exists at ${MAINT_LOCK} without restore journal; manual inspection required" >&2
			return 1
		fi
		# Lock belongs to a dead crashed process with a valid journal -> recover first!
		return 2
	fi
	if [ -e "$JOURNAL_FILE" ]; then
		return 2
	fi
	return 0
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

DB_PATH="${DATA_DIR}/agent.db"
ARTIFACTS_DIR="${DATA_DIR}/artifacts"
SKILLS_DIR="${DATA_DIR}/skills"
MAINT_LOCK="${DATA_DIR}/.maintenance.lock"
STATE_DIR="${DATA_DIR}/.restore-state"
JOURNAL_FILE="${STATE_DIR}/journal"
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
		check_integrity "${SNAP_DIR}/agent.db"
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
		mkdir -p "${STATE_DIR}/stage" "${STATE_DIR}/orig" "$PRE_DIR"
		chmod 0700 "$STATE_DIR" "${STATE_DIR}/stage" "${STATE_DIR}/orig" "$PRE_DIR"
		write_journal "PREPARE"

		if [ "$HAD_DB" -eq 1 ]; then
			sqlite3 "$DB_PATH" ".timeout 10000" ".backup '${PRE_DIR}/agent.db'"
			check_integrity "${PRE_DIR}/agent.db"
		fi
		inject_fault "stage_db_copy"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		sqlite3 "${RESTORE_SRC}/agent.db" ".timeout 10000" ".backup '${STATE_DIR}/stage/agent.db'"
		check_integrity "${STATE_DIR}/stage/agent.db"
		apply_mode_owner "${STATE_DIR}/stage/agent.db" "$DB_MODE" "$DB_OWNER"

		if [ "$HAS_STAGE_ARTIFACTS" -eq 1 ]; then
			inject_fault "stage_artifacts_extract"
			[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
			tar -C "${STATE_DIR}/stage" -xzf "${RESTORE_SRC}/artifacts.tar.gz"
			if [ ! -d "${STATE_DIR}/stage/artifacts" ]; then
				echo "error: staged artifacts.tar.gz did not extract an artifacts/ directory" >&2
				exit 1
			fi
			apply_mode_owner "${STATE_DIR}/stage/artifacts" "$ART_MODE" "$ART_OWNER"
		fi
		if [ "$HAS_STAGE_SKILLS" -eq 1 ]; then
			inject_fault "stage_skills_extract"
			[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
			tar -C "${STATE_DIR}/stage" -xzf "${RESTORE_SRC}/skills.tar.gz"
			if [ ! -d "${STATE_DIR}/stage/skills" ]; then
				echo "error: staged skills.tar.gz did not extract a skills/ directory" >&2
				exit 1
			fi
			apply_mode_owner "${STATE_DIR}/stage/skills" "$SKILLS_MODE" "$SKILLS_OWNER"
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
		write_journal "SWAPPING"

		if [ -e "$DB_PATH" ]; then mv "$DB_PATH" "${STATE_DIR}/orig/agent.db"; fi
		inject_fault "between_db_and_wal_move"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		if [ -e "${DB_PATH}-wal" ]; then mv "${DB_PATH}-wal" "${STATE_DIR}/orig/agent.db-wal"; fi
		if [ -e "${DB_PATH}-shm" ]; then mv "${DB_PATH}-shm" "${STATE_DIR}/orig/agent.db-shm"; fi
		mv "${STATE_DIR}/stage/agent.db" "$DB_PATH"
		apply_mode_owner "$DB_PATH" "$DB_MODE" "$DB_OWNER"

		inject_fault "after_swap_db"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

		if [ "$HAS_STAGE_ARTIFACTS" -eq 1 ]; then
			if [ -e "$ARTIFACTS_DIR" ]; then mv "$ARTIFACTS_DIR" "${STATE_DIR}/orig/artifacts"; fi
			mv "${STATE_DIR}/stage/artifacts" "$ARTIFACTS_DIR"
			apply_mode_owner "$ARTIFACTS_DIR" "$ART_MODE" "$ART_OWNER"
		fi

		inject_fault "after_swap_artifacts"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

		if [ "$HAS_STAGE_SKILLS" -eq 1 ]; then
			if [ -e "$SKILLS_DIR" ]; then mv "$SKILLS_DIR" "${STATE_DIR}/orig/skills"; fi
			mv "${STATE_DIR}/stage/skills" "$SKILLS_DIR"
			apply_mode_owner "$SKILLS_DIR" "$SKILLS_MODE" "$SKILLS_OWNER"
		fi

		inject_fault "after_swap_skills"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143

		# Phase 3: VERIFYING
		write_journal "VERIFYING"
		inject_fault "before_verify"
		[ "$SIGNAL_ABORT" -eq 0 ] || exit 143
		check_integrity "$DB_PATH"
		chmod "$DATA_DIR_MODE" "$DATA_DIR" 2>/dev/null || true

		# Phase 4: COMMITTED
		write_journal "COMMITTED"
		rm -rf "$STATE_DIR"
		rm -f "$MAINT_LOCK"
		RESTORE_COMPLETED=1
		echo "Restore completed into ${DATA_DIR} (pre-restore backup at ${PRE_DIR}). Start new-agent and check /api/health."
		;;
esac
