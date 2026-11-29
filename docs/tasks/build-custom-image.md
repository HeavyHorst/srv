# Build a custom guest image

The default guest image is an Arch Linux rootfs with Docker, Go, Neovim, OpenCode, Pi, and common development tools. You can customize it by modifying the overlay or building a completely different rootfs.

For a basic Debian 13 guest without the Arch developer/agent tools, use the
[Debian builder](../../images/debian-base/README.md). It reuses the custom
Firecracker kernel and matching modules, plus the existing srv bootstrap.
Register its artifacts in the [image catalog](../reference/configuration.md#guest-artifacts)
and select it with `ssh srv new demo --image debian-13`.

## Default image builder

The `images/arch-base/` directory contains the official builder. The fixed output path in the examples below is for an initial install only. On a host with existing guests, use a new image directory so you do not overwrite artifacts they may still use.

```bash
sudo OUTPUT_DIR=/var/lib/srv/images/arch-base ./images/arch-base/build.sh
```

This produces two artifacts:

- `vmlinux` — an x86_64 Firecracker-compatible kernel built from the 6.12 LTS source
- `rootfs-base.img` — a sparse ext4 image populated via `pacstrap`

### What the image includes

- Docker, docker-compose
- Go, gopls, Odin, odinfmt, OLS
- Neovim with a prewarmed LazyVim config (BMW heritage amber theme)
- OpenCode and Pi CLIs with per-VM provider gateway bootstrap
- Git, fd, ripgrep, tree-sitter-cli, gcc, perf, valgrind
- iptables-nft with IPv4/IPv6 nftables support
- `srv-bootstrap.service` for Tailscale and MMDS setup

### Build overrides

```bash
# Change kernel version
sudo KERNEL_VERSION=6.1.167 OUTPUT_DIR=/var/lib/srv/images/arch-base ./images/arch-base/build.sh

# Change rootfs size (default 10G)
ROOTFS_SIZE=20G sudo OUTPUT_DIR=/var/lib/srv/images/arch-base ./images/arch-base/build.sh

# Reduce kernel build parallelism
sudo KERNEL_JOBS=2 OUTPUT_DIR=/var/lib/srv/images/arch-base ./images/arch-base/build.sh
```

## Podman build on non-Arch hosts

If your host is not Arch Linux and does not provide `pacstrap`:

```bash
sudo podman run --rm --privileged --network host \
  -v "$PWD":/work \
  -v /var/lib/srv/images/arch-base:/var/lib/srv/images/arch-base \
  -w /work \
  docker.io/library/archlinux:latest \
  bash -lc '
    set -euo pipefail
    pacman -Sy --noconfirm archlinux-keyring
    pacman -Syu --noconfirm arch-install-scripts base-devel bc e2fsprogs rsync curl systemd
    OUTPUT_DIR=/var/lib/srv/images/arch-base ./images/arch-base/build.sh
  '
```

- `--privileged` is required because the builder uses `losetup`, `mkfs.ext4`, and `mount`
- `--network host` keeps mirror and kernel downloads simple

## Customizing the overlay

The `images/arch-base/overlay/` directory contains files that are copied into the guest rootfs during the build. Changes here only affect new guests after you rebuild `rootfs-base.img` and refresh `SRV_BASE_ROOTFS`.

After modifying the overlay, build into a new image directory and point the image catalog entry at the new artifacts before creating guests. Restart `srv.service` to load the updated catalog.

## Rolling out a new image

Rootfs changes only affect newly created guests. Existing guests keep their own writable `rootfs.img`. There is no host-driven in-place rootfs update.

To migrate an existing guest to a new base image:

1. Follow the [golden rootfs rollout](../reference/operations.md#golden-rootfs-rollout) to make the new kernel and rootfs available together
2. Create a new guest with `ssh srv new <name>`
3. Migrate workload data to the new guest
4. Delete the old guest

Or manage the existing guest locally with `pacman -Syu`, accepting guest-local drift.

## Kernel rollout

Existing guests keep their stored boot paths on restart. To update the kernel without replacing the guest's OS, build a complete image and follow the [kernel and module rollout](../reference/operations.md#kernel-rollout-for-existing-guests). Use `stop`, `upgrade`, then `start` so the guest gets both the new kernel and its matching modules. Do not replace the kernel file in place.
