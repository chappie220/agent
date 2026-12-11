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

	# 6b. Failure during formal replacement phase (corrupt artifacts.tar.gz after DB swap) rolls back to preserved original DB.
	bad_art_snap="${TMP_ROOT}/snap-bad-artifacts"
	mkdir -p "$bad_art_snap"
	cp -p "${snap_dir}/agent.db" "${bad_art_snap}/agent.db"
	printf 'not-a-valid-gzip-archive\n' > "${bad_art_snap}/artifacts.tar.gz"
	(cd "$bad_art_snap" && sha256sum agent.db artifacts.tar.gz > SHA256SUMS)
	if sh "${REPO_ROOT}/deploy/scripts/backup-restore.sh" --data-dir "$data_dir" restore "$bad_art_snap" >/dev/null 2>&1; then
		fail "backup-restore.sh restore succeeded with corrupt artifacts.tar.gz"
	fi
	[ "$(sqlite3 "$db" "SELECT COUNT(*) FROM notes WHERE body='committed-after-safety-snapshot';")" = "1" ] || fail "formal-phase rollback did not restore committed-after-safety-snapshot row"
	[ "$(sqlite3 "$db" "SELECT COUNT(*) FROM notes WHERE body='pre-race-live-row';")" = "1" ] || fail "formal-phase rollback did not restore pre-race-live-row"
	[ ! -e "${data_dir}/.maintenance.lock" ] || fail "maintenance lock left behind after formal-phase rollback"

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
