#!/usr/bin/env bash
# Install NATS (JetStream) and VictoriaMetrics as systemd services on the host
# that runs the pool robot. Run it ON that host, as root:
#
#   sudo ./install-services.sh
#
# or from a dev machine with `make install-services` (copies this script to
# GORAI_POOL_HOST and runs it there under sudo).
#
# Native binaries from the official GitHub releases, checksum-verified, for
# linux amd64 or arm64. Safe to re-run: it upgrades or downgrades to the pinned
# versions, rewrites config and units, and restarts only what changed. Data is
# never touched.
#
# Settings (environment variables; defaults match compose.yaml and robot.json):
#   NATS_VERSION       2.12.15
#   VM_VERSION         1.110.0
#   DATA_DIR           /var/lib/gorai-pool   (nats/ and vm/ go under it; put it on
#                                             NVMe/eMMC, not an SD card)
#   NATS_LISTEN        0.0.0.0               (client address; 127.0.0.1 = this host only)
#   NATS_PORT          4222
#   NATS_MONITOR_PORT  8222                  (always bound to 127.0.0.1)
#   VM_LISTEN          0.0.0.0               (vmui and the import API)
#   VM_PORT            8428
#   VM_RETENTION       2y
#   SERVICE_USER       gorai                 (system user both services run as)
#
# The robot then uses the defaults in robot.json: NATS_URL=nats://localhost:4222,
# VM_URL=http://localhost:8428.

set -euo pipefail

NATS_VERSION=${NATS_VERSION:-2.12.15}
VM_VERSION=${VM_VERSION:-1.110.0}
DATA_DIR=${DATA_DIR:-/var/lib/gorai-pool}
NATS_LISTEN=${NATS_LISTEN:-0.0.0.0}
NATS_PORT=${NATS_PORT:-4222}
NATS_MONITOR_PORT=${NATS_MONITOR_PORT:-8222}
VM_LISTEN=${VM_LISTEN:-0.0.0.0}
VM_PORT=${VM_PORT:-8428}
VM_RETENTION=${VM_RETENTION:-2y}
SERVICE_USER=${SERVICE_USER:-gorai}

BIN_DIR=/usr/local/bin
NATS_CONF=/etc/nats/nats-server.conf
UNIT_DIR=/etc/systemd/system

log() { printf '\033[36m==>\033[0m %s\n' "$*"; }
die() { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run as root (sudo $0)"
command -v systemctl >/dev/null || die "systemd is required"
for c in curl tar sha256sum install; do
	command -v "$c" >/dev/null || die "missing $c (apt-get install -y $c)"
done

case "$(uname -m)" in
	x86_64 | amd64) ARCH=amd64 ;;
	aarch64 | arm64) ARCH=arm64 ;;
	*) die "unsupported CPU $(uname -m): need amd64 or arm64" ;;
esac
log "host: linux/$ARCH"

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# fetch URL FILE: download into $WORK.
fetch() { curl -fsSL --retry 3 -o "$WORK/$2" "$1" || die "download failed: $1"; }

# verify FILE SUMS: check FILE against its line in the SUMS file.
verify() {
	(cd "$WORK" && grep -E "[[:space:]]\*?$1\$" "$2" | sha256sum -c --quiet -) ||
		die "checksum mismatch for $1"
}

# install_if_changed SRC DST MODE: install SRC to DST; return 0 if DST changed.
install_if_changed() {
	if [ -f "$2" ] && cmp -s "$1" "$2"; then return 1; fi
	install -m "$3" "$1" "$2"
	return 0
}

# port_free PORT SERVICE: fail if PORT is held by something other than SERVICE
# (for example the `make nats-up` / `make stack-up` Docker containers).
port_free() {
	systemctl is-active --quiet "$2" && return 0
	if ss -Hltn "sport = :$1" 2>/dev/null | grep -q .; then
		die "port $1 is already in use (docker ps? make stack-down / nats-down / vm-down) - or set a different port"
	fi
}

declare -A CHANGED=()

# --- user and directories ----------------------------------------------------

if ! id "$SERVICE_USER" >/dev/null 2>&1; then
	log "creating system user $SERVICE_USER"
	useradd --system --no-create-home --home-dir "$DATA_DIR" --shell /usr/sbin/nologin "$SERVICE_USER"
fi
install -d -m 0750 -o "$SERVICE_USER" -g "$SERVICE_USER" "$DATA_DIR" "$DATA_DIR/nats" "$DATA_DIR/vm"
install -d -m 0755 /etc/nats

# --- NATS ----------------------------------------------------------------------

have=$("$BIN_DIR/nats-server" --version 2>/dev/null | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' || true)
if [ "$have" = "$NATS_VERSION" ]; then
	log "nats-server $NATS_VERSION already installed"
else
	log "installing nats-server $NATS_VERSION (have: ${have:-none})"
	base="https://github.com/nats-io/nats-server/releases/download/v$NATS_VERSION"
	tgz="nats-server-v$NATS_VERSION-linux-$ARCH.tar.gz"
	fetch "$base/$tgz" "$tgz"
	fetch "$base/SHA256SUMS" nats.sums
	verify "$tgz" nats.sums
	tar -xzf "$WORK/$tgz" -C "$WORK"
	install -m 0755 "$WORK/nats-server-v$NATS_VERSION-linux-$ARCH/nats-server" "$BIN_DIR/nats-server"
	CHANGED[nats-server]=1
fi

cat >"$WORK/nats-server.conf" <<EOF
# Managed by gorai-pool scripts/install-services.sh; edits are overwritten.
server_name: gorai-pool
host: $NATS_LISTEN
port: $NATS_PORT
http: 127.0.0.1:$NATS_MONITOR_PORT

jetstream {
  store_dir: "$DATA_DIR/nats"
}
EOF
install_if_changed "$WORK/nats-server.conf" "$NATS_CONF" 0644 && CHANGED[nats-server]=1

cat >"$WORK/nats-server.service" <<EOF
# Managed by gorai-pool scripts/install-services.sh; edits are overwritten.
[Unit]
Description=NATS server (JetStream) for gorai-pool
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$SERVICE_USER
Group=$SERVICE_USER
ExecStart=$BIN_DIR/nats-server -c $NATS_CONF
ExecReload=/bin/kill -HUP \$MAINPID
# lame duck mode: drain clients before exiting
KillSignal=SIGUSR2
TimeoutStopSec=60
Restart=on-failure
RestartSec=5
LimitNOFILE=65536
NoNewPrivileges=true
ProtectSystem=full
ProtectHome=true
PrivateTmp=true
ReadWritePaths=$DATA_DIR/nats

[Install]
WantedBy=multi-user.target
EOF
install_if_changed "$WORK/nats-server.service" "$UNIT_DIR/nats-server.service" 0644 && CHANGED[nats-server]=1

# --- VictoriaMetrics -------------------------------------------------------------

have=$("$BIN_DIR/victoria-metrics" -version 2>/dev/null | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+' | head -1 | tr -d v || true)
if [ "$have" = "$VM_VERSION" ]; then
	log "victoria-metrics $VM_VERSION already installed"
else
	log "installing victoria-metrics $VM_VERSION (have: ${have:-none})"
	base="https://github.com/VictoriaMetrics/VictoriaMetrics/releases/download/v$VM_VERSION"
	tgz="victoria-metrics-linux-$ARCH-v$VM_VERSION.tar.gz"
	fetch "$base/$tgz" "$tgz"
	fetch "$base/victoria-metrics-linux-$ARCH-v${VM_VERSION}_checksums.txt" vm.sums
	verify "$tgz" vm.sums
	tar -xzf "$WORK/$tgz" -C "$WORK" victoria-metrics-prod
	install -m 0755 "$WORK/victoria-metrics-prod" "$BIN_DIR/victoria-metrics"
	CHANGED[victoriametrics]=1
fi

cat >"$WORK/victoriametrics.service" <<EOF
# Managed by gorai-pool scripts/install-services.sh; edits are overwritten.
[Unit]
Description=VictoriaMetrics for gorai-pool
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$SERVICE_USER
Group=$SERVICE_USER
ExecStart=$BIN_DIR/victoria-metrics -storageDataPath=$DATA_DIR/vm -retentionPeriod=$VM_RETENTION -httpListenAddr=$VM_LISTEN:$VM_PORT
TimeoutStopSec=60
Restart=on-failure
RestartSec=5
LimitNOFILE=65536
NoNewPrivileges=true
ProtectSystem=full
ProtectHome=true
PrivateTmp=true
ReadWritePaths=$DATA_DIR/vm

[Install]
WantedBy=multi-user.target
EOF
install_if_changed "$WORK/victoriametrics.service" "$UNIT_DIR/victoriametrics.service" 0644 && CHANGED[victoriametrics]=1

# --- start ---------------------------------------------------------------------

port_free "$NATS_PORT" nats-server
port_free "$NATS_MONITOR_PORT" nats-server
port_free "$VM_PORT" victoriametrics

systemctl daemon-reload
for svc in nats-server victoriametrics; do
	systemctl enable --quiet "$svc"
	if [ -n "${CHANGED[$svc]:-}" ] || ! systemctl is-active --quiet "$svc"; then
		log "(re)starting $svc"
		systemctl restart "$svc"
	else
		log "$svc unchanged and running"
	fi
done

# wait_ok NAME URL: poll URL until it answers 2xx (30s).
wait_ok() {
	for _ in $(seq 30); do
		curl -fsS -o /dev/null "$2" 2>/dev/null && { log "$1 healthy ($2)"; return 0; }
		sleep 1
	done
	journalctl -u "$1" -n 30 --no-pager >&2 || true
	die "$1 did not become healthy: $2"
}
wait_ok nats-server "http://127.0.0.1:$NATS_MONITOR_PORT/healthz?js-enabled-only=true"
wait_ok victoriametrics "http://127.0.0.1:$VM_PORT/health"

cat <<EOF

Done.
  NATS              nats://localhost:$NATS_PORT (JetStream data: $DATA_DIR/nats)
  NATS monitor      http://127.0.0.1:$NATS_MONITOR_PORT
  VictoriaMetrics   http://localhost:$VM_PORT  (vmui: /vmui, data: $DATA_DIR/vm, retention $VM_RETENTION)

  systemctl status nats-server victoriametrics
  journalctl -u nats-server -u victoriametrics -f
EOF
