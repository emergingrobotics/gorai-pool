#!/usr/bin/env bash
# Check, and fix, Docker storage on hosts whose root filesystem is an overlayfs.
#
#   scripts/docker-storage.sh check          # exit 0 OK, 1 needs a fix, 2 cannot tell
#   sudo scripts/docker-storage.sh fix       # move Docker's storage off the overlay
#   scripts/docker-storage.sh fix --dry-run  # show what fix would do (no root needed)
#
# or `make docker-check` / `make docker-fix`. docs/docker-storage.md explains it.
#
# The problem: Docker keeps container layers in overlayfs mounts under
# /var/lib/containerd (containerd image store) or /var/lib/docker (overlay2).
# When that directory is itself on an overlayfs (FriendlyELEC images, Raspberry
# Pi "Overlay File System", the overlayroot package), the kernel refuses the
# mount and every `docker run` fails with
#   failed to mount /tmp/containerd-mount...: ... fstype: overlay ... invalid argument
# Pulling still works; only starting a container fails.
#
# The fix: put both directories on a real filesystem. With no STORE_DIR, fix
# finds the disk partition behind the root overlay's writable layer (on
# FriendlyELEC, the `userdata` partition), mounts it at MOUNT_POINT as well
# (fstab, by UUID), and points containerd's `root` and dockerd's `data-root` at
# it. The partition is not reformatted and nothing on it is moved. Docker's old
# images and containers stay where they were (not used, not deleted).
#
# Settings (environment variables):
#   STORE_DIR    directory on a persistent non-overlay filesystem to use as is
#                (for example /mnt/nvme/docker); skips partition detection
#   DEVICE       the partition to mount, if detection picks wrong or finds none
#                (for example /dev/mmcblk2p9)
#   MOUNT_POINT  /mnt/userdata   (where DEVICE is mounted)
#
# containerd gets STORE_DIR/containerd, dockerd STORE_DIR/docker. With a
# detected or given DEVICE, STORE_DIR is MOUNT_POINT. Safe to re-run: once the
# storage is on a real filesystem, fix reports OK and changes nothing.

set -euo pipefail

MOUNT_POINT=${MOUNT_POINT:-/mnt/userdata}
CONTAINERD_CONF=/etc/containerd/config.toml
DOCKER_CONF=/etc/docker/daemon.json

log() { printf '\033[36m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[33mwarning:\033[0m %s\n' "$*" >&2; }
die() { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 2; }

usage() {
	sed -n '2,8p' "$0" | sed 's/^# \{0,1\}//'
	exit 2
}

CMD=${1:-check}
shift || true
DRY=0 YES=0 QUIET=0
for a in "$@"; do
	case "$a" in
		--dry-run | -n) DRY=1 ;;
		--yes | -y) YES=1 ;;
		--quiet | -q) QUIET=1 ;;
		*) usage ;;
	esac
done
say() { [ "$QUIET" -eq 1 ] || log "$*"; }

# fstype DIR: filesystem type of DIR, or of its nearest existing parent.
fstype() {
	local d=$1
	while [ ! -e "$d" ]; do d=$(dirname "$d"); done
	findmnt -no FSTYPE -T "$d" | head -1
}

# bad_fs TYPE: 0 if Docker cannot keep overlay layers on TYPE.
bad_fs() { case "$1" in overlay | aufs) return 0 ;; *) return 1 ;; esac; }

# volatile_fs TYPE: 0 if TYPE loses its contents at reboot.
volatile_fs() { case "$1" in tmpfs | ramfs) return 0 ;; *) return 1 ;; esac; }

# probe DIR: try a throwaway overlay mount under DIR (root only). 0 = works.
probe() {
	local d=$1 t
	while [ ! -d "$d" ]; do d=$(dirname "$d"); done
	t=$(mktemp -d "$d/.docker-storage-probe.XXXXXX")
	mkdir "$t/l" "$t/u" "$t/w" "$t/m"
	if mount -t overlay overlay -o "lowerdir=$t/l,upperdir=$t/u,workdir=$t/w" "$t/m" 2>/dev/null; then
		umount "$t/m"
		rm -rf "$t"
		return 0
	fi
	rm -rf "$t"
	return 1
}

# Where Docker keeps layers now. The containerd root only matters when dockerd
# uses the system containerd (containerd image store, Docker 29+ default).
docker_root() {
	local r
	r=$(docker info -f '{{.DockerRootDir}}' 2>/dev/null || true)
	[ -n "$r" ] || r=$(sed -nE 's/^[[:space:]]*"data-root"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$DOCKER_CONF" 2>/dev/null | head -1)
	echo "${r:-/var/lib/docker}"
}
containerd_root() {
	local r=
	systemctl is-enabled --quiet containerd 2>/dev/null || return 0
	r=$(containerd config dump 2>/dev/null | sed -nE "s/^root = ['\"]([^'\"]+)['\"]/\1/p" | head -1 || true)
	echo "${r:-/var/lib/containerd}"
}

# check: report, and return 0 OK / 1 needs fix / 2 cannot tell.
check() {
	if ! command -v docker >/dev/null; then
		say "docker is not installed; nothing to check"
		return 0
	fi
	local rc=0 d t
	for d in $(containerd_root) $(docker_root); do
		t=$(fstype "$d")
		if bad_fs "$t"; then
			say "$d is on $t: Docker cannot run containers from there"
			rc=1
		elif volatile_fs "$t"; then
			say "$d is on $t: works, but images and volumes vanish at reboot"
			rc=1
		elif [ "$(id -u)" -eq 0 ] && ! probe "$d"; then
			say "$d is on $t, but a test overlay mount there failed"
			rc=1
		else
			say "$d is on $t: OK"
		fi
	done
	if [ "$rc" -ne 0 ] && [ "$QUIET" -eq 0 ]; then
		log "fix: sudo $0 fix   (see docs/docker-storage.md)"
	fi
	return "$rc"
}

# find_device: print the partition behind the root overlay's writable layer.
# Only works for ext4 and f2fs (the kernel lists their mounts in /proc/fs/*,
# including mounts the initramfs made that this namespace cannot see).
find_device() {
	local opts upper cands=() p dev
	opts=$(findmnt -no OPTIONS /)
	upper=$(sed -nE 's/.*upperdir=([^,]+).*/\1/p' <<<"$opts")
	[ -n "$upper" ] || return 1
	for p in /proc/fs/ext4/* /proc/fs/f2fs/*; do
		[ -f "$p/options" ] || continue
		grep -qx rw "$p/options" || continue
		dev=/dev/$(basename "$p")
		[ -b "$dev" ] || continue
		# A partition mounted here already (/home, /mnt/nvme, ...) is not the
		# hidden upper layer.
		findmnt -rn -S "$dev" >/dev/null && continue
		cands+=("$dev")
	done
	[ "${#cands[@]}" -eq 1 ] || {
		[ "${#cands[@]}" -eq 0 ] && return 1
		warn "several candidate partitions: ${cands[*]}"
		return 1
	}
	echo "${cands[0]}"
}

# run CMD...: run, or print under --dry-run.
run() {
	if [ "$DRY" -eq 1 ]; then printf '   would run: %s\n' "$*"; else "$@"; fi
}

# set_containerd_root DIR: set the top-level root = in config.toml. A
# top-level key must come before the first [table], so it is not appended.
set_containerd_root() {
	local f=$CONTAINERD_CONF tmp
	tmp=$(mktemp)
	if [ -f "$f" ]; then
		awk -v r="$1" '
			BEGIN { done = 0; intable = 0 }
			/^[[:space:]]*\[/ { if (!done) { print "root = \"" r "\""; done = 1 }; intable = 1 }
			!intable && /^[[:space:]]*root[[:space:]]*=/ { if (!done) { print "root = \"" r "\""; done = 1 }; next }
			{ print }
			END { if (!done) print "root = \"" r "\"" }' "$f" >"$tmp"
		cp -p "$f" "$f.bak.$(date +%Y%m%d%H%M%S)"
	else
		mkdir -p "$(dirname "$f")"
		echo "root = \"$1\"" >"$tmp"
	fi
	install -m 0644 "$tmp" "$f"
	rm -f "$tmp"
}

# set_docker_root DIR: set "data-root" in daemon.json, keeping other keys.
set_docker_root() {
	local f=$DOCKER_CONF
	mkdir -p "$(dirname "$f")"
	if [ -s "$f" ]; then
		command -v python3 >/dev/null || die "need python3 to edit $f (or set \"data-root\": \"$1\" there by hand)"
		cp -p "$f" "$f.bak.$(date +%Y%m%d%H%M%S)"
	fi
	python3 -I - "$f" "$1" <<'EOF'
import json, os, sys
path, root = sys.argv[1], sys.argv[2]
conf = {}
if os.path.exists(path) and os.path.getsize(path):
    with open(path) as f:
        conf = json.load(f)
conf["data-root"] = root
with open(path, "w") as f:
    json.dump(conf, f, indent=2)
    f.write("\n")
EOF
}

fix() {
	if check; then
		log "nothing to fix"
		return 0
	fi
	[ "$DRY" -eq 1 ] || [ "$(id -u)" -eq 0 ] || die "run as root (sudo $0 fix), or try --dry-run"
	command -v systemctl >/dev/null || die "systemd is required (on OpenWrt, set data-root by hand; see docs/docker-storage.md)"

	local store dev= uuid
	if [ -n "${STORE_DIR:-}" ]; then
		store=$STORE_DIR
	else
		dev=${DEVICE:-$(find_device || true)}
		if [ -z "$dev" ]; then
			die "found no disk partition behind the root overlay. If the writable layer is RAM (Raspberry Pi
       'Overlay File System', overlayroot=tmpfs) there is nothing persistent to use: turn the
       overlay off, or set STORE_DIR to a directory on a real disk. Otherwise set DEVICE=/dev/..."
		fi
		[ -b "$dev" ] || die "$dev is not a block device"
		uuid=$(lsblk -no UUID "$dev" | head -1)
		[ -n "$uuid" ] || die "$dev has no filesystem UUID"
		store=$MOUNT_POINT
		log "writable layer of / is on $dev (UUID $uuid); mounting it at $MOUNT_POINT"
	fi

	if [ "$DRY" -eq 0 ] && [ "$YES" -eq 0 ]; then
		[ -t 0 ] || die "this stops Docker (and every running container); re-run with --yes"
		read -r -p "This stops Docker and every running container, then restarts Docker on $store. Continue? [y/N] " ans
		case "$ans" in y | Y | yes) ;; *) die "cancelled" ;; esac
	fi

	if [ -n "$dev" ]; then
		run mkdir -p "$MOUNT_POINT"
		if ! grep -qE "^[^#]*[[:space:]]$MOUNT_POINT[[:space:]]" /etc/fstab; then
			# nofail: a missing disk must not drop boot into emergency mode;
			# the drop-ins below keep Docker off until it is mounted.
			if [ "$DRY" -eq 1 ]; then
				printf '   would add to /etc/fstab: UUID=%s %s auto defaults,noatime,nofail 0 2\n' "$uuid" "$MOUNT_POINT"
			else
				printf 'UUID=%s %s auto defaults,noatime,nofail 0 2\n' "$uuid" "$MOUNT_POINT" >>/etc/fstab
			fi
		fi
		run systemctl daemon-reload
		findmnt -rn "$MOUNT_POINT" >/dev/null || run mount "$MOUNT_POINT"
	fi

	if [ "$DRY" -eq 0 ]; then
		local t
		t=$(fstype "$store")
		bad_fs "$t" && die "$store is on $t too; pick a STORE_DIR on a real disk"
		volatile_fs "$t" && die "$store is on $t (lost at reboot); pick a STORE_DIR on a real disk"
		probe "$store" || die "a test overlay mount under $store failed; pick another STORE_DIR"
	fi

	local cd_root old_cd old_docker units=(docker docker.socket)
	old_cd=$(containerd_root)
	old_docker=$(docker_root)
	[ -n "$old_cd" ] && units+=(containerd)

	log "stopping ${units[*]}"
	run systemctl stop "${units[@]}"
	run mkdir -p "$store/docker"
	if [ -n "$old_cd" ]; then
		cd_root=$store/containerd
		run mkdir -p "$cd_root"
		log "containerd root -> $cd_root ($CONTAINERD_CONF)"
		[ "$DRY" -eq 1 ] || set_containerd_root "$cd_root"
	fi
	log "docker data-root -> $store/docker ($DOCKER_CONF)"
	[ "$DRY" -eq 1 ] || set_docker_root "$store/docker"

	# Never start Docker on the overlay again because the disk was late.
	local s
	for s in containerd docker; do
		[ "$s" = containerd ] && [ -z "$old_cd" ] && continue
		log "$s waits for $store at boot"
		run mkdir -p "/etc/systemd/system/$s.service.d"
		if [ "$DRY" -eq 1 ]; then
			printf '   would write /etc/systemd/system/%s.service.d/docker-storage.conf\n' "$s"
		else
			printf '# Managed by gorai-pool scripts/docker-storage.sh\n[Unit]\nRequiresMountsFor=%s\n' "$store" \
				>"/etc/systemd/system/$s.service.d/docker-storage.conf"
		fi
	done

	run systemctl daemon-reload
	[ -n "$old_cd" ] && run systemctl start containerd
	run systemctl start docker

	[ "$DRY" -eq 1 ] && { log "dry run: nothing changed"; return 0; }
	check || die "Docker storage is still not usable; see journalctl -u docker -u containerd"
	cat <<EOF

Done. Images and containers start empty here; pull and create them again
(make nats-up, make vm-up, make stack-up).

The old storage is no longer used. Once things work, free its space with:
EOF
	for s in $old_cd $old_docker; do
		[ -d "$s" ] && printf '  sudo rm -rf %s   # %s\n' "$s" "$(du -sh "$s" 2>/dev/null | cut -f1)"
	done
	return 0
}

case "$CMD" in
	check) check ;;
	fix) fix ;;
	-h | --help | help) usage ;;
	*) usage ;;
esac
