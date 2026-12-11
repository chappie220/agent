# Shared snapshot validation and crash recovery. Source from a restore entry point.

restore_hash() (
	h_result="$(sha256sum < "$1")" || exit 1
	printf '%s\n' "${h_result%% *}"
)

check_integrity() (
	[ -f "$1" ] && [ ! -L "$1" ] && [ -s "$1" ] || {
		echo "error: SQLite database missing, symlinked, or empty at $1" >&2
		exit 1
	}
	integrity_db=$1
	if [ "${2:-}" = snapshot ]; then
		integrity_db="$(sqlite_snapshot_uri "$1")" || exit 1
	fi
	chk="$(sqlite3 -readonly "$integrity_db" 'PRAGMA integrity_check;')" || exit 1
	[ "$chk" = ok ] || {
		echo "error: SQLite integrity check failed for $1" >&2
		exit 1
	}
)

sqlite_snapshot_uri() (
	case "$1" in
		/*) source_db=$1 ;;
		*) source_db="$(pwd -P)/$1" ;;
	esac
	escaped="$(printf '%s' "$source_db" | sed 's/%/%25/g; s/?/%3F/g; s/#/%23/g')" || exit 1
	printf 'file:%s?immutable=1\n' "$escaped"
)

verify_snapshot() (
	src=$1
	manifest="$src/SHA256SUMS"
	[ -f "$manifest" ] && [ ! -L "$manifest" ] || exit 1
	names="$(LC_ALL=C awk -v flavor="$RESTORE_SOURCE" '
		/^[ \t]*$/ { next }
		{
			h = substr($0, 1, 64)
			if (length(h) != 64 || h !~ /^[0-9a-fA-F]+$/ || substr($0, 65, 2) != "  ") exit 1
			p = substr($0, 67)
			sub(/^\.\//, "", p)
			if (p ~ /[[:space:]\\]/ || p ~ /(^|\/)(\.|\.\.)(\/|$)/ || p ~ /\/\// || seen[p]++) exit 1
			if (p != "agent.db" && p != "artifacts.tar.gz" && p != "skills.tar.gz" &&
				!(flavor == "alpine" && (p == "new-agent.env" || p == "new-agent.prev" || p ~ /^(artifacts|skills)\/.*[^\/]$/))) exit 1
			print p
		}
		END { if (!seen["agent.db"]) exit 1 }
	' "$manifest")" || {
		echo "error: invalid backup manifest $manifest" >&2
		exit 1
	}
	for item in $names; do
		[ -f "$src/$item" ] && [ ! -L "$src/$item" ] || exit 1
	done
	for item in artifacts.tar.gz skills.tar.gz new-agent.env new-agent.prev; do
		if [ -e "$src/$item" ] || [ -L "$src/$item" ]; then
			printf '%s\n' "$names" | grep -Fxq "$item" || {
				echo "error: missing SHA256SUMS coverage for $item" >&2
				exit 1
			}
		fi
	done
	for tree in artifacts skills; do
		if [ "$RESTORE_SOURCE" = alpine ] && { [ -e "$src/$tree" ] || [ -L "$src/$tree" ]; }; then
			[ -d "$src/$tree" ] && [ ! -L "$src/$tree" ] && [ ! -e "$src/$tree.tar.gz" ] || exit 1
			bad="$(cd "$src" && find "$tree" ! -type d ! -type f -print)" || exit 1
			[ -z "$bad" ] || exit 1
			files="$(cd "$src" && find "$tree" -type f -print)" || exit 1
			if [ -n "$files" ]; then
				while IFS= read -r item; do
					printf '%s\n' "$names" | grep -Fxq "$item" || {
						echo "error: missing SHA256SUMS coverage for $item" >&2
						exit 1
					}
				done <<END_FILES
$files
END_FILES
			fi
		fi
	done
	(cd "$src" && sha256sum -c SHA256SUMS >/dev/null) || exit 1
	for item in agent.db-wal agent.db-shm agent.db-journal; do
		[ ! -e "$src/$item" ] && [ ! -L "$src/$item" ] || {
			echo "error: backup contains an unmanaged SQLite sidecar" >&2
			exit 1
		}
	done
	check_integrity "$src/agent.db" snapshot
)

extract_restore_tree() (
	archive=$1
	tree=$2
	target=$3
	mkdir -p "$target" || exit 1
	# Validate both listing formats before extraction. The destination is private
	# and separate from the DB and the other restore components.
	tar -tzf "$archive" > "$target/members" || exit 1
	tar -tvzf "$archive" > "$target/types" || exit 1
	LC_ALL=C awk -v root="$tree" '
		{
			p=$0
			sub(/^\.\//, "", p)
			sub(/\/$/, "", p)
			if ((p != root && index(p, root "/") != 1) ||
				p ~ /[[:cntrl:]\\]/ || p ~ /(^|\/)(\.|\.\.)(\/|$)/ || p ~ /\/\// || seen[p]++) exit 1
		}
		END { if (NR == 0) exit 1 }
	' "$target/members" || exit 1
	LC_ALL=C awk 'substr($0, 1, 1) !~ /^[-d]$/ { exit 1 }' "$target/types" || exit 1
	[ "$(wc -l < "$target/members")" = "$(wc -l < "$target/types")" ] || exit 1
	tar -C "$target" -xzf "$archive" || exit 1
	[ -d "$target/$tree" ] && [ ! -L "$target/$tree" ]
)

restore_exists() {
	[ -e "$1" ] || [ -L "$1" ]
}

initialize_restore_control() {
	# Both entry points use the same target identity so a mismatched source
	# cannot miss an existing journal and start a second restore.
	case "$DATA_DIR" in
		/*) ;;
		*) DATA_DIR="$(pwd -P)/$DATA_DIR" ;;
	esac
	[ ! -L "$DATA_DIR" ] || return 1
	if [ -d "$DATA_DIR" ]; then
		DATA_DIR="$(cd "$DATA_DIR" && pwd -P)" || return 1
	else
		data_parent="$(dirname "$DATA_DIR")"
		if [ -d "$data_parent" ]; then
			data_parent="$(cd "$data_parent" && pwd -P)" || return 1
			DATA_DIR="$data_parent/$(basename "$DATA_DIR")"
		fi
	fi
	ADMIN_UID="$(id -u)" || return 1
	if [ "$ADMIN_UID" -eq 0 ]; then
		CONTROL_DIR=/var/lib/new-agent-restore
	else
		CONTROL_DIR="${HOME:?}/.new-agent-restore"
	fi
	CONTROL_DIR="${NEW_AGENT_RESTORE_CONTROL_DIR:-$CONTROL_DIR}"
	case "$CONTROL_DIR" in
		/*/../*|/*/./*|*/..|*/.|*//*|*/) return 1 ;;
		/*) ;;
		*) return 1 ;;
	esac
	control_key="$(printf '%s' "$DATA_DIR" | sha256sum)" || return 1
	JOURNAL_FILE="$CONTROL_DIR/${control_key%% *}.journal"
	STATE_DIR="$DATA_DIR/.restore-state"
	MAINT_LOCK="$DATA_DIR/.maintenance.lock"
	DB_PATH="$DATA_DIR/agent.db"
	ARTIFACTS_DIR="$DATA_DIR/artifacts"
	SKILLS_DIR="$DATA_DIR/skills"
}

trusted_restore_control() (
	check_path=$CONTROL_DIR
	while [ "$check_path" != / ]; do
		if restore_exists "$check_path"; then
			[ -d "$check_path" ] && [ ! -L "$check_path" ] || exit 1
			info="$(stat -c '%u:%a' "$check_path")" || exit 1
			case "${info%:*}" in
				0|"$ADMIN_UID") ;;
				*) exit 1 ;;
			esac
			case "${info#*:}" in
				*[2367]?|*?[2367]) exit 1 ;;
			esac
		fi
		check_path="$(dirname "$check_path")" || exit 1
	done
	if restore_exists "$CONTROL_DIR"; then
		[ "$(stat -c '%u:%a' "$CONTROL_DIR")" = "$ADMIN_UID:700" ] || exit 1
	fi
)

restore_stage_identity() {
	[ -d "$STATE_DIR" ] && [ ! -L "$STATE_DIR" ] || return 1
	[ "$(stat -c '%u:%a' "$STATE_DIR")" = "$ADMIN_UID:700" ] || return 1
	stat -c '%d:%i' "$STATE_DIR"
}

restore_fingerprint() (
	[ ! -L "$1" ] || exit 1
	if [ -f "$1" ]; then
		restore_hash "$1"
	elif [ -d "$1" ]; then
		parent="$(dirname "$1")" || exit 1
		member="$(basename "$1")" || exit 1
		status_file="$(mktemp "$STATE_DIR/.archive-status.XXXXXX")" || exit 1
		trap 'rm -f "$status_file"' EXIT
		digest="$({ tar -C "$parent" -cf - "$member"; printf '%s' "$?" > "$status_file"; } | sha256sum)" || exit 1
		[ "$(cat "$status_file")" = 0 ] || exit 1
		printf '%s\n' "${digest%% *}"
	else
		exit 1
	fi
)

capture_restore_originals() {
	ORIG_DB=- ORIG_WAL=- ORIG_SHM=- ORIG_ARTIFACTS=- ORIG_SKILLS=- ORIG_ENV=-
	[ "$HAD_DB" = 0 ] || ORIG_DB="$(restore_fingerprint "$DB_PATH")" || return 1
	[ "$HAD_WAL" = 0 ] || ORIG_WAL="$(restore_fingerprint "$DB_PATH-wal")" || return 1
	[ "$HAD_SHM" = 0 ] || ORIG_SHM="$(restore_fingerprint "$DB_PATH-shm")" || return 1
	[ "$HAD_ARTIFACTS" = 0 ] || ORIG_ARTIFACTS="$(restore_fingerprint "$ARTIFACTS_DIR")" || return 1
	[ "$HAD_SKILLS" = 0 ] || ORIG_SKILLS="$(restore_fingerprint "$SKILLS_DIR")" || return 1
	[ "${HAD_ENV:-0}" = 0 ] || ORIG_ENV="$(restore_fingerprint "$ENV_FILE")" || return 1
}

write_journal() (
	phase=$1
	inject_fault "journal_write:$phase" || exit 1
	trusted_restore_control || exit 1
	(umask 077; mkdir -p "$CONTROL_DIR") || exit 1
	trusted_restore_control || exit 1
	identity="$(restore_stage_identity)" || exit 1
	if [ "$phase" != PREPARE ]; then
		validate_restore_journal || exit 1
		[ "$identity" = "$(read_journal_val STAGE_ID)" ] || exit 1
	fi
	temp="$(mktemp "$CONTROL_DIR/.journal.XXXXXX")" || exit 1
	trap 'rm -f "$temp"' EXIT
	cat > "$temp" <<END_JOURNAL || exit 1
VERSION=1
SOURCE=$RESTORE_SOURCE
PHASE=$phase
PID=$$
DATA_DIR=$DATA_DIR
ENV_FILE=${ENV_FILE:-}
STAGE_ID=$identity
SAFETY_SNAPSHOT=${PRE_DIR:-${SAFETY_DIR:-}}
MANIFEST_SHA256=$MANIFEST_SHA256
HAD_DB=$HAD_DB
HAD_WAL=$HAD_WAL
HAD_SHM=$HAD_SHM
HAD_ARTIFACTS=$HAD_ARTIFACTS
HAD_SKILLS=$HAD_SKILLS
HAD_ENV=${HAD_ENV:-0}
HAS_STAGE_ARTIFACTS=$HAS_STAGE_ARTIFACTS
HAS_STAGE_SKILLS=$HAS_STAGE_SKILLS
HAS_STAGE_ENV=${HAS_STAGE_ENV:-0}
ORIG_DB=$ORIG_DB
ORIG_WAL=$ORIG_WAL
ORIG_SHM=$ORIG_SHM
ORIG_ARTIFACTS=$ORIG_ARTIFACTS
ORIG_SKILLS=$ORIG_SKILLS
ORIG_ENV=$ORIG_ENV
END_JOURNAL
	seal="$(restore_hash "$temp")" || exit 1
	printf 'SHA256=%s\n' "$seal" >> "$temp" || exit 1
	sync || exit 1
	mv -f "$temp" "$JOURNAL_FILE" || exit 1
	sync
)

read_journal_val() {
	awk -F= -v k="$1" '$1 == k { sub(/^[^=]*=/, ""); print; exit }' "$JOURNAL_FILE"
}

validate_restore_journal() (
	trusted_restore_control || exit 1
	[ -f "$JOURNAL_FILE" ] && [ ! -L "$JOURNAL_FILE" ] || exit 1
	[ "$(stat -c '%u:%a' "$JOURNAL_FILE")" = "$ADMIN_UID:600" ] || exit 1
	checked="$(sed '$d' "$JOURNAL_FILE")" || exit 1
	digest="$(printf '%s\n' "$checked" | sha256sum)" || exit 1
	[ "$(tail -n 1 "$JOURNAL_FILE")" = "SHA256=${digest%% *}" ] || exit 1
	LC_ALL=C awk -F= '
		BEGIN {
			keys="VERSION SOURCE PHASE PID DATA_DIR ENV_FILE STAGE_ID SAFETY_SNAPSHOT MANIFEST_SHA256 HAD_DB HAD_WAL HAD_SHM HAD_ARTIFACTS HAD_SKILLS HAD_ENV HAS_STAGE_ARTIFACTS HAS_STAGE_SKILLS HAS_STAGE_ENV ORIG_DB ORIG_WAL ORIG_SHM ORIG_ARTIFACTS ORIG_SKILLS ORIG_ENV SHA256"
			n=split(keys, expected, " ")
		}
		$1 != expected[NR] || NF < 2 { exit 1 }
		/^(HAD_|HAS_STAGE_)/ && $2 !~ /^[01]$/ { exit 1 }
		/^PID=/ && $2 !~ /^[1-9][0-9]*$/ { exit 1 }
		/^MANIFEST_SHA256=/ && (length($2) != 64 || $2 !~ /^[0-9a-f]+$/) { exit 1 }
		END { if (NR != n) exit 1 }
	' "$JOURNAL_FILE" || exit 1
	for original in DB WAL SHM ARTIFACTS SKILLS ENV; do
		expected="$(read_journal_val "ORIG_$original")" || exit 1
		case "$(read_journal_val "HAD_$original")" in
			0) [ "$expected" = - ] || exit 1 ;;
			1) [ "${#expected}" -eq 64 ] || exit 1
			   case "$expected" in *[!0-9a-f]*) exit 1 ;; esac ;;
			*) exit 1 ;;
		esac
	done
	[ "$(read_journal_val VERSION)" = 1 ] &&
		[ "$(read_journal_val SOURCE)" = "$RESTORE_SOURCE" ] &&
		[ "$(read_journal_val DATA_DIR)" = "$DATA_DIR" ] &&
		[ "$(read_journal_val ENV_FILE)" = "${ENV_FILE:-}" ]
)

print_manual_recovery_instructions() {
	cat >&2 <<END_HELP
error: restore rollback/recovery halted fail-closed: $1
Maintenance lock: $MAINT_LOCK
Restore journal: $JOURNAL_FILE
Recovery files: $STATE_DIR
Operator recovery steps:
  1. Stop new-agent and any other processes accessing $DB_PATH.
  2. Inspect the journal and preserved originals, then retry with the matching restore script and target paths.
END_HELP
}

restore_finish_cleanup() {
	rm -rf "$STATE_DIR" || return 1
	if [ "$RESTORE_SOURCE" = alpine ]; then
		rm -rf "$ENV_STAGE_DIR" || return 1
	fi
	rm -f "$MAINT_LOCK" || return 1
	sync || return 1
	rm -f "$JOURNAL_FILE" || return 1
	sync
}

rollback_restore_item() (
	live=$1 original=$2 failed=$3 had=$4 expected=$5
	if [ "$had" = 1 ]; then
		if restore_exists "$original"; then
			[ "$(restore_fingerprint "$original")" = "$expected" ] || exit 1
			if restore_exists "$live"; then
				! restore_exists "$failed" || exit 1
				mv "$live" "$failed" || exit 1
			fi
			inject_fault "rollback_after_move:$(basename "$live")" || exit 1
			mv "$original" "$live" || exit 1
		fi
		[ "$(restore_fingerprint "$live")" = "$expected" ] || exit 1
	elif restore_exists "$live"; then
		! restore_exists "$failed" || exit 1
		mv "$live" "$failed" || exit 1
	fi
)

recover_from_journal() (
	if ! recover_restore_state; then
		print_manual_recovery_instructions "journal validation or a recovery file operation failed"
		exit 1
	fi
)

recover_restore_state() {
	validate_restore_journal || return 1
	phase="$(read_journal_val PHASE)" || return 1
	case "$phase" in
		CLEANUP)
			if restore_exists "$STATE_DIR"; then
				[ "$(restore_stage_identity)" = "$(read_journal_val STAGE_ID)" ] || return 1
			fi
			restore_finish_cleanup
			return $?
			;;
		PREPARE|COMMITTED|SWAPPING|VERIFYING) ;;
		*) return 1 ;;
	esac
	[ "$(restore_stage_identity)" = "$(read_journal_val STAGE_ID)" ] || return 1
	case "$phase" in
		PREPARE)
			[ "$(read_journal_val HAD_DB)" = 0 ] || { [ -f "$DB_PATH" ] && [ ! -L "$DB_PATH" ]; } || return 1
			[ "$(read_journal_val HAD_ENV)" = 0 ] || { [ -f "$ENV_FILE" ] && [ ! -L "$ENV_FILE" ]; } || return 1
			;;
		COMMITTED)
			check_integrity "$DB_PATH" || return 1
			;;
		SWAPPING|VERIFYING)
			check_no_active_db_process "$DB_PATH" || return 1
			inject_rollback_fault rollback_write || return 1
			original="$STATE_DIR/orig"
			failed="$STATE_DIR/failed"
			[ -d "$original" ] && [ ! -L "$original" ] && [ ! -L "$failed" ] || return 1
			(umask 077; mkdir -p "$failed") || return 1
			rollback_restore_item "$DB_PATH" "$original/agent.db" "$failed/agent.db" "$(read_journal_val HAD_DB)" "$(read_journal_val ORIG_DB)" || return 1
			rollback_restore_item "$DB_PATH-wal" "$original/agent.db-wal" "$failed/agent.db-wal" "$(read_journal_val HAD_WAL)" "$(read_journal_val ORIG_WAL)" || return 1
			rollback_restore_item "$DB_PATH-shm" "$original/agent.db-shm" "$failed/agent.db-shm" "$(read_journal_val HAD_SHM)" "$(read_journal_val ORIG_SHM)" || return 1
			if [ "$(read_journal_val HAS_STAGE_ARTIFACTS)" = 1 ]; then
				rollback_restore_item "$ARTIFACTS_DIR" "$original/artifacts" "$failed/artifacts" "$(read_journal_val HAD_ARTIFACTS)" "$(read_journal_val ORIG_ARTIFACTS)" || return 1
			fi
			if [ "$(read_journal_val HAS_STAGE_SKILLS)" = 1 ]; then
				rollback_restore_item "$SKILLS_DIR" "$original/skills" "$failed/skills" "$(read_journal_val HAD_SKILLS)" "$(read_journal_val ORIG_SKILLS)" || return 1
			fi
			if [ "$(read_journal_val HAS_STAGE_ENV)" = 1 ]; then
				if [ "$(read_journal_val HAD_ENV)" = 1 ]; then
					[ "$(restore_fingerprint "$original/new-agent.env")" = "$(read_journal_val ORIG_ENV)" ] || return 1
					ensure_env_stage || return 1
					install -m 0600 -o root -g root "$original/new-agent.env" "$ENV_STAGE_DIR/rollback" || return 1
					mv -f "$ENV_STAGE_DIR/rollback" "$ENV_FILE" || return 1
				else
					rm -f "$ENV_FILE" || return 1
				fi
			fi
			if [ "$(read_journal_val HAD_DB)" = 1 ]; then
				# SQLite can checkpoint or recreate sidecars even during verification.
				# Verify a private copy so fingerprints are stable across repeated recovery.
				verify_dir="$STATE_DIR/rollback-verification"
				rm -rf "$verify_dir" || return 1
				mkdir "$verify_dir" || return 1
				cp "$DB_PATH" "$verify_dir/agent.db" || return 1
				if [ "$(read_journal_val HAD_WAL)" = 1 ]; then
					cp "$DB_PATH-wal" "$verify_dir/agent.db-wal" || return 1
				fi
				check_integrity "$verify_dir/agent.db" || return 1
			fi
			;;
	esac
	# Persist the cleanup transition before removing originals or any staging.
	persist_recovery_cleanup || return 1
	restore_finish_cleanup
}

persist_recovery_cleanup() (
	tmp="$(mktemp "$CONTROL_DIR/.journal.XXXXXX")" || exit 1
	trap 'rm -f "$tmp"' EXIT
	sed -e '$d' -e 's/^PHASE=.*/PHASE=CLEANUP/' "$JOURNAL_FILE" > "$tmp" || exit 1
	hash="$(restore_hash "$tmp")" || exit 1
	printf 'SHA256=%s\n' "$hash" >> "$tmp" || exit 1
	sync || exit 1
	mv -f "$tmp" "$JOURNAL_FILE" || exit 1
	sync
)

check_stale_or_active_lock() (
	if ! trusted_restore_control; then
		print_manual_recovery_instructions "untrusted restore control directory"
		exit 1
	fi
	if restore_exists "$JOURNAL_FILE"; then
		if ! validate_restore_journal; then
			print_manual_recovery_instructions "invalid journal or restore source does not match"
			exit 1
		fi
		if pid_is_alive "$(read_journal_val PID)"; then
			echo "error: restore process is active for $DATA_DIR" >&2
			exit 1
		fi
		exit 2
	fi
	if restore_exists "$MAINT_LOCK" || restore_exists "$STATE_DIR"; then
		print_manual_recovery_instructions "maintenance or staging files exist without a trusted journal"
		exit 1
	fi
)

copy_restore_snapshot() (
	src=$1
	dest=$2
	mkdir -p "$dest" || exit 1
	cp "$src/SHA256SUMS" "$dest/SHA256SUMS" || exit 1
	[ "$(restore_hash "$dest/SHA256SUMS")" = "$MANIFEST_SHA256" ] || exit 1
	for item in agent.db artifacts.tar.gz skills.tar.gz new-agent.env new-agent.prev; do
		if restore_exists "$src/$item"; then
			[ -f "$src/$item" ] && [ ! -L "$src/$item" ] || exit 1
			cp "$src/$item" "$dest/$item" || exit 1
		fi
	done
	if [ "$RESTORE_SOURCE" = alpine ]; then
		for item in artifacts skills; do
			if restore_exists "$src/$item"; then
				[ -d "$src/$item" ] && [ ! -L "$src/$item" ] || exit 1
				cp -R "$src/$item" "$dest/$item" || exit 1
			fi
		done
	fi
	verify_snapshot "$dest"
)

inject_rollback_fault() {
	if [ "${NEW_AGENT_ROLLBACK_INJECT_FAIL:-}" = "$1" ]; then
		echo "injected rollback fault at $1 (simulated ENOSPC/disk write error)" >&2
		return 1
	fi
}

acquire_restore_control() {
	trusted_restore_control || return 1
	(umask 077; mkdir -p "$CONTROL_DIR") || return 1
	trusted_restore_control || return 1
	control_lock="$JOURNAL_FILE.lock"
	if restore_exists "$control_lock"; then
		[ -f "$control_lock" ] && [ ! -L "$control_lock" ] || return 1
		[ "$(stat -c '%u:%a' "$control_lock")" = "$ADMIN_UID:600" ] || return 1
	fi
	previous_umask="$(umask)" || return 1
	umask 077
	exec 9>>"$control_lock"
	umask "$previous_umask"
	if ! flock -n 9; then
		echo "error: an administrator restore or recovery is already in progress for $DATA_DIR" >&2
		return 1
	fi
}


get_file_mode() {
	path="$1"
	fallback="$2"
	m="$(stat -c '%a' "$path" 2>/dev/null || stat -f '%Lp' "$path" 2>/dev/null || printf '%s' "$fallback")"
	case "$m" in
		[0-7][0-7][0-7]|[0-7][0-7][0-7][0-7]) printf '%s' "$m" ;;
		*) printf '%s' "$fallback" ;;
	esac
}

pid_is_alive() {
	p="$1"
	case "$p" in
		''|*[!0-9]*) return 1 ;;
	esac
	if [ -d "/proc/${p}" ]; then
		return 0
	fi
	kill -0 "$p" 2>/dev/null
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

inject_fault() {
	point="$1"
	inj="${NEW_AGENT_RESTORE_INJECT_FAIL:-}"
	[ -n "$inj" ] || return 0
	if [ "$inj" = "$point" ]; then
		echo "injected fault at ${point}" >&2
		return 1
	fi
	if [ "$inj" = "term:${point}" ]; then
		echo "injected SIGTERM at ${point}" >&2
		kill -TERM "$$"
		return 143
	fi
	if [ "$inj" = "kill:${point}" ]; then
		echo "injected SIGKILL at ${point}" >&2
		kill -KILL "$$"
		return 137
	fi
	return 0
}
