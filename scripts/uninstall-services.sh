#!/usr/bin/env bash
# Remove everything scripts/install-services.sh installed on a host: the
# gorai-pool, nats-server, victoriametrics, node_exporter, alertmanager and
# vmalert services, their binaries, config, sudoers drop-in, the service user,
# and (after archiving it) the data.
#
#   sudo DATA_DIR=/data/gorai-pool ARCHIVE=/home/me/gorai-pool-data.tar.gz ./uninstall-services.sh
#
# or from a dev machine: make uninstall-services GORAI_POOL_HOST=nano1 (copies
# the archive back to your home directory).
#
# Settings:
#   DATA_DIR      /var/lib/gorai-pool   data to archive and delete (nats/, vm/, pentair/, alertmanager/)
#   ARCHIVE       (required)            tar.gz of DATA_DIR written before it is deleted;
#                                       "none" deletes the data without an archive
#   KEEP_DATA     0                     1 = leave DATA_DIR in place
#   SERVICE_USER  gorai
#   CONFIRM       (unset)               the host's name; when unset, asked for on the terminal
#
# Refuses to touch a host whose robot is running unless that is confirmed too.

set -euo pipefail

DATA_DIR=${DATA_DIR:-/var/lib/gorai-pool}
ARCHIVE=${ARCHIVE:-}
KEEP_DATA=${KEEP_DATA:-0}
SERVICE_USER=${SERVICE_USER:-gorai}
UNITS=(gorai-pool vmalert alertmanager node_exporter victoriametrics nats-server)

log() { printf '\033[36m==>\033[0m %s\n' "$*"; }
die() { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run as root (sudo $0)"
case "$DATA_DIR" in
	/*/*gorai-pool*) ;;
	*) die "DATA_DIR=$DATA_DIR does not look like a gorai-pool data directory (absolute, containing 'gorai-pool')" ;;
esac
[ "$KEEP_DATA" = 1 ] || [ -n "$ARCHIVE" ] || die "set ARCHIVE=/path/file.tar.gz (or ARCHIVE=none, or KEEP_DATA=1)"

host=$(hostname)
echo "This removes the gorai-pool stack from $host:"
for u in "${UNITS[@]}"; do
	printf '  %-16s %s, %s\n' "$u" "$(systemctl is-enabled "$u" 2>/dev/null || true)" "$(systemctl is-active "$u" 2>/dev/null || true)"
done
if [ "$KEEP_DATA" = 1 ]; then
	echo "  data             $DATA_DIR (kept)"
else
	echo "  data             $DATA_DIR ($(du -sh "$DATA_DIR" 2>/dev/null | cut -f1 || echo missing)) -> ${ARCHIVE}, then deleted"
fi
if systemctl is-active --quiet gorai-pool; then
	echo "  WARNING: the robot is RUNNING here: removing it leaves the pump without a robot."
fi
if [ -z "${CONFIRM:-}" ]; then
	[ -t 0 ] || die "no terminal to confirm on: set CONFIRM=$host"
	read -r -p "Type the host name ($host) to continue: " CONFIRM
fi
[ "$CONFIRM" = "$host" ] || die "not confirmed; nothing changed"

for u in "${UNITS[@]}"; do
	if systemctl cat "$u.service" >/dev/null 2>&1; then
		if [ "$u" = gorai-pool ]; then log "stopping and disabling $u (up to 3m to finish a sample)"; else log "stopping and disabling $u"; fi
		systemctl disable --now "$u" >/dev/null 2>&1 || true
	fi
	rm -f "/etc/systemd/system/$u.service"
	rm -rf "/etc/systemd/system/$u.service.d"
done
systemctl daemon-reload
systemctl reset-failed "${UNITS[@]}" 2>/dev/null || true

log "removing binaries, config and sudoers drop-in"
rm -f /usr/local/bin/nats-server /usr/local/bin/victoria-metrics /usr/local/bin/node_exporter \
	/usr/local/bin/alertmanager /usr/local/bin/amtool /usr/local/bin/vmalert /etc/sudoers.d/gorai-pool
rm -rf /etc/nats /etc/victoriametrics /etc/alertmanager /etc/gorai-pool /opt/gorai-pool

if [ "$KEEP_DATA" = 1 ]; then
	log "keeping $DATA_DIR"
elif [ -d "$DATA_DIR" ]; then
	if [ "$ARCHIVE" != none ]; then
		log "archiving $DATA_DIR to $ARCHIVE"
		tar -czf "$ARCHIVE" -C "$(dirname "$DATA_DIR")" "$(basename "$DATA_DIR")"
		[ -z "${SUDO_USER:-}" ] || chown "$SUDO_USER:" "$ARCHIVE"
		tar -tzf "$ARCHIVE" >/dev/null || die "archive $ARCHIVE is unreadable; $DATA_DIR NOT deleted"
	fi
	log "deleting $DATA_DIR"
	rm -rf -- "$DATA_DIR"
fi

if id "$SERVICE_USER" >/dev/null 2>&1; then
	log "removing user $SERVICE_USER"
	userdel "$SERVICE_USER" 2>/dev/null || true
fi

log "done: no gorai-pool stack left on $host"
