# stages: quick full
# G39: clean --caches holds the port index cache to its size (v0.9.3).
# The row makes an indexing environment of its own in the index cache, the
# stage's, else the user's default: a latest and 30 generations of 30 MB
# each, sparse, which the limit measures by length. Twenty were used
# within the hour, ten 2 to 11 hours ago. That is 930 MB, past the 500 MB
# limit, and the twenty within the hour alone take 600 MB. clean --caches
# --plan says what it would remove and removes nothing; clean --caches
# removes the ten older ones, 300 MB, and keeps the latest and all twenty
# used within the hour, though they stay past the limit: past the eight
# most recently used, only the hour keeps them, as a command may still be
# reading them. The teardown removes the environment.
G39_ENV=
g39_generation() { printf '%s/generations/%040x' "$G39_ENV" "$1"; }
# g39_size is the space the environment's files take, by their length.
g39_size() { find "$G39_ENV" -type f -exec stat -f %z {} + 2>/dev/null | awk '{ s += $1 } END { print s + 0 }'; }
setup() {
	local cache=${DOCKHAND_INDEX_CACHE:-$HOME/Library/Caches/dockhand/indexes} i ago path
	G39_ENV=$cache/$(printf 'a39%061x' 0)
	rm -rf "$G39_ENV"
	mkdir -p "$G39_ENV/generations" || return 1
	: >"$G39_ENV/cache.lock"
	printf '%040x\n' 99 >"$G39_ENV/latest"
	for i in $(seq 1 30) 99; do
		path=$(g39_generation "$i")
		mkdir -p "$path" || return 1
		dd if=/dev/zero of="$path/PortIndex" bs=1 count=0 seek=30000000 2>/dev/null || return 1
		# 1 to 20 minutes ago, then 2 to 11 hours ago; the latest, ten days.
		if [ "$i" = 99 ]; then
			ago=864000
		elif [ "$i" -le 20 ]; then
			ago=$((i * 60))
		else
			ago=$(((i - 19) * 3600))
		fi
		perl -e '$t = time - shift; utime $t, $t, @ARGV or exit 1' "$ago" "$path" || return 1
	done
	G39_BEFORE=$(g39_size)
}
act() {
	dh_json clean --caches --plan </dev/null || :
	G39_PLANNED=$(g39_size)
	dh_json clean --caches </dev/null || :
	G39_AFTER=$(g39_size)
}
assert() {
	[ -f "$ROW_DIR/result" ] && return 0
	local planned=$ROW_DIR/json/1.json done=$ROW_DIR/json/2.json i
	[ "$(cat "$planned.exit" 2>/dev/null)" = 0 ] || { row_fail "clean --caches --plan exited $(cat "$planned.exit" 2>/dev/null): $(jq -r '.error // empty' "$planned" 2>/dev/null)"; return; }
	[ "$(cat "$done.exit" 2>/dev/null)" = 0 ] || { row_fail "clean --caches exited $(cat "$done.exit" 2>/dev/null): $(jq -r '.error // empty' "$done" 2>/dev/null)"; return; }
	[ "$G39_PLANNED" = "$G39_BEFORE" ] || { row_fail "the plan removed something: $G39_BEFORE bytes before, $G39_PLANNED after"; return; }
	jq -e --arg env "$G39_ENV" '[.result.indexes[]? | select(startswith($env + "/"))] | length > 0' "$planned" >/dev/null ||
		{ row_fail "the plan named none of the row's generations: $(jq -c '.result // empty' "$planned")"; return; }
	[ -d "$(g39_generation 99)" ] || { row_fail "the latest was removed"; return; }
	for i in $(seq 1 20); do
		[ -d "$(g39_generation "$i")" ] || { row_fail "generation $i, used $i minutes ago, was removed"; return; }
	done
	for i in $(seq 21 30); do
		[ ! -d "$(g39_generation "$i")" ] || { row_fail "generation $i, used $((i - 19)) hours ago, was kept past the limit"; return; }
	done
	[ $((G39_BEFORE - G39_AFTER)) = 300000000 ] || { row_fail "the environment went from $G39_BEFORE to $G39_AFTER bytes, not 300 MB less"; return; }
	jq -e --arg env "$G39_ENV" '.result.applied == true and .result.freed_bytes >= 300000000 and ([.result.indexes[]? | select(startswith($env + "/"))] | length) == 10' "$done" >/dev/null ||
		{ row_fail "clean --caches didn't say the space it freed: $(jq -c '.result // empty' "$done")"; return; }
	row_pass "clean --caches took the row's environment from $G39_BEFORE to $G39_AFTER bytes, removing the ten used hours ago and keeping the latest and the twenty used within the hour past the limit; the plan removed nothing"
}
teardown() {
	[ -n "$G39_ENV" ] && rm -rf "$G39_ENV"
}
