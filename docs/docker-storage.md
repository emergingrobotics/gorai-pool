# Docker on an overlayfs root

Some single-board-computer images make the root filesystem itself an overlayfs. On those
hosts Docker pulls images normally, but every container fails to start:

```
docker: Error response from daemon: failed to mount /tmp/containerd-mount2253927335:
mount source: "overlay", ... fstype: overlay, ... err: invalid argument
```

`make nats-up`, `make vm-up` and `make stack-up` check for this first and stop with the
fix instead. To check by hand, run `make docker-check`. To fix it, run `make docker-fix`.

## Why

Docker stores each container's filesystem as an overlayfs mount. With the containerd
image store (the default on new Docker 29+ installs) the layers live in
`/var/lib/containerd`; with the older `overlay2` driver they live in `/var/lib/docker`.
If that directory is itself on an overlayfs, Linux refuses to use it as the writable
layer of another overlay mount and returns `EINVAL`. That rule is in the kernel, so no
Docker version or setting gets around it. The only fix is to keep Docker's storage on a
real filesystem (ext4, xfs, btrfs or f2fs).

## Which systems

Docker is affected when `findmnt -no FSTYPE -T /var/lib/containerd` (or `/var/lib/docker`)
prints `overlay`.

| System | Root overlay | Writable layer | What `docker-fix` does |
|---|---|---|---|
| **FriendlyELEC images** (FriendlyCore, Debian/Ubuntu core and desktop) on NanoPi R2S/R3S/R4S/R5S/R6S, M-series, CM3588 and others. Seen on a NanoPi-R3S-LTS running Debian 13. | always | the `userdata` ext4 partition, mounted only in the initramfs, so it doesn't show up in `df` | mounts that partition at `/mnt/userdata` and moves Docker there |
| **Raspberry Pi OS** with *Overlay File System* turned on (`raspi-config` → Performance) | when enabled | RAM (tmpfs) | refuses: nothing would survive a reboot. Turn the overlay off, or set `STORE_DIR` to a USB/NVMe disk |
| **Ubuntu/Debian `overlayroot`** package, and Armbian's overlayroot option | when enabled | RAM (`overlayroot=tmpfs`) or a disk (`overlayroot=device:...`) | tmpfs: as for Raspberry Pi. Device: mounts it, like FriendlyELEC |
| **OpenWrt / FriendlyWrt** | always (squashfs + `/overlay`) | `/overlay`, visible | not handled (no systemd). Set `data-root` to a directory on `/overlay` or an attached disk in the dockerd config |
| Live USB systems, read-only appliance images, Docker inside a container without a volume on `/var/lib/docker` | varies | usually RAM | refuses. Use `STORE_DIR` on a real disk, or a volume |

These are **not** affected: a normal Debian, Ubuntu, Raspberry Pi OS or Armbian install
on an ext4/xfs/btrfs root, Jetson L4T, and a PC.

The native services from `make install-services` (NATS and VictoriaMetrics as systemd
services, no Docker) work on every system above. Their data lives in a plain directory,
and the overlay handles plain files fine. On these boards, `install-services` is the
better way to run the always-on stack. Docker is only needed for `make stack-up`,
`nats-up` and `vm-up`.

## What `scripts/docker-storage.sh` does

`check` (no root needed; `make docker-check`):

- Finds Docker's storage: dockerd's `DockerRootDir` and, when the system containerd
  service is in use, containerd's `root`.
- Looks at the filesystem under each one. `overlay` is reported as broken; `tmpfs` as
  working but wiped at reboot. When run as root it also tries a throwaway overlay mount
  there, which catches filesystems the type check doesn't know about.
- Exits 0 if OK (or if Docker isn't installed), 1 if a fix is needed. This is the
  preflight in the Makefile.

`fix` (root; `make docker-fix`; `--dry-run` shows the plan without root):

1. Runs `check`. If everything is OK, it stops there, so re-running is safe.
2. Picks the storage location:
   - `STORE_DIR=/some/dir`: use that directory as is (for example an NVMe mount).
   - Otherwise it looks for the partition behind the root overlay's writable layer: an
     ext4 or f2fs filesystem that the kernel has mounted read-write (`/proc/fs/ext4/*`,
     `/proc/fs/f2fs/*`) but that has no mount in this namespace. That is the partition
     the initramfs mounted for the overlay. It needs exactly one such partition, or
     `DEVICE=/dev/...`. If it finds none, the writable layer is RAM, and the script stops.
3. For a partition: adds `UUID=... /mnt/userdata auto defaults,noatime,nofail 0 2` to
   `/etc/fstab` and mounts it (`MOUNT_POINT` changes the path). Mounting a partition that
   is already mounted elsewhere just exposes the same filesystem a second time. Nothing
   is formatted or moved. The overlay's own `root/` and `work/` directories show up there
   too; leave them alone.
4. Checks the target with a test overlay mount.
5. Stops `docker`, `docker.socket` and `containerd` (this stops every running container;
   the script asks first, or pass `--yes`).
6. Sets `root = "<store>/containerd"` in `/etc/containerd/config.toml` (as a top-level
   key, before the first table) and `"data-root": "<store>/docker"` in
   `/etc/docker/daemon.json`, keeping all other keys. Both files are backed up to
   `*.bak.<timestamp>` first.
7. Adds `RequiresMountsFor=<store>` drop-ins for `containerd.service` and
   `docker.service`. If the disk is missing at boot, Docker stays down instead of quietly
   writing to the overlay again. Because of `nofail`, the board still boots.
8. Starts the services and runs `check` again.

Docker starts with no images or containers after the move; `make nats-up` / `vm-up` /
`stack-up` pull and create them again. The bind-mounted `./data/nats` and `./data/vm`
are plain directories, so they aren't affected. The old `/var/lib/containerd` and
`/var/lib/docker` are left in place, and the script prints how much space they use and
the `rm -rf` that frees it.

## On a new host

Before the first Docker run:

```bash
make docker-check          # OK on most systems; nothing else to do
make docker-fix            # only if the check said so
```

Or copy `scripts/docker-storage.sh` over and run `sudo ./docker-storage.sh fix --yes` as
part of provisioning. It is a no-op on hosts that don't need it.

## Undo

```bash
sudo systemctl stop docker docker.socket containerd
sudo rm /etc/systemd/system/{docker,containerd}.service.d/docker-storage.conf
# restore /etc/containerd/config.toml and /etc/docker/daemon.json from the .bak.* copies
# remove the /mnt/userdata line from /etc/fstab, then: sudo umount /mnt/userdata
sudo systemctl daemon-reload && sudo systemctl start containerd docker
```
