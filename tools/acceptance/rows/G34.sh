# stages: full
# G34: a check's wait for its slot is said (the check-execution service's
# first step, c69cee54). After a check of the small Go port's update has
# run, logs <check> says "Queued <time>, waited <took> for its slot,
# finished <time>." under its state, and logs --json's run carries
# started_at and waited_seconds. It needs a check that takes a slot and
# runs, so a VM: the quick stage run without an image can't show it.
# Then two checks hold dockhand's own Tart slots, of the Go and the Rust
# port's branches, and a third, of another branch of the Go port, started
# in the foreground, says it waits for a slot; dockhand cancel of it by
# name from a second shell ends it canceled within a few polls, and the
# two holding it keep running (#398, ed0cec8f: Reserve's wait).
port() { printf '%s' "${ACCEPT_GO_PORT:?}"; }
act() {
	host_only "a check that runs in a VM" || return 0
	dh_setup update "$(port)" --new || return 0
	G34_BRANCH=$(own_branch)
	[ -n "$G34_BRANCH" ] || return 0
	# --fresh: an earlier run's check of the same change on the same master
	# would be reused, and nothing built (#227).
	dh_json check -b "$G34_BRANCH" --fresh </dev/null || :
	G34_RUN=$(jq -r '.result.run.name // empty' "$DH_LAST_JSON")
	[ -n "$G34_RUN" ] || return 0
	dh logs "$G34_RUN" </dev/null || :
	dh_json logs "$G34_RUN" </dev/null || :
	g34_reserve
}

# g34_branches are the stage's branch names, one a line.
g34_branches() { "$DH_BIN" --json status 2>/dev/null | jq -r '.result.branches[]?.name' | sort; }

# g34_new is the branch a setup step made: in the stage's names after it,
# not before.
g34_new() { g34_branches | comm -13 "$1" - | tail -1; }

# g34_reserve holds both of dockhand's Tart slots and cancels a check
# waiting for one, recording what it saw in G34_RESERVE_* for assert.
g34_reserve() {
	local before="$ROW_DIR/branches.g34" rust waiter
	g34_branches >"$before"
	dh_setup update "${ACCEPT_RUST_PORT:?}" --new || return 0
	rust=$(g34_new "$before")
	g34_branches >"$before"
	dh_setup update "$(port)" --new="$(run_name g34-waiter)" || return 0
	waiter=$(g34_new "$before")
	[ -n "$rust" ] && [ -n "$waiter" ] || { G34_RESERVE_WHY="its setup made no branch for the holding Rust check or the waiting one"; return 0; }
	local holders="" logs="" pid
	for branch in "$G34_BRANCH" "$rust"; do
		dh_bg check -b "$branch" --fresh
		holders="$holders $DH_BG_PID"
		logs="$logs $DH_BG_LOG"
	done
	for log in $logs; do
		wait_for_line "$log" "attempt 1 of 3" 600 || { G34_RESERVE_WHY="a holding check didn't take its slot within 600s: $(tail -2 "$log" | tr '\n' ' ')"; break; }
	done
	if [ -z "${G34_RESERVE_WHY:-}" ]; then
		dh_bg check -b "$waiter" --fresh
		if wait_for_line "$DH_BG_LOG" "waits for a slot" 300; then
			G34_WAITER=$(grep -oE '^check-[0-9]+ (runs|is running) here' "$DH_BG_LOG" | head -1 | cut -d' ' -f1)
			[ -n "$G34_WAITER" ] || G34_RESERVE_WHY="the waiting check didn't name itself (check-N is running here): $(head -3 "$DH_BG_LOG" | tr '\n' ' ')"
		else
			G34_RESERVE_WHY="the third check didn't say it waits for a slot within 300s: $(tail -2 "$DH_BG_LOG" | tr '\n' ' ')"
		fi
		if [ -n "${G34_WAITER:-}" ]; then
			local asked=$SECONDS
			dh cancel "$G34_WAITER" </dev/null || :
			while kill -0 "$DH_BG_PID" 2>/dev/null && [ $((SECONDS - asked)) -lt 90 ]; do
				sleep 1
			done
			kill -0 "$DH_BG_PID" 2>/dev/null || G34_ENDED=$((SECONDS - asked))
			G34_HELD=0
			for pid in $holders; do
				! kill -0 "$pid" 2>/dev/null || G34_HELD=$((G34_HELD + 1))
			done
			G34_STATE=$(stage_db "SELECT state FROM runs WHERE number = ${G34_WAITER#check-}" 2>>"$ROW_DIR/out.log")
		fi
		kill "$DH_BG_PID" 2>/dev/null || :
		dh_bg_wait || :
	fi
	# The holders are cancelled too: what they build is none of the row's.
	for log in $logs; do
		local holder
		holder=$(grep -oE '^check-[0-9]+ (runs|is running) here' "$log" | head -1 | cut -d' ' -f1)
		[ -z "$holder" ] || dh cancel "$holder" </dev/null || :
	done
	for pid in $holders; do
		wait "$pid" 2>/dev/null || :
	done
	for log in $logs; do
		cat "$log" >>"$ROW_DIR/out.log"
	done
}
assert() {
	[ -f "$ROW_DIR/result" ] && return 0
	[ -n "${G34_RUN:-}" ] || { row_fail "the check named no run: $(jq -r '.error // empty' "$ROW_DIR/json/1.json" 2>/dev/null)"; return; }
	if ! sed -n "/^\\\$ dockhand logs $G34_RUN\$/,/^\\[exit/p" "$ROW_DIR/out.log" | matches -E '^  Queued .*, waited .* for its slot'; then
		row_fail "logs $G34_RUN didn't say its wait for its slot: $(sed -n "/^\\\$ dockhand logs $G34_RUN\$/,/^\\[exit/p" "$ROW_DIR/out.log" | sed -n 2,3p | tr '\n' ' ')"
		return
	fi
	if [ -z "$(jq -r '.. | objects | select(has("waited_seconds")) | .started_at // empty' "$DH_LAST_JSON" | head -1)" ]; then
		row_fail "logs --json $G34_RUN carried no started_at and waited_seconds"
		return
	fi
	if [ -n "${G34_RESERVE_WHY:-}" ]; then
		row_fail "Reserve's wait: $G34_RESERVE_WHY"
		return
	fi
	if [ -n "${G34_WAITER:-}" ]; then
		[ -n "${G34_ENDED:-}" ] || { row_fail "dockhand cancel $G34_WAITER didn't end the check waiting for a slot within 90s"; return; }
		[ "${G34_STATE:-}" = canceled ] || { row_fail "$G34_WAITER ended ${G34_STATE:-with no state}, not canceled, after dockhand cancel"; return; }
		[ "${G34_HELD:-0}" = 2 ] || { row_fail "the checks holding the slots didn't keep running: ${G34_HELD:-0} of 2 still running when $G34_WAITER ended"; return; }
	fi
	row_pass "$(sed -n "/^\\\$ dockhand logs $G34_RUN\$/,/^\\[exit/p" "$ROW_DIR/out.log" | grep -E '^  Queued ' | head -1 | sed 's/^ *//')${G34_WAITER:+; $G34_WAITER, waiting for a slot both checks held, ended canceled ${G34_ENDED}s after dockhand cancel, with both still running}"
}
