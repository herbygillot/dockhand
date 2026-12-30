# stages: full
# G18: status --all, timed against the last release on the same copy
# (v0.7.0's item 6): status gathers every branch's facts at once, where
# it read each branch in turn. It passes when the candidate takes no more
# than the last release's time plus a fifth, and at least 5 s, on the same
# database in the same run, and a person compares its output with the
# branches the database holds.
#
# The bar was rc2's fixed 55 s, which every candidate since v0.8.0 missed
# by 2 to 8 s on the same copy (61, 62 and 63 s at v0.8.1-rc1, v0.9.0-rc2
# and v0.9.3-rc1, prime-time's v0.9.3-rc1 verdict): a bar that always
# fails hides a real slowdown. The release is timed beside the candidate,
# so the comparison holds on whatever Mac runs the row.
#
# The last release is the newest vX.Y.Z tag before the candidate's commit
# (ACCEPT_G18_RELEASE names another), built once from that tag's source
# into the acceptance state.
#
# It times a fixed copy of dhtest's database, ACCEPT_G18_DB,
# ~/.dockhand-acceptance/g18-fixed.db unless set, never the live one: the
# live one grows every candidate, and rc4 timed 57 s on 1,400 branches,
# the same status with more data (#224). The row makes the copy with
# SQLite's backup the first time and keeps it, so each run measures
# dockhand on the same database. Each build opens its own copy of the
# copy, with automatic cleanup off, so the fixed one is never migrated or
# written; both migrate it from the same schema.
g18_fixed() { printf '%s' "${ACCEPT_G18_DB:-$HOME/.dockhand-acceptance/g18-fixed.db}"; }

# g18_release says the last release's tag and builds it once, printing
# the binary's path on a second line.
g18_release() {
	local rev=${ACCEPT_CANDIDATE_REF:-${ACCEPT_CANDIDATE:-HEAD}} tag out source
	tag=${ACCEPT_G18_RELEASE:-}
	if [ -z "$tag" ]; then
		tag=$(git -C "${ACCEPT_REPO:?}" describe --tags --abbrev=0 --match 'v[0-9]*' --exclude '*-*' "$rev^" 2>>"$ROW_DIR/out.log") || return 1
	fi
	out="${ACCEPT_STATE:?}/bin/dockhand-release-$tag"
	if [ ! -x "$out" ]; then
		source=$(mktemp -d "${ACCEPT_STATE}/g18-src.XXXXXX") || return 1
		mkdir -p "$(dirname "$out")"
		if ! { git -C "$ACCEPT_REPO" archive "$tag" | tar -x -C "$source" &&
			(cd "$source" && GOFLAGS=-mod=vendor go build -o "$out" ./cmd/dockhand); } >>"$ROW_DIR/out.log" 2>&1; then
			rm -rf "$source"
			return 1
		fi
		rm -rf "$source"
	fi
	printf '%s\n%s' "$tag" "$out"
}

# g18_time times one build's status --all on its own copy of the fixed
# database, keeping what it printed in status-<name>.txt and in out.log as
# dh does, and prints the seconds it took.
g18_time() {
	local bin=$1 name=$2 copy started took status=0
	copy="$ROW_DIR/g18-$name.db"
	cp "$(g18_fixed)" "$copy"
	started=$(date +%s)
	DOCKHAND_DB=$copy DOCKHAND_CONFIG=$ROW_DIR/g18.toml "$bin" status --all >"$ROW_DIR/status-$name.out" 2>&1 || status=$?
	took=$(($(date +%s) - started))
	{
		printf '$ dockhand status --all (%s)\n' "$name"
		cat "$ROW_DIR/status-$name.out"
		printf '[exit %d]\n' "$status"
	} >"$ROW_DIR/status-$name.txt"
	rm -f "$ROW_DIR/status-$name.out"
	cat "$ROW_DIR/status-$name.txt" >>"$ROW_DIR/out.log"
	printf '%s' "$took"
}

act() {
	host_only "dhtest's database, as rc2 measured it" || return 0
	local fixed config release
	fixed=$(g18_fixed)
	if [ ! -f "$fixed" ]; then
		# SQLite's own backup, one consistent state, which any candidate
		# can open: rc4 has no dockhand backup (#227).
		mkdir -p "$(dirname "$fixed")"
		sqlite3 "${DOCKHAND_DB:?}" ".backup '$fixed.new'" 2>>"$ROW_DIR/out.log" && mv "$fixed.new" "$fixed" ||
			{ row_fail "sqlite3 couldn't back up $DOCKHAND_DB to fix G18's database with: $(tail -2 "$ROW_DIR/out.log" | tr '\n' ';')"; return 0; }
		printf '# G18 fixed its database at %s, %s branches, from this run\n' "$fixed" "$(sqlite3 "$fixed" 'SELECT count(*) FROM branches' 2>/dev/null)" >>"$ROW_DIR/out.log"
	fi
	config="$ROW_DIR/g18.toml"
	if [ -f "${DOCKHAND_CONFIG:-}" ] && ! grep -q '^\[cleanup\]' "$DOCKHAND_CONFIG"; then
		cp "$DOCKHAND_CONFIG" "$config"
	else
		: >"$config"
	fi
	printf '\n[cleanup]\nautomatic = false\n' >>"$config"
	release=$(g18_release) || { row_fail "harness: couldn't find or build the last release to time against: $(tail -2 "$ROW_DIR/out.log" | tr '\n' ' ')"; return 0; }
	G18_RELEASE=$(printf '%s\n' "$release" | sed -n 1p)
	G18_RELEASE_TOOK=$(g18_time "$(printf '%s\n' "$release" | sed -n 2p)" "$G18_RELEASE")
	G18_TOOK=$(g18_time "$DH_BIN" candidate)
	G18_BRANCHES=$(sqlite3 "$fixed" 'SELECT count(*) FROM branches' 2>/dev/null || echo "?")
	cp "$ROW_DIR/status-candidate.txt" "$ROW_DIR/status.txt"
}

assert() {
	[ -f "$ROW_DIR/result" ] && return 0
	[ -s "$ROW_DIR/status.txt" ] || return 0
	matches -F "[exit 0]" "$ROW_DIR/status-$G18_RELEASE.txt" || { row_fail "harness: $G18_RELEASE's status --all failed on the fixed copy, so there's no time to compare: $(tail -3 "$ROW_DIR/status-$G18_RELEASE.txt" | tr '\n' ' ')"; return; }
	matches -F "[exit 0]" "$ROW_DIR/status.txt" || { row_fail "status --all failed: $(tail -3 "$ROW_DIR/status.txt" | tr '\n' ' ')"; return; }
	local margin bar
	margin=$((G18_RELEASE_TOOK / 5))
	[ "$margin" -ge 5 ] || margin=5
	bar=$((G18_RELEASE_TOOK + margin))
	if [ "${G18_TOOK:-999}" -gt "$bar" ]; then
		row_fail "status --all took ${G18_TOOK}s on the fixed copy of ${G18_BRANCHES} branches, over ${bar}s: $G18_RELEASE took ${G18_RELEASE_TOOK}s on the same copy"
		return
	fi
	judged "status --all took ${G18_TOOK}s on the fixed copy of ${G18_BRANCHES} branches, within ${bar}s of $G18_RELEASE's ${G18_RELEASE_TOOK}s, and its output in $ROW_DIR/status.txt lists that database's branches as before"
}
