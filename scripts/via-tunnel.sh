#!/usr/bin/env bash
# Run a command against a pool host's NATS and VictoriaMetrics, which listen on
# that host's 127.0.0.1 only: an ssh tunnel (over ZeroTier) brings them to this
# machine's 127.0.0.1:$TUNNEL_NATS_PORT and :$TUNNEL_VM_PORT for the length of
# the command.
#
#   scripts/via-tunnel.sh HOST command args...
#
# The tunnel is kept up while the command runs: if ssh exits (network drop,
# the host rebooting, a dead connection found by the keepalives) it is opened
# again every few seconds, so a client that reconnects by itself (pool-watch
# retries NATS forever) carries on once the host is back.
#
# ssh goes through one shared connection per host (SSH_MUX, as the Makefile
# sets it): it is opened here in the foreground, so a YubiKey PIN or touch is
# asked once, and the tunnel (which cannot prompt) rides on it. If the shared
# connection is lost, the tunnel cannot re-authenticate by itself: it says so
# and keeps trying; run `ssh HOST true` in another terminal to bring it back.
#
# With HOST empty the command runs as is (the local Docker test stack).
set -euo pipefail

host=${1:-}
shift
[ -n "$host" ] || exec "$@"

nats_port=${TUNNEL_NATS_PORT:-14222}
vm_port=${TUNNEL_VM_PORT:-18428}
retry=${TUNNEL_RETRY:-5}
mux=${SSH_MUX:--o ControlMaster=auto -o ControlPath=$HOME/.ssh/gorai-pool-%C -o ControlPersist=10m}

open_port() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }

for port in "$nats_port" "$vm_port"; do
	if open_port "$port"; then
		echo "port $port is already in use here (another tunnel?): set TUNNEL_NATS_PORT / TUNNEL_VM_PORT" >&2
		exit 1
	fi
done

# Authenticate once, here, where ssh can prompt (PIN, touch).
# shellcheck disable=SC2086 # mux is a list of options
if ! ssh $mux -o ConnectTimeout=10 "$host" true; then
	echo "ssh to $host failed" >&2
	exit 1
fi

# keep_tunnel: run ssh, and run it again whenever it exits, until killed.
keep_tunnel() {
	local ssh_pid=
	trap '[ -z "$ssh_pid" ] || kill "$ssh_pid" 2>/dev/null; exit 0' TERM INT
	while :; do
		# ServerAlive*: a connection that died silently is noticed in ~45s.
		# shellcheck disable=SC2086
		ssh $mux -o BatchMode=yes -o ExitOnForwardFailure=yes -o ConnectTimeout=10 \
			-o ServerAliveInterval=15 -o ServerAliveCountMax=3 -N \
			-L "127.0.0.1:$nats_port:127.0.0.1:4222" -L "127.0.0.1:$vm_port:127.0.0.1:8428" "$host" &
		ssh_pid=$!
		wait "$ssh_pid" || true
		ssh_pid=
		echo "via-tunnel: ssh tunnel to $host closed; reopening in ${retry}s (if it needs your YubiKey: ssh $host true, in another terminal)" >&2
		sleep "$retry"
	done
}

keep_tunnel &
keeper=$!
trap 'kill "$keeper" 2>/dev/null || true; wait "$keeper" 2>/dev/null || true' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

for _ in $(seq 75); do
	if open_port "$nats_port"; then
		status=0
		"$@" || status=$?
		exit "$status"
	fi
	sleep 0.2
done
echo "ssh tunnel to $host did not come up (is the host reachable? ssh $host)" >&2
exit 1
