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
	target_path="$1"
	sum_file="$2"
	if [ ! -f "$target_path" ] || [ -L "$target_path" ]; then
		echo "error: required artifact missing or symlinked: $target_path" >&2
		exit 1
	fi
	if [ ! -f "$sum_file" ] || [ -L "$sum_file" ]; then
		echo "error: checksum file missing or symlinked: $sum_file" >&2
		exit 1
	fi
	rel_target="${target_path#./}"
	base="$(basename "$target_path")"
	expected="$(awk -v rel="$rel_target" -v b="$base" '
		/^[ \t]*$/ { next }
		{
			h = tolower(substr($0, 1, 64))
			sep = substr($0, 65, 2)
			f = substr($0, 67)
			if (length(h) != 64 || h !~ /^[0-9a-f]+$/ || sep != "  " || f == "" || f ~ /[ \t\r\n]/) {
				printf("error: malformed checksum line %d\n", NR) > "/dev/stderr"
				exit 2
			}
			sub(/^\.\//, "", f)
			if (f == "" || substr(f, 1, 1) == "/" || f == ".." || substr(f, 1, 3) == "../" || index(f, "/../") > 0 || (length(f) >= 3 && substr(f, length(f) - 2) == "/..")) {
				printf("error: unsafe path %s on checksum line %d\n", f, NR) > "/dev/stderr"
				exit 2
			}
			if (seen_path[f]++) {
				printf("error: duplicate checksum path %s\n", f) > "/dev/stderr"
				exit 4
			}
			if (f == rel) {
				exact_matches++
				exact_hash = h
			}
			fb = f
			sub(/^.*\//, "", fb)
			if (fb == b) {
				base_matches++
				base_hash = h
			}
		}
		END {
			if (exact_matches == 1) {
				print exact_hash
				exit 0
			}
			if (exact_matches > 1) {
				printf("error: duplicate checksum entries for %s\n", rel) > "/dev/stderr"
				exit 4
			}
			if (base_matches == 1) {
				print base_hash
				exit 0
			}
			if (base_matches > 1) {
				printf("error: ambiguous basename checksum entries for %s\n", b) > "/dev/stderr"
				exit 4
			}
			exit 3
		}
	' "$sum_file")" || {
		echo "error: no unique valid checksum entry for $target_path in $sum_file" >&2
		exit 1
	}
	actual="$(sha256sum "$target_path" | awk '{print tolower($1)}')"
	if [ "$actual" != "$expected" ]; then
		echo "error: SHA-256 mismatch for $target_path (expected $expected, got $actual)" >&2
		exit 1
	fi
	echo "verified SHA-256 for $rel_target ($actual)"
}

verify_required_artifacts() {
	verify_checksum "$BINARY" "$CHECKSUMS"
	verify_checksum "$INITD_SRC" "$CHECKSUMS"
	verify_checksum "$CONFD_SRC" "$CHECKSUMS"
	verify_checksum "$ENV_EXAMPLE" "$CHECKSUMS"
}

gen_random_hex() {
	bytes="$1"
	if command -v openssl >/dev/null 2>&1; then
		openssl rand -hex "$bytes"
	else
		od -An -tx1 -N "$bytes" /dev/urandom | tr -d ' \n'
	fi
}

backup_sqlite_wal_safe() {
	src_db="$1"
	dest_db="$2"
	if ! command -v sqlite3 >/dev/null 2>&1; then
		echo "error: sqlite3 is required for WAL-safe backup before modifying an existing installation (apk add sqlite); refusing raw main-db cp fallback" >&2
		return 1
	fi
	sqlite3 "$src_db" ".timeout 10000" ".backup '${dest_db}'"
	chk="$(sqlite3 "$dest_db" "PRAGMA integrity_check;" | head -n 1)"
	if [ "$chk" != "ok" ]; then
		echo "error: SQLite backup integrity check failed (${chk:-empty})" >&2
		return 1
	fi
	return 0
}

if [ "$DRY_RUN" -eq 1 ]; then
	# Dry-run MUST verify binary, OpenRC/env templates, and SHA256SUMS entries exist and match; fail closed if absent.
	verify_required_artifacts
	cat <<EOF
[dry-run] install-alpine-arm64.sh plan
  arch:          $ARCH
  binary:        $BINARY -> $TARGET_BIN (mode 0755, SHA-256 verified)
  checksums:     $CHECKSUMS (verified binary + initd + confd + env.example)
  initd:         $INITD_SRC -> $TARGET_INITD (mode 0755, SHA-256 verified)
  confd:         $CONFD_SRC -> $TARGET_CONFD (mode 0644, SHA-256 verified)
  env_file:      $ENV_FILE (mode 0600, root:root; template SHA-256 verified; generates secure random pairing/signing secrets on first install; preserved if already present)
  data_dir:      $DATA_DIR (mode 0750, owned by ${SERVICE_USER}:${SERVICE_GROUP}; never deleted)
  workspace_dir: $WORKSPACE_DIR (mode 0750, owned by ${SERVICE_USER}:${SERVICE_GROUP})
  log_dir:       $LOG_DIR (mode 0750, owned by ${SERVICE_USER}:${SERVICE_GROUP})
  backup_root:   $BACKUP_ROOT (WAL-safe sqlite3 online .backup)
  enable_svc:    $ENABLE_SERVICE
EOF
	exit 0
fi

verify_required_artifacts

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
	backup_sqlite_wal_safe "${DATA_DIR}/agent.db" "${BACKUP_DIR}/agent.db.prev"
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
if [ -L "$ENV_FILE" ]; then
	echo "error: refusing to overwrite or use symlinked env file $ENV_FILE" >&2
	exit 1
fi
if [ ! -f "$ENV_FILE" ]; then
	# Generate cryptographically secure unique pairing code and signing secret on first install
	# without printing secrets to stdout/stderr.
	(
		umask 077
		gen_pair="$(gen_random_hex 12)"
		gen_auth="$(gen_random_hex 32)"
		if [ "${#gen_pair}" -lt 24 ] || [ "${#gen_auth}" -lt 64 ]; then
			echo "error: failed to generate cryptographically random credentials" >&2
			exit 1
		fi
		tmp_env="${ENV_FILE}.tmp.$$"
		cp "$ENV_EXAMPLE" "$tmp_env"
		printf '\n# Auto-generated cryptographically secure first-install credentials (mode 0600)\n' >> "$tmp_env"
		printf 'NEW_AGENT_PAIRING_CODE=%s\n' "$gen_pair" >> "$tmp_env"
		printf 'NEW_AGENT_AUTH_SECRET=%s\n' "$gen_auth" >> "$tmp_env"
		chown root:root "$tmp_env"
		chmod 0600 "$tmp_env"
		mv -f "$tmp_env" "$ENV_FILE"
	)
	echo "created $ENV_FILE (mode 0600) with cryptographically generated pairing code and auth secret (not logged)"
	echo "retrieve pairing code as root: grep '^NEW_AGENT_PAIRING_CODE=' $ENV_FILE"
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
