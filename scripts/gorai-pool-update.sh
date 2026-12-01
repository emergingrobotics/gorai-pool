#!/usr/bin/env bash
# Install or update the gorai-pool robot from a .deb package. Run as root on the
# host that runs the robot:
#
#   sudo gorai-pool-update                 # latest GitHub release
#   sudo gorai-pool-update v0.3.0          # that release (also downgrades)
#   sudo gorai-pool-update ./gorai-pool_0.3.0_arm64.deb   # a local package (make deploy)
#
# Installed by the package as /usr/sbin/gorai-pool-update; for the very first
# install run this file (scripts/gorai-pool-update.sh) directly.
#
# The robot's config, /etc/gorai-pool/robot.json, is never overwritten: if a
# release ships a different default, it is saved next to it as
# robot.json.dpkg-dist. Before installing, the new binary validates the config in
# place; if it rejects it, nothing is installed.
#
# GitHub releases of a private repository need a token with read access to its
# contents: GITHUB_TOKEN, or the file /etc/gorai-pool/github-token (root, 0600;
# install-services.sh writes it from GORAI_POOL_GITHUB_TOKEN in .envrc).
#
# Settings: GORAI_POOL_REPO (emergingrobotics/gorai-pool), FORCE=1 (reinstall
# the same version).

set -euo pipefail

REPO=${GORAI_POOL_REPO:-emergingrobotics/gorai-pool}
TOKEN_FILE=/etc/gorai-pool/github-token
CONFIG=/etc/gorai-pool/robot.json

log() { printf '\033[36m==>\033[0m %s\n' "$*"; }
die() { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run as root (sudo $0)"
[ $# -le 1 ] || die "usage: $0 [vX.Y.Z | FILE.deb]"
command -v dpkg >/dev/null || die "this host has no dpkg (Debian/Ubuntu only)"
ARCH=$(dpkg --print-architecture)
case "$ARCH" in amd64 | arm64) ;; *) die "no gorai-pool package for $ARCH (amd64 or arm64)" ;; esac

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
chmod 0755 "$WORK" # _apt reads the package from here

want=${1:-latest}
if [[ "$want" == *.deb ]]; then
	[ -f "$want" ] || die "no such file: $want"
	cp "$want" "$WORK/gorai-pool.deb"
	log "package: $want"
else
	[[ "$want" == latest || "$want" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([-.+~][0-9A-Za-z.+~-]+)?$ ]] ||
		die "not a version (vX.Y.Z) or a .deb file: $want"
	for c in curl sha256sum; do command -v "$c" >/dev/null || die "missing $c"; done
	if ! command -v jq >/dev/null; then
		log "installing jq"
		apt-get install -y -qq jq >/dev/null || die "missing jq (apt-get install -y jq)"
	fi
	token=${GITHUB_TOKEN:-}
	[ -n "$token" ] || [ ! -r "$TOKEN_FILE" ] || token=$(tr -d '[:space:]' <"$TOKEN_FILE")
	gh() { curl -fsSL --retry 3 ${token:+-H "Authorization: Bearer $token"} -H "X-GitHub-Api-Version: 2022-11-28" "$@"; }

	if [ "$want" = latest ]; then url="https://api.github.com/repos/$REPO/releases/latest"; else url="https://api.github.com/repos/$REPO/releases/tags/$want"; fi
	gh -H "Accept: application/vnd.github+json" -o "$WORK/release.json" "$url" ||
		die "cannot read $url (no such release, or a private repo without a token: see $TOKEN_FILE)"
	tag=$(jq -r .tag_name "$WORK/release.json")
	version=${tag#v}
	deb="gorai-pool_${version}_${ARCH}.deb"
	asset() { jq -r --arg n "$1" '.assets[] | select(.name == $n) | .url' "$WORK/release.json"; }
	deb_url=$(asset "$deb")
	sums_url=$(asset checksums.txt)
	[ -n "$deb_url" ] || die "release $tag has no $deb"
	[ -n "$sums_url" ] || die "release $tag has no checksums.txt"

	have=$(dpkg-query -W -f='${Version}' gorai-pool 2>/dev/null || true)
	if [ "$have" = "$version" ] && [ -z "${FORCE:-}" ]; then
		log "gorai-pool $version is already installed (FORCE=1 to reinstall)"
		exit 0
	fi
	log "downloading $REPO $tag ($deb; installed: ${have:-none})"
	gh -H "Accept: application/octet-stream" -o "$WORK/$deb" "$deb_url" || die "download failed: $deb"
	gh -H "Accept: application/octet-stream" -o "$WORK/checksums.txt" "$sums_url" || die "download failed: checksums.txt"
	(cd "$WORK" && grep -E "[[:space:]]\*?$deb\$" checksums.txt | sha256sum -c --quiet -) || die "checksum mismatch for $deb"
	mv "$WORK/$deb" "$WORK/gorai-pool.deb"
fi

pkg=$(dpkg-deb -f "$WORK/gorai-pool.deb" Package)
version=$(dpkg-deb -f "$WORK/gorai-pool.deb" Version)
pkg_arch=$(dpkg-deb -f "$WORK/gorai-pool.deb" Architecture)
[ "$pkg" = gorai-pool ] || die "not a gorai-pool package: $pkg"
[ "$pkg_arch" = "$ARCH" ] || die "package is for $pkg_arch, this host is $ARCH"

# Validate the config this host will keep with the new binary, before anything
# changes. A first install validates the package's own default.
dpkg-deb -x "$WORK/gorai-pool.deb" "$WORK/root"
cfg=$CONFIG
[ -f "$cfg" ] || cfg=/opt/gorai-pool/robot.json # taken over by the package's preinst
[ -f "$cfg" ] || cfg="$WORK/root$CONFIG"
"$WORK/root/usr/bin/gorai-pool" validate "$cfg" >"$WORK/validate.out" 2>&1 ||
	{ cat "$WORK/validate.out" >&2; die "gorai-pool $version rejects $cfg: not installed (fix the config first)"; }
log "gorai-pool $version accepts $cfg"

before_dist=$(stat -c %Y "$CONFIG.dpkg-dist" 2>/dev/null || true)
log "installing gorai-pool $version (a running sample gets up to 3m to finish)"
DEBIAN_FRONTEND=noninteractive apt-get install -y -q --allow-downgrades \
	-o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold \
	"$WORK/gorai-pool.deb"

if [ -f "$CONFIG.dpkg-dist" ] && [ "$(stat -c %Y "$CONFIG.dpkg-dist")" != "$before_dist" ]; then
	log "kept your $CONFIG; this release's default is in $CONFIG.dpkg-dist"
	echo "    diff -u $CONFIG $CONFIG.dpkg-dist"
fi

if [ ! -f /etc/gorai-pool/env ]; then
	log "installed, not started: write the logins to /etc/gorai-pool/env (see /usr/share/doc/gorai-pool/env.example)"
	exit 0
fi
if [ -d /run/systemd/system ]; then
	sleep 5
	if ! systemctl is-active --quiet gorai-pool.service; then
		journalctl -u gorai-pool -n 30 --no-pager >&2 || true
		die "gorai-pool is not running"
	fi
	log "gorai-pool $version running on $(hostname)"
fi
