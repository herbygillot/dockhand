# stages: full
# G13: a batch's checks run together (v0.7.0). With no serve leading,
# ship of three small outdated ports, --yes --to check --on tart, queues
# the three checks, then runs them together within Tart's two VMs, where
# they ran one at a time in input order: a second check starts before the
# first records a result, and each change is finished as its check ends.
# ACCEPT_BATCH_PORTS names the three, the day's, since only a person
# knows which are outdated and small; without it the row isn't run, nor
# where outdated says any of them is current, naming which: a stale list
# ran ship of one due port and failed the row (rc4's full stage,
# influx-cli and monolith current). Once one check is starting its VM,
# another of the three is cancelled from a second shell: it ends canceled
# within a few polls, not when that start ends, and the other two run on
# (#409). It stops at the checks, opening no pull request; the
# submissions' order is the command's tests'.
ports() { printf '%s' "${ACCEPT_BATCH_PORTS:-}"; }

act() {
	host_only "three small outdated ports, checked in Tart with no serve" || return 0
	# shellcheck disable=SC2046
	set -- $(ports)
	if [ $# -ne 3 ]; then
		row_result "not run" "ACCEPT_BATCH_PORTS names $# ports, not three small outdated ones of the day"
		return 0
	fi
	local current
	current=$("$DH_BIN" --json outdated "$@" 2>/dev/null | jq -r '.result.ports[]? | select(.outdated != true) | .port' | tr '\n' ' ' | sed 's/ $//')
	if [ -n "$current" ]; then
		row_result "not run" "ACCEPT_BATCH_PORTS is stale: outdated finds no newer release of $current; name three small ports that are due"
		return 0
	fi
	if "$DH_BIN" --json status --all 2>/dev/null | jq -e '.result.serve_state.running == true' >/dev/null; then
		row_result "not run" "a serve is running, which would run the checks itself"
		return 0
	fi
	G13_STARTED=$(date +%s)
	dh_bg ship "$@" --yes --to check --on tart -v
	# The check starting its VM is the first of the batch whose execution
	# names its clone (the launch the provider notes before it clones), in
	# the stage's database: ship forwards a check's waits as they come,
	# not its progress, so no "starting" line shows while it runs (Codex's
	# read of the row).
	local numbers="" picked
	while kill -0 "$DH_BG_PID" 2>/dev/null; do
		[ -n "$numbers" ] || numbers=$(said -p 'are checked as a batch' "$DH_BG_LOG" | head -1 | grep -oE 'check-[0-9]+' | sed 's/check-//' | tr '\n' ',' | sed 's/,$//')
		if [ -n "$numbers" ]; then
			picked=$(g13_pick "$numbers")
			if [ -n "$picked" ]; then
				G13_STARTER=${picked% *}
				G13_CANCELED=${picked#* }
				break
			fi
		fi
		sleep 2
	done
	if [ -n "${G13_CANCELED:-}" ]; then
		local asked=$SECONDS state=""
		dh cancel "$G13_CANCELED" </dev/null || :
		while [ $((SECONDS - asked)) -lt 90 ]; do
			state=$(stage_db "SELECT state FROM runs WHERE number = ${G13_CANCELED#check-} AND finished_at IS NOT NULL" 2>>"$ROW_DIR/out.log")
			[ -z "$state" ] || break
			sleep 2
		done
		G13_CANCEL_STATE=$state
		[ -z "$state" ] || G13_CANCEL_TOOK=$((SECONDS - asked))
	fi
	local status=0
	wait "$DH_BG_PID" || status=$?
	G13_TOOK=$(($(date +%s) - G13_STARTED))
	{
		printf '$ dockhand ship %s --yes --to check --on tart -v\n' "$*"
		cat "$DH_BG_LOG"
		printf '[exit %d]\n' "$status"
	} >"$ROW_DIR/ship.log"
	cat "$ROW_DIR/ship.log" >>"$ROW_DIR/out.log"
}

# g13_pick is, once one of the batch's checks (numbers, comma-separated)
# is starting its VM, "check-<starter> check-<other>": the first whose
# execution names its clone and hasn't finished, and another of the batch
# still unfinished, preferring one whose execution names no clone yet,
# the one waiting for that start. Empty until one is starting.
g13_pick() {
	stage_db "SELECT 'check-' || r.number || '|' || (e.launch <> '') FROM runs r JOIN executions e ON e.repository_id = r.repository_id AND e.run_id = r.id WHERE r.number IN ($1) AND e.finished_at IS NULL ORDER BY (e.launch = ''), e.created_at" 2>>"$ROW_DIR/out.log" | awk -F'|' '
		$2 == 1 && starter == "" { starter = $1; next }
		$1 != starter && other == "" { other = $1 }
		END { if (starter != "" && other != "") print starter " " other }'
}

# g13_waiters names each check a ship.log says is waiting, by the prefix
# ship gives its line, "<branch or check>: waits for a slot on ..." or
# "<branch or check>: waiting for the Mac's VMs: ...", never a holder the
# line names after it.
g13_waiters() {
	grep -E "^[^ :]+: (waiting for the Mac's VMs|waits for a slot)" "$1" | sed -E 's/^([^ :]+): .*/\1/' | sort -u
}

assert() {
	[ -f "$ROW_DIR/result" ] && return 0
	[ -s "$ROW_DIR/ship.log" ] || return 0
	local exit started
	exit=$(sed -n 's/^\[exit \([0-9]*\)\]$/\1/p' "$ROW_DIR/ship.log" | tail -1)
	case "$exit" in
	0 | 3) ;;
	*) [ -n "${G13_CANCELED:-}" ] || { row_fail "ship exited $exit: $(grep -v '^\[exit' "$ROW_DIR/ship.log" | tail -2 | tr '\n' ' ')"; return; } ;;
	esac
	# The check cancelled while another started its VM ended canceled,
	# promptly; the measure below is of the other two.
	if [ -n "${G13_CANCELED:-}" ]; then
		[ -n "${G13_CANCEL_TOOK:-}" ] || { row_fail "dockhand cancel $G13_CANCELED, while $G13_STARTER started its VM, didn't end it within 90s"; return; }
		[ "$G13_CANCEL_STATE" = canceled ] || { row_fail "$G13_CANCELED ended $G13_CANCEL_STATE, not canceled, after dockhand cancel"; return; }
		local unfinished
		unfinished=$(stage_db "SELECT group_concat('check-' || number || ' ' || state, ', ') FROM runs WHERE number IN ($(said -p 'are checked as a batch' "$ROW_DIR/ship.log" | head -1 | grep -oE 'check-[0-9]+' | grep -vxF "$G13_CANCELED" | sed 's/check-//' | tr '\n' ',' | sed 's/,$//')) AND state IN ('canceled', 'queued', 'running')" 2>>"$ROW_DIR/out.log")
		[ -z "$unfinished" ] || { row_fail "the batch's other checks didn't run on after $G13_CANCELED was cancelled: $unfinished"; return; }
	fi
	# The checks ship named, and their first executions' times, from the
	# stage's database: ship says each check once it ends, so its text
	# read three checks run side by side as one at a time (rc1's full
	# stage, check-820 to 822).
	local numbers rows
	numbers=$(grep -oE 'check-[0-9]+: attempt 1 of 3' "$ROW_DIR/ship.log" | grep -vF "${G13_CANCELED:-none}:" | sed 's/check-//; s/:.*//' | sort -un | tr '\n' ',' | sed 's/,$//')
	# ship has no --fresh: where its three checks each reused an earlier
	# check's results, no build ran, and running together wasn't shown
	# (rc4: check-1094 to 1096 reused 1084 to 1086 from three hours
	# before). That's not exercised, with the checks it reused named.
	if [ -z "$numbers" ]; then
		local named
		named=$(grep -oE 'check-[0-9]+' "$ROW_DIR/ship.log" | sort -uV | tr '\n' ' ')
		if [ -n "$named" ]; then
			row_result "not exercised" "ship's checks ran no build, each reusing an earlier check's results ($named); set ACCEPT_BATCH_PORTS to three due ports no check has built since"
		else
			row_fail "ship named no check: $(tail -3 "$ROW_DIR/ship.log" | tr '\n' ' ')"
		fi
		return
	fi
	rows=$(stage_db "SELECT r.number, e.created_at, coalesce(e.finished_at, 0) FROM executions e JOIN runs r ON r.repository_id = e.repository_id AND r.id = e.run_id WHERE r.number IN ($numbers) AND e.attempt = 1 ORDER BY e.created_at" 2>>"$ROW_DIR/out.log")
	printf '%s\n' "$rows" >"$ROW_DIR/executions.txt"
	local want=3
	[ -z "${G13_CANCELED:-}" ] || want=2
	[ "$(printf '%s\n' "$rows" | grep -c '|')" -ge "$want" ] || { row_fail "the stage's database has $(printf '%s\n' "$rows" | grep -c '|') of the $want checks' executions: $rows"; return; }
	# How many started before the first to finish ended. An execution is
	# recorded before it waits for a slot or one of the Mac's VMs, which
	# the batch says (ec5a4846), so a check said waiting doesn't count. The
	# waiter is the line's prefix, what ship names the check by, a branch
	# or a check: the first check-N in the line can be a holder, as both
	# wordings name the holders after the waiter (rc4's reruns counted
	# all three as waiting).
	local waited="" waiter number
	while IFS= read -r waiter; do
		[ -n "$waiter" ] || continue
		case "$waiter" in
		check-[0-9]*) number=${waiter#check-} ;;
		*) number=$(stage_db "SELECT r.number FROM runs r JOIN branches b ON b.repository_id = r.repository_id AND b.id = r.branch_id WHERE r.number IN ($numbers) AND (b.name = '$waiter' OR b.name = 'dockhand/$waiter')" 2>>"$ROW_DIR/out.log") ;;
		esac
		waited="$waited $number"
	done <<EOT
$(g13_waiters "$ROW_DIR/ship.log")
EOT
	started=$(printf '%s\n' "$rows" | awk -F'|' -v waited=" $waited " '
		$3 > 0 && (end == 0 || $3 < end) { end = $3 }
		index(waited, " " $1 " ") == 0 { start[NR] = $2 }
		END { n = 0; for (i in start) if (start[i] < end) n++; print n }')
	if [ "$started" -lt 2 ]; then
		row_fail "only $started check had started when the first finished: they ran one at a time ($ROW_DIR/executions.txt)"
		return
	fi
	local cancelled=""
	[ -z "${G13_CANCELED:-}" ] || cancelled="; $G13_CANCELED, cancelled while $G13_STARTER started its VM, ended canceled in ${G13_CANCEL_TOOK}s, and the others ran on"
	row_pass "ship of three ports had $started checks building together before the first finished, within Tart's two VMs, in ${G13_TOOK:-?}s (by the stage's database)$cancelled"
}
