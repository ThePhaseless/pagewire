#!/usr/bin/env bash
# Runs a deploy/compose layout end to end with the locally built images and
# TestStaticLayout: start, hardening, a print and a scan, a panel restart that
# leaves the device's services running, a device restart, and a clean stop.
# Usage, from the repo root: bash test/integration/static.sh host|ports
# Needs the external network proxy (docker network create proxy) and the token
# in test/integration/token. Every wait follows an event (a log line, an engine
# event, the panel's SSE stream) up to one deadline, and says how it ended.
set -euo pipefail

layout=${1:?usage: static.sh host|ports}
case $layout in
host | ports) ;;
*) echo "unknown layout $layout (want host or ports)" >&2 && exit 2 ;;
esac
repo=$(cd "$(dirname "$0")/../.." && pwd)
cd "$repo"

export PAGEWIRE_IMAGE=${PAGEWIRE_IMAGE:-localhost/pagewire:dev}
export PAGEWIRE_DEVICE_IMAGE=${PAGEWIRE_DEVICE_IMAGE:-localhost/pagewire-device:dev}
# No USB device in this test: the container's own gid stands in for the udev group.
export PAGEWIRE_USB_GID=${PAGEWIRE_USB_GID:-65532}
export PAGEWIRE_TOKEN_FILE=${PAGEWIRE_TOKEN_FILE:-$repo/test/integration/token}
export PAGEWIRE_ALLOWED_HOSTS=127.0.0.1 PAGEWIRE_DEVICE_NAME=it
# The runner's default-route source address: what the device advertises in
# both layouts (set here for ports, found on its own on the host network).
PAGEWIRE_ADVERTISE_ADDRESS=$(ip -4 -o route get 192.0.2.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p')
export PAGEWIRE_ADVERTISE_ADDRESS
test -n "$PAGEWIRE_ADVERTISE_ADDRESS" || { echo "no default route" >&2 && exit 1; }

compose() {
	docker compose -p pagewire-static -f "deploy/compose/compose.$layout.yaml" -f test/integration/compose.static.yaml "$@"
}

finish() {
	local rc=$?
	if [ "$rc" -ne 0 ]; then
		compose logs --tail=500 || true
		docker ps -a || true
	fi
	compose down -v || true
	exit "$rc"
}
trap finish EXIT

# await <what> <seconds> <pattern> <command...>: success when the command's
# output matches the pattern, failure when the command ends first, timeout at
# the deadline. The command is a stream (docker logs -f, docker events).
await() {
	local what=$1 secs=$2 pattern=$3 start=$SECONDS
	shift 3
	if grep -m1 -q -- "$pattern" <(timeout "$secs" "$@" 2>&1); then
		echo "wait for $what: success after $((SECONDS - start)) s"
		return 0
	fi
	if [ $((SECONDS - start)) -ge "$secs" ]; then
		echo "wait for $what: timeout after $secs s" >&2
	else
		echo "wait for $what: failure, the stream ended after $((SECONDS - start)) s" >&2
	fi
	return 1
}

phase() {
	echo "--- phase $1"
	PAGEWIRE_IT_PHASE=$1 go test -tags integration,static -count=1 -run '^TestStaticLayout$' ./test/integration/...
}

# pids prints the pids of airsane and sim-printer-0 as s6 sees them.
pids() {
	local s
	for s in airsane sim-printer-0; do
		docker exec "$device" s6-svstat -o pid "/run/service/$s"
	done
}

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

since=$(date +%s)
compose up -d
panel=$(compose ps -q panel)
device=$(compose ps -q device)
await "the panel to serve" 60 'pagewire serving' docker logs -f --since "$since" "$panel"

# Hardening as the engine reports it, then the capability sets of every process.
check() { # <container> <user>
	local c=$1 user=$2 got
	got=$(docker inspect --format '{{.HostConfig.ReadonlyRootfs}} {{.HostConfig.Privileged}} {{len .HostConfig.CapAdd}} {{.Config.User}}' "$c")
	[ "$got" = "true false 0 $user" ] || fail "$c: read-only, privileged, added caps, user = $got; want true false 0 $user"
	docker inspect --format '{{json .HostConfig.SecurityOpt}}' "$c" | grep -q 'no-new-privileges' || fail "$c: no no-new-privileges"
	# Podman's compat inspect lists the dropped capabilities instead of ALL;
	# the bounding sets below decide either way.
	docker inspect --format '{{json .HostConfig.CapDrop}}' "$c" | grep -q 'ALL' || echo "$c: CapDrop $(docker inspect --format '{{json .HostConfig.CapDrop}}' "$c")"
}
check "$panel" 65532:65532
check "$device" 65532:65532
# The panel image has no shell: read its one process from the host.
caps=$(grep -E '^Cap(Eff|Prm|Bnd):' "/proc/$(docker inspect --format '{{.State.Pid}}' "$panel")/status")
caps+=$'\n'$(docker exec "$device" sh -c 'grep -s -H -E "^Cap(Eff|Prm|Bnd):" /proc/[0-9]*/status')
echo "$caps" | grep -q 'CapBnd' || fail "no capability sets read"
if echo "$caps" | grep -v -E ':[[:space:]]*0+$'; then
	fail "a process holds capabilities"
fi
ids=$(docker exec "$device" sh -c 'grep -s -H -E "^(Uid|Gid):" /proc/[0-9]*/status')
echo "$ids" | grep -q 'Uid:' || fail "no process ids read"
if echo "$ids" | grep -v -E '(Uid|Gid):[[:space:]]+65532([[:space:]]+65532){3}$'; then
	fail "a process runs with another uid or gid than 65532"
fi

phase first
before=$(pids)
if echo "$before" | grep -qx -- '-1'; then fail "a service is down: pids $before"; fi
[ "$(echo "$before" | wc -w)" = 2 ] || fail "airsane and sim-printer-0 pids: $before"

since=$(date +%s)
docker restart "$panel"
await "the restarted panel to serve" 60 'pagewire serving' docker logs -f --since "$since" "$panel"
phase after-panel-restart
after=$(pids)
[ "$after" = "$before" ] || fail "device services restarted with the panel: pids $before, then $after"

since=$(date +%s)
echo "=== DIAG label before restart: $(sudo cat /proc/$(docker inspect -f '{{.State.Pid}}' "$device")/attr/current 2>&1)"
docker restart "$device"
await "the device to start" 60 ' start ' docker events --since "$since" --filter "container=$device" --filter event=start
phase after-device-restart

# Pagewire creates no containers of its own.
if docker ps -a --format '{{.Names}}' | grep '^pagewire-device-'; then
	fail "containers named pagewire-device-*"
fi

# DIAG (temporary, revert): host-side view of PID 1 if the stop hangs.
dpid=$(docker inspect -f '{{.State.Pid}}' "$device")
(
	timeout 5 docker wait "$device" >/dev/null 2>&1 && exit 0
	echo "=== DIAG 5s into stop, pid $dpid running=$(docker inspect -f '{{.State.Running}}' "$device" 2>&1)"
	sudo cat /proc/$dpid/comm
	sudo grep -E 'State|SigPnd|ShdPnd|SigBlk|SigIgn|SigCgt' /proc/$dpid/status
	sudo pstree -apT $dpid | head -40
	for p in $(sudo pgrep -P $dpid); do echo "child $p $(sudo cat /proc/$p/comm) $(sudo grep -E 'State|SigPnd|ShdPnd' /proc/$p/status | tr '\n' ' ')"; done
	sudo journalctl -u podman.service --no-pager --since '-2min' | grep -i -E 'stop|kill|signal|restart|resort|warn|error' | tail -30
	echo "=== DIAG LSM labels: pid1=$(sudo cat /proc/$dpid/attr/current 2>&1)"
	for p in $(sudo pgrep -P $dpid); do echo "child $p label=$(sudo cat /proc/$p/attr/current 2>&1)"; done
	sudo dmesg | grep -i -E 'apparmor|denied' | tail -20
	sudo aa-status 2>/dev/null | grep -i -E 'container|podman|docker' | head
	echo "=== DIAG wchan=$(sudo cat /proc/$dpid/wchan) syscall=$(sudo cat /proc/$dpid/syscall)"
	sudo cat /proc/$dpid/stack
	sudo ls -l /proc/$dpid/fd
	for p in $(sudo pgrep -P $dpid); do echo "child $p wchan=$(sudo cat /proc/$p/wchan) syscall=$(sudo cat /proc/$p/syscall)"; done
	echo "=== DIAG scandir"; sudo nsenter -t $dpid -m -p ls -la --time-style=full-iso /run/service /run/service/.s6-svscan
	for sv in avahi agent sim-printer-0; do echo "svstat $sv: $(sudo nsenter -t $dpid -m -p s6-svstat /run/service/$sv 2>&1)"; done
	echo "=== DIAG sending SIGTERM to host pid $dpid ourselves"
	sudo kill -TERM $dpid
	timeout 5 docker wait "$device" >/dev/null 2>&1 && echo "=== DIAG exited after our SIGTERM" || echo "=== DIAG still running after our SIGTERM"
	wait
) &
if [ "${DOCKER_HOST:-}" != "" ]; then
	command -v strace >/dev/null || sudo apt-get install -y -qq strace >/dev/null 2>&1
	sudo timeout 4 strace -f -tt -s 64 -p "$dpid" -o /tmp/svscan-stop.strace &
	timeout 1 docker wait "$device" >/dev/null 2>&1 || true
fi
start=$(date +%s%N)
docker stop -t 15 "$device"
ms=$((($(date +%s%N) - start) / 1000000))
code=$(docker inspect --format '{{.State.ExitCode}}' "$device")
echo "device stopped in $ms ms with exit code $code"
wait
echo "=== DIAG strace from the stop"; sudo head -150 /tmp/svscan-stop.strace 2>/dev/null || true
echo "=== DIAG s6 lines in the device log"; docker logs --timestamps "$device" 2>&1 | grep -E "s6-sv|warning|fatal" | tail -60 || true
[ "$code" = 0 ] || fail "device exit code $code, want 0"
[ "$ms" -le 12000 ] || fail "device stop took $ms ms, want 12 s at most"
echo "static layout $layout: ok"
