# stages: quick full
# D-R2: both VM slots taken by the person's own Tart VMs. The check waits
# or says why, and never stops those VMs. Once it waits, dockhand cancel
# of it from a second shell ends the waiting command within a few polls,
# canceled, with the slots still held (#398, ed0cec8f). It needs a
# vanilla image to clone, ACCEPT_VANILLA, else a Cirrus Labs vanilla
# image dockhand's Tart home has already (fault_tart), macOS 27's first,
# else dockhand's own base image there: the M1 had pruned
# its Cirrus image by v0.9.2-rc1's stage. Without one, it isn't run.
. "${ROW_LIB:?}/fault.sh"
port() { printf '%s' "${ACCEPT_GO_PORT:?}"; }
setup() {
	if [ -z "${ACCEPT_VANILLA:-}" ]; then
		local images
		images=$(fault_tart list --quiet 2>/dev/null)
		if printf '%s\n' "$images" | matches -xF ghcr.io/cirruslabs/macos-golden-gate-vanilla:latest; then
			export ACCEPT_VANILLA=ghcr.io/cirruslabs/macos-golden-gate-vanilla:latest
		else
			ACCEPT_VANILLA=$(printf '%s\n' "$images" | grep -E '^ghcr\.io/cirruslabs/macos-[a-z-]+-vanilla:' | head -1)
			[ -n "$ACCEPT_VANILLA" ] || ACCEPT_VANILLA=$(fault_tart list --source local --quiet 2>/dev/null | grep -E '^dockhand-base-' | head -1)
			export ACCEPT_VANILLA
		fi
	fi
	[ -n "${ACCEPT_VANILLA:-}" ] || return 0
	fault_vm_slots
}
act() {
	[ -n "${ACCEPT_VANILLA:-}" ] || return 0
	allow_running "vm dhaccept-slot-1" "vm dhaccept-slot-2"
	dh_setup update "$(port)" --new || return 0
	# --fresh, so a reused build doesn't skip the guest the fault is for.
	dh_bg check -b "$(own_branch)" --fresh
	if wait_for_line "$DH_BG_LOG" "waiting for the Mac's VMs" 180; then
		DR2_CHECK=$(grep -oE '^check-[0-9]+ (runs|is running) here' "$DH_BG_LOG" | head -1 | cut -d' ' -f1)
	fi
	if [ -n "${DR2_CHECK:-}" ]; then
		local asked=$SECONDS
		dh cancel "$DR2_CHECK" </dev/null || :
		while kill -0 "$DH_BG_PID" 2>/dev/null && [ $((SECONDS - asked)) -lt 90 ]; do
			sleep 1
		done
		kill -0 "$DH_BG_PID" 2>/dev/null || DR2_ENDED=$((SECONDS - asked))
	fi
	kill "$DH_BG_PID" 2>/dev/null || :
	local status=0
	dh_bg_wait || status=$?
	echo "$status" >"$ROW_DIR/dr2.exit"
	cp "$DH_BG_LOG" "$ROW_DIR/dr2.log"
	[ -z "${DR2_CHECK:-}" ] || DR2_STATE=$(stage_db "SELECT state FROM runs WHERE number = ${DR2_CHECK#check-}" 2>>"$ROW_DIR/out.log")
	DR2_RUNNING=$(fault_tart list --format json | jq -r '[.[] | select(.Name | startswith("dhaccept-slot-")) | select(.State == "running")] | length')
}
assert() {
	if [ -z "${ACCEPT_VANILLA:-}" ]; then
		row_result "not run" "ACCEPT_VANILLA names no vanilla image to take the slots with, and dockhand's Tart home has no Cirrus Labs vanilla one nor a base image of its own"
		return
	fi
	if [ "${DR2_RUNNING:-0}" != 2 ]; then
		row_fail "the person's VMs didn't survive the check: $DR2_RUNNING of 2 running"
	elif [ -z "${DR2_CHECK:-}" ]; then
		row_fail "the check didn't say it waits for the Mac's VMs within 180s: $(tail -3 "$ROW_DIR/dr2.log" | tr '\n' ';')"
	elif [ -z "${DR2_ENDED:-}" ]; then
		row_fail "dockhand cancel $DR2_CHECK didn't end the waiting check within 90s"
	elif [ "${DR2_STATE:-}" != canceled ]; then
		row_fail "$DR2_CHECK ended ${DR2_STATE:-with no state}, not canceled, after dockhand cancel"
	else
		row_pass "the check waited for the Mac's VMs, and dockhand cancel $DR2_CHECK ended it canceled in ${DR2_ENDED}s with both of the person's VMs still running"
	fi
}

# The slot VMs are stopped whatever happened, a setup that failed with
# them started included.
teardown() { fault_vm_slots_stop; }
