# shellcheck shell=bash
# The fault kit (the project's plan/prime-time-environment.md): what the
# abnormal rows do to dockhand's surroundings. Each fault is undone by its
# _stop, which the row calls in assert, or the runner's next reset.

# fault_proxy starts faultproxy in a mode, stall, reset, 5xx, or pass, and
# says its address, for HTTPS_PROXY; FAULT_PROXY_PID is its process.
fault_proxy() {
	# Built once per source: a binary kept by name alone ran an older
	# proxy's behaviour after the source changed (the rc3 full stage's
	# D-N3, after ecad15f3).
	local mode=$1 bin sum
	sum=$(shasum -a 256 "${ACCEPT_REPO:?}/tools/acceptance/faultproxy/main.go" | cut -c1-12)
	bin="$ACCEPT_STATE/bin/faultproxy-$sum"
	if [ ! -x "$bin" ]; then
		(cd "${ACCEPT_REPO:?}" && GOFLAGS=-mod=vendor go build -o "$bin" ./tools/acceptance/faultproxy) || return 1
	fi
	shift
	"$bin" -mode "$mode" "$@" >"$ROW_DIR/faultproxy.addr" 2>"$ROW_DIR/faultproxy.log" &
	FAULT_PROXY_PID=$!
	# A row calls this in $(...), whose variables go with it: the pid is
	# kept in a file, which _stop reads (the M1's runs: D-N1's proxy was
	# left running each time).
	echo "$FAULT_PROXY_PID" >"$ROW_DIR/faultproxy.pid"
	local i
	for i in 1 2 3 4 5 6 7 8 9 10; do
		[ -s "$ROW_DIR/faultproxy.addr" ] && break
		sleep 0.2
	done
	# A proxy that never said where it listens isn't there: "http://"
	# alone, returned as success, sent dockhand nowhere in particular
	# (Codex's cold read at 2cdaf571, #232).
	if [ ! -s "$ROW_DIR/faultproxy.addr" ] || ! kill -0 "$FAULT_PROXY_PID" 2>/dev/null; then
		printf 'fault_proxy: the %s proxy didn'"'"'t start: %s\n' "$mode" "$(head -1 "$ROW_DIR/faultproxy.log" 2>/dev/null)" >>"$ROW_DIR/out.log"
		return 1
	fi
	printf 'http://%s' "$(head -1 "$ROW_DIR/faultproxy.addr")"
}
# fault_proxy_asked says how many requests the row's proxy was asked: a
# fault nothing went through tested nothing.
fault_proxy_asked() { grep -cE ' (CONNECT|GET|POST|HEAD) ' "$ROW_DIR/faultproxy.log" 2>/dev/null || echo 0; }
fault_proxy_stop() {
	local pid=${FAULT_PROXY_PID:-}
	[ -n "$pid" ] || pid=$(cat "$ROW_DIR/faultproxy.pid" 2>/dev/null)
	[ -n "$pid" ] && kill "$pid" 2>/dev/null
	rm -f "$ROW_DIR/faultproxy.pid"
	FAULT_PROXY_PID=""
}

# fault_vm_slots takes the Mac's two VM slots with two running clones of a
# vanilla macOS image, ACCEPT_VANILLA, in the user's own Tart home, as a
# person's own VMs would. It says nothing and does nothing without one.
# fault_tart runs tart in dockhand's Tart home, DOCKHAND_TART_HOME, else
# ~/.dockhand/tart, where dockhand keeps its images: a plain tart reads
# Tart's own home, and D-R2 found no vanilla image there (the rc8 full
# stage).
fault_tart() { TART_HOME="${DOCKHAND_TART_HOME:-$HOME/.dockhand/tart}" tart "$@"; }

fault_vm_slots() {
	[ -n "${ACCEPT_VANILLA:-}" ] || return 1
	local n
	# Slots a run killed before it stopped them are its own, cleared first
	# (the M1's rerun: VM "dhaccept-slot-1" already exists).
	fault_vm_slots_stop
	for n in 1 2; do
		fault_tart clone "$ACCEPT_VANILLA" "dhaccept-slot-$n" || return 1
		fault_tart run --no-graphics "dhaccept-slot-$n" >"$ROW_DIR/slot-$n.log" 2>&1 &
	done
	sleep 20
}
fault_vm_slots_stop() {
	local n
	for n in 1 2; do
		fault_tart stop "dhaccept-slot-$n" >/dev/null 2>&1
		fault_tart delete "dhaccept-slot-$n" >/dev/null 2>&1
	done
}

# fault_shims makes a directory of PATH shims and says it: each tool named
# hidden, as if not installed; with old-git, a git that says it's 2.39;
# and with old-tart, a Tart that says it's 2.38.0.
fault_shims() {
	local dir="$ROW_DIR/shims" tool real
	mkdir -p "$dir"
	for tool in "$@"; do
		case "$tool" in
		old-git)
			real=$(command -v git)
			cat >"$dir/git" <<SH
#!/bin/sh
[ "\$1" = --version ] && { echo "git version 2.39.0"; exit 0; }
exec "$real" "\$@"
SH
			;;
		old-tart)
			real=$(command -v tart)
			cat >"$dir/tart" <<SH
#!/bin/sh
[ "\$1" = --version ] && { echo "2.38.0"; exit 0; }
exec "$real" "\$@"
SH
			;;
		*)
			printf '#!/bin/sh\necho "%s: command not found" >&2\nexit 127\n' "$tool" >"$dir/$tool"
			;;
		esac
		chmod +x "$dir"/* 2>/dev/null || :
	done
	printf '%s' "$dir"
}

# fault_flip changes one byte of a file, at an offset, or its middle.
fault_flip() {
	local file=$1 offset=${2:-} size byte
	size=$(stat -f %z "$file")
	[ -n "$offset" ] || offset=$((size / 2))
	byte=$(dd if="$file" bs=1 skip="$offset" count=1 2>/dev/null | od -An -tu1 | tr -d ' ')
	printf "$(printf '\\%03o' $(((byte + 1) % 256)))" | dd of="$file" bs=1 seek="$offset" conv=notrunc 2>/dev/null
}

# fault_truncate cuts a file to a size in bytes.
fault_truncate() { truncate -s "$2" "$1" 2>/dev/null || python3 -c "import os,sys; os.truncate(sys.argv[1], int(sys.argv[2]))" "$1" "$2"; }
