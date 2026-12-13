# Installation

## System requirements

- Linux 5.10.51 or newer with cgroup v2, `/dev/kvm` and `io_uring` available to the jailed Firecracker process
- IPv4 forwarding enabled: `net.ipv4.ip_forward=1`
- `SRV_DATA_DIR` must be a btrfs subvolume root for all VMs and Orbs, with every base rootfs image on the same btrfs filesystem
- `btrfs-progs` installed and the btrfs mount option `user_subvol_rm_allowed` enabled for deletion of service-owned subvolumes by unprivileged `srv`
- Orb runtime and jail directories in the same subvolume, not merely the same filesystem; see [path constraints](../reference/configuration.md#path-constraints)
- Tailscale installed and working on the host
- Tailscale OAuth client credentials (`TS_CLIENT_ID` and `TS_CLIENT_SECRET`) with permission to mint auth keys for the configured guest tags
- `ip`, `iptables`, `cp`, `e2fsck`, and `resize2fs` available on the host
- The pinned static Firecracker and jailer pair built below

Existing installations must follow the [storage migration runbook](../reference/operations.md#storage-layout-migration) before upgrading a non-btrfs host. Starting the new service on XFS cannot convert it in place.

!!! note
    srv is intentionally a single-host control plane. Clustering, multi-host scheduling, and high availability are out of scope for the current phase.

## Build

Build the three binaries from source:

```bash
go build ./cmd/srv
go build ./cmd/srv-net-helper
go build ./cmd/srv-vm-runner
```

Or install them to a standard location with the provided installer (see below).

## Build the guest image

The Arch base image builder produces the `vmlinux` kernel and `rootfs-base.img` rootfs that srv provisions from.

On an Arch Linux host:

```bash
sudo OUTPUT_DIR=/var/lib/srv/images/arch-base ./images/arch-base/build.sh
```

On a non-Arch host, use the podman workflow:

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

See [Building a custom guest image](../tasks/build-custom-image.md) and the [guest image reference](../reference/guest-image.md) for details on what the image includes and how to customize it.

## Install and configure

Build Firecracker and jailer as a regular user on Linux (`x86_64` or `aarch64`). You need Git, Make, Cargo, the native Rust musl target, a musl C compiler with Linux headers, Clang/libclang and CMake. With rustup, Cargo uses Firecracker's pinned toolchain. The build fetches the commit in `contrib/firecracker/revision` and uses its lockfile.

```bash
make firecracker
sudo ./contrib/systemd/install.sh
```

The installer checks both binaries in `build/firecracker/<commit>-<architecture>/` before changing the host. You can copy that directory from a trusted build machine of the same architecture. Set `INSTALL_FIRECRACKER_RELEASE=0` only if you manage the same pair separately.

The runner uses [Firecracker PR #5935](https://github.com/firecracker-microvm/firecracker/pull/5935) for Async I/O with Writeback and discard. Official 1.17 and 1.18 releases reject this combination. VMs and Orbs use the VMM thread for one vCPU, two block queues for 2–7 vCPUs and four queues for 8 or more. A RAM restore keeps the saved device configuration.

Before upgrading from 1.17, resume suspended guests with the old build and save their work to disk. The snapshot format changes from v12 to v13. On a mismatch srv discards saved RAM and cold boots from the existing disk.

Enable IPv4 forwarding:

```bash
sudo tee /etc/sysctl.d/90-srv-ip-forward.conf >/dev/null <<'EOF'
net.ipv4.ip_forward = 1
EOF
sudo sysctl --system
```

Write the environment file. At minimum you need Tailscale credentials and guest artifact paths:

```bash
sudoedit /etc/srv/srv.env
```

Key entries to fill in:

```bash
TS_AUTHKEY=tskey-auth-xxxxxxxxxxxxxxxx
TS_CLIENT_ID=your-oauth-client-id
TS_CLIENT_SECRET=your-oauth-client-secret
TS_TAILNET=your-tailnet.ts.net
SRV_BASE_KERNEL=/var/lib/srv/images/arch-base/vmlinux
SRV_BASE_ROOTFS=/var/lib/srv/images/arch-base/rootfs-base.img
SRV_GUEST_AUTH_TAGS=tag:microvm
```

See the full [configuration reference](../reference/configuration.md) for every variable.

Then start the services:

```bash
sudo ./contrib/systemd/install.sh --enable-now
```

## Validate

Run the end-to-end smoke test to confirm everything works:

```bash
sudo ./contrib/smoke/host-smoke.sh
```

The smoke test verifies systemd units, SSH reachability, guest creation, readiness polling, backup/restore, cgroup limits, and cleanup. It is the supported validation gate after install, restore, and upgrade.

See the [smoke test reference](../reference/troubleshooting.md#smoke-test) for details on overrides and failure artifacts.

## Next steps

- [Walkthrough](walkthrough.md) — create your first VM
- [Running as a daemon](running-as-daemon.md) — systemd details
