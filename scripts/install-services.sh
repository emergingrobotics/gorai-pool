#!/usr/bin/env bash
# Install the pool robot's whole stack as systemd services on the host that runs
# it: NATS (JetStream), VictoriaMetrics, the robot itself (gorai-pool) and the
# monitoring around them: node_exporter (host metrics), vmalert (evaluates
# alerts.yml) and Alertmanager (delivers alerts). VictoriaMetrics scrapes
# node_exporter, itself, vmalert, Alertmanager and the robot's /metrics. All are
# enabled and restart on any exit, so they come back after a crash or reboot.
# Run it ON that host, as root:
#
#   sudo ROBOT_BIN=./gorai-pool ROBOT_CONFIG=./robot.json ROBOT_ENV=./.envrc ./install-services.sh
#
# or from a dev machine with `make install-services`, which cross-compiles the
# robot, copies it, robot.json, the logins from .envrc and this script to
# GORAI_POOL_HOST and runs it there under sudo. After that, `make deploy`
# updates the robot without a password.
#
# Every binary is the official GitHub release,
# checksum-verified, for linux amd64 or arm64. Safe to re-run: it upgrades or
# downgrades to the pinned versions, rewrites config and units, and restarts only
# what changed. Data is never deleted.
#
# Only one robot may drive the pump: make sure no other one (another host, a
# local Docker test stack) is running against the same devices. Existing files
# in DATA_DIR (for example copied from an earlier host) are chowned to
# SERVICE_USER and used.
#
# Settings (environment variables; defaults match robot.json):
#   NATS_VERSION       2.12.15
#   VM_VERSION         1.110.0               (also vmalert)
#   NODE_EXPORTER_VERSION 1.9.1
#   ALERTMANAGER_VERSION  0.28.1
#   DATA_DIR           /var/lib/gorai-pool   (nats/, vm/ and pentair/ go under it;
#                                             put it on NVMe/eMMC, not an SD card)
#   NATS_LISTEN        127.0.0.1             (client address; 0.0.0.0 = reachable from the
#                                             network: anyone who can reach it can run the pump)
#   NATS_PORT          4222
#   NATS_MONITOR_PORT  8222                  (always bound to 127.0.0.1)
#   VM_LISTEN          127.0.0.1             (vmui and the import/delete APIs; tools reach both
#                                             over ssh: make watch HOST=..., scripts/via-tunnel.sh)
#   VM_PORT            8428
#   VM_RETENTION       2y
#   NODE_EXPORTER_PORT 9100, VMALERT_PORT 8880, ALERTMANAGER_PORT 9093,
#   ROBOT_METRICS_PORT 9101                  (all bound to 127.0.0.1)
#   SERVICE_USER       gorai                 (system user all three run as)
#   DEPLOY_USER        $SUDO_USER            (owns /opt/gorai-pool, may restart
#                                             gorai-pool via sudo without a password,
#                                             and reads its journal: `make deploy`)
#   ROBOT_BIN          (unset)               robot binary to install as /opt/gorai-pool/gorai-pool
#   ROBOT_CONFIG       (unset)               robot.json to install as /opt/gorai-pool/robot.json
#   ROBOT_ENV          (unset)               .envrc-style file; its PENTAIR_* and AQUATEMP_*
#                                             lines become /etc/gorai-pool/env, its ALERT_*
#                                             lines the Alertmanager config (unset: keep both)
#   ALERT_RULES        alerts.yml next to ROBOT_CONFIG, if there
#                                            vmalert rules to install as /etc/gorai-pool/alerts.yml
#                                            (unset and none installed: vmalert is not started)
#   PENTAIR_TOKENS     ~DEPLOY_USER/.config/pentair/tokens.json
#                                            seeds the robot's Pentair session if it has none
#   ROBOT_START        1                     1 = enable and start the robot; 0 = never change
#                                             whether it is enabled or running (it is only
#                                             restarted if already running and something changed)
#
# Alert delivery (ROBOT_ENV lines; any combination, none = alerts are only
# visible in vmui's Alerts tab and Alertmanager's UI):
#   ALERT_PUSHOVER_USER_KEY + ALERT_PUSHOVER_TOKEN   Pushover user key + application token
#   ALERT_NTFY_URL [+ ALERT_NTFY_TOKEN]              ntfy topic URL (https://ntfy.sh/<secret topic>)
#   ALERT_HEARTBEAT_URL                              dead man's switch (healthchecks.io ping URL):
#                                                    the always-firing Watchdog alert is POSTed every minute
#
# The control web site (web/VISION.md), when the release has it:
#   WEB_BIN            pool-web next to ROBOT_BIN, if there
#   WEB_USER           gorai-web             (system user the site runs as; DEPLOY_USER joins its group)
#   WEB_PORT           8090                  (127.0.0.1; Caddy proxies to it)
#   CADDY_VERSION      2.11.9
#   CADDY_DATA         /var/lib/caddy        (certificates; not under DATA_DIR, which is the robot's)
# With pool-web installed, robot.json lives in /opt/gorai-pool/conf/ (owned by
# WEB_USER; /opt/gorai-pool/robot.json links to it) with every earlier version in
# conf/versions/, and a release's robot.json is merged with the settings people
# changed on the site (pool-web render) instead of replacing them. The site's
# settings are the POOL_WEB_* lines of ROBOT_ENV (-> /etc/gorai-pool/web.env);
# with POOL_WEB_BASE_URL=https://<host>, Caddy serves <host> on ports 80/443
# with a Let's Encrypt certificate (kept in CADDY_DATA).
#
# The robot can run only once its binary, robot.json and env file are in place;
# until then the rest runs on its own.

set -euo pipefail

NATS_VERSION=${NATS_VERSION:-2.12.15}
VM_VERSION=${VM_VERSION:-1.110.0}
DATA_DIR=${DATA_DIR:-/var/lib/gorai-pool}
NATS_LISTEN=${NATS_LISTEN:-127.0.0.1}
NATS_PORT=${NATS_PORT:-4222}
NATS_MONITOR_PORT=${NATS_MONITOR_PORT:-8222}
VM_LISTEN=${VM_LISTEN:-127.0.0.1}
VM_PORT=${VM_PORT:-8428}
VM_RETENTION=${VM_RETENTION:-2y}
NODE_EXPORTER_VERSION=${NODE_EXPORTER_VERSION:-1.9.1}
ALERTMANAGER_VERSION=${ALERTMANAGER_VERSION:-0.28.1}
NODE_EXPORTER_PORT=${NODE_EXPORTER_PORT:-9100}
VMALERT_PORT=${VMALERT_PORT:-8880}
ALERTMANAGER_PORT=${ALERTMANAGER_PORT:-9093}
ROBOT_METRICS_PORT=${ROBOT_METRICS_PORT:-9101}
SERVICE_USER=${SERVICE_USER:-gorai}
DEPLOY_USER=${DEPLOY_USER:-${SUDO_USER:-}}
ROBOT_BIN=${ROBOT_BIN:-}
ROBOT_CONFIG=${ROBOT_CONFIG:-}
ROBOT_ENV=${ROBOT_ENV:-}
ROBOT_START=${ROBOT_START:-1}
ALERT_RULES=${ALERT_RULES:-}
WEB_BIN=${WEB_BIN:-}
if [ -z "$WEB_BIN" ] && [ -n "$ROBOT_BIN" ] && [ -f "$(dirname "$ROBOT_BIN")/pool-web" ]; then
	WEB_BIN="$(dirname "$ROBOT_BIN")/pool-web"
fi
WEB_USER=${WEB_USER:-gorai-web}
WEB_PORT=${WEB_PORT:-8090}
CADDY_VERSION=${CADDY_VERSION:-2.11.9}
CADDY_DATA=${CADDY_DATA:-/var/lib/caddy}
RELEASE_VERSION=
if [ -n "$ROBOT_CONFIG" ] && [ -f "$(dirname "$ROBOT_CONFIG")/VERSION" ]; then
	RELEASE_VERSION=$(head -1 "$(dirname "$ROBOT_CONFIG")/VERSION")
fi
if [ -z "$ALERT_RULES" ] && [ -n "$ROBOT_CONFIG" ] && [ -f "$(dirname "$ROBOT_CONFIG")/alerts.yml" ]; then
	ALERT_RULES="$(dirname "$ROBOT_CONFIG")/alerts.yml"
fi
[ "$DEPLOY_USER" = root ] && DEPLOY_USER=
if [ -z "${PENTAIR_TOKENS:-}" ] && [ -n "$DEPLOY_USER" ]; then
	PENTAIR_TOKENS="$(getent passwd "$DEPLOY_USER" | cut -d: -f6)/.config/pentair/tokens.json"
fi

BIN_DIR=/usr/local/bin
NATS_CONF=/etc/nats/nats-server.conf
UNIT_DIR=/etc/systemd/system
ROBOT_DIR=/opt/gorai-pool
ROBOT_ENV_FILE=/etc/gorai-pool/env
SUDOERS_FILE=/etc/sudoers.d/gorai-pool
VM_SCRAPE_CONF=/etc/victoriametrics/scrape.yml
ALERT_RULES_FILE=/etc/gorai-pool/alerts.yml
AM_DIR=/etc/alertmanager
CONF_DIR=$ROBOT_DIR/conf
WEB_ENV_FILE=/etc/gorai-pool/web.env
POLKIT_RULE=/etc/polkit-1/rules.d/50-gorai-pool-web.rules
CADDY_DIR=/etc/caddy

log() { printf '\033[36m==>\033[0m %s\n' "$*"; }
die() { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run as root (sudo $0)"
command -v systemctl >/dev/null || die "systemd is required"
[ -z "$DEPLOY_USER" ] || id "$DEPLOY_USER" >/dev/null 2>&1 || die "DEPLOY_USER $DEPLOY_USER does not exist"
for f in "$ROBOT_BIN" "$ROBOT_CONFIG" "$ROBOT_ENV" "$ALERT_RULES" "$WEB_BIN"; do
	[ -z "$f" ] || [ -f "$f" ] || die "no such file: $f"
done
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

# verify512 FILE SUMS: like verify, for SHA-512 sums files (Caddy's).
verify512() {
	(cd "$WORK" && grep -E "[[:space:]]\*?$1\$" "$2" | sha512sum -c --quiet -) ||
		die "checksum mismatch for $1"
}

# install_if_changed SRC DST MODE: install SRC to DST; return 0 if DST changed.
install_if_changed() {
	if [ -f "$2" ] && cmp -s "$1" "$2"; then return 1; fi
	install -m "$3" "$1" "$2"
	return 0
}

# install_release NAME WANT HAVE BASE_URL TARBALL SUMS MEMBER...: unless HAVE is
# WANT, download TARBALL, check it against the SUMS file and install each MEMBER
# (a path in the tarball) as $BIN_DIR/<its basename>. Returns 0 if it installed.
install_release() {
	local name=$1 want=$2 have=$3 base=$4 tgz=$5 sums=$6
	shift 6
	if [ "$have" = "$want" ]; then
		log "$name $want already installed"
		return 1
	fi
	log "installing $name $want (have: ${have:-none})"
	fetch "$base/$tgz" "$tgz"
	fetch "$base/$sums" "$name.sums"
	verify "$tgz" "$name.sums"
	tar -xzf "$WORK/$tgz" -C "$WORK" "$@"
	for m in "$@"; do install -m 0755 "$WORK/$m" "$BIN_DIR/$(basename "$m")"; done
}

# version_of BINARY FLAG: the first x.y.z in BINARY's version output ("" if none).
version_of() {
	[ -x "$1" ] || return 0
	"$1" "$2" 2>&1 | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -1 || true
}

# simple_unit DESCRIPTION EXECSTART [READWRITEPATH]: a hardened unit running as
# SERVICE_USER that restarts on any exit, forever (and waits for READWRITEPATH
# to be mounted, e.g. a data volume).
simple_unit() {
	cat <<EOF
# Managed by gorai-pool scripts/install-services.sh; edits are overwritten.
[Unit]
Description=$1
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0
${3:+RequiresMountsFor=$3}

[Service]
Type=simple
User=$SERVICE_USER
Group=$SERVICE_USER
ExecStart=$2
ExecReload=/bin/kill -HUP \$MAINPID
TimeoutStopSec=30
Restart=always
RestartSec=10
NoNewPrivileges=true
ProtectSystem=full
ProtectHome=true
PrivateTmp=true
${3:+ReadWritePaths=$3}

[Install]
WantedBy=multi-user.target
EOF
}

# port_free PORT SERVICE: fail if PORT is held by something other than SERVICE.
port_free() {
	systemctl is-active --quiet "$2" && return 0
	if ss -Hltn "sport = :$1" 2>/dev/null | grep -q .; then
		die "port $1 is already in use by another program (ss -ltnp 'sport = :$1') - stop it or set a different port"
	fi
}

declare -A CHANGED=()

# --- user and directories ----------------------------------------------------

if ! id "$SERVICE_USER" >/dev/null 2>&1; then
	log "creating system user $SERVICE_USER"
	useradd --system --no-create-home --home-dir "$DATA_DIR" --shell /usr/sbin/nologin "$SERVICE_USER"
fi
install -d -m 0750 -o "$SERVICE_USER" -g "$SERVICE_USER" "$DATA_DIR" "$DATA_DIR/nats" "$DATA_DIR/vm" "$DATA_DIR/pentair" "$DATA_DIR/alertmanager"
install -d -m 0755 /etc/nats /etc/victoriametrics
install -d -m 0750 -g "$SERVICE_USER" "$AM_DIR" "$AM_DIR/secrets"
install -d -m 0750 -g "$SERVICE_USER" /etc/gorai-pool
install -d -m 0755 -o "${DEPLOY_USER:-root}" -g "${DEPLOY_USER:-root}" "$ROBOT_DIR"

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
# Like the robot: restart on any exit, retry forever.
StartLimitIntervalSec=0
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
Restart=always
RestartSec=10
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
# Like the robot: restart on any exit, retry forever.
StartLimitIntervalSec=0
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$SERVICE_USER
Group=$SERVICE_USER
ExecStart=$BIN_DIR/victoria-metrics -storageDataPath=$DATA_DIR/vm -retentionPeriod=$VM_RETENTION -httpListenAddr=$VM_LISTEN:$VM_PORT -promscrape.config=$VM_SCRAPE_CONF -vmalert.proxyURL=http://127.0.0.1:$VMALERT_PORT
TimeoutStopSec=60
Restart=always
RestartSec=10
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

# What VictoriaMetrics scrapes. A target that is not running (the robot after
# aws-stop) is just "up 0"; the alerts take that into account.
cat >"$WORK/scrape.yml" <<EOF
# Managed by gorai-pool scripts/install-services.sh; edits are overwritten.
global:
  scrape_interval: 30s
scrape_configs:
  - job_name: victoriametrics
    static_configs: [{ targets: ["127.0.0.1:$VM_PORT"], labels: { host: "$(hostname)" } }]
  - job_name: node
    static_configs: [{ targets: ["127.0.0.1:$NODE_EXPORTER_PORT"], labels: { host: "$(hostname)" } }]
  - job_name: vmalert
    static_configs: [{ targets: ["127.0.0.1:$VMALERT_PORT"], labels: { host: "$(hostname)" } }]
  - job_name: alertmanager
    static_configs: [{ targets: ["127.0.0.1:$ALERTMANAGER_PORT"], labels: { host: "$(hostname)" } }]
  - job_name: gorai-pool
    static_configs: [{ targets: ["127.0.0.1:$ROBOT_METRICS_PORT"], labels: { host: "$(hostname)" } }]
EOF
install_if_changed "$WORK/scrape.yml" "$VM_SCRAPE_CONF" 0644 && CHANGED[victoriametrics]=1

# --- node_exporter -----------------------------------------------------------------

install_release node_exporter "$NODE_EXPORTER_VERSION" "$(version_of "$BIN_DIR/node_exporter" --version)" \
	"https://github.com/prometheus/node_exporter/releases/download/v$NODE_EXPORTER_VERSION" \
	"node_exporter-$NODE_EXPORTER_VERSION.linux-$ARCH.tar.gz" sha256sums.txt \
	"node_exporter-$NODE_EXPORTER_VERSION.linux-$ARCH/node_exporter" && CHANGED[node_exporter]=1

# The systemd collector reports the state and restart count of the stack's units
# ([.] not \. : systemd would eat the backslash).
simple_unit "node_exporter: host metrics for gorai-pool" \
	"$BIN_DIR/node_exporter --web.listen-address=127.0.0.1:$NODE_EXPORTER_PORT --collector.systemd --collector.systemd.enable-restarts-metrics --collector.systemd.unit-include=(gorai-pool|gorai-pool-web|caddy|nats-server|victoriametrics|vmalert|alertmanager|node_exporter|zerotier-one|ssh)[.]service" \
	>"$WORK/node_exporter.service"
install_if_changed "$WORK/node_exporter.service" "$UNIT_DIR/node_exporter.service" 0644 && CHANGED[node_exporter]=1

# --- Alertmanager --------------------------------------------------------------------

install_release alertmanager "$ALERTMANAGER_VERSION" "$(version_of "$BIN_DIR/alertmanager" --version)" \
	"https://github.com/prometheus/alertmanager/releases/download/v$ALERTMANAGER_VERSION" \
	"alertmanager-$ALERTMANAGER_VERSION.linux-$ARCH.tar.gz" sha256sums.txt \
	"alertmanager-$ALERTMANAGER_VERSION.linux-$ARCH/alertmanager" \
	"alertmanager-$ALERTMANAGER_VERSION.linux-$ARCH/amtool" && CHANGED[alertmanager]=1

# Delivery comes from the ALERT_* lines of ROBOT_ENV; secrets go in files under
# $AM_DIR/secrets (root:SERVICE_USER 0640), never in the config itself.
if [ -n "$ROBOT_ENV" ]; then
	# envval NAME: NAME's value in ROBOT_ENV, quotes stripped ("" if unset).
	envval() {
		sed -nE "s/^[[:space:]]*(export[[:space:]]+)?$1=(.*)$/\2/p" "$ROBOT_ENV" | tail -1 |
			sed -E "s/^[\"']//; s/[\"']\$//"
	}
	# secret NAME VALUE: install VALUE as $AM_DIR/secrets/NAME, or remove it if empty.
	secret() {
		if [ -z "$2" ]; then
			[ ! -e "$AM_DIR/secrets/$1" ] || { rm -f "$AM_DIR/secrets/$1"; CHANGED[alertmanager]=1; }
			return
		fi
		printf '%s' "$2" >"$WORK/secret"
		install_if_changed "$WORK/secret" "$AM_DIR/secrets/$1" 0640 && CHANGED[alertmanager]=1
		chown "root:$SERVICE_USER" "$AM_DIR/secrets/$1"
	}
	po_user=$(envval ALERT_PUSHOVER_USER_KEY)
	po_token=$(envval ALERT_PUSHOVER_TOKEN)
	ntfy_url=$(envval ALERT_NTFY_URL)
	ntfy_token=$(envval ALERT_NTFY_TOKEN)
	heartbeat=$(envval ALERT_HEARTBEAT_URL)
	[ -z "$po_user$po_token" ] || [ -n "$po_user" -a -n "$po_token" ] ||
		die "set both ALERT_PUSHOVER_USER_KEY and ALERT_PUSHOVER_TOKEN, or neither"
	[ -z "$ntfy_token" ] || [ -n "$ntfy_url" ] || die "ALERT_NTFY_TOKEN without ALERT_NTFY_URL"
	# ntfy's built-in "alertmanager" template turns the webhook JSON into a readable message.
	[ -z "$ntfy_url" ] || case "$ntfy_url" in *\?*) ntfy_url="$ntfy_url&template=alertmanager" ;; *) ntfy_url="$ntfy_url?template=alertmanager" ;; esac
	secret pushover_user_key "$po_user"
	secret pushover_token "$po_token"
	secret ntfy_url "$ntfy_url"
	secret ntfy_token "$ntfy_token"
	secret heartbeat_url "$heartbeat"

	{
		cat <<EOF
# Managed by gorai-pool scripts/install-services.sh (from the ALERT_* lines of
# ROBOT_ENV); edits are overwritten.
route:
  receiver: notify
  group_by: [alertname]
  group_wait: 30s
  group_interval: 5m
  repeat_interval: 4h
  routes:
    - matchers: ['alertname="Watchdog"']
      receiver: heartbeat
      group_wait: 0s
      group_interval: 1m
      repeat_interval: 1m
receivers:
  - name: notify
EOF
		if [ -n "$po_user" ]; then
			cat <<EOF
    pushover_configs:
      - user_key_file: $AM_DIR/secrets/pushover_user_key
        token_file: $AM_DIR/secrets/pushover_token
        # critical: high priority (sounds in quiet hours); resolved: quiet.
        priority: '{{ if eq .Status "firing" }}{{ if eq .CommonLabels.severity "critical" }}1{{ else }}0{{ end }}{{ else }}-1{{ end }}'
        title: '{{ if eq .Status "firing" }}{{ .CommonLabels.severity | toUpper }}{{ else }}RESOLVED{{ end }}: {{ .CommonLabels.alertname }} ({{ .CommonLabels.host }})'
        message: '{{ range .Alerts }}{{ .Annotations.summary }}{{ "\n" }}{{ end }}'
EOF
		fi
		if [ -n "$ntfy_url" ]; then
			echo "    webhook_configs:"
			echo "      - url_file: $AM_DIR/secrets/ntfy_url"
			[ -z "$ntfy_token" ] || cat <<EOF
        http_config:
          authorization:
            credentials_file: $AM_DIR/secrets/ntfy_token
EOF
		fi
		echo "  - name: heartbeat"
		if [ -n "$heartbeat" ]; then
			cat <<EOF
    webhook_configs:
      - url_file: $AM_DIR/secrets/heartbeat_url
        send_resolved: false
EOF
		fi
	} >"$WORK/alertmanager.yml"
	"$BIN_DIR/amtool" check-config "$WORK/alertmanager.yml" >"$WORK/amtool.out" 2>&1 ||
		{ cat "$WORK/amtool.out" >&2; die "generated Alertmanager config is invalid"; }
	install_if_changed "$WORK/alertmanager.yml" "$AM_DIR/alertmanager.yml" 0640 && CHANGED[alertmanager]=1
	chown "root:$SERVICE_USER" "$AM_DIR/alertmanager.yml"
	[ -n "$po_user$ntfy_url" ] || log "no ALERT_PUSHOVER_* / ALERT_NTFY_URL: alerts are not delivered anywhere (vmui Alerts tab only)"
	[ -n "$heartbeat" ] || log "no ALERT_HEARTBEAT_URL: nothing outside this host notices if it dies"
fi
if [ ! -f "$AM_DIR/alertmanager.yml" ]; then
	# First install without ROBOT_ENV: deliver nowhere until there is one.
	printf 'route:\n  receiver: none\nreceivers:\n  - name: none\n' >"$WORK/alertmanager.yml"
	install -m 0640 -g "$SERVICE_USER" "$WORK/alertmanager.yml" "$AM_DIR/alertmanager.yml"
	CHANGED[alertmanager]=1
fi

# No clustering (one host): --cluster.listen-address= keeps port 9094 closed.
simple_unit "Alertmanager for gorai-pool" \
	"$BIN_DIR/alertmanager --config.file=$AM_DIR/alertmanager.yml --storage.path=$DATA_DIR/alertmanager --web.listen-address=127.0.0.1:$ALERTMANAGER_PORT --cluster.listen-address=" \
	"$DATA_DIR/alertmanager" >"$WORK/alertmanager.service"
install_if_changed "$WORK/alertmanager.service" "$UNIT_DIR/alertmanager.service" 0644 && CHANGED[alertmanager]=1

# --- vmalert -------------------------------------------------------------------------

have=$("$BIN_DIR/vmalert" -version 2>/dev/null | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+' | head -1 | tr -d v || true)
install_release vmalert "$VM_VERSION" "$have" \
	"https://github.com/VictoriaMetrics/VictoriaMetrics/releases/download/v$VM_VERSION" \
	"vmutils-linux-$ARCH-v$VM_VERSION.tar.gz" "vmutils-linux-$ARCH-v${VM_VERSION}_checksums.txt" \
	vmalert-prod && { mv "$BIN_DIR/vmalert-prod" "$BIN_DIR/vmalert"; CHANGED[vmalert]=1; }

if [ -n "$ALERT_RULES" ]; then
	"$BIN_DIR/vmalert" -dryRun -rule="$ALERT_RULES" >"$WORK/vmalert.out" 2>&1 ||
		{ cat "$WORK/vmalert.out" >&2; die "$ALERT_RULES is not a valid vmalert rules file"; }
	install_if_changed "$ALERT_RULES" "$ALERT_RULES_FILE" 0644 && CHANGED[vmalert]=1
fi
VMALERT_READY=
VMALERT_STATE="not started: no rules (ALERT_RULES)"
[ -f "$ALERT_RULES_FILE" ] && { VMALERT_READY=1; VMALERT_STATE="rules: $ALERT_RULES_FILE"; } || log "no alert rules installed (ALERT_RULES): vmalert not started"

# Alert state is written back to VictoriaMetrics (ALERTS, ALERTS_FOR_STATE) and
# restored from it after a restart. host= labels every notification.
simple_unit "vmalert: evaluates gorai-pool alert rules" \
	"$BIN_DIR/vmalert -rule=$ALERT_RULES_FILE -datasource.url=http://127.0.0.1:$VM_PORT -remoteWrite.url=http://127.0.0.1:$VM_PORT -remoteRead.url=http://127.0.0.1:$VM_PORT -notifier.url=http://127.0.0.1:$ALERTMANAGER_PORT -external.label=host=$(hostname) -evaluationInterval=30s -httpListenAddr=127.0.0.1:$VMALERT_PORT" \
	>"$WORK/vmalert.service"
install_if_changed "$WORK/vmalert.service" "$UNIT_DIR/vmalert.service" 0644 && CHANGED[vmalert]=1

# --- robot ----------------------------------------------------------------------

# Binary and robot.json live in ROBOT_DIR, owned by DEPLOY_USER, so `make deploy`
# can replace them over ssh without sudo.
own=${DEPLOY_USER:-root}
# The binary that will run decides what is valid: the release's when there is
# one. Config is checked and merged with it first; the binary goes in place
# last, so a failure leaves the old binary with the old robot.json.
CHECK_BIN="$ROBOT_DIR/gorai-pool"
if [ -n "$ROBOT_BIN" ]; then
	"$ROBOT_BIN" version >/dev/null 2>&1 || die "$ROBOT_BIN does not run on this host (wrong GORAI_POOL_CPU?)"
	CHECK_BIN="$ROBOT_BIN"
fi
if [ -n "$ROBOT_CONFIG" ] && [ -x "$CHECK_BIN" ]; then
	"$CHECK_BIN" validate "$ROBOT_CONFIG" >"$WORK/validate.out" 2>&1 ||
		{ cat "$WORK/validate.out" >&2; die "$ROBOT_CONFIG is not a valid robot config"; }
	"$CHECK_BIN" check-config "$ROBOT_CONFIG" >"$WORK/check.out" 2>&1 ||
		{ cat "$WORK/check.out" >&2; die "$ROBOT_CONFIG has invalid settings"; }
fi

# --- control web site ------------------------------------------------------------

if [ -n "$WEB_BIN" ]; then
	install_if_changed "$WEB_BIN" "$BIN_DIR/pool-web" 0755 && CHANGED[gorai-pool-web]=1
fi
WEB=
[ -x "$BIN_DIR/pool-web" ] && WEB=1
if [ -n "$WEB" ]; then
	if ! id "$WEB_USER" >/dev/null 2>&1; then
		log "creating system user $WEB_USER"
		useradd --system --no-create-home --home-dir "$CONF_DIR" --shell /usr/sbin/nologin "$WEB_USER"
	fi
	if [ -n "$DEPLOY_USER" ] && ! id -nG "$DEPLOY_USER" | grep -qw "$WEB_USER"; then
		log "adding $DEPLOY_USER to $WEB_USER (make deploy writes robot.json in $CONF_DIR)"
		usermod -aG "$WEB_USER" "$DEPLOY_USER"
	fi
	# conf/: robot.json and its versions, writable by the site and the deploy
	# user (group, setgid); the robot binary next to it is not.
	install -d -m 2775 -o "$WEB_USER" -g "$WEB_USER" "$CONF_DIR" "$CONF_DIR/versions"
	if [ -f "$ROBOT_DIR/robot.json" ] && [ ! -L "$ROBOT_DIR/robot.json" ]; then
		[ -f "$CONF_DIR/robot.json" ] || cp -p "$ROBOT_DIR/robot.json" "$CONF_DIR/robot.json"
		log "robot.json moves to $CONF_DIR (the site keeps its versions there)"
		ln -sfn conf/robot.json "$ROBOT_DIR/robot.json.new"
		mv -Tf "$ROBOT_DIR/robot.json.new" "$ROBOT_DIR/robot.json"
	fi
	[ -e "$ROBOT_DIR/robot.json" ] || [ -L "$ROBOT_DIR/robot.json" ] || ln -sfn conf/robot.json "$ROBOT_DIR/robot.json"
	[ -z "$RELEASE_VERSION" ] || printf '%s\n' "$RELEASE_VERSION" >"$CONF_DIR/VERSION"
	if [ -n "$ROBOT_CONFIG" ]; then
		before=$(sha256sum "$CONF_DIR/robot.json" 2>/dev/null || true)
		if [ ! -f "$CONF_DIR/robot.json" ]; then
			install -m 0664 "$ROBOT_CONFIG" "$CONF_DIR/robot.json"
		else
			POOL_WEB_ROBOT_DIR="$CONF_DIR" POOL_WEB_ROBOT_BIN="$CHECK_BIN" \
				"$BIN_DIR/pool-web" render "$ROBOT_CONFIG" "deploy ${RELEASE_VERSION:-release}" ||
				die "could not merge the release's robot.json with the site's settings"
		fi
		[ "$before" = "$(sha256sum "$CONF_DIR/robot.json")" ] || CHANGED[gorai-pool]=1
	fi
	chown -R "$WEB_USER:$WEB_USER" "$CONF_DIR"
	find "$CONF_DIR" -type d -exec chmod 2775 {} +
	find "$CONF_DIR" -type f -exec chmod 0664 {} +
elif [ -n "$ROBOT_CONFIG" ]; then
	install_if_changed "$ROBOT_CONFIG" "$ROBOT_DIR/robot.json" 0644 && CHANGED[gorai-pool]=1
	chown "$own:$own" "$ROBOT_DIR/robot.json"
fi
if [ -n "$ROBOT_BIN" ]; then
	install_if_changed "$ROBOT_BIN" "$ROBOT_DIR/gorai-pool" 0755 && CHANGED[gorai-pool]=1
	chown "$own:$own" "$ROBOT_DIR/gorai-pool"
fi

# Only the logins the robot reads. PENTAIR_TOKEN_FILE, NATS_URL and VM_URL are set
# in the unit (an EnvironmentFile would override them).
if [ -n "$ROBOT_ENV" ]; then
	{
		echo "# Managed by gorai-pool scripts/install-services.sh (from ROBOT_ENV); edits are overwritten."
		sed -nE 's/^[[:space:]]*(export[[:space:]]+)?((PENTAIR|AQUATEMP)_[A-Z0-9_]+=.*)$/\2/p' "$ROBOT_ENV" |
			grep -v '^PENTAIR_TOKEN_FILE=' || true
	} >"$WORK/env"
	grep -q '^PENTAIR_USERNAME=.' "$WORK/env" || die "$ROBOT_ENV has no PENTAIR_USERNAME"
	grep -q '^AQUATEMP_USERNAME=.' "$WORK/env" || die "$ROBOT_ENV has no AQUATEMP_USERNAME"
	install_if_changed "$WORK/env" "$ROBOT_ENV_FILE" 0640 && CHANGED[gorai-pool]=1
	chown "root:$SERVICE_USER" "$ROBOT_ENV_FILE"
	chmod 0640 "$ROBOT_ENV_FILE"
fi

cat >"$WORK/gorai-pool.service" <<EOF
# Managed by gorai-pool scripts/install-services.sh; edits are overwritten.
[Unit]
Description=gorai-pool robot (pool pump, heat pump, sampler, thermostat, recorder)
After=network-online.target nats-server.service victoriametrics.service
Wants=network-online.target nats-server.service victoriametrics.service
# Keep retrying forever: the cloud APIs or the network may be down at boot.
StartLimitIntervalSec=0

[Service]
Type=simple
User=$SERVICE_USER
Group=$SERVICE_USER
EnvironmentFile=$ROBOT_ENV_FILE
Environment=NATS_URL=nats://localhost:$NATS_PORT
Environment=VM_URL=http://localhost:$VM_PORT
Environment=PENTAIR_TOKEN_FILE=$DATA_DIR/pentair/tokens.json
Environment=METRICS_LISTEN=127.0.0.1:$ROBOT_METRICS_PORT
# nats-server has no readiness notification: "started" comes ~1s before it
# accepts clients, and the robot exits if it cannot connect. Wait for JetStream.
ExecStartPre=/bin/sh -c 'for i in \$\$(seq 60); do curl -fsS -o /dev/null "http://127.0.0.1:$NATS_MONITOR_PORT/healthz?js-enabled-only=true" 2>/dev/null && exit 0; sleep 1; done; echo "NATS not ready after 60s" >&2; exit 1'
ExecStart=$ROBOT_DIR/gorai-pool run $ROBOT_DIR/robot.json
# A stop mid-sample must leave time to stop the pump program and turn the heat
# pump back on.
KillSignal=SIGTERM
TimeoutStopSec=180
Restart=always
RestartSec=10
NoNewPrivileges=true
ProtectSystem=full
ProtectHome=true
PrivateTmp=true
ReadWritePaths=$DATA_DIR/pentair

[Install]
WantedBy=multi-user.target
EOF
install_if_changed "$WORK/gorai-pool.service" "$UNIT_DIR/gorai-pool.service" 0644 && CHANGED[gorai-pool]=1

# `make deploy` restarts the robot and reads its journal as DEPLOY_USER.
if [ -n "$DEPLOY_USER" ]; then
	{
		echo "# Managed by gorai-pool scripts/install-services.sh; edits are overwritten."
		printf '%s ALL=(root) NOPASSWD:' "$DEPLOY_USER"
		sep=' '
		for sc in /usr/bin/systemctl /bin/systemctl; do
			for verb in start stop restart; do
				printf '%s%s %s gorai-pool.service' "$sep" "$sc" "$verb"
				sep=', '
			done
		done
		echo
	} >"$WORK/sudoers"
	visudo -cqf "$WORK/sudoers" || die "generated sudoers file is invalid"
	install_if_changed "$WORK/sudoers" "$SUDOERS_FILE" 0440 || true
	if getent group systemd-journal >/dev/null && ! id -nG "$DEPLOY_USER" | grep -qw systemd-journal; then
		log "adding $DEPLOY_USER to systemd-journal (journalctl -u gorai-pool without sudo; next login)"
		usermod -aG systemd-journal "$DEPLOY_USER"
	fi
fi

# The site's settings: the POOL_WEB_* lines of ROBOT_ENV.
WEB_HOST=
if [ -n "$WEB" ] && [ -n "$ROBOT_ENV" ]; then
	{
		echo "# Managed by gorai-pool scripts/install-services.sh (POOL_WEB_* lines of ROBOT_ENV); edits are overwritten."
		sed -nE 's/^[[:space:]]*(export[[:space:]]+)?(POOL_WEB_[A-Z0-9_]+=.*)$/\2/p' "$ROBOT_ENV" | grep -v '^POOL_WEB_DEV_USER=' || true
	} >"$WORK/web.env"
	install_if_changed "$WORK/web.env" "$WEB_ENV_FILE" 0640 && CHANGED[gorai-pool-web]=1
	chown "root:$WEB_USER" "$WEB_ENV_FILE"
	chmod 0640 "$WEB_ENV_FILE"
fi
if [ -n "$WEB" ] && [ -f "$WEB_ENV_FILE" ]; then
	WEB_HOST=$(sed -nE 's#^POOL_WEB_BASE_URL=["'\'']?https://([A-Za-z0-9.-]+)/?["'\'']?$#\1#p' "$WEB_ENV_FILE" | tail -1)
fi

if [ -n "$WEB_HOST" ]; then
	cat >"$WORK/gorai-pool-web.service" <<UNIT_END
# Managed by gorai-pool scripts/install-services.sh; edits are overwritten.
[Unit]
Description=gorai-pool control web site ($WEB_HOST)
After=network-online.target nats-server.service
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
User=$WEB_USER
Group=$WEB_USER
# Reads the robot's log for the Admin page (journalctl -u gorai-pool).
SupplementaryGroups=systemd-journal
EnvironmentFile=$WEB_ENV_FILE
Environment=POOL_WEB_LISTEN=127.0.0.1:$WEB_PORT
Environment=POOL_WEB_ROBOT_DIR=$CONF_DIR
Environment=POOL_WEB_ROBOT_BIN=$ROBOT_DIR/gorai-pool
Environment=NATS_URL=nats://127.0.0.1:$NATS_PORT
Environment=VM_URL=http://127.0.0.1:$VM_PORT
Environment=VMALERT_URL=http://127.0.0.1:$VMALERT_PORT
ExecStart=$BIN_DIR/pool-web
Restart=always
RestartSec=5
UMask=0002
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=$CONF_DIR
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true
RestrictNamespaces=true
CapabilityBoundingSet=
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX

[Install]
WantedBy=multi-user.target
UNIT_END
	install_if_changed "$WORK/gorai-pool-web.service" "$UNIT_DIR/gorai-pool-web.service" 0644 && CHANGED[gorai-pool-web]=1

	# The site may restart the robot (to apply a setting), and nothing else.
	cat >"$WORK/polkit.rules" <<RULES_END
// Managed by gorai-pool scripts/install-services.sh; edits are overwritten.
polkit.addRule(function(action, subject) {
  if (action.id == "org.freedesktop.systemd1.manage-units" &&
      action.lookup("unit") == "gorai-pool.service" &&
      action.lookup("verb") == "restart" &&
      subject.user == "$WEB_USER") {
    return polkit.Result.YES;
  }
});
RULES_END
	install -d -m 0750 -g polkitd /etc/polkit-1/rules.d 2>/dev/null || install -d -m 0755 /etc/polkit-1/rules.d
	install_if_changed "$WORK/polkit.rules" "$POLKIT_RULE" 0644 || true

	# --- Caddy: HTTPS for the site ---
	have=$(version_of "$BIN_DIR/caddy" version)
	if [ "$have" != "$CADDY_VERSION" ]; then
		log "installing caddy $CADDY_VERSION (have: ${have:-none})"
		base="https://github.com/caddyserver/caddy/releases/download/v$CADDY_VERSION"
		tgz="caddy_${CADDY_VERSION}_linux_$ARCH.tar.gz"
		fetch "$base/$tgz" "$tgz"
		fetch "$base/caddy_${CADDY_VERSION}_checksums.txt" caddy.sums
		verify512 "$tgz" caddy.sums
		tar -xzf "$WORK/$tgz" -C "$WORK" caddy
		install -m 0755 "$WORK/caddy" "$BIN_DIR/caddy"
		CHANGED[caddy]=1
	else
		log "caddy $CADDY_VERSION already installed"
	fi
	id caddy >/dev/null 2>&1 || useradd --system --no-create-home --home-dir "$CADDY_DATA" --shell /usr/sbin/nologin caddy
	install -d -m 0750 -o caddy -g caddy "$CADDY_DATA"
	install -d -m 0755 "$CADDY_DIR"
	cat >"$WORK/Caddyfile" <<CADDY_END
# Managed by gorai-pool scripts/install-services.sh; edits are overwritten.
{
	admin off
}

$WEB_HOST {
	encode gzip
	header {
		Strict-Transport-Security "max-age=31536000"
		-Server
	}
	reverse_proxy 127.0.0.1:$WEB_PORT
}
CADDY_END
	"$BIN_DIR/caddy" validate --adapter caddyfile --config "$WORK/Caddyfile" >"$WORK/caddy.out" 2>&1 ||
		{ cat "$WORK/caddy.out" >&2; die "generated Caddyfile is invalid"; }
	install_if_changed "$WORK/Caddyfile" "$CADDY_DIR/Caddyfile" 0644 && CHANGED[caddy]=1
	cat >"$WORK/caddy.service" <<CUNIT_END
# Managed by gorai-pool scripts/install-services.sh; edits are overwritten.
[Unit]
Description=Caddy: HTTPS for the gorai-pool web site ($WEB_HOST)
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0
RequiresMountsFor=$CADDY_DATA

[Service]
Type=notify
User=caddy
Group=caddy
Environment=XDG_DATA_HOME=$CADDY_DATA XDG_CONFIG_HOME=$CADDY_DATA
ExecStart=$BIN_DIR/caddy run --environ --config $CADDY_DIR/Caddyfile --adapter caddyfile
TimeoutStopSec=10
Restart=always
RestartSec=5
LimitNOFILE=65536
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=$CADDY_DATA
ProtectHome=true
PrivateTmp=true
PrivateDevices=true

[Install]
WantedBy=multi-user.target
CUNIT_END
	install_if_changed "$WORK/caddy.service" "$UNIT_DIR/caddy.service" 0644 && CHANGED[caddy]=1
fi

ROBOT_READY=1
ROBOT_STATE=installed
for f in "$ROBOT_DIR/gorai-pool" "$ROBOT_DIR/robot.json" "$ROBOT_ENV_FILE"; do
	[ -f "$f" ] || { ROBOT_READY=; ROBOT_STATE="not installed"; log "robot not installed yet: no $f (set ROBOT_BIN / ROBOT_CONFIG / ROBOT_ENV)"; }
done

# --- data ----------------------------------------------------------------------

# Data copied from elsewhere (or written by an earlier user) becomes the service user's.
if [ -n "$(find "$DATA_DIR" ! -user "$SERVICE_USER" -print -quit)" ]; then
	log "chowning $DATA_DIR to $SERVICE_USER"
	chown -R "$SERVICE_USER:$SERVICE_USER" "$DATA_DIR"
fi

# Seed the robot's Pentair session. The robot keeps it fresh from then on.
if [ ! -f "$DATA_DIR/pentair/tokens.json" ] && [ -n "${PENTAIR_TOKENS:-}" ] && [ -f "$PENTAIR_TOKENS" ]; then
	log "seeding the Pentair session from $PENTAIR_TOKENS"
	install -m 0600 -o "$SERVICE_USER" -g "$SERVICE_USER" "$PENTAIR_TOKENS" "$DATA_DIR/pentair/tokens.json"
fi

# --- start ---------------------------------------------------------------------

port_free "$NATS_PORT" nats-server
port_free "$NATS_MONITOR_PORT" nats-server
port_free "$VM_PORT" victoriametrics
port_free "$NODE_EXPORTER_PORT" node_exporter
port_free "$ALERTMANAGER_PORT" alertmanager
port_free "$VMALERT_PORT" vmalert

systemctl daemon-reload
SERVICES=(nats-server victoriametrics node_exporter alertmanager)
[ -z "$VMALERT_READY" ] || SERVICES+=(vmalert)
for svc in "${SERVICES[@]}"; do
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
wait_ok node_exporter "http://127.0.0.1:$NODE_EXPORTER_PORT/metrics"
wait_ok alertmanager "http://127.0.0.1:$ALERTMANAGER_PORT/-/ready"
[ -z "$VMALERT_READY" ] || wait_ok vmalert "http://127.0.0.1:$VMALERT_PORT/health"

# check_robot: fail loudly if the robot did not stay up after a (re)start.
check_robot() {
	sleep 5
	if ! systemctl is-active --quiet gorai-pool; then
		journalctl -u gorai-pool -n 30 --no-pager >&2 || true
		die "gorai-pool is not running"
	fi
	log "gorai-pool running"
}

if [ -n "$ROBOT_READY" ] && [ "$ROBOT_START" = 1 ]; then
	systemctl enable --quiet gorai-pool
	ROBOT_STATE=enabled
	if [ -n "${CHANGED[gorai-pool]:-}" ] || ! systemctl is-active --quiet gorai-pool; then
		log "(re)starting gorai-pool (a running sample gets up to 3m to finish)"
		systemctl restart gorai-pool
	else
		log "gorai-pool unchanged and running"
	fi
	check_robot
elif [ -n "$ROBOT_READY" ]; then
	# Installed only: whether the robot runs is decided elsewhere (aws-start/aws-stop).
	ROBOT_STATE="$(systemctl is-enabled gorai-pool 2>/dev/null || true), $(systemctl is-active gorai-pool 2>/dev/null || true)"
	if systemctl is-active --quiet gorai-pool; then
		if [ -n "${CHANGED[gorai-pool]:-}" ]; then
			log "restarting the running gorai-pool on the new version (a running sample gets up to 3m)"
			systemctl restart gorai-pool
			check_robot
		else
			log "gorai-pool unchanged and running"
		fi
	else
		log "gorai-pool installed, not running (ROBOT_START=0: start it deliberately)"
	fi
fi

WEB_STATE="not installed (no pool-web in the release, or no POOL_WEB_BASE_URL)"
if [ -n "$WEB_HOST" ]; then
	port_free "$WEB_PORT" gorai-pool-web
	systemctl daemon-reload
	for svc in gorai-pool-web caddy; do
		systemctl enable --quiet "$svc"
		if [ -n "${CHANGED[$svc]:-}" ] || ! systemctl is-active --quiet "$svc"; then
			log "(re)starting $svc"
			systemctl restart "$svc"
		else
			log "$svc unchanged and running"
		fi
	done
	wait_ok gorai-pool-web "http://127.0.0.1:$WEB_PORT/healthz"
	WEB_STATE="https://$WEB_HOST (pool-web on 127.0.0.1:$WEB_PORT behind Caddy; robot.json in $CONF_DIR)"
fi

cat <<EOF

Done.
  NATS              nats://localhost:$NATS_PORT (JetStream data: $DATA_DIR/nats)
  NATS monitor      http://127.0.0.1:$NATS_MONITOR_PORT
  VictoriaMetrics   http://localhost:$VM_PORT  (vmui: /vmui, data: $DATA_DIR/vm, retention $VM_RETENTION)
  Robot             $ROBOT_DIR/gorai-pool run $ROBOT_DIR/robot.json ($ROBOT_STATE)
                    metrics http://127.0.0.1:$ROBOT_METRICS_PORT/metrics
  node_exporter     http://127.0.0.1:$NODE_EXPORTER_PORT/metrics
  Alertmanager      http://127.0.0.1:$ALERTMANAGER_PORT (delivery: $AM_DIR/alertmanager.yml)
  vmalert           http://127.0.0.1:$VMALERT_PORT ($VMALERT_STATE; also vmui's Alerts tab)
  Web site          $WEB_STATE

  systemctl status nats-server victoriametrics node_exporter alertmanager vmalert gorai-pool
  journalctl -u gorai-pool -f
EOF
