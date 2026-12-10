#!/bin/sh
# Safe Alpine Linux ARM64 restore script for new-agent (OpenRC).
# Validates architecture, root, backup checksums (when present), snapshots current state,
# restores SQLite DB and optional env/artifacts with strict permissions, and rolls back on failure.
#
# UNTESTED ON PHYSICAL RASPBERRY PI 5 HARDWARE.

set -eu

BACKUP_DIR=""
DATA_DIR="/var/lib/new-agent/data"
ENV_FILE="/etc/new-agent/new-agent.env"
SERVICE_USER="newagent"
SERVICE_GROUP="newagent"
SAFETY_ROOT="/var/backups/new-agent"
RESTORE_ENV=0
DRY_RUN=0
ALLOW_NON_ARM64=0

usage() {
	cat <<'EOF'
Usage:
  restore-alpine-arm64.sh --backup-dir DIR [options]

Options:
  --backup-dir DIR      Backup directory containing agent.db (and optional SHA256SUMS, new-agent.env, artifacts/)
  --restore-env         Also restore new-agent.env from backup (enforces mode 0600)
  --allow-non-arm64     Allow dry-run/testing on non-aarch64 hosts
  --dry-run             Validate backup and print planned restore steps without modifying host state
  -h, --help            Show this help
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
		--backup-dir) BACKUP_DIR="$2"; shift 2 ;;
		--restore-env) RESTORE_ENV=1; shift ;;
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
if [ -z "$BACKUP_DIR" ]; then
	echo "error: --backup-dir is required" >&2
	usage >&2
	exit 2
fi
if [ "$DRY_RUN" -ne 1 ] && [ "$(id -u)" -ne 0 ]; then
	echo "error: restore-alpine-arm64.sh must be run as root" >&2
	exit 1
fi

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
	(cd "$src_dir" && sha256sum -c SHA256SUMS)
	chk="$(sqlite3 "${src_dir}/agent.db" "PRAGMA integrity_check;" | head -n 1)"
	if [ "$chk" != "ok" ]; then
		echo "error: backup database failed integrity check (${chk:-empty})" >&2
		return 1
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
verify_backup_manifest "$BACKUP_DIR"

MAINT_LOCK="${DATA_DIR}/.maintenance.lock"
if [ "$DRY_RUN" -eq 1 ]; then
	if [ -e "$MAINT_LOCK" ]; then
		echo "error: maintenance lock already active at ${MAINT_LOCK}" >&2
		exit 1
	fi
	if [ -f "${DATA_DIR}/agent.db" ]; then
		check_no_active_db_process "${DATA_DIR}/agent.db"
	fi
	cat <<EOF
[dry-run] restore-alpine-arm64.sh plan
  arch:        $ARCH
  backup_dir:  $BACKUP_DIR (strict SHA256SUMS + agent.db + PRAGMA integrity_check ok)
  target_db:   ${DATA_DIR}/agent.db
  restore_env: $RESTORE_ENV (target: $ENV_FILE mode 0600 root:root)
  locking:     exclusive ${MAINT_LOCK} (prevents OpenRC restart) + pre-stage & pre-replace active-process recheck
  safety_dir:  ${SAFETY_ROOT}/pre-restore-<timestamp> (WAL-safe sqlite3 .backup snapshot & automatic rollback)
EOF
	exit 0
fi

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
SAFETY_DIR="${SAFETY_ROOT}/pre-restore-${STAMP}"
mkdir -p "$SAFETY_DIR" "$DATA_DIR"
chmod 0700 "$SAFETY_DIR"

# Acquire exclusive maintenance lock BEFORE stopping service so OpenRC start_pre() refuses restart.
if ! (set -C; printf 'pid=%s\nstarted=%s\n' "$$" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$MAINT_LOCK") 2>/dev/null; then
	echo "error: failed to acquire exclusive maintenance lock at ${MAINT_LOCK}" >&2
	exit 1
fi

SERVICE_WAS_RUNNING=0
if command -v rc-service >/dev/null 2>&1 && rc-service new-agent status >/dev/null 2>&1; then
	SERVICE_WAS_RUNNING=1
	rc-service new-agent stop
fi

ROLLBACK_NEEDED=1
rollback() {
	if [ "$ROLLBACK_NEEDED" -eq 1 ]; then
		echo "warning: restore failed; rolling back from ${SAFETY_DIR}" >&2
		rm -f "${DATA_DIR}/agent.db.restoring"
		if [ -f "${SAFETY_DIR}/agent.db" ]; then
			rm -f "${DATA_DIR}/agent.db-wal" "${DATA_DIR}/agent.db-shm"
			if sqlite3 "${SAFETY_DIR}/agent.db" ".timeout 10000" ".backup '${DATA_DIR}/agent.db.rollback'" >/dev/null 2>&1; then
				chown "${SERVICE_USER}:${SERVICE_GROUP}" "${DATA_DIR}/agent.db.rollback" || true
				chmod 0640 "${DATA_DIR}/agent.db.rollback" || true
				mv -f "${DATA_DIR}/agent.db.rollback" "${DATA_DIR}/agent.db" || true
			fi
		fi
		if [ "$RESTORE_ENV" -eq 1 ] && [ -f "${SAFETY_DIR}/new-agent.env" ]; then
			install -m 0600 -o root -g root "${SAFETY_DIR}/new-agent.env" "$ENV_FILE" || true
		fi
	fi
	rm -f "$MAINT_LOCK"
	if [ "$ROLLBACK_NEEDED" -eq 1 ] && [ "$SERVICE_WAS_RUNNING" -eq 1 ] && command -v rc-service >/dev/null 2>&1; then
		rc-service new-agent start >/dev/null 2>&1 || true
	fi
}
trap rollback EXIT INT TERM

check_no_active_db_process "${DATA_DIR}/agent.db"

if [ -f "${DATA_DIR}/agent.db" ]; then
	sqlite3 "${DATA_DIR}/agent.db" ".timeout 10000" ".backup '${SAFETY_DIR}/agent.db'"
	safety_chk="$(sqlite3 "${SAFETY_DIR}/agent.db" "PRAGMA integrity_check;" | head -n 1)"
	if [ "$safety_chk" != "ok" ]; then
		echo "error: pre-restore safety snapshot failed integrity check (${safety_chk:-empty})" >&2
		exit 1
	fi
fi
if [ -f "$ENV_FILE" ] && [ ! -L "$ENV_FILE" ]; then
	cp -p "$ENV_FILE" "${SAFETY_DIR}/new-agent.env"
	chmod 0600 "${SAFETY_DIR}/new-agent.env"
fi

# Stage a clean self-contained SQLite file and verify integrity BEFORE replacing live DB.
sqlite3 "${BACKUP_DIR}/agent.db" ".timeout 10000" ".backup '${DATA_DIR}/agent.db.restoring'"
chk="$(sqlite3 "${DATA_DIR}/agent.db.restoring" "PRAGMA integrity_check;" | head -n 1)"
if [ "$chk" != "ok" ]; then
	echo "error: staged restored database failed integrity check (${chk:-empty})" >&2
	exit 1
fi
chown "${SERVICE_USER}:${SERVICE_GROUP}" "${DATA_DIR}/agent.db.restoring"
chmod 0640 "${DATA_DIR}/agent.db.restoring"

# Immediately re-verify no active DB process right before replacing live agent.db.
check_no_active_db_process "${DATA_DIR}/agent.db"

rm -f "${DATA_DIR}/agent.db-wal" "${DATA_DIR}/agent.db-shm"
mv -f "${DATA_DIR}/agent.db.restoring" "${DATA_DIR}/agent.db"
chk="$(sqlite3 "${DATA_DIR}/agent.db" "PRAGMA integrity_check;" | head -n 1)"
if [ "$chk" != "ok" ]; then
	echo "error: restored database failed integrity check (${chk:-empty})" >&2
	exit 1
fi

if [ -d "${BACKUP_DIR}/artifacts" ]; then
	mkdir -p "${DATA_DIR}/artifacts"
	cp -R "${BACKUP_DIR}/artifacts/." "${DATA_DIR}/artifacts/"
	chown -R "${SERVICE_USER}:${SERVICE_GROUP}" "${DATA_DIR}/artifacts"
fi

if [ "$RESTORE_ENV" -eq 1 ] && [ -f "${BACKUP_DIR}/new-agent.env" ]; then
	if [ -L "$ENV_FILE" ]; then
		echo "error: refusing to restore over symlinked env file $ENV_FILE" >&2
		exit 1
	fi
	install -m 0600 -o root -g root "${BACKUP_DIR}/new-agent.env" "$ENV_FILE"
fi

rm -f "$MAINT_LOCK"
if [ "$SERVICE_WAS_RUNNING" -eq 1 ] && command -v rc-service >/dev/null 2>&1; then
	rc-service new-agent start
fi

ROLLBACK_NEEDED=0
echo "restore completed successfully (pre-restore snapshot saved in $SAFETY_DIR)"
