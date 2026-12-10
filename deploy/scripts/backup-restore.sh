#!/bin/sh
# WAL-aware SQLite backup, verify, and restore helper for new-agent.
# Supports --dry-run so operators can inspect every command before touching disk.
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
  - Uses sqlite3 online ".backup" API (WAL-aware, safe while new-agent is running).
  - Never copy agent.db with plain cp while the service is running in WAL mode.
  - Stop new-agent BEFORE running restore so no open WAL handles conflict.
EOF
}

run_cmd() {
	if [ "$DRY_RUN" -eq 1 ]; then
		printf '[dry-run] %s\n' "$*"
	else
		"$@"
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

DB_PATH="${DATA_DIR}/agent.db"
ARTIFACTS_DIR="${DATA_DIR}/artifacts"
SKILLS_DIR="${DATA_DIR}/skills"

case "$ACTION" in
	backup)
		STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
		SNAP_DIR="${BACKUP_ROOT}/new-agent-${STAMP}"
		if [ "$DRY_RUN" -eq 0 ] && [ ! -f "$DB_PATH" ]; then
			echo "error: database not found at $DB_PATH" >&2
			exit 1
		fi
		run_cmd mkdir -p "$SNAP_DIR"
		# Online WAL-aware consistent SQLite snapshot (does not require stopping service).
		run_cmd sqlite3 "$DB_PATH" ".timeout 10000" ".backup '${SNAP_DIR}/agent.db'"
		# Verify snapshot integrity immediately.
		run_cmd sqlite3 "${SNAP_DIR}/agent.db" "PRAGMA integrity_check;"
		if [ -d "$ARTIFACTS_DIR" ] || [ "$DRY_RUN" -eq 1 ]; then
			run_cmd tar -C "$DATA_DIR" -czf "${SNAP_DIR}/artifacts.tar.gz" artifacts
		fi
		if [ -d "$SKILLS_DIR" ] || [ "$DRY_RUN" -eq 1 ]; then
			run_cmd tar -C "$DATA_DIR" -czf "${SNAP_DIR}/skills.tar.gz" skills
		fi
		if [ "$DRY_RUN" -eq 1 ]; then
			printf '[dry-run] (cd %s && sha256sum agent.db *.tar.gz > SHA256SUMS)\n' "$SNAP_DIR"
		else
			(
				cd "$SNAP_DIR"
				# shellcheck disable=SC2035
				sha256sum agent.db *.tar.gz 2>/dev/null > SHA256SUMS || sha256sum agent.db > SHA256SUMS
			)
		fi
		echo "Backup completed: ${SNAP_DIR}"
		;;

	verify)
		if [ "$DRY_RUN" -eq 0 ] && [ ! -f "${RESTORE_SRC}/agent.db" ]; then
			echo "error: snapshot database missing at ${RESTORE_SRC}/agent.db" >&2
			exit 1
		fi
		if [ "$DRY_RUN" -eq 1 ]; then
			printf '[dry-run] (cd %s && sha256sum -c SHA256SUMS)\n' "$RESTORE_SRC"
		elif [ -f "${RESTORE_SRC}/SHA256SUMS" ]; then
			(cd "$RESTORE_SRC" && sha256sum -c SHA256SUMS)
		fi
		run_cmd sqlite3 "${RESTORE_SRC}/agent.db" "PRAGMA integrity_check;"
		echo "Verification passed: ${RESTORE_SRC}"
		;;

	restore)
		if [ "$DRY_RUN" -eq 0 ] && [ ! -f "${RESTORE_SRC}/agent.db" ]; then
			echo "error: snapshot database missing at ${RESTORE_SRC}/agent.db" >&2
			exit 1
		fi
		echo "REMINDER: Ensure new-agent service is STOPPED before restoring."
		PRE_DIR="${DATA_DIR}.pre-restore-$(date -u +%Y%m%dT%H%M%SZ)"
		run_cmd mkdir -p "$DATA_DIR"
		if [ -f "$DB_PATH" ] || [ "$DRY_RUN" -eq 1 ]; then
			run_cmd mkdir -p "$PRE_DIR"
			run_cmd cp -a "$DB_PATH" "${PRE_DIR}/agent.db"
		fi
		# Remove stale WAL/SHM sidecars so SQLite opens the restored snapshot cleanly.
		run_cmd rm -f "${DB_PATH}-wal" "${DB_PATH}-shm"
		run_cmd cp -p "${RESTORE_SRC}/agent.db" "$DB_PATH"
		run_cmd sqlite3 "$DB_PATH" "PRAGMA integrity_check;"
		if [ -f "${RESTORE_SRC}/artifacts.tar.gz" ] || [ "$DRY_RUN" -eq 1 ]; then
			run_cmd tar -C "$DATA_DIR" -xzf "${RESTORE_SRC}/artifacts.tar.gz"
		fi
		if [ -f "${RESTORE_SRC}/skills.tar.gz" ] || [ "$DRY_RUN" -eq 1 ]; then
			run_cmd tar -C "$DATA_DIR" -xzf "${RESTORE_SRC}/skills.tar.gz"
		fi
		echo "Restore completed into ${DATA_DIR}. Start new-agent and check /api/health."
		;;
esac
