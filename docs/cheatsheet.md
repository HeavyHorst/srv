# srv Cheatsheet

Quick reference for the srv control plane.

## Commands (via SSH)

```bash
ssh srv -- [--json] <command> [args]
```

Use `--json` with the non-streaming instance and backup commands when you need machine-readable output.

| Command | Description |
|---------|-------------|
| `new <name>` | Create new VM with optional `--cpus`, `--ram`, `--rootfs-size` |
| `new <name> --image debian-13` | Create with a registered image (default: `arch`) |
| `new <name> --pool <pool> --ram <size>` | Create a pooled VM with elastic memory; idle guest RAM may be reclaimed |
| `new <name> --integration <name>` | Create a VM and enable one or more existing integrations (admin only) |
| `list` | Show visible VMs (all for admins, own for regular users) |
| `top [--interval DURATION]` | Live per-VM CPU, memory, disk, and network view; press `q` to exit |
| `status` | Admin-only host capacity and allocation summary |
| `inspect <name>` | Show VM details and status |
| `logs <name>` | View serial or firecracker logs |
| `start <name> [--discard-state]` | Resume saved RAM if present; optionally discard it and cold boot |
| `stop <name> [--save-state \| --cache-state]` | Graceful shutdown, save RAM and stop, or keep RAM only if the host cache has room |
| `restart <name>` | Restart VM |
| `fsck <name>` | Force-check and repair stopped VM rootfs |
| `delete <name>` | Remove VM |
| `resize <name>` | Resize stopped VM (CPU/RAM up or down, rootfs grow-only) |
| `backup create <name>` | Create an in-place backup for a stopped VM |
| `backup list <name>` | List stored backups for a VM |
| `backup delete <name> <backup-id>` | Permanently delete a stored backup |
| `restore <name> <backup-id>` | Restore a stopped VM from one of its backups |

Use fixed mode for databases, JVMs, caches, and other memory-sensitive services. Pooled mode is for workloads that tolerate elastic memory.

## Integrations (admin only)

| Command | Description |
|---------|-------------|
| `integration list` | List configured integrations |
| `integration add http <name> --target <url> ...` | Create an HTTP integration with host-managed auth or headers |
| `integration inspect <name>` | Show target, auth mode, headers, and timestamps |
| `integration enable <vm> <name>` | Enable an integration for a VM |
| `integration disable <vm> <name>` | Disable an integration for a VM |
| `integration list-enabled <vm>` | Show integrations enabled for a VM |

## Quick Examples

```bash
# Create VM
ssh srv new demo
ssh srv status
ssh srv -- --json inspect demo

# With sizing
ssh srv new demo --cpus 4 --ram 8G --rootfs-size 20G

# Integrations
ssh srv integration add http openai --target https://api.openai.com/v1 --bearer-env SRV_SECRET_OPENAI_PROD
ssh srv integration enable demo openai
ssh srv inspect demo

# Resize (must be stopped)
ssh srv stop demo
ssh srv resize demo --cpus 4 --ram 8G
ssh srv start demo

# Force rootfs check (must be stopped)
ssh srv stop demo
ssh srv fsck demo && ssh srv start demo

# Backup and restore (stop VM first for safety)
ssh srv backup create demo
ssh srv backup list demo
ssh srv backup delete demo <backup-id>
ssh srv restore demo <backup-id>

# View logs
ssh srv logs demo
ssh srv logs demo serial
ssh srv logs demo firecracker
ssh srv logs -f demo serial
ssh srv logs -f demo firecracker

# Live VM usage
ssh -t srv top
ssh -t srv top --interval 2s
```

## Systemd Management

```bash
# Status
sudo systemctl status srv srv-net-helper srv-vm-runner

# Restart
sudo systemctl stop srv srv-net-helper srv-vm-runner
sleep 5
sudo systemctl start srv-vm-runner srv-net-helper srv

# View logs
sudo journalctl -u srv -f
sudo journalctl -u srv-vm-runner -f
```

## Smoke Test

```bash
sudo ./contrib/smoke/host-smoke.sh
```

## Build Artifacts

```bash
# Binaries
go build ./cmd/srv
go build ./cmd/srv-net-helper
go build ./cmd/srv-vm-runner

# Guest image
sudo OUTPUT_DIR=/var/lib/srv/images/arch-base ./images/arch-base/build.sh

# Install
make firecracker
sudo ./contrib/systemd/install.sh
sudoedit /etc/srv/srv.env
sudo ./contrib/systemd/install.sh --enable-now
```

## Key Env Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SRV_DATA_DIR` | `/var/lib/srv` | btrfs subvolume root on the same filesystem as every base rootfs image; requires `btrfs-progs` and `user_subvol_rm_allowed` |
| `SRV_BASE_KERNEL` | - | Firecracker kernel path |
| `SRV_BASE_ROOTFS` | - | Base rootfs image on the same btrfs filesystem as `SRV_DATA_DIR` |
| `SRV_BASE_INITRD` | - | Optional initrd |
| `SRV_ALLOWED_USERS` | - | Comma-separated Tailscale allowlist |
| `SRV_ADMIN_USERS` | - | Cross-instance admin access |
| `SRV_GUEST_AUTH_TAGS` | - | Tags for guest auth keys |
| `TS_TAILNET` | - | Tailnet name |
| `SRV_FIRECRACKER_BIN` | `/usr/bin/jailer` | Firecracker binary |
| `SRV_JAILER_BIN` | `/usr/bin/jailer` | Jailer binary |
| `SRV_INTEGRATION_GATEWAY_PORT` | `11435` | Per-VM host-side HTTP integration gateway port |
| `SRV_SECRET_*` | - | Host-managed integration secret values referenced by name from the SSH API |

## Backup & Restore

Stop every VM and Orb first. Follow the [operations runbook](reference/operations.md#backup)
for metadata and runner receipts: tar does not preserve subvolume boundaries or
readonly properties, which must be restored before starting services. Prefer
[host snapshot bundles](tasks/host-snapshots.md) for btrfs backup and restore.

```bash
# Backup
sudo systemctl stop srv srv-net-helper srv-vm-runner
sudo tar -czf backup.tar.gz /etc/srv /var/lib/srv

# Restore
make firecracker
sudo ./contrib/systemd/install.sh
# restore /etc/srv/srv.env and /var/lib/srv
sudo systemctl daemon-reload
sudo systemctl enable --now srv-vm-runner srv-net-helper srv
sudo ./contrib/smoke/host-smoke.sh
```

## Debug Commands

```bash
# VM inspection
ssh srv inspect <name>

# Recent logs
ssh srv logs <name> serial
ssh srv logs <name> firecracker

# System logs
journalctl -u srv-vm-runner | tail

# Check cgroups
cat /sys/fs/cgroup/firecracker-vms/<name>/cpu.max
cat /sys/fs/cgroup/firecracker-vms/<name>/memory.max
```

## Notes

- VM and Orb disks at: `SRV_DATA_DIR/instances/<name>/disk/rootfs.img`, in a dedicated `disk` subvolume
- Legacy stopped instances migrate automatically on start with a durable journal; non-btrfs hosts require an [offline storage migration](reference/operations.md#storage-layout-migration)
- VM backups live at: `SRV_DATA_DIR/backups/<name>/<backup-id>/`
- Resize requires a stopped VM; CPU and RAM can go up or down within limits, but rootfs shrink is rejected
- Resize and fsck only work on stopped VMs
- Backup and restore only work on stopped VMs and only restore onto the original VM record, not a newly recreated VM with the same name
- Creators manage their own VMs; admins manage all VMs
- Integration commands are admin-only, and integration secrets are referenced by host env name rather than passed as raw SSH arguments
- Warm start/restart reuses tailscaled state
- Host reboot auto-restarts active VMs
