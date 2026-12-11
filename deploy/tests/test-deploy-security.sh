#!/bin/sh
# Security & reliability shell regression tests for OpenRC env validation and
# WAL-safe SQLite backup/restore scripts. Executed in GitHub Actions CI.

set -eu

REPO_ROOT="$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)"
MODE="all"
if [ "${1:-}" = "--openrc-root-only" ]; then
	MODE="openrc-root-only"
fi

TMP_ROOT="$(mktemp -d)"
cleanup() {
	rm -rf "$TMP_ROOT" 2>/dev/null || {
		if [ "$(id -u)" -ne 0 ] && command -v sudo >/dev/null 2>&1; then
			sudo -n rm -rf "$TMP_ROOT" 2>/dev/null || true
		fi
	}
}
trap cleanup EXIT INT TERM

fail() {
	echo "FAIL: $1" >&2
	exit 1
}

journal_for() (
	target=$1
	if [ "$2" -eq 0 ]; then
		base=/var/lib/new-agent-restore
	else
		base="$HOME/.new-agent-restore"
	fi
	digest="$(printf '%s' "$target" | sha256sum)"
	printf '%s/%s.journal\n' "${NEW_AGENT_RESTORE_CONTROL_DIR:-$base}" "${digest%% *}"
)

seed_restore_journal() (
	DATA_DIR=$1
	RESTORE_SOURCE=generic
	. "${REPO_ROOT}/deploy/scripts/restore-common.sh"
	initialize_restore_control
	inject_fault() { return 0; }
	HAD_DB=1 HAD_WAL=$2 HAD_SHM=$3 HAD_ARTIFACTS=0 HAD_SKILLS=0
	HAS_STAGE_ARTIFACTS=0 HAS_STAGE_SKILLS=0
	PRE_DIR="$DATA_DIR.pre-restore"
	MANIFEST_SHA256="$(restore_hash "$cs_snap/SHA256SUMS")"
	ORIG_DB="$(restore_fingerprint "$STATE_DIR/orig/agent.db" || printf '%064d' 0)"
	ORIG_WAL=- ORIG_SHM=- ORIG_ARTIFACTS=- ORIG_SKILLS=- ORIG_ENV=-
	[ "$HAD_WAL" -eq 0 ] || ORIG_WAL="$(restore_fingerprint "$DB_PATH-wal")"
	[ "$HAD_SHM" -eq 0 ] || ORIG_SHM="$(restore_fingerprint "$DB_PATH-shm")"
	write_journal PREPARE
	write_journal SWAPPING
)

write_restore_fixture() {
	{
		printf 'set -eu\nREPO_ROOT=$1\ncs_snap=$2\n'
		sed -n '/^seed_restore_journal() (/,/^)/p' "$REPO_ROOT/deploy/tests/test-deploy-security.sh"
		printf 'seed_restore_journal "$3" "$4" "$5"\n'
	} | sh -s -- "$REPO_ROOT" "$cs_snap" "$1" "$2" "$3"
}

test_openrc_env_validation() {
	# Load validate_env_file & check_maintenance_lock from deploy/openrc/new-agent.initd
	# without running OpenRC; provide RC_SVCNAME (which OpenRC sets at runtime) and restore it.
	if [ "${RC_SVCNAME+set}" = "set" ]; then
		saved_rc_svcname="$RC_SVCNAME"
		had_rc_svcname=1
	else
		had_rc_svcname=0
	fi
	RC_SVCNAME="new-agent"
	# shellcheck disable=SC1091
	. "${REPO_ROOT}/deploy/openrc/new-agent.initd"
	if [ "$had_rc_svcname" -eq 1 ]; then
		RC_SVCNAME="$saved_rc_svcname"
	else
		unset RC_SVCNAME
	fi

	env_dir="${TMP_ROOT}/etc-new-agent"
	mkdir -p "$env_dir"
	chmod 0750 "$env_dir"

	# 1. Symlink env file MUST be rejected.
	real_target="${TMP_ROOT}/real.env"
	printf 'NEW_AGENT_ADDR=127.0.0.1:8080\n' > "$real_target"
	chmod 0600 "$real_target"
	ln -s "$real_target" "${env_dir}/symlink.env"
	if validate_env_file "${env_dir}/symlink.env" >/dev/null 2>&1; then
		fail "OpenRC validate_env_file accepted a symlink env file"
	fi

	# 2. Directory (non-regular file) MUST be rejected.
	mkdir -p "${env_dir}/dir.env"
	chmod 0600 "${env_dir}/dir.env"
	if validate_env_file "${env_dir}/dir.env" >/dev/null 2>&1; then
		fail "OpenRC validate_env_file accepted a directory as env file"
	fi

	# 3. Loose mode 0644 MUST be rejected.
	printf 'NEW_AGENT_ADDR=127.0.0.1:8080\n' > "${env_dir}/loose.env"
	chmod 0644 "${env_dir}/loose.env"
	if validate_env_file "${env_dir}/loose.env" >/dev/null 2>&1; then
		fail "OpenRC validate_env_file accepted mode 0644 env file"
	fi

	# 4. Group-writable parent directory MUST be rejected.
	gw_dir="${TMP_ROOT}/gw-etc"
	mkdir -p "$gw_dir"
	chmod 0770 "$gw_dir"
	printf 'NEW_AGENT_ADDR=127.0.0.1:8080\n' > "${gw_dir}/new-agent.env"
	chmod 0600 "${gw_dir}/new-agent.env"
	if validate_env_file "${gw_dir}/new-agent.env" >/dev/null 2>&1; then
		fail "OpenRC validate_env_file accepted env file in group-writable parent directory"
	fi

	# 4b. OpenRC maintenance lock MUST refuse start when .maintenance.lock is present.
	maint_dir="${TMP_ROOT}/maint-data"
	mkdir -p "$maint_dir"
	check_maintenance_lock "$maint_dir" || fail "check_maintenance_lock failed when lock absent"
	printf 'pid=123\n' > "${maint_dir}/.maintenance.lock"
	if check_maintenance_lock "$maint_dir" >/dev/null 2>&1; then
		fail "check_maintenance_lock allowed service start while .maintenance.lock was active"
	fi
	rm -f "${maint_dir}/.maintenance.lock"

	if [ "$(id -u)" -eq 0 ]; then
		# 5. Root-owned 0600 regular file inside root-owned 0750 dir MUST pass.
		chown 0:0 "$env_dir"
		chmod 0750 "$env_dir"
		printf 'NEW_AGENT_ADDR=127.0.0.1:8080\n' > "${env_dir}/ok.env"
		chown 0:0 "${env_dir}/ok.env"
		chmod 0600 "${env_dir}/ok.env"
		validate_env_file "${env_dir}/ok.env" || fail "OpenRC validate_env_file rejected valid root:root 0600 env file"

		# 6. Non-root-owned 0600 regular file MUST be rejected (prevents privilege escalation).
		printf 'NEW_AGENT_ADDR=127.0.0.1:8080\n' > "${env_dir}/nonroot.env"
		chown 65534:65534 "${env_dir}/nonroot.env"
		chmod 0600 "${env_dir}/nonroot.env"
		if validate_env_file "${env_dir}/nonroot.env" >/dev/null 2>&1; then
			fail "OpenRC validate_env_file accepted non-root-owned env file"
		fi
		echo "PASS: OpenRC root-level env validation tests"
	else
		# Non-root-owned 0600 file in non-root dir MUST be rejected.
		printf 'NEW_AGENT_ADDR=127.0.0.1:8080\n' > "${env_dir}/nonroot.env"
		chmod 0600 "${env_dir}/nonroot.env"
		if validate_env_file "${env_dir}/nonroot.env" >/dev/null 2>&1; then
			fail "OpenRC validate_env_file accepted non-root-owned env file"
		fi
		echo "PASS: OpenRC negative env validation tests"
	fi
}

test_wal_backup_restore_and_active_process() {
	if ! command -v sqlite3 >/dev/null 2>&1; then
		fail "sqlite3 must be installed in CI to test WAL backup/restore"
	fi

	data_dir="${TMP_ROOT}/data"
	backup_root="${TMP_ROOT}/backups"
	mkdir -p "$data_dir" "$backup_root"
	db="${data_dir}/agent.db"

	# Create WAL-mode database and commit rows (some sitting in WAL).
	sqlite3 "$db" "PRAGMA journal_mode=WAL; CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT); INSERT INTO notes(body) VALUES ('wal-row-1'), ('wal-row-2');"

	# 1. Online WAL-safe backup + verify succeeds.
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" --backup-dir "$backup_root" backup
	snap_dir="$(find "$backup_root" -mindepth 1 -maxdepth 1 -type d | head -n 1)"
	[ -n "$snap_dir" ] || fail "expected snapshot directory to be created"
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" verify "$snap_dir"

	# 2. Missing SHA256SUMS MUST fail verify, backup-restore restore --dry-run, and restore-alpine-arm64 --dry-run.
	mv "${snap_dir}/SHA256SUMS" "${snap_dir}/SHA256SUMS.saved"
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" verify "$snap_dir" >/dev/null 2>&1; then
		fail "backup-restore.sh verify succeeded without SHA256SUMS"
	fi
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --dry-run --data-dir "$data_dir" restore "$snap_dir" >/dev/null 2>&1; then
		fail "backup-restore.sh restore --dry-run succeeded without SHA256SUMS"
	fi
	if sh "${REPO_ROOT}/deploy/scripts/restore-alpine-arm64.sh" --allow-non-arm64 --backup-dir "$snap_dir" --dry-run >/dev/null 2>&1; then
		fail "restore-alpine-arm64.sh --dry-run succeeded without SHA256SUMS"
	fi
	mv "${snap_dir}/SHA256SUMS.saved" "${snap_dir}/SHA256SUMS"

	# 3. Valid restore-alpine-arm64.sh --dry-run succeeds when SHA256SUMS and DB are valid.
	sh "${REPO_ROOT}/deploy/scripts/restore-alpine-arm64.sh" --allow-non-arm64 --backup-dir "$snap_dir" --dry-run >/dev/null

	# 4. Tampered snapshot DB MUST fail verify and restore BEFORE replacing live DB.
	cp -p "${snap_dir}/agent.db" "${snap_dir}/agent.db.good"
	printf 'CORRUPT' >> "${snap_dir}/agent.db"
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" verify "$snap_dir" >/dev/null 2>&1; then
		fail "backup-restore.sh verify succeeded on tampered DB"
	fi
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" restore "$snap_dir" >/dev/null 2>&1; then
		fail "backup-restore.sh restore succeeded on tampered DB"
	fi
	mv -f "${snap_dir}/agent.db.good" "${snap_dir}/agent.db"

	# 4b. Manifest omitting agent.db (while listing valid unrelated file) + tampered agent.db MUST fail before live DB changes.
	live_before_hash="$(sha256sum "$db" | awk '{print $1}')"
	cp -p "${snap_dir}/SHA256SUMS" "${snap_dir}/SHA256SUMS.orig"
	cp -p "${snap_dir}/agent.db" "${snap_dir}/agent.db.orig"
	printf 'unrelated payload\n' > "${snap_dir}/other.txt"
	(cd "$snap_dir" && sha256sum other.txt > SHA256SUMS)
	printf 'TAMPERED' >> "${snap_dir}/agent.db"
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" verify "$snap_dir" >/dev/null 2>&1; then
		fail "backup-restore.sh verify succeeded when SHA256SUMS omitted agent.db"
	fi
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" restore "$snap_dir" >/dev/null 2>&1; then
		fail "backup-restore.sh restore succeeded when SHA256SUMS omitted agent.db and agent.db was tampered"
	fi
	if sh "${REPO_ROOT}/deploy/scripts/restore-alpine-arm64.sh" --allow-non-arm64 --backup-dir "$snap_dir" --dry-run >/dev/null 2>&1; then
		fail "restore-alpine-arm64.sh --dry-run succeeded when SHA256SUMS omitted agent.db"
	fi
	# Duplicate agent.db entry and traversal entry MUST also fail.
	mv -f "${snap_dir}/agent.db.orig" "${snap_dir}/agent.db"
	(cd "$snap_dir" && sha256sum agent.db agent.db > SHA256SUMS)
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" verify "$snap_dir" >/dev/null 2>&1; then
		fail "backup-restore.sh verify succeeded with duplicate agent.db manifest entries"
	fi
	(cd "$snap_dir" && sha256sum agent.db > SHA256SUMS && printf '%s  ../escape.db\n' "$(sha256sum agent.db | awk '{print $1}')" >> SHA256SUMS)
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" verify "$snap_dir" >/dev/null 2>&1; then
		fail "backup-restore.sh verify succeeded with path traversal in SHA256SUMS"
	fi
	rm -f "${snap_dir}/other.txt"
	mv -f "${snap_dir}/SHA256SUMS.orig" "${snap_dir}/SHA256SUMS"
	live_after_manifest_hash="$(sha256sum "$db" | awk '{print $1}')"
	[ "$live_before_hash" = "$live_after_manifest_hash" ] || fail "live DB was modified during failed manifest verification"

	# 5. Running managed OpenRC service (simulated via rc-service shim) MUST block restore and leave live DB unchanged.
	sqlite3 "$db" "DELETE FROM notes; INSERT INTO notes(body) VALUES ('live-only-sentinel');"
	live_sentinel_hash="$(sha256sum "$db" | awk '{print $1}')"
	shim_bin="${TMP_ROOT}/shim-bin"
	mkdir -p "$shim_bin"
	cat > "${shim_bin}/rc-service" <<'SHIM'
#!/bin/sh
if [ "$1" = "new-agent" ] && [ "$2" = "status" ]; then
	exit 0
fi
exit 1
SHIM
	chmod 0755 "${shim_bin}/rc-service"
	if PATH="${shim_bin}:${PATH}" sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" restore "$snap_dir" >/dev/null 2>&1; then
		fail "backup-restore.sh restore succeeded while managed rc-service reported new-agent running"
	fi
	[ "$(sha256sum "$db" | awk '{print $1}')" = "$live_sentinel_hash" ] || fail "live DB changed while OpenRC service was running"

	# 5b. Existing .maintenance.lock (concurrent restore) MUST block restore and leave live DB unchanged.
	printf 'pid=99999\n' > "${data_dir}/.maintenance.lock"
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" restore "$snap_dir" >/dev/null 2>&1; then
		rm -f "${data_dir}/.maintenance.lock"
		fail "backup-restore.sh restore succeeded while .maintenance.lock already existed"
	fi
	rm -f "${data_dir}/.maintenance.lock"
	[ "$(sha256sum "$db" | awk '{print $1}')" = "$live_sentinel_hash" ] || fail "live DB changed while maintenance lock existed"

	# 5c. Active external DB holder process MUST block restore (both dry-run and live) and leave live DB unchanged.
	python3 -c 'import sys, time; f = open(sys.argv[1], "rb"); time.sleep(15)' "$db" &
	holder_pid="$!"
	sleep 1
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --dry-run --data-dir "$data_dir" restore "$snap_dir" >/dev/null 2>&1; then
		kill "$holder_pid" >/dev/null 2>&1 || true
		wait "$holder_pid" 2>/dev/null || true
		fail "backup-restore.sh restore --dry-run did not block while active process held agent.db open"
	fi
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" restore "$snap_dir" >/dev/null 2>&1; then
		kill "$holder_pid" >/dev/null 2>&1 || true
		wait "$holder_pid" 2>/dev/null || true
		fail "backup-restore.sh restore did not block while active process held agent.db open"
	fi
	kill "$holder_pid" >/dev/null 2>&1 || true
	wait "$holder_pid" 2>/dev/null || true
	[ "$(sha256sum "$db" | awk '{print $1}')" = "$live_sentinel_hash" ] || fail "live DB changed while active DB holder process existed"
	sentinel_cnt="$(sqlite3 "$db" "SELECT COUNT(*) FROM notes WHERE body = 'live-only-sentinel';")"
	[ "$sentinel_cnt" = "1" ] || fail "live DB sentinel row lost during refused restores"

	# 6. Restore cleanly after all DB processes stopped; original WAL rows must return.
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" restore "$snap_dir"
	cnt="$(sqlite3 "$db" "SELECT COUNT(*) FROM notes WHERE body IN ('wal-row-1','wal-row-2');")"
	[ "$cnt" = "2" ] || fail "expected 2 restored rows after WAL restore, got ${cnt}"

	# 6a. A separate SQLite process reconnects and commits after the safety .backup.
	# Both restore paths must detect this drift, refuse replacement, and preserve the new row.
	sqlite3 "$db" "INSERT INTO notes(body) VALUES ('pre-race-live-row');"
	sqlite3_real="$(command -v sqlite3)"
	race_shim="${TMP_ROOT}/race-shim"
	race_marker="${TMP_ROOT}/race-writer-fired"
	mkdir -p "$race_shim"
	cat > "${race_shim}/sqlite3" <<'SHIM'
#!/bin/sh
"$REAL_SQLITE3" "$@"
rc="$?"
[ "$rc" -eq 0 ] || exit "$rc"
backup_cmd=0
safety_target=0
for arg in "$@"; do
	case "$arg" in .backup*) backup_cmd=1 ;; esac
	case "$arg" in *pre-restore*/agent.db*) case "$arg" in *agent.db.recheck*) ;; *) safety_target=1 ;; esac ;; esac
done
if [ "$backup_cmd" -eq 1 ] && [ "$safety_target" -eq 1 ] && [ ! -e "$RACE_MARKER" ]; then
	"$REAL_SQLITE3" "$RACE_DB" "INSERT INTO notes(body) VALUES ('committed-after-safety-snapshot');" || exit 1
	touch "$RACE_MARKER"
fi
exit 0
SHIM
	chmod 0755 "${race_shim}/sqlite3"
	if REAL_SQLITE3="$sqlite3_real" RACE_DB="$db" RACE_MARKER="$race_marker" PATH="${race_shim}:${PATH}" sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" restore "$snap_dir" >/dev/null 2>&1; then
		fail "backup-restore.sh replaced the DB after a concurrent post-snapshot commit"
	fi
	[ -e "$race_marker" ] || fail "SQLite race shim did not commit after safety snapshot"
	cnt="$(sqlite3 "$db" "SELECT COUNT(*) FROM notes WHERE body='committed-after-safety-snapshot';")"
	[ "$cnt" = "1" ] || fail "backup-restore.sh lost concurrent committed row"
	[ "$(sqlite3 "$db" "SELECT COUNT(*) FROM notes WHERE body='pre-race-live-row';")" = "1" ] || fail "backup-restore.sh altered the live DB before refusing a stale restore"

	# Repeat against restore-alpine-arm64.sh using isolated fixture paths and the same real SQLite writer.
	alpine_data="${TMP_ROOT}/alpine-data"
	alpine_safety="${TMP_ROOT}/alpine-safety"
	alpine_env="${TMP_ROOT}/alpine-env"
	alpine_db="${alpine_data}/agent.db"
	mkdir -p "$alpine_data" "$alpine_safety"
	sqlite3 "$alpine_db" "PRAGMA journal_mode=WAL; CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT); INSERT INTO notes(body) VALUES ('alpine-pre-race-row');"
	rm -f "$race_marker"
	if [ "$(id -u)" -eq 0 ]; then
		REAL_SQLITE3="$sqlite3_real" RACE_DB="$alpine_db" RACE_MARKER="$race_marker" PATH="${race_shim}:${PATH}" NEW_AGENT_DATA_DIR="$alpine_data" NEW_AGENT_SAFETY_ROOT="$alpine_safety" NEW_AGENT_ENV_FILE="$alpine_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" sh "${REPO_ROOT}/deploy/scripts/restore-alpine-arm64.sh" --allow-non-arm64 --backup-dir "$snap_dir" >/dev/null 2>&1 && alpine_restore_status=0 || alpine_restore_status=$?
	else
		sudo -n env REAL_SQLITE3="$sqlite3_real" RACE_DB="$alpine_db" RACE_MARKER="$race_marker" PATH="${race_shim}:${PATH}" NEW_AGENT_DATA_DIR="$alpine_data" NEW_AGENT_SAFETY_ROOT="$alpine_safety" NEW_AGENT_ENV_FILE="$alpine_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" sh "${REPO_ROOT}/deploy/scripts/restore-alpine-arm64.sh" --allow-non-arm64 --backup-dir "$snap_dir" >/dev/null 2>&1 && alpine_restore_status=0 || alpine_restore_status=$?
		sudo -n chown -R "$(id -u):$(id -g)" "$alpine_data" "$alpine_safety" "$race_marker" 2>/dev/null || true
	fi
	[ "${alpine_restore_status:-0}" -ne 0 ] || fail "restore-alpine-arm64.sh replaced the DB after a concurrent post-snapshot commit"
	[ -e "$race_marker" ] || fail "Alpine SQLite race shim did not commit after safety snapshot"
	[ "$(sqlite3 "$alpine_db" "SELECT COUNT(*) FROM notes WHERE body='committed-after-safety-snapshot';")" = "1" ] || fail "restore-alpine-arm64.sh lost concurrent committed row"
	[ "$(sqlite3 "$alpine_db" "SELECT COUNT(*) FROM notes WHERE body='alpine-pre-race-row';")" = "1" ] || fail "restore-alpine-arm64.sh altered the live DB before refusing a stale restore"

	# 6b. Corrupt and truncated mid-extract artifacts.tar.gz are rejected during PREPARE staging
	# before any live replacement, installing NO partial attachment tree.
	mkdir -p "${data_dir}/artifacts"
	chmod 0750 "${data_dir}/artifacts"
	printf 'live-keep-attachment\n' > "${data_dir}/artifacts/keep.txt"
	bad_art_snap="${TMP_ROOT}/snap-bad-artifacts"
	mkdir -p "$bad_art_snap"
	cp -p "${snap_dir}/agent.db" "${bad_art_snap}/agent.db"
	printf 'not-a-valid-gzip-archive\n' > "${bad_art_snap}/artifacts.tar.gz"
	(cd "$bad_art_snap" && sha256sum agent.db artifacts.tar.gz > SHA256SUMS)
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" restore "$bad_art_snap" >/dev/null 2>&1; then
		fail "backup-restore.sh restore succeeded with corrupt artifacts.tar.gz"
	fi
	# Build a real gzipped tar archive with a file followed by truncated/corrupt tail so tar extracts
	# partially into stage/ before exiting non-zero.
	part_src="${TMP_ROOT}/partial-tar-src"
	mkdir -p "${part_src}/artifacts"
	printf 'partial-file-must-not-reach-live\n' > "${part_src}/artifacts/partial-leak.txt"
	python3 - "${part_src}/artifacts/big.bin" <<'PYEOF'
import sys
with open(sys.argv[1], "wb") as f:
    f.write(bytes((i * 31) & 0xff for i in range(65536)))
PYEOF
	tar -C "$part_src" -czf "${bad_art_snap}/artifacts.full.tar.gz" artifacts
	python3 - "${bad_art_snap}/artifacts.full.tar.gz" "${bad_art_snap}/artifacts.tar.gz" <<'PYEOF'
import sys
data = open(sys.argv[1], "rb").read()
# Keep header + first member but truncate mid-second-member and corrupt trailing bytes.
cut = max(200, len(data) // 2)
with open(sys.argv[2], "wb") as f:
    f.write(data[:cut] + b"\xff\x00\xfe\x01corrupt")
PYEOF
	rm -f "${bad_art_snap}/artifacts.full.tar.gz"
	(cd "$bad_art_snap" && sha256sum agent.db artifacts.tar.gz > SHA256SUMS)
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" restore "$bad_art_snap" >/dev/null 2>&1; then
		fail "backup-restore.sh restore succeeded with truncated mid-extract artifacts.tar.gz"
	fi
	[ "$(sqlite3 "$db" "SELECT COUNT(*) FROM notes WHERE body='committed-after-safety-snapshot';")" = "1" ] || fail "PREPARE failure lost committed-after-safety-snapshot row"
	[ "$(sqlite3 "$db" "SELECT COUNT(*) FROM notes WHERE body='pre-race-live-row';")" = "1" ] || fail "PREPARE failure lost pre-race-live-row"
	[ "$(cat "${data_dir}/artifacts/keep.txt")" = "live-keep-attachment" ] || fail "PREPARE extract failure altered live artifacts/keep.txt"
	[ ! -e "${data_dir}/artifacts/partial-leak.txt" ] || fail "truncated archive installed partial attachment into live artifacts/"
	[ ! -e "${data_dir}/artifacts/big.bin" ] || fail "truncated archive installed partial big.bin into live artifacts/"
	[ ! -e "${data_dir}/.maintenance.lock" ] || fail "maintenance lock left behind after PREPARE failure"
	[ ! -e "${data_dir}/.restore-state" ] || fail ".restore-state left behind after PREPARE failure"

	# 6c. Crash-safety & fault-injection suite for backup-restore.sh (DB + WAL/SHM + artifacts + skills + perms).
	cs_data="${TMP_ROOT}/crash-data"
	cs_backups="${TMP_ROOT}/crash-backups"
	mkdir -p "${cs_data}/artifacts" "${cs_data}/skills" "$cs_backups"
	chmod 0750 "$cs_data" "${cs_data}/artifacts" "${cs_data}/skills"
	cs_db="${cs_data}/agent.db"
	sqlite3 "$cs_db" "PRAGMA journal_mode=WAL; CREATE TABLE items(id INTEGER PRIMARY KEY, val TEXT); INSERT INTO items(val) VALUES ('snap-row-1');"
	chmod 0640 "$cs_db"
	printf 'snap-artifact\n' > "${cs_data}/artifacts/a.txt"
	printf 'snap-skill\n' > "${cs_data}/skills/s.md"
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" --backup-dir "$cs_backups" backup >/dev/null
	cs_snap="$(find "$cs_backups" -mindepth 1 -maxdepth 1 -type d | head -n 1)"
	[ -n "$cs_snap" ] || fail "expected crash-safety backup snapshot"

	# Mutate live DB (keeping WAL active), artifacts, and skills so live != snapshot.
	sqlite3 "$cs_db" "PRAGMA journal_mode=WAL; DELETE FROM items; INSERT INTO items(val) VALUES ('live-row-1'), ('live-row-2');"
	chmod 0640 "$cs_db"
	printf 'live-artifact\n' > "${cs_data}/artifacts/a.txt"
	printf 'live-only-artifact\n' > "${cs_data}/artifacts/live.txt"
	printf 'live-skill\n' > "${cs_data}/skills/s.md"

	assert_cs_live_intact() {
		label="$1"
		[ -f "$cs_db" ] || fail "${label}: live agent.db missing"
		[ "$(sqlite3 "$cs_db" "SELECT COUNT(*) FROM items WHERE val IN ('live-row-1','live-row-2');")" = "2" ] || fail "${label}: live DB rows not preserved"
		[ "$(sqlite3 "$cs_db" "SELECT COUNT(*) FROM items WHERE val='snap-row-1';")" = "0" ] || fail "${label}: snapshot row leaked into live DB"
		[ "$(cat "${cs_data}/artifacts/a.txt")" = "live-artifact" ] || fail "${label}: live artifacts/a.txt not preserved"
		[ -f "${cs_data}/artifacts/live.txt" ] || fail "${label}: live artifacts/live.txt missing"
		[ "$(cat "${cs_data}/skills/s.md")" = "live-skill" ] || fail "${label}: live skills/s.md not preserved"
		[ "$(stat -c '%a' "$cs_db")" = "640" ] || fail "${label}: live agent.db mode changed from 640"
		[ "$(stat -c '%a' "${cs_data}/artifacts")" = "750" ] || fail "${label}: live artifacts mode changed from 750"
		[ "$(stat -c '%a' "${cs_data}/skills")" = "750" ] || fail "${label}: live skills mode changed from 750"
		[ ! -e "${cs_data}/.maintenance.lock" ] || fail "${label}: .maintenance.lock still present"
		[ ! -e "${cs_data}/.restore-state" ] || fail "${label}: .restore-state still present"
	}

	# 6c-0. Explicit staging copy, archive extraction, and ENOSPC-style disk/journal write failures
	# before and after swap (both real failing sqlite3 staging shim and explicit hooks).
	enospc_sql_shim="${TMP_ROOT}/enospc-sqlite-shim"
	mkdir -p "$enospc_sql_shim"
	cat > "${enospc_sql_shim}/sqlite3" <<'SHIM'
#!/bin/sh
for arg in "$@"; do
	case "$arg" in
		*.restore-state/stage/database/agent.db*)
			printf '' > "$(printf '%s' "$arg" | sed "s/^\\.backup '//; s/'$//")" 2>/dev/null || true
			echo "Error: database or disk is full (simulated ENOSPC)" >&2
			exit 1
			;;
	esac
done
exec "$REAL_SQLITE3" "$@"
SHIM
	chmod 0755 "${enospc_sql_shim}/sqlite3"
	if REAL_SQLITE3="$sqlite3_real" PATH="${enospc_sql_shim}:${PATH}" sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" >/dev/null 2>&1; then
		fail "backup-restore.sh succeeded despite ENOSPC failure during staging DB copy"
	fi
	assert_cs_live_intact "sqlite3 staging DB copy ENOSPC"

	for fault in journal_write:PREPARE stage_db_copy stage_artifacts_extract stage_skills_extract journal_write:SWAPPING journal_write:VERIFYING; do
		if NEW_AGENT_RESTORE_INJECT_FAIL="$fault" sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" >/dev/null 2>&1; then
			fail "backup-restore.sh succeeded despite injected fault ${fault}"
		fi
		assert_cs_live_intact "backup-restore fault ${fault}"
	done

	# Post-swap failure where rollback itself hits a disk-write error MUST retain lock, journal,
	# orig/, and safety backup with explicit operator instructions, then recover idempotently once cleared.
	rb_err="${TMP_ROOT}/cs-rollback-enospc.err"
	if NEW_AGENT_RESTORE_INJECT_FAIL=after_swap_db NEW_AGENT_ROLLBACK_INJECT_FAIL=rollback_write sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" 2>"$rb_err"; then
		fail "backup-restore.sh succeeded despite post-swap + rollback write failure"
	fi
	[ -f "${cs_data}/.maintenance.lock" ] || fail "failed rollback must retain .maintenance.lock"
	[ -f "$(journal_for "$cs_data" "$(id -u)")" ] || fail "failed rollback must retain restore journal"
	[ -f "${cs_data}/.restore-state/orig/agent.db" ] || fail "failed rollback must retain orig/agent.db"
	grep -q "Operator recovery steps:" "$rb_err" || fail "failed rollback did not print operator recovery instructions"
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" recover >/dev/null 2>&1
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" recover >/dev/null 2>&1
	assert_cs_live_intact "idempotent recovery after rollback_write ENOSPC"

	# A valid journal must survive any failed recovery attempt, including
	# failures of the actual rename command and interruption during rollback.
	if NEW_AGENT_RESTORE_INJECT_FAIL=kill:after_swap_db sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" >/dev/null 2>&1; then
		fail "expected interrupted swap for rollback integrity tests"
	fi
	cs_journal="$(journal_for "$cs_data" "$(id -u)")"
	cp "$cs_journal" "${TMP_ROOT}/journal.good"
	for corruption in truncated missing_had_db; do
		case "$corruption" in
			truncated) head -n 8 "${TMP_ROOT}/journal.good" > "$cs_journal" ;;
			missing_had_db)
				sed -e '$d' -e '/^HAD_DB=/d' "${TMP_ROOT}/journal.good" > "$cs_journal"
				j_hash="$(sha256sum < "$cs_journal")"
				printf 'SHA256=%s\n' "${j_hash%% *}" >> "$cs_journal"
				;;
		esac
		if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" recover >/dev/null 2>&1; then
			fail "recover accepted $corruption journal"
		fi
		[ -f "$cs_journal" ] && [ -f "$cs_data/.maintenance.lock" ] && [ -f "$cs_data/.restore-state/orig/agent.db" ] ||
			fail "recover deleted preserved state after $corruption journal"
	done
	cp "${TMP_ROOT}/journal.good" "$cs_journal"

	rollback_mv_shim="${TMP_ROOT}/rollback-mv-shim"
	mkdir "$rollback_mv_shim"
	cat > "$rollback_mv_shim/mv" <<'SHIM'
#!/bin/sh
for arg in "$@"; do
	case "$arg" in
		*/.restore-state/orig/agent.db) echo "injected rollback mv error" >&2; exit 1 ;;
	esac
done
exec "$REAL_MV" "$@"
SHIM
	chmod 0755 "$rollback_mv_shim/mv"
	if REAL_MV="$(command -v mv)" PATH="$rollback_mv_shim:$PATH" sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" recover >"${TMP_ROOT}/rollback-mv.log" 2>&1; then
		fail "recover reported success after original rename failed"
	fi
	grep -q 'injected rollback mv error' "${TMP_ROOT}/rollback-mv.log" || fail "mv shim was not exercised"
	[ -f "$cs_journal" ] && [ -f "$cs_data/.maintenance.lock" ] && [ -f "$cs_data/.restore-state/orig/agent.db" ] ||
		fail "recover deleted preserved state despite rollback mv error"
	if NEW_AGENT_RESTORE_INJECT_FAIL=kill:rollback_after_move:agent.db sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" recover >/dev/null 2>&1; then
		fail "recover survived a simulated power loss mid-rollback"
	fi
	[ -f "$cs_journal" ] && [ -f "$cs_data/.maintenance.lock" ] || fail "mid-rollback kill removed recovery state"
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" recover
	assert_cs_live_intact "second interruption during rollback"

	# Simulate disk-full while copying the rolled-back database for independent
	# integrity verification. The originals must remain usable on the retry.
	if NEW_AGENT_RESTORE_INJECT_FAIL=kill:after_swap_db sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" >/dev/null 2>&1; then
		fail "expected an interrupted swap for rollback verification ENOSPC"
	fi
	rollback_cp_shim="${TMP_ROOT}/rollback-cp-shim"
	mkdir "$rollback_cp_shim"
	cat > "$rollback_cp_shim/cp" <<'SHIM'
#!/bin/sh
case "$2" in
	*/rollback-verification/agent.db)
		printf partial > "$2"
		echo "No space left on device during rollback verification" >&2
		exit 1
		;;
esac
exec "$REAL_CP" "$@"
SHIM
	chmod 0755 "$rollback_cp_shim/cp"
	if REAL_CP="$(command -v cp)" PATH="$rollback_cp_shim:$PATH" sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" recover >"${TMP_ROOT}/rollback-cp.log" 2>&1; then
		fail "recover reported success despite disk-full during rollback verification"
	fi
	grep -q 'No space left on device during rollback verification' "${TMP_ROOT}/rollback-cp.log" || fail "rollback verification ENOSPC was not exercised"
	[ -f "$cs_journal" ] && [ -f "$cs_data/.maintenance.lock" ] && [ -f "$cs_data/agent.db" ] ||
		fail "rollback ENOSPC removed the journal, lock, or restored original"
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" recover
	assert_cs_live_intact "retry after rollback verification ENOSPC"


	archive_extra="${TMP_ROOT}/archive-extra-db"
	mkdir "$archive_extra"
	cp "$cs_snap/agent.db" "$archive_extra/agent.db"
	tar -czf "$archive_extra/artifacts.tar.gz" -C "$cs_data" artifacts agent.db
	(cd "$archive_extra" && sha256sum agent.db artifacts.tar.gz > SHA256SUMS)
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$archive_extra" >/dev/null 2>&1; then
		fail "restore accepted an attachment archive with an extra top-level database"
	fi
	assert_cs_live_intact "attachment archive with an extra top-level database"

	# 6c-1. Injected mid-swap disk/write failure after DB swap rolls back cleanly.
	if NEW_AGENT_RESTORE_INJECT_FAIL=after_swap_db sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" >/dev/null 2>&1; then
		fail "restore succeeded despite injected after_swap_db failure"
	fi
	assert_cs_live_intact "after_swap_db failure"

	# 6c-2. Injected SIGTERM before DB swap and after DB swap aborts without running later stages and rolls back.
	if NEW_AGENT_RESTORE_INJECT_FAIL=term:before_swap_db sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" >/dev/null 2>&1; then
		fail "restore succeeded despite injected SIGTERM before_swap_db"
	fi
	assert_cs_live_intact "term:before_swap_db"
	if NEW_AGENT_RESTORE_INJECT_FAIL=term:after_swap_db sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" >/dev/null 2>&1; then
		fail "restore succeeded despite injected SIGTERM after_swap_db"
	fi
	assert_cs_live_intact "term:after_swap_db"

	# 6c-3. Injected SIGKILL right between moving agent.db and moving agent.db-wal MUST preserve
	# uncheckpointed WAL rows (both when PREPARE checkpoints WAL and when -wal is still live at SWAPPING)!
	python3 - "$cs_db" <<'PYEOF'
import os, sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
conn.execute("PRAGMA journal_mode=WAL")
conn.execute("PRAGMA wal_autocheckpoint=0")
conn.execute("INSERT INTO items(val) VALUES ('uncheckpointed-wal-only-row')")
conn.commit()
# Exit without SQLite's clean-close checkpoint so the committed row sits ONLY in agent.db-wal.
os._exit(0)
PYEOF
	[ -s "${cs_db}-wal" ] || fail "expected non-empty agent.db-wal before between_db_and_wal_move SIGKILL test"
	chmod 0640 "$cs_db"
	if NEW_AGENT_RESTORE_INJECT_FAIL=kill:between_db_and_wal_move sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" >/dev/null 2>&1; then
		fail "restore succeeded despite injected SIGKILL between_db_and_wal_move"
	fi
	[ -f "${cs_data}/.maintenance.lock" ] || fail "SIGKILL between_db_and_wal_move should keep .maintenance.lock"
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" recover >/dev/null 2>&1
	[ "$(sqlite3 "$cs_db" "SELECT COUNT(*) FROM items WHERE val='uncheckpointed-wal-only-row';")" = "1" ] || fail "recover after SIGKILL between_db_and_wal_move lost WAL row"
	sqlite3 "$cs_db" "DELETE FROM items WHERE val='uncheckpointed-wal-only-row';"
	chmod 0640 "$cs_db"

	# 6c-3a. Direct inter-rename crash state: orig/agent.db moved, stage/agent.db NOT yet placed,
	# and uncheckpointed agent.db-wal STILL at live path -> recover MUST NOT move live -wal into failed/!
	wal_crash_dir="${TMP_ROOT}/wal-inter-rename"
	mkdir -p "${wal_crash_dir}/.restore-state/orig" "${wal_crash_dir}/.restore-state/stage"
	wal_crash_db="${wal_crash_dir}/agent.db"
	sqlite3 "$wal_crash_db" "PRAGMA journal_mode=WAL; CREATE TABLE items(id INTEGER PRIMARY KEY, val TEXT); INSERT INTO items(val) VALUES ('base-row');"
	python3 - "$wal_crash_db" <<'PYEOF'
import os, sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
conn.execute("PRAGMA journal_mode=WAL")
conn.execute("PRAGMA wal_autocheckpoint=0")
conn.execute("INSERT INTO items(val) VALUES ('inter-rename-wal-only-row')")
conn.commit()
os._exit(0)
PYEOF
	[ -s "${wal_crash_db}-wal" ] || fail "expected non-empty WAL for inter-rename crash fixture"
	cp -p "${cs_snap}/agent.db" "${wal_crash_dir}/.restore-state/stage/agent.db"
	mv "$wal_crash_db" "${wal_crash_dir}/.restore-state/orig/agent.db"
	printf 'pid=999999\n' > "${wal_crash_dir}/.maintenance.lock"
	chmod 0700 "${wal_crash_dir}/.restore-state"
	write_restore_fixture "$wal_crash_dir" 1 1
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$wal_crash_dir" recover >/dev/null 2>&1
	[ "$(sqlite3 "$wal_crash_db" "SELECT COUNT(*) FROM items WHERE val='inter-rename-wal-only-row';")" = "1" ] || fail "inter-rename WAL recovery discarded unmoved live agent.db-wal"
	[ ! -e "${wal_crash_dir}/.maintenance.lock" ] || fail "inter-rename WAL recovery left .maintenance.lock behind"

	# 6c-3b. Injected SIGKILL after DB swap + after artifacts swap -> verify lock+journal preserved -> recover restores everything & is idempotent!
	if NEW_AGENT_RESTORE_INJECT_FAIL=kill:after_swap_db sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" >/dev/null 2>&1; then
		fail "restore succeeded despite injected SIGKILL after_swap_db"
	fi
	[ -f "${cs_data}/.maintenance.lock" ] || fail "SIGKILL after_swap_db should leave .maintenance.lock in place"
	[ -f "$(journal_for "$cs_data" "$(id -u)")" ] || fail "SIGKILL after_swap_db should leave persistent restore journal"
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" recover >/dev/null 2>&1
	assert_cs_live_intact "recover after kill:after_swap_db"
	# Idempotent rerun of recover MUST succeed with zero side effects.
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" recover >/dev/null 2>&1
	assert_cs_live_intact "idempotent second recover"

	if NEW_AGENT_RESTORE_INJECT_FAIL=kill:after_swap_artifacts sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" >/dev/null 2>&1; then
		fail "restore succeeded despite injected SIGKILL after_swap_artifacts"
	fi
	[ -f "$(journal_for "$cs_data" "$(id -u)")" ] || fail "SIGKILL after_swap_artifacts should leave persistent restore journal"
	# Re-running restore directly after SIGKILL MUST auto-recover first and then complete cleanly!
	sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$cs_data" restore "$cs_snap" >/dev/null 2>&1
	[ "$(sqlite3 "$cs_db" "SELECT COUNT(*) FROM items WHERE val='snap-row-1';")" = "1" ] || fail "restore after SIGKILL did not restore snapshot DB"
	[ "$(cat "${cs_data}/artifacts/a.txt")" = "snap-artifact" ] || fail "restore after SIGKILL did not restore snapshot artifacts"
	[ ! -e "${cs_data}/artifacts/live.txt" ] || fail "restore after SIGKILL left stale live-only artifact behind"
	[ "$(cat "${cs_data}/skills/s.md")" = "snap-skill" ] || fail "restore after SIGKILL did not restore snapshot skills"
	[ ! -e "${cs_data}/.maintenance.lock" ] || fail "restore after SIGKILL left .maintenance.lock behind"

	# 6c-4. Fail-closed ambiguity test: journal claims HAD_DB=1 in SWAPPING, but both live & orig agent.db are missing.
	# Must fail closed, MUST NOT create an empty agent.db, MUST preserve .maintenance.lock and .restore-state, and print instructions.
	amb_dir="${TMP_ROOT}/ambiguous-data"
	mkdir -p "${amb_dir}/.restore-state/orig"
	printf 'pid=999999\n' > "${amb_dir}/.maintenance.lock"
	chmod 0700 "${amb_dir}/.restore-state"
	write_restore_fixture "$amb_dir" 0 0
	amb_err="${TMP_ROOT}/ambiguous.err"
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$amb_dir" recover 2>"$amb_err"; then
		fail "backup-restore.sh recover succeeded on ambiguous missing DB state"
	fi
	[ ! -e "${amb_dir}/agent.db" ] || fail "recover created an empty agent.db on ambiguous state"
	[ -f "${amb_dir}/.maintenance.lock" ] || fail "recover removed .maintenance.lock despite failed rollback"
	[ -f "$(journal_for "$amb_dir" "$(id -u)")" ] || fail "recover deleted journal despite failed rollback"
	grep -q "Operator recovery steps:" "$amb_err" || fail "ambiguous recovery failure did not print explicit operator instructions"

	# 6d. Crash-safety & fault-injection suite for restore-alpine-arm64.sh (DB + artifacts + skills + --restore-env + separate safety root).
	run_alpine_restore() {
		if [ "$(id -u)" -eq 0 ]; then
			env "$@" sh "${REPO_ROOT}/deploy/scripts/restore-alpine-arm64.sh" $ALPINE_ARGS
		else
			sudo -n env ${NEW_AGENT_RESTORE_CONTROL_DIR:+NEW_AGENT_RESTORE_CONTROL_DIR="$NEW_AGENT_RESTORE_CONTROL_DIR"} "$@" sh "${REPO_ROOT}/deploy/scripts/restore-alpine-arm64.sh" $ALPINE_ARGS
		fi
	}
	alp_data="${TMP_ROOT}/alp-cs-data"
	alp_safety="${TMP_ROOT}/alp-cs-safety"
	alp_env_dir="${TMP_ROOT}/alp-cs-etc"
	alp_env="${alp_env_dir}/new-agent.env"
	alp_snap="${TMP_ROOT}/alp-cs-snap"
	mkdir -p "${alp_data}/artifacts" "${alp_data}/skills" "$alp_safety" "$alp_env_dir" "$alp_snap"
	chmod 0750 "$alp_data" "${alp_data}/artifacts" "${alp_data}/skills" "$alp_env_dir"
	sqlite3 "${alp_data}/agent.db" "PRAGMA journal_mode=WAL; CREATE TABLE cfg(k TEXT PRIMARY KEY, v TEXT); INSERT INTO cfg VALUES ('state','live-v2');"
	chmod 0640 "${alp_data}/agent.db"
	printf 'live-art-v2\n' > "${alp_data}/artifacts/doc.txt"
	printf 'live-skill-v2\n' > "${alp_data}/skills/sk.md"
	printf 'NEW_AGENT_ADDR=127.0.0.1:8080\nENV_TAG=live-v2\n' > "$alp_env"
	chmod 0600 "$alp_env"

	# Build a snapshot with DB + artifacts.tar.gz + skills.tar.gz + new-agent.env.
	sqlite3 "${alp_snap}/agent.db" "PRAGMA journal_mode=WAL; CREATE TABLE cfg(k TEXT PRIMARY KEY, v TEXT); INSERT INTO cfg VALUES ('state','snap-v1');"
	mkdir -p "${TMP_ROOT}/alp-snap-src/artifacts" "${TMP_ROOT}/alp-snap-src/skills"
	printf 'snap-art-v1\n' > "${TMP_ROOT}/alp-snap-src/artifacts/doc.txt"
	printf 'snap-skill-v1\n' > "${TMP_ROOT}/alp-snap-src/skills/sk.md"
	tar -C "${TMP_ROOT}/alp-snap-src" -czf "${alp_snap}/artifacts.tar.gz" artifacts
	tar -C "${TMP_ROOT}/alp-snap-src" -czf "${alp_snap}/skills.tar.gz" skills
	printf 'NEW_AGENT_ADDR=127.0.0.1:8080\nENV_TAG=snap-v1\n' > "${alp_snap}/new-agent.env"
	(cd "$alp_snap" && sha256sum agent.db artifacts.tar.gz skills.tar.gz new-agent.env > SHA256SUMS)

	assert_alp_live_intact() {
		label="$1"
		if [ "$(id -u)" -ne 0 ]; then
			sudo -n chown -R "$(id -u):$(id -g)" "$alp_data" "$alp_safety" "$alp_env_dir" 2>/dev/null || true
		fi
		[ -f "${alp_data}/agent.db" ] || fail "${label}: live Alpine agent.db missing"
		[ "$(sqlite3 "${alp_data}/agent.db" "SELECT v FROM cfg WHERE k='state';")" = "live-v2" ] || fail "${label}: live Alpine DB not preserved"
		[ "$(cat "${alp_data}/artifacts/doc.txt")" = "live-art-v2" ] || fail "${label}: live Alpine artifacts/doc.txt not preserved"
		[ ! -e "${alp_data}/artifacts/partial-leak.txt" ] || fail "${label}: partial extracted artifact leaked into live Alpine artifacts/"
		[ ! -e "${alp_data}/artifacts/partial-copy.txt" ] || fail "${label}: partial copied artifact leaked into live Alpine artifacts/"
		[ "$(cat "${alp_data}/skills/sk.md")" = "live-skill-v2" ] || fail "${label}: live Alpine skills/sk.md not preserved"
		grep -q 'ENV_TAG=live-v2' "$alp_env" || fail "${label}: live Alpine env not preserved"
		[ "$(stat -c '%a' "$alp_env")" = "600" ] || fail "${label}: live Alpine env mode changed from 600"
		[ "$(stat -c '%a' "${alp_data}/agent.db")" = "640" ] || fail "${label}: live Alpine agent.db mode changed from 640"
		[ "$(stat -c '%a' "${alp_data}/artifacts")" = "750" ] || fail "${label}: live Alpine artifacts mode changed from 750"
		[ "$(stat -c '%a' "${alp_data}/skills")" = "750" ] || fail "${label}: live Alpine skills mode changed from 750"
		[ ! -e "${alp_data}/.maintenance.lock" ] || fail "${label}: .maintenance.lock still present"
		[ ! -e "${alp_data}/.restore-state" ] || fail "${label}: .restore-state still present"
		[ ! -e "${alp_env}.restoring" ] || fail "${label}: stale ${alp_env}.restoring left behind"
	}

	# 6d-0. Pre-swap & post-swap copy, extraction, and ENOSPC journal/staging write failures for Alpine restore.
	# 6d-0a: Real sqlite3 staging ENOSPC shim on Alpine restore.
	ALPINE_ARGS="--allow-non-arm64 --backup-dir ${alp_snap} --restore-env"
	if run_alpine_restore REAL_SQLITE3="$sqlite3_real" PATH="${enospc_sql_shim}:${PATH}" NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1; then
		fail "restore-alpine-arm64.sh succeeded despite sqlite3 staging ENOSPC"
	fi
	assert_alp_live_intact "Alpine sqlite3 staging ENOSPC"

	# 6d-0b: Real cp failure (ENOSPC mid-copy) on a plain-directory backup (artifacts/ dir, not tarball).
	alp_dir_snap="${TMP_ROOT}/alp-dir-snap"
	mkdir -p "${alp_dir_snap}/artifacts" "${alp_dir_snap}/skills"
	cp -p "${alp_snap}/agent.db" "${alp_dir_snap}/agent.db"
	printf 'partial-copy-must-not-reach-live\n' > "${alp_dir_snap}/artifacts/partial-copy.txt"
	printf 'snap-dir-skill\n' > "${alp_dir_snap}/skills/sk.md"
	(cd "$alp_dir_snap" && sha256sum agent.db artifacts/partial-copy.txt skills/sk.md > SHA256SUMS)
	cp_real="$(command -v cp)"
	cp_enospc_shim="${TMP_ROOT}/cp-enospc-shim"
	mkdir -p "$cp_enospc_shim"
	cat > "${cp_enospc_shim}/cp" <<'SHIM'
#!/bin/sh
for arg in "$@"; do
	case "$arg" in
		*.restore-state/stage/artifacts*)
			printf 'partial\n' > "${arg%/}/partial-copy.txt" 2>/dev/null || true
			echo "cp: error writing '${arg}': No space left on device" >&2
			exit 1
			;;
	esac
done
exec "$REAL_CP" "$@"
SHIM
	chmod 0755 "${cp_enospc_shim}/cp"
	ALPINE_ARGS="--allow-non-arm64 --backup-dir ${alp_dir_snap}"
	if run_alpine_restore REAL_CP="$cp_real" PATH="${cp_enospc_shim}:${PATH}" NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1; then
		fail "restore-alpine-arm64.sh succeeded despite cp ENOSPC during directory staging"
	fi
	assert_alp_live_intact "Alpine real cp ENOSPC staging"
	if run_alpine_restore NEW_AGENT_RESTORE_INJECT_FAIL=stage_artifacts_copy NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1; then
		fail "restore-alpine-arm64.sh succeeded despite stage_artifacts_copy failure"
	fi
	assert_alp_live_intact "Alpine stage_artifacts_copy"

	# 6d-0c: Real truncated mid-extract artifacts.tar.gz on Alpine restore installs NO partial tree.
	alp_bad_tar="${TMP_ROOT}/alp-bad-tar-snap"
	mkdir -p "$alp_bad_tar"
	cp -p "${alp_snap}/agent.db" "${alp_bad_tar}/agent.db"
	cp -p "${bad_art_snap}/artifacts.tar.gz" "${alp_bad_tar}/artifacts.tar.gz"
	(cd "$alp_bad_tar" && sha256sum agent.db artifacts.tar.gz > SHA256SUMS)
	ALPINE_ARGS="--allow-non-arm64 --backup-dir ${alp_bad_tar}"
	if run_alpine_restore NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1; then
		fail "restore-alpine-arm64.sh succeeded with truncated artifacts.tar.gz"
	fi
	assert_alp_live_intact "Alpine truncated tar extraction"

	# 6d-0d: Explicit journal write, staging copy, extraction, and post-swap journal failures on Alpine.
	ALPINE_ARGS="--allow-non-arm64 --backup-dir ${alp_snap} --restore-env"
	for fault in journal_write:PREPARE stage_db_copy stage_artifacts_extract stage_skills_extract stage_env_copy journal_write:SWAPPING journal_write:VERIFYING; do
		if run_alpine_restore NEW_AGENT_RESTORE_INJECT_FAIL="$fault" NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1; then
			fail "restore-alpine-arm64.sh succeeded despite injected fault ${fault}"
		fi
		assert_alp_live_intact "Alpine fault ${fault}"
	done

	# 6d-0e: Post-swap rollback disk-write failure on Alpine retains lock/journal/safety and recovers idempotently.
	alp_rb_err="${TMP_ROOT}/alp-rollback-enospc.err"
	ALPINE_ARGS="--allow-non-arm64 --backup-dir ${alp_snap} --restore-env"
	if run_alpine_restore NEW_AGENT_RESTORE_INJECT_FAIL=after_swap_db NEW_AGENT_ROLLBACK_INJECT_FAIL=rollback_write NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" 2>"$alp_rb_err"; then
		fail "restore-alpine-arm64.sh succeeded despite post-swap + rollback write failure"
	fi
	[ -f "${alp_data}/.maintenance.lock" ] || fail "Alpine failed rollback must retain .maintenance.lock"
	if [ "$(id -u)" -eq 0 ]; then
		[ -f "$(journal_for "$alp_data" 0)" ] || fail "Alpine failed rollback must retain journal"
	else
		sudo -n test -f "$(journal_for "$alp_data" 0)" || fail "Alpine failed rollback must retain journal"
	fi
	grep -q "Operator recovery steps:" "$alp_rb_err" || fail "Alpine failed rollback did not print operator instructions"
	if [ "$(id -u)" -eq 0 ]; then
		if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$alp_data" recover >"${TMP_ROOT}/mismatch.log" 2>&1; then
			fail "generic restore accepted an Alpine journal"
		fi
	else
		if sudo -n sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$alp_data" recover >"${TMP_ROOT}/mismatch.log" 2>&1; then
			fail "generic restore accepted an Alpine journal"
		fi
	fi
	grep -q 'restore source does not match' "${TMP_ROOT}/mismatch.log" || fail "restore did not identify the journal mismatch"
	[ -f "$alp_data/.maintenance.lock" ] || fail "mismatched restore source removed lock"

	ALPINE_ARGS="--allow-non-arm64 --recover"
	run_alpine_restore NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1
	run_alpine_restore NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1
	assert_alp_live_intact "Alpine idempotent recovery after rollback_write ENOSPC"

	# 6d-1 & 6d-2. Explicit SIGTERM and SIGKILL before & after every critical DB/asset/env swap boundary on Alpine.
	for boundary in before_swap_db after_swap_db after_swap_artifacts after_swap_skills after_swap_env before_verify; do
		ALPINE_ARGS="--allow-non-arm64 --backup-dir ${alp_snap} --restore-env"
		if run_alpine_restore NEW_AGENT_RESTORE_INJECT_FAIL="term:${boundary}" NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1; then
			fail "restore-alpine-arm64.sh succeeded despite SIGTERM at ${boundary}"
		fi
		assert_alp_live_intact "Alpine term:${boundary}"

		ALPINE_ARGS="--allow-non-arm64 --backup-dir ${alp_snap} --restore-env"
		if run_alpine_restore NEW_AGENT_RESTORE_INJECT_FAIL="kill:${boundary}" NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1; then
			fail "restore-alpine-arm64.sh succeeded despite SIGKILL at ${boundary}"
		fi
		[ -f "${alp_data}/.maintenance.lock" ] || fail "Alpine SIGKILL at ${boundary} should keep .maintenance.lock"
		if [ "$(id -u)" -eq 0 ]; then
			[ -f "$(journal_for "$alp_data" 0)" ] || fail "Alpine SIGKILL at ${boundary} should keep restore journal"
		else
			sudo -n test -f "$(journal_for "$alp_data" 0)" || fail "Alpine SIGKILL at ${boundary} should keep restore journal"
		fi
		ALPINE_ARGS="--allow-non-arm64 --recover"
		run_alpine_restore NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1
		# Idempotent second --recover
		run_alpine_restore NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1
		assert_alp_live_intact "Alpine recover after kill:${boundary}"
	done

	# 6d-3. Clean Alpine restore with --restore-env replaces DB + artifacts + skills + env atomically.
	ALPINE_ARGS="--allow-non-arm64 --backup-dir ${alp_snap} --restore-env"
	run_alpine_restore NEW_AGENT_DATA_DIR="$alp_data" NEW_AGENT_SAFETY_ROOT="$alp_safety" NEW_AGENT_ENV_FILE="$alp_env" NEW_AGENT_SERVICE_USER="$(id -un)" NEW_AGENT_SERVICE_GROUP="$(id -gn)" >/dev/null 2>&1
	if [ "$(id -u)" -ne 0 ]; then sudo -n chown -R "$(id -u):$(id -g)" "$alp_data" "$alp_safety" "$alp_env_dir" 2>/dev/null || true; fi
	[ "$(sqlite3 "${alp_data}/agent.db" "SELECT v FROM cfg WHERE k='state';")" = "snap-v1" ] || fail "Alpine clean restore did not install snapshot DB"
	[ "$(cat "${alp_data}/artifacts/doc.txt")" = "snap-art-v1" ] || fail "Alpine clean restore did not install snapshot artifacts"
	[ "$(cat "${alp_data}/skills/sk.md")" = "snap-skill-v1" ] || fail "Alpine clean restore did not install snapshot skills"
	grep -q 'ENV_TAG=snap-v1' "$alp_env" || fail "Alpine clean restore did not install snapshot env"
	[ "$(stat -c '%a' "$alp_env")" = "600" ] || fail "Alpine clean restore did not enforce 0600 mode on env"
	[ ! -e "${alp_data}/.maintenance.lock" ] || fail "Alpine clean restore left .maintenance.lock behind"

	# 7. Complete bundle SHA256SUMS coverage + installer/upgrader dry-run verification.
	bundle_dir="${TMP_ROOT}/bundle-check"
	mkdir -p "${bundle_dir}/bin" "${bundle_dir}/deploy/openrc" "${bundle_dir}/deploy/systemd" "${bundle_dir}/deploy/logrotate" "${bundle_dir}/docs"
	printf 'fake-arm64-binary\n' > "${bundle_dir}/bin/new-agent-linux-arm64"
	cp "${REPO_ROOT}/deploy/openrc/new-agent.initd" "${bundle_dir}/deploy/openrc/new-agent.initd"
	cp "${REPO_ROOT}/deploy/openrc/new-agent.confd" "${bundle_dir}/deploy/openrc/new-agent.confd"
	cp "${REPO_ROOT}/deploy/systemd/new-agent.env.example" "${bundle_dir}/deploy/systemd/new-agent.env.example"
	cp "${REPO_ROOT}/deploy/systemd/new-agent.service" "${bundle_dir}/deploy/systemd/new-agent.service"
	cp "${REPO_ROOT}/deploy/logrotate/new-agent" "${bundle_dir}/deploy/logrotate/new-agent"
	cp "${REPO_ROOT}/README.md" "${bundle_dir}/README.md"
	cp "${REPO_ROOT}/docs/deployment.md" "${bundle_dir}/docs/deployment.md"
	cp "${REPO_ROOT}/docs/deployment-zh.md" "${bundle_dir}/docs/deployment-zh.md"

	# 7a. SHA256SUMS covering only binary (omitting initd/confd/env.example) MUST fail dry-run!
	(cd "$bundle_dir" && sha256sum bin/new-agent-linux-arm64 > SHA256SUMS)
	if (cd "$bundle_dir" && sh "${REPO_ROOT}/deploy/scripts/install-alpine-arm64.sh" --allow-non-arm64 --dry-run >/dev/null 2>&1); then
		fail "install-alpine-arm64.sh --dry-run succeeded when SHA256SUMS omitted OpenRC/env templates"
	fi

	# 7b. SHA256SUMS covering EVERY regular packaged file passes exact coverage diff + install/upgrade dry-run.
	(
		cd "$bundle_dir"
		LC_ALL=C find . -type f ! -path './SHA256SUMS' | sed 's|^\./||' | LC_ALL=C sort | while IFS= read -r rel; do
			sha256sum "$rel"
		done > SHA256SUMS
		LC_ALL=C find . -type f ! -path './SHA256SUMS' | sed 's|^\./||' | LC_ALL=C sort > "${TMP_ROOT}/b_actual.files"
		awk '{ h = substr($0, 1, 64); f = substr($0, 67); if (length(h) != 64 || h !~ /^[0-9a-fA-F]+$/ || substr($0, 65, 2) != "  " || f == "" || f ~ /[ \t\r\n]/) exit 2; print f }' SHA256SUMS | LC_ALL=C sort > "${TMP_ROOT}/b_manifest.files"
		diff -u "${TMP_ROOT}/b_actual.files" "${TMP_ROOT}/b_manifest.files" >/dev/null
		sha256sum -c SHA256SUMS >/dev/null
		sh "${REPO_ROOT}/deploy/scripts/install-alpine-arm64.sh" --allow-non-arm64 --dry-run >/dev/null
		sh "${REPO_ROOT}/deploy/scripts/upgrade-alpine-arm64.sh" --allow-non-arm64 --dry-run >/dev/null
	) || fail "complete bundle SHA256SUMS coverage or install/upgrade --dry-run failed"

	# 7c. Omitting a packaged doc file (docs/deployment.md) from SHA256SUMS MUST fail coverage diff!
	(
		cd "$bundle_dir"
		grep -v '  docs/deployment.md$' SHA256SUMS > SHA256SUMS.omit
		awk '{ print substr($0, 67) }' SHA256SUMS.omit | LC_ALL=C sort > "${TMP_ROOT}/b_omit.files"
		if diff -u "${TMP_ROOT}/b_actual.files" "${TMP_ROOT}/b_omit.files" >/dev/null 2>&1; then
			exit 1
		fi
		rm -f SHA256SUMS.omit
	) || fail "coverage check failed to detect omitted docs/deployment.md in SHA256SUMS"

	# 7d. Tampering with new-agent.initd MUST fail dry-run even when binary checksum still matches!
	printf '# tampered\n' >> "${bundle_dir}/deploy/openrc/new-agent.initd"
	if (cd "$bundle_dir" && sh "${REPO_ROOT}/deploy/scripts/install-alpine-arm64.sh" --allow-non-arm64 --dry-run >/dev/null 2>&1); then
		fail "install-alpine-arm64.sh --dry-run accepted tampered new-agent.initd"
	fi

	# 7e. Missing artifacts fail closed in dry-run for install/upgrade.
	if sh "${REPO_ROOT}/deploy/scripts/install-alpine-arm64.sh" --allow-non-arm64 --dry-run >/dev/null 2>&1; then
		fail "install-alpine-arm64.sh --dry-run should fail when binary/checksums are absent"
	fi
	if sh "${REPO_ROOT}/deploy/scripts/upgrade-alpine-arm64.sh" --allow-non-arm64 --dry-run >/dev/null 2>&1; then
		fail "upgrade-alpine-arm64.sh --dry-run should fail when binary/checksums are absent"
	fi

	echo "PASS: WAL backup/restore, checksum, and active-process protection tests"
}

if [ "$MODE" = "openrc-root-only" ]; then
	test_openrc_env_validation
else
	test_openrc_env_validation
	test_wal_backup_restore_and_active_process
fi
