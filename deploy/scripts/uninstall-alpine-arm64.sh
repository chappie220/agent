#!/bin/sh
# Safe, idempotent Alpine Linux ARM64 uninstaller for new-agent (OpenRC).
# Retains all user data (/var/lib/new-agent), config (/etc/new-agent), and logs by default.
# User data is NEVER removed unless BOTH --purge-data AND --confirm-purge are explicitly passed.
#
# UNTESTED ON PHYSICAL RASPBERRY PI 5 HARDWARE.

set -eu

TARGET_BIN="/usr/local/bin/new-agent"
TARGET_INITD="/etc/init.d/new-agent"
TARGET_CONFD="/etc/conf.d/new-agent"
ENV_DIR="/etc/new-agent"
DATA_ROOT="/var/lib/new-agent"
LOG_DIR="/var/log/new-agent"

PURGE_DATA=0
CONFIRM_PURGE=0
DRY_RUN=0

usage() {
	cat <<'EOF'
Usage:
  uninstall-alpine-arm64.sh [options]

Options:
  --dry-run        Print planned uninstall actions without modifying the host
  --purge-data     Request removal of /var/lib/new-agent, /etc/new-agent, and /var/log/new-agent
  --confirm-purge  Explicit confirmation required together with --purge-data
  -h, --help       Show this help

By default, uninstall retains all SQLite databases, workspace files, artifacts, and /etc/new-agent config.
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
		--dry-run) DRY_RUN=1; shift ;;
		--purge-data) PURGE_DATA=1; shift ;;
		--confirm-purge) CONFIRM_PURGE=1; shift ;;
		-h|--help) usage; exit 0 ;;
		*) echo "error: unknown option: $1" >&2; usage >&2; exit 2 ;;
	esac
done

if [ "$PURGE_DATA" -eq 1 ] && [ "$CONFIRM_PURGE" -ne 1 ]; then
	echo "error: --purge-data requires explicit --confirm-purge to delete user data" >&2
	exit 2
fi
if [ "$DRY_RUN" -ne 1 ] && [ "$(id -u)" -ne 0 ]; then
	echo "error: uninstall-alpine-arm64.sh must be run as root" >&2
	exit 1
fi

if [ "$DRY_RUN" -eq 1 ]; then
	cat <<EOF
[dry-run] uninstall-alpine-arm64.sh plan
  stop/disable: OpenRC service new-agent
  remove:       $TARGET_BIN, $TARGET_INITD, $TARGET_CONFD
  user_data:    $( [ "$PURGE_DATA" -eq 1 ] && echo "PURGE $DATA_ROOT, $ENV_DIR, $LOG_DIR (explicit --purge-data --confirm-purge)" || echo "RETAINED ($DATA_ROOT, $ENV_DIR, $LOG_DIR preserved)" )
EOF
	exit 0
fi

if command -v rc-service >/dev/null 2>&1; then
	rc-service new-agent stop >/dev/null 2>&1 || true
fi
if command -v rc-update >/dev/null 2>&1; then
	rc-update del new-agent default >/dev/null 2>&1 || true
fi

rm -f "$TARGET_BIN" "$TARGET_INITD" "$TARGET_CONFD"

if [ "$PURGE_DATA" -eq 1 ] && [ "$CONFIRM_PURGE" -eq 1 ]; then
	rm -rf "$DATA_ROOT" "$ENV_DIR" "$LOG_DIR"
	echo "uninstalled new-agent and purged data/config/logs as explicitly requested"
else
	echo "uninstalled new-agent binary and OpenRC service; preserved user data in $DATA_ROOT and config in $ENV_DIR"
fi
