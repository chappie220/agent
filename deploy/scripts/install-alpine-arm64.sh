#!/bin/sh
# Safe, idempotent Alpine Linux ARM64 installer for new-agent (OpenRC).
# Validates architecture, root privileges, SHA-256 checksum, and 0600 secret permissions.
# Creates backups before modifying existing files and rolls back automatically on failure.
# Never deletes user data.
#
# UNTESTED ON PHYSICAL RASPBERRY PI 5 HARDWARE.

set -eu

BINARY="./bin/new-agent-linux-arm64"
CHECKSUMS="./SHA256SUMS"
INITD_SRC="./deploy/openrc/new-agent.initd"
CONFD_SRC="./deploy/openrc/new-agent.confd"
ENV_EXAMPLE="./deploy/systemd/new-agent.env.example"

TARGET_BIN="/usr/local/bin/new-agent"
TARGET_INITD="/etc/init.d/new-agent"
TARGET_CONFD="/etc/conf.d/new-agent"
ENV_DIR="/etc/new-agent"
ENV_FILE="/etc/new-agent/new-agent.env"
DATA_DIR="/var/lib/new-agent/data"
WORKSPACE_DIR="/var/lib/new-agent/workspace"
LOG_DIR="/var/log/new-agent"
BACKUP_ROOT="/var/backups/new-agent"
SERVICE_USER="newagent"
SERVICE_GROUP="newagent"

DRY_RUN=0
ALLOW_NON_ARM64=0
ENABLE_SERVICE=1

usage() {
	cat <<'EOF'
Usage:
  install-alpine-arm64.sh [options]

Options:
  --binary PATH         Path to prebuilt new-agent-linux-arm64 binary (default: ./bin/new-agent-linux-arm64)
  --checksums PATH      Path to SHA256SUMS file (default: ./SHA256SUMS)
  --initd PATH          Path to OpenRC init script (default: ./deploy/openrc/new-agent.initd)
  --confd PATH          Path to OpenRC conf.d file (default: ./deploy/openrc/new-agent.confd)
  --env-example PATH    Path to secret-free env template (default: ./deploy/systemd/new-agent.env.example)
  --backup-dir DIR      Backup root directory (default: /var/backups/new-agent)
  --no-enable           Install files without enabling/starting OpenRC service
  --allow-non-arm64     Allow dry-run/testing on non-aarch64 hosts
  --dry-run             Validate inputs and print planned operations without modifying the host
  -h, --help            Show this help
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
		--binary) BINARY="$2"; shift 2 ;;
		--checksums) CHECKSUMS="$2"; shift 2 ;;
		--initd) INITD_SRC="$2"; shift 2 ;;
		--confd) CONFD_SRC="$2"; shift 2 ;;
		--env-example) ENV_EXAMPLE="$2"; shift 2 ;;
		--backup-dir) BACKUP_ROOT="$2"; shift 2 ;;
		--no-enable) ENABLE_SERVICE=0; shift ;;
		--allow-non-arm64) ALLOW_NON_ARM64=1; shift ;;
		--dry-run) DRY_RUN=1; shift ;;
		-h|--help) usage; exit 0 ;;
		*) echo "error: unknown option: $1" >&2; usage >&2; exit 2 ;;
	esac
done

ARCH="$(uname -m)"
if [ "$ARCH" != "aarch64" ] && [ "$ALLOW_NON_ARM64" -ne 1 ]; then
	echo "error: expected aarch64 architecture, found ${ARCH} (pass --allow-non-arm64 only for non-target dry runs)" >&2
	exit 1
fi

if [ "$DRY_RUN" -ne 1 ] && [ "$(id -u)" -ne 0 ]; then
	echo "error: install-alpine-arm64.sh must be run as root" >&2
	exit 1
fi

verify_checksum() {
	bin_path="$1"
	sum_file="$2"
	if [ ! -f "$bin_path" ]; then
		echo "error: binary not found: $bin_path" >&2
		exit 1
	fi
	if [ ! -f "$sum_file" ]; then
		echo "error: checksum file not found: $sum_file" >&2
		exit 1
	fi
	base="$(basename "$bin_path")"
	expected="$(awk -v b="$base" '{f=$2; sub(/^.*\//, "", f); if (f == b) {print $1; exit}}' "$sum_file")"
	if [ -z "$expected" ]; then
		echo "error: no checksum entry for $base in $sum_file" >&2
		exit 1
	fi
	actual="$(sha256sum "$bin_path" | awk '{print $1}')"
	if [ "$actual" != "$expected" ]; then
		echo "error: SHA-256 mismatch for $bin_path (expected $expected, got $actual)" >&2
		exit 1
	fi
	echo "verified SHA-256 for $base ($actual)"
}

if [ "$DRY_RUN" -eq 1 ]; then
	cat <<EOF
[dry-run] install-alpine-arm64.sh plan
  arch:          $ARCH
  binary:        $BINARY -> $TARGET_BIN (mode 0755)
  checksums:     $CHECKSUMS (verified before install)
  initd:         $INITD_SRC -> $TARGET_INITD (mode 0755)
  confd:         $CONFD_SRC -> $TARGET_CONFD (mode 0644)
  env_file:      $ENV_FILE (mode 0600, owned by root:root; preserved if already present)
  data_dir:      $DATA_DIR (mode 0750, owned by ${SERVICE_USER}:${SERVICE_GROUP}; never deleted)
  workspace_dir: $WORKSPACE_DIR (mode 0750, owned by ${SERVICE_USER}:${SERVICE_GROUP})
  log_dir:       $LOG_DIR (mode 0750, owned by ${SERVICE_USER}:${SERVICE_GROUP})
  backup_root:   $BACKUP_ROOT
  enable_svc:    $ENABLE_SERVICE
EOF
	if [ -f "$BINARY" ] && [ -f "$CHECKSUMS" ]; then
		verify_checksum "$BINARY" "$CHECKSUMS"
	fi
	exit 0
fi

verify_checksum "$BINARY" "$CHECKSUMS"

for req_file in "$INITD_SRC" "$CONFD_SRC" "$ENV_EXAMPLE"; do
	if [ ! -f "$req_file" ]; then
		echo "error: required file not found: $req_file" >&2
		exit 1
	fi
done

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
BACKUP_DIR="${BACKUP_ROOT}/install-${STAMP}"
INSTALLED_BIN_BACKUP=""
INSTALLED_INITD_BACKUP=""
INSTALLED_CONFD_BACKUP=""
ROLLBACK_NEEDED=1

rollback() {
	if [ "$ROLLBACK_NEEDED" -ne 1 ]; then
		return
	fi
	echo "warning: installation failed; rolling back modified files from ${BACKUP_DIR}" >&2
	if [ -n "$INSTALLED_BIN_BACKUP" ] && [ -f "$INSTALLED_BIN_BACKUP" ]; then
		cp -p "$INSTALLED_BIN_BACKUP" "$TARGET_BIN" || true
		chmod 0755 "$TARGET_BIN" || true
	fi
	if [ -n "$INSTALLED_INITD_BACKUP" ] && [ -f "$INSTALLED_INITD_BACKUP" ]; then
		cp -p "$INSTALLED_INITD_BACKUP" "$TARGET_INITD" || true
		chmod 0755 "$TARGET_INITD" || true
	fi
	if [ -n "$INSTALLED_CONFD_BACKUP" ] && [ -f "$INSTALLED_CONFD_BACKUP" ]; then
		cp -p "$INSTALLED_CONFD_BACKUP" "$TARGET_CONFD" || true
		chmod 0644 "$TARGET_CONFD" || true
	fi
}
trap rollback EXIT INT TERM

mkdir -p "$BACKUP_DIR"
chmod 0700 "$BACKUP_DIR"

if [ -f "$TARGET_BIN" ]; then
	INSTALLED_BIN_BACKUP="${BACKUP_DIR}/new-agent.prev"
	cp -p "$TARGET_BIN" "$INSTALLED_BIN_BACKUP"
fi
if [ -f "$TARGET_INITD" ]; then
	INSTALLED_INITD_BACKUP="${BACKUP_DIR}/new-agent.initd.prev"
	cp -p "$TARGET_INITD" "$INSTALLED_INITD_BACKUP"
fi
if [ -f "$TARGET_CONFD" ]; then
	INSTALLED_CONFD_BACKUP="${BACKUP_DIR}/new-agent.confd.prev"
	cp -p "$TARGET_CONFD" "$INSTALLED_CONFD_BACKUP"
fi
if [ -f "$ENV_FILE" ]; then
	cp -p "$ENV_FILE" "${BACKUP_DIR}/new-agent.env.prev"
	chmod 0600 "${BACKUP_DIR}/new-agent.env.prev"
fi
if [ -f "${DATA_DIR}/agent.db" ]; then
	if command -v sqlite3 >/dev/null 2>&1; then
		sqlite3 "${DATA_DIR}/agent.db" ".backup '${BACKUP_DIR}/agent.db.prev'"
	else
		cp -p "${DATA_DIR}/agent.db" "${BACKUP_DIR}/agent.db.prev"
	fi
fi

# Idempotent service group/user creation.
if ! getent group "$SERVICE_GROUP" >/dev/null 2>&1; then
	addgroup -S "$SERVICE_GROUP"
fi
if ! getent passwd "$SERVICE_USER" >/dev/null 2>&1; then
	adduser -S -D -H -h /var/lib/new-agent -s /sbin/nologin -G "$SERVICE_GROUP" "$SERVICE_USER"
fi

install -d -m 0750 -o root -g "$SERVICE_GROUP" "$ENV_DIR"
install -d -m 0750 -o "$SERVICE_USER" -g "$SERVICE_GROUP" /var/lib/new-agent "$DATA_DIR" "$WORKSPACE_DIR" "$LOG_DIR"

# Install binary atomically.
cp "$BINARY" "${TARGET_BIN}.new"
chown root:root "${TARGET_BIN}.new"
chmod 0755 "${TARGET_BIN}.new"
mv -f "${TARGET_BIN}.new" "$TARGET_BIN"

install -m 0755 -o root -g root "$INITD_SRC" "$TARGET_INITD"
if [ ! -f "$TARGET_CONFD" ]; then
	install -m 0644 -o root -g root "$CONFD_SRC" "$TARGET_CONFD"
fi
if [ ! -f "$ENV_FILE" ]; then
	install -m 0600 -o root -g root "$ENV_EXAMPLE" "$ENV_FILE"
	echo "created template env file at $ENV_FILE (mode 0600); edit secrets before starting service"
else
	chmod 0600 "$ENV_FILE"
	chown root:root "$ENV_FILE"
	echo "preserved existing env file at $ENV_FILE (enforced mode 0600)"
fi

if [ "$ENABLE_SERVICE" -eq 1 ] && command -v rc-update >/dev/null 2>&1; then
	rc-update add new-agent default >/dev/null 2>&1 || true
fi

ROLLBACK_NEEDED=0
echo "install completed successfully (backup saved in $BACKUP_DIR)"
echo "next: edit $ENV_FILE (chmod 0600) and run: rc-service new-agent start"
