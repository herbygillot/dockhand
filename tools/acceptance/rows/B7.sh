# stages: full
# B7: serve --install left running overnight, across the 8-hour token
# expiry and the daily look at serve.outdated_at: the look runs, PR states
# refresh, the login renews without a prompt, notifications arrive, and
# serve --uninstall removes it cleanly. C1's renewal is read here too.

# b7_config gives serve's daily look a maintainer to look for: the config's
# own, else ACCEPT_SERVE_MAINTAINER, written at its top, the config as it
# was kept for teardown to put back; with neither, the row isn't run. An
# emptied config with only outdated_at let serve refuse its look, "set
# maintainer", and the night tested nothing (the rc3 full stage).
b7_config() {
	local config=${DOCKHAND_CONFIG:?}
	[ -f "$config" ] || : >"$config"
	cp "$config" "$ROW_DIR/config.before"
	grep -qE '^[[:space:]]*maintainer[[:space:]]*=' "$config" && return 0
	if [ -z "${ACCEPT_SERVE_MAINTAINER:-}" ]; then
		row_result "not run" "$config names no maintainer for serve's daily look, and ACCEPT_SERVE_MAINTAINER is unset"
		return 1
	fi
	{
		printf 'maintainer = "%s"\n' "$ACCEPT_SERVE_MAINTAINER"
		cat "$ROW_DIR/config.before"
	} >"$config"
}

act() {
	host_only "serve as a launchd agent overnight" || return 0
	# A stopped S1 leaves its config, which ships to check only, and
	# serve would run the night on it (the rc3 full stage).
	if cmp -s "$(dirname "$ROW_DIR")/S1/config.toml" "${DOCKHAND_CONFIG:?}"; then
		row_result "not run" "$DOCKHAND_CONFIG is the config a stopped S1 left; rerun S1's setup or put the config back first"
		return 0
	fi
	b7_config || return 0
	allow_change "*"
	dh setup || :
	dh serve --install || return 0
	# A check queued to serve gives the night something to notify: with no
	# check or pull request changing in the window, and the daily look
	# saying only what's new, none could show (rc4's full stage).
	local queued="no check was queued for serve to notify about (ACCEPT_GO_PORT is unset), so only the daily look's notice, where it finds something new, can arrive"
	if [ -n "${ACCEPT_GO_PORT:-}" ]; then
		B7_BRANCH=$(run_name b7-notify)
		dh_setup revbump "$ACCEPT_GO_PORT" --new="$B7_BRANCH" --subject "rebuild for serve's overnight notification" || return 0
		dh check -b "$B7_BRANCH" -d --fresh </dev/null || :
		queued="serve should notify when $B7_BRANCH's check ends"
	fi
	checkpoint "leave serve running overnight, past the token's 8-hour expiry and serve.outdated_at; $queued; note whether notifications arrived in $ROW_DIR/notes" || return 0
	dh setup || :
	dh status || :
	# serve has no --json; dh_json made rc4 refuse the uninstall (the rc4
	# batch).
	dh serve --uninstall || :
	# launchd unloads the agent after bootout returns, a few seconds on:
	# read at once, rc6's and rc10's runs found it still there. --uninstall
	# waits until launchd has let it go, so it's read once, at once.
	launchctl print "gui/$(id -u)" 2>/dev/null | grep -i dockhand >"$ROW_DIR/agents" || :
}
# serve's agent goes when the row does, skipped or not, as A7's and A8's
# do (the rc6 full stage).
teardown() {
	"$DH_BIN" serve --uninstall >/dev/null 2>&1 || :
	[ -f "$ROW_DIR/config.before" ] && cp "$ROW_DIR/config.before" "$DOCKHAND_CONFIG"
	return 0
}

assert() {
	[ ! -s "$ROW_DIR/agents" ] || { row_fail "serve --uninstall returned with launchd still holding its agent"; return; }
	judged "the daily look ran, PR states refreshed, the login renewed without a prompt, and notifications arrived"
}
