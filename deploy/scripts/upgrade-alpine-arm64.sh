#!/bin/sh
# Safe, idempotent Alpine Linux ARM64 upgrader for new-agent (OpenRC).
# Validates architecture, root, and SHA-256 checksum; backs up DB, binary, and config;
# swaps binary atomically; verifies /api/health; rolls back automatically on failure.
#
# UNTESTED ON PHYSICAL RASPBERRY PI 5 HARDWARE.

set -eu

BINARY="./bin/new-agent-linux-arm64"
CHECKSUMS="./SHA256SUMS"
TARGET_BIN="/usr/local/bin/new-agent"
ENV_FILE="/etc/new-agent/new-agent.env"
DATA_DIR="/var/lib/new-agent/data"
BACKUP_ROOT="/var/backups/new-agent"
HEALTH_URL="http://127.0.0.1:8080/api/health"
HEALTH_TIMEOUT=20

DRY_RUN=0
ALLOW_NON_ARM64=0

usage() {
	cat <<'EOF'
Usage:
  upgrade-alpine-arm64.sh [options]

Options:
  --binary PATH         Path to new prebuilt new-agent-linux-arm64 binary (default: ./bin/new-agent-linux-arm64)
  --checksums PATH      Path to SHA256SUMS file (default: ./SHA256SUMS)
  --backup-dir DIR      Backup root directory (default: /var/backups/new-agent)
  --health-url URL      Local health endpoint to verify after restart (default: http://127.0.0.1:8080/api/health)
  --allow-non-arm64     Allow dry-run/testing on non-aarch64 hosts
  --dry-run             Validate inputs and print planned upgrade steps without modifying the host
  -h, --help            Show this help
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
		--binary) BINARY="$2"; shift 2 ;;
		--checksums) CHECKSUMS="$2"; shift 2 ;;
		--backup-dir) BACKUP_ROOT="$2"; shift 2 ;;
		--health-url) HEALTH_URL="$2"; shift 2 ;;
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
if [ "$DRY_RUN" -ne 1 ] && [ "$(id -u)" -ne 0 ]; then
	echo "error: upgrade-alpine-arm64.sh must be run as root" >&2
	exit 1
fi

verify_checksum() {
	bin_path="$1"
	sum_file="$2"
	if [ ! -f "$bin_path" ] || [ -L "$bin_path" ] || [ ! -f "$sum_file" ] || [ -L "$sum_file" ]; then
		echo "error: regular binary ($bin_path) and checksums ($sum_file) are required" >&2
		exit 1
	fi
	rel_target="${bin_path#./}"
	base="$(basename "$bin_path")"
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
			if (exact_matches == 1) { print exact_hash; exit 0 }
			if (exact_matches > 1) { exit 4 }
			if (base_matches == 1) { print base_hash; exit 0 }
			if (base_matches > 1) { exit 4 }
			exit 3
		}
	' "$sum_file")" || {
		echo "error: no unique valid checksum entry for $bin_path in $sum_file" >&2
		exit 1
	}
	actual="$(sha256sum "$bin_path" | awk '{print tolower($1)}')"
	if [ "$actual" != "$expected" ]; then
		echo "error: SHA-256 mismatch for $bin_path (expected $expected, got $actual)" >&2
		exit 1
	fi
	echo "verified SHA-256 for $rel_target ($actual)"
}

if [ "$DRY_RUN" -eq 1 ]; then
	# Dry-run MUST verify binary and SHA256SUMS exist and match; fail closed if absent.
	verify_checksum "$BINARY" "$CHECKSUMS"
	cat <<EOF
[dry-run] upgrade-alpine-arm64.sh plan
  arch:        $ARCH
  binary:      $BINARY -> $TARGET_BIN (mode 0755)
  checksums:   $CHECKSUMS (verified)
  backup_root: $BACKUP_ROOT (WAL-safe sqlite3 online .backup or stopped-service full WAL backup, binary, env 0600)
  health_url:  $HEALTH_URL (automatic rollback if health check fails)
EOF
	exit 0
fi

verify_checksum "$BINARY" "$CHECKSUMS"
if [ ! -f "$TARGET_BIN" ]; then
	echo "error: existing binary $TARGET_BIN not found; run install-alpine-arm64.sh first" >&2
	exit 1
fi

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
BACKUP_DIR="${BACKUP_ROOT}/upgrade-${STAMP}"
mkdir -p "$BACKUP_DIR"
chmod 0700 "$BACKUP_DIR"

SERVICE_WAS_RUNNING=0
if command -v rc-service >/dev/null 2>&1 && rc-service new-agent status >/dev/null 2>&1; then
	SERVICE_WAS_RUNNING=1
fi

cp -p "$TARGET_BIN" "${BACKUP_DIR}/new-agent.prev"
if [ -f "$ENV_FILE" ]; then
	cp -p "$ENV_FILE" "${BACKUP_DIR}/new-agent.env"
	chmod 0600 "${BACKUP_DIR}/new-agent.env"
fi

if [ -f "${DATA_DIR}/agent.db" ]; then
	if ! command -v sqlite3 >/dev/null 2>&1; then
		echo "error: sqlite3 is required for WAL-safe online backup before upgrade (apk add sqlite); refusing raw main-db cp fallback" >&2
		exit 1
	fi
	# Online WAL-safe consistent snapshot via SQLite backup API + integrity check.
	sqlite3 "${DATA_DIR}/agent.db" ".timeout 10000" ".backup '${BACKUP_DIR}/agent.db'"
	chk="$(sqlite3 "${BACKUP_DIR}/agent.db" "PRAGMA integrity_check;" | head -n 1)"
	if [ "$chk" != "ok" ]; then
		echo "error: SQLite online backup integrity check failed (${chk:-empty})" >&2
		exit 1
	fi
fi
(cd "$BACKUP_DIR" && sha256sum ./* > .SHA256SUMS.tmp 2>/dev/null && mv .SHA256SUMS.tmp SHA256SUMS || rm -f .SHA256SUMS.tmp)

ROLLBACK_NEEDED=1
rollback() {
	if [ "$ROLLBACK_NEEDED" -ne 1 ]; then
		return
	fi
	echo "warning: upgrade failed; rolling back binary from ${BACKUP_DIR}/new-agent.prev" >&2
	if command -v rc-service >/dev/null 2>&1; then
		rc-service new-agent stop >/dev/null 2>&1 || true
	fi
	cp -p "${BACKUP_DIR}/new-agent.prev" "${TARGET_BIN}.rollback"
	chmod 0755 "${TARGET_BIN}.rollback"
	mv -f "${TARGET_BIN}.rollback" "$TARGET_BIN"
	if [ "$SERVICE_WAS_RUNNING" -eq 1 ] && command -v rc-service >/dev/null 2>&1; then
		rc-service new-agent start >/dev/null 2>&1 || true
	fi
}
trap rollback EXIT INT TERM

if [ "$SERVICE_WAS_RUNNING" -eq 1 ] && command -v rc-service >/dev/null 2>&1 && rc-service new-agent status >/dev/null 2>&1; then
	rc-service new-agent stop
fi

if [ -L "$ENV_FILE" ]; then
	echo "error: refusing to use symlinked env file $ENV_FILE" >&2
	exit 1
fi
if [ -f "$ENV_FILE" ]; then
	chown root:root "$ENV_FILE"
	chmod 0600 "$ENV_FILE"
fi

cp "$BINARY" "${TARGET_BIN}.new"
chown root:root "${TARGET_BIN}.new"
chmod 0755 "${TARGET_BIN}.new"
mv -f "${TARGET_BIN}.new" "$TARGET_BIN"

if [ "$SERVICE_WAS_RUNNING" -eq 1 ]; then
	rc-service new-agent start
	i=0
	healthy=0
	while [ "$i" -lt "$HEALTH_TIMEOUT" ]; do
		if command -v curl >/dev/null 2>&1 && curl -fsS --max-time 2 "$HEALTH_URL" >/dev/null 2>&1; then
			healthy=1
			break
		elif command -v wget >/dev/null 2>&1 && wget -q -T 2 -O - "$HEALTH_URL" >/dev/null 2>&1; then
			healthy=1
			break
		fi
		sleep 1
		i=$((i + 1))
	done
	if [ "$healthy" -ne 1 ]; then
		echo "error: upgraded service failed health check at $HEALTH_URL" >&2
		exit 1
	fi
fi

ROLLBACK_NEEDED=0
echo "upgrade succeeded (backup retained at $BACKUP_DIR)"
