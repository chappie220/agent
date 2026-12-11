#!/bin/sh
# WAL-aware SQLite backup, verify, and restore helper for new-agent.
# Requires sqlite3 online .backup + PRAGMA integrity_check + strict SHA256SUMS manifest
# explicitly verifying agent.db (rejecting missing/duplicate/malformed/traversal entries).
#
# Restore locking & boundary:
# - Acquires an exclusive maintenance lock (${DATA_DIR}/.maintenance.lock, checked by
#   OpenRC start_pre()) so the managed new-agent service cannot restart during restore,
#   and prevents concurrent restores.
# - Scans OpenRC status, /proc/[0-9]*/fd/*, and fuser BOTH before staging AND immediately
#   before replacing live agent.db (failing closed if process-check proof is unavailable).
# - Limitation: /proc and fuser scans are point-in-time checks, NOT a kernel-enforced
#   exclusive lock against arbitrary unmanaged external processes opening files in the
#   narrow window immediately before mv; operators must keep unmanaged tools off DATA_DIR.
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

Notes:
  - Uses sqlite3 online ".backup" API + PRAGMA integrity_check (WAL-aware, safe while running).
  - Never copies an active SQLite WAL main DB file with plain cp.
  - verify and restore require both agent.db and a valid SHA256SUMS manifest explicitly containing agent.db.
  - restore creates an exclusive ${DATA_DIR}/.maintenance.lock (honored by OpenRC start_pre()) and
    verifies no active DB process before staging AND immediately before replacing live agent.db.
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

check_integrity() {
	db_target="$1"
	chk="$(sqlite3 "$db_target" "PRAGMA integrity_check;" | head -n 1)"
	if [ "$chk" != "ok" ]; then
		echo "error: SQLite integrity check failed for ${db_target} (${chk:-empty})" >&2
		return 1
	fi
	return 0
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

# verify_snapshot enforces:
# 1) agent.db and SHA256SUMS exist as regular non-symlink files,
# 2) every manifest line is strictly "<64-hex>  <clean-basename>" with no duplicates/traversal/unexpected names,
# 3) agent.db is explicitly present in SHA256SUMS and its computed SHA-256 matches,
# 4) sha256sum -c passes for all manifest entries, and
# 5) agent.db passes PRAGMA integrity_check.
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
		backup|verify|restore)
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

	restore)
		verify_snapshot "$RESTORE_SRC"
		MAINT_LOCK="${DATA_DIR}/.maintenance.lock"
		if [ -e "$MAINT_LOCK" ]; then
			echo "error: maintenance/restore lock already exists at ${MAINT_LOCK}; another restore may be in progress" >&2
			exit 1
		fi
		check_no_active_db_process "$DB_PATH"
		if [ "$DRY_RUN" -eq 1 ]; then
			echo "[dry-run] backup-restore.sh restore plan"
			echo "  snapshot:  ${RESTORE_SRC} (strict SHA256SUMS + agent.db + PRAGMA integrity_check ok)"
			echo "  target_db: ${DB_PATH} (no active DB process detected; maintenance lock checked)"
			echo "  method:    exclusive .maintenance.lock + pre-restore sqlite3 .backup + recheck before atomic replace + rollback"
			exit 0
		fi

		mkdir -p "$DATA_DIR"
		# Atomically acquire exclusive maintenance lock (OpenRC start_pre() refuses to start while present).
		if ! (set -C; printf 'pid=%s\nstarted=%s\n' "$$" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$MAINT_LOCK") 2>/dev/null; then
			echo "error: failed to acquire exclusive maintenance lock at ${MAINT_LOCK}" >&2
			exit 1
		fi

		PRE_DIR="${DATA_DIR}.pre-restore-$(date -u +%Y%m%dT%H%M%SZ)"
		DB_MODIFIED=0
		ORIG_DB_SAVED=0
		ORIG_WAL_SAVED=0
		ORIG_SHM_SAVED=0
		cleanup_and_rollback() {
			trap - EXIT INT TERM
			rm -f "${DB_PATH}.restoring"
			if [ "$DB_MODIFIED" -eq 1 ]; then
				DB_MODIFIED=0
				if check_no_active_db_process "$DB_PATH"; then
					echo "warning: formal database changed; restoring preserved original files from ${PRE_DIR}" >&2
					[ ! -e "$DB_PATH" ] || mv "$DB_PATH" "${PRE_DIR}/failed-agent.db" || true
					[ ! -e "${DB_PATH}-wal" ] || mv "${DB_PATH}-wal" "${PRE_DIR}/failed-agent.db-wal" || true
					[ ! -e "${DB_PATH}-shm" ] || mv "${DB_PATH}-shm" "${PRE_DIR}/failed-agent.db-shm" || true
					[ "$ORIG_DB_SAVED" -ne 1 ] || mv "${PRE_DIR}/original-agent.db" "$DB_PATH" || true
					[ "$ORIG_WAL_SAVED" -ne 1 ] || mv "${PRE_DIR}/original-agent.db-wal" "${DB_PATH}-wal" || true
					[ "$ORIG_SHM_SAVED" -ne 1 ] || mv "${PRE_DIR}/original-agent.db-shm" "${DB_PATH}-shm" || true
				else
					echo "error: active DB process prevents rollback; preserved files remain in ${PRE_DIR}" >&2
				fi
			fi
			rm -f "$MAINT_LOCK"
		}
		trap cleanup_and_rollback EXIT INT TERM

		# Preparation phase: snapshot the live DB, stage the restore, and verify the
		# live DB has not changed since the snapshot. Failures here never roll back
		# or touch the formal DB/WAL/SHM files.
		mkdir -p "$PRE_DIR"
		chmod 0700 "$PRE_DIR"
		BASE_DB_PRESENT=0
		if [ -f "$DB_PATH" ]; then
			BASE_DB_PRESENT=1
			sqlite3 "$DB_PATH" ".timeout 10000" ".backup '${PRE_DIR}/agent.db'"
			check_integrity "${PRE_DIR}/agent.db"
		fi
		sqlite3 "${RESTORE_SRC}/agent.db" ".timeout 10000" ".backup '${DB_PATH}.restoring'"
		check_integrity "${DB_PATH}.restoring"
		check_no_active_db_process "$DB_PATH"
		if [ "$BASE_DB_PRESENT" -eq 1 ]; then
			if [ ! -f "$DB_PATH" ]; then echo "error: live database disappeared after safety snapshot; refusing restore" >&2; exit 1; fi
			sqlite3 "$DB_PATH" ".timeout 10000" ".backup '${PRE_DIR}/agent.db.recheck'"
			if ! cmp -s "${PRE_DIR}/agent.db" "${PRE_DIR}/agent.db.recheck"; then echo "error: live database changed after safety snapshot; refusing restore" >&2; exit 1; fi
		else
			if [ -e "$DB_PATH" ]; then echo "error: live database appeared after safety snapshot; refusing restore" >&2; exit 1; fi
		fi

		# Formal replacement phase. Preserve the exact original DB and any existing
		# SQLite sidecars by rename; never unlink WAL/SHM as part of replacement.
		check_no_active_db_process "$DB_PATH"
		if [ -e "$DB_PATH" ]; then mv "$DB_PATH" "${PRE_DIR}/original-agent.db"; ORIG_DB_SAVED=1; DB_MODIFIED=1; fi
		if [ -e "${DB_PATH}-wal" ]; then mv "${DB_PATH}-wal" "${PRE_DIR}/original-agent.db-wal"; ORIG_WAL_SAVED=1; DB_MODIFIED=1; fi
		if [ -e "${DB_PATH}-shm" ]; then mv "${DB_PATH}-shm" "${PRE_DIR}/original-agent.db-shm"; ORIG_SHM_SAVED=1; DB_MODIFIED=1; fi
		mv "${DB_PATH}.restoring" "$DB_PATH"
		DB_MODIFIED=1
		check_integrity "$DB_PATH"

		if [ -f "${RESTORE_SRC}/artifacts.tar.gz" ]; then
			tar -C "$DATA_DIR" -xzf "${RESTORE_SRC}/artifacts.tar.gz"
		fi
		if [ -f "${RESTORE_SRC}/skills.tar.gz" ]; then
			tar -C "$DATA_DIR" -xzf "${RESTORE_SRC}/skills.tar.gz"
		fi

		DB_MODIFIED=0
		echo "Restore completed into ${DATA_DIR} (pre-restore backup at ${PRE_DIR}). Start new-agent and check /api/health."
		;;
esac
