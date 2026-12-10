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

if [ "$DRY_RUN" -eq 1 ]; then
	cat <<EOF
[dry-run] restore-alpine-arm64.sh plan
  arch:        $ARCH
  backup_dir:  $BACKUP_DIR
  target_db:   ${DATA_DIR}/agent.db
  restore_env: $RESTORE_ENV (target: $ENV_FILE mode 0600)
  safety_dir:  ${SAFETY_ROOT}/pre-restore-<timestamp> (automatic rollback on failure)
EOF
	if [ -f "${BACKUP_DIR}/SHA256SUMS" ]; then
		(cd "$BACKUP_DIR" && sha256sum -c SHA256SUMS)
	fi
	exit 0
fi

if [ ! -f "${BACKUP_DIR}/agent.db" ]; then
	echo "error: backup database not found at ${BACKUP_DIR}/agent.db" >&2
	exit 1
fi
if [ -f "${BACKUP_DIR}/SHA256SUMS" ]; then
	(cd "$BACKUP_DIR" && sha256sum -c SHA256SUMS)
fi

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
SAFETY_DIR="${SAFETY_ROOT}/pre-restore-${STAMP}"
mkdir -p "$SAFETY_DIR"
chmod 0700 "$SAFETY_DIR"

SERVICE_WAS_RUNNING=0
if command -v rc-service >/dev/null 2>&1 && rc-service new-agent status >/dev/null 2>&1; then
	SERVICE_WAS_RUNNING=1
	rc-service new-agent stop
fi

if [ -f "${DATA_DIR}/agent.db" ]; then
	cp -p "${DATA_DIR}/agent.db" "${SAFETY_DIR}/agent.db"
fi
if [ -f "$ENV_FILE" ]; then
	cp -p "$ENV_FILE" "${SAFETY_DIR}/new-agent.env"
	chmod 0600 "${SAFETY_DIR}/new-agent.env"
fi

ROLLBACK_NEEDED=1
rollback() {
	if [ "$ROLLBACK_NEEDED" -ne 1 ]; then
		return
	fi
	echo "warning: restore failed; rolling back from ${SAFETY_DIR}" >&2
	if [ -f "${SAFETY_DIR}/agent.db" ]; then
		cp -p "${SAFETY_DIR}/agent.db" "${DATA_DIR}/agent.db"
		chown "${SERVICE_USER}:${SERVICE_GROUP}" "${DATA_DIR}/agent.db" || true
		chmod 0640 "${DATA_DIR}/agent.db" || true
	fi
	if [ "$RESTORE_ENV" -eq 1 ] && [ -f "${SAFETY_DIR}/new-agent.env" ]; then
		cp -p "${SAFETY_DIR}/new-agent.env" "$ENV_FILE"
		chmod 0600 "$ENV_FILE" || true
	fi
	if [ "$SERVICE_WAS_RUNNING" -eq 1 ] && command -v rc-service >/dev/null 2>&1; then
		rc-service new-agent start >/dev/null 2>&1 || true
	fi
}
trap rollback EXIT INT TERM

mkdir -p "$DATA_DIR"
rm -f "${DATA_DIR}/agent.db-wal" "${DATA_DIR}/agent.db-shm"
cp "${BACKUP_DIR}/agent.db" "${DATA_DIR}/agent.db.restoring"
chown "${SERVICE_USER}:${SERVICE_GROUP}" "${DATA_DIR}/agent.db.restoring"
chmod 0640 "${DATA_DIR}/agent.db.restoring"
mv -f "${DATA_DIR}/agent.db.restoring" "${DATA_DIR}/agent.db"

if [ -d "${BACKUP_DIR}/artifacts" ]; then
	mkdir -p "${DATA_DIR}/artifacts"
	cp -R "${BACKUP_DIR}/artifacts/." "${DATA_DIR}/artifacts/"
	chown -R "${SERVICE_USER}:${SERVICE_GROUP}" "${DATA_DIR}/artifacts"
fi

if [ "$RESTORE_ENV" -eq 1 ] && [ -f "${BACKUP_DIR}/new-agent.env" ]; then
	install -m 0600 -o root -g root "${BACKUP_DIR}/new-agent.env" "$ENV_FILE"
fi

if [ "$SERVICE_WAS_RUNNING" -eq 1 ] && command -v rc-service >/dev/null 2>&1; then
	rc-service new-agent start
fi

ROLLBACK_NEEDED=0
echo "restore completed successfully (pre-restore snapshot saved in $SAFETY_DIR)"
