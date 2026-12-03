#!/usr/bin/env bash
# Run a command against a pool host's NATS and VictoriaMetrics, which listen on
# that host's 127.0.0.1 only: an ssh tunnel (over ZeroTier) brings them to this
# machine's 127.0.0.1:$TUNNEL_NATS_PORT and :$TUNNEL_VM_PORT for the length of
# the command.
#
#   scripts/via-tunnel.sh HOST command args...
#
# With HOST empty the command runs as is (the local Docker test stack).
set -euo pipefail

host=${1:-}
shift
[ -n "$host" ] || exec "$@"

nats_port=${TUNNEL_NATS_PORT:-14222}
vm_port=${TUNNEL_VM_PORT:-18428}
for port in "$nats_port" "$vm_port"; do
	if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
		echo "port $port is already in use here (another tunnel?): set TUNNEL_NATS_PORT / TUNNEL_VM_PORT" >&2
		exit 1
	fi
done

ssh -o BatchMode=yes -o ExitOnForwardFailure=yes -N \
	-L "127.0.0.1:$nats_port:127.0.0.1:4222" -L "127.0.0.1:$vm_port:127.0.0.1:8428" "$host" &
tunnel=$!
trap 'kill "$tunnel" 2>/dev/null || true' EXIT INT TERM

for _ in $(seq 50); do
	if (exec 3<>"/dev/tcp/127.0.0.1/$nats_port") 2>/dev/null; then
		"$@"
		exit $?
	fi
	kill -0 "$tunnel" 2>/dev/null || { echo "ssh tunnel to $host failed" >&2; exit 1; }
	sleep 0.2
done
echo "ssh tunnel to $host did not come up" >&2
exit 1
