# srv

> **Note:** This project is under active development. APIs, configuration, and behavior may change without notice.

Self-hosted control-plane service for creating Firecracker microVMs over SSH on a Tailscale tailnet.

`srv` exposes an SSH command surface on one Linux host and manages Firecracker microVMs behind it.

```bash
ssh srv new demo
```

Per-instance sizing can be overridden at create time:

```bash
ssh srv new demo --cpus 4 --ram 8G --rootfs-size 20G
```

Existing stopped instances can be resized later:

```bash
ssh srv stop demo
ssh srv resize demo --cpus 4 --ram 8G --rootfs-size 20G
ssh srv start demo
```

The service treats SSH as command transport only. Caller identity comes from Tailscale `WhoIs` data resolved from the incoming tailnet connection.
Control-plane examples omit a username because authorization is based on that Tailscale identity, not the SSH username.

Most non-streaming instance and backup commands accept a global `--json` flag. With OpenSSH, terminate local ssh option parsing first, for example `ssh srv -- --json inspect demo` or `ssh srv -- --json list`.

## Run a long-lived service

Deploy matching versions of `srv`, `srv-vm-runner` and the systemd units before
using these options. A runner without support refuses the new start request.
Do not downgrade while VMs rely on volumes or custom shutdown timeouts.

```bash
ssh srv stop demo
ssh srv policy demo --restart on-failure --shutdown-timeout 120s
ssh srv volume create demo data --size 20G
ssh srv start demo
```

Mount the new ext4 filesystem by UUID inside the guest. A [data volume](docs/tasks/volumes.md)
has its own backup and restore. VM backups include attached and detached volumes
unless excluded by policy. Exports and migrations carry all volumes as images.
Stop the VM for a consistent multi-disk backup.
See [restart and shutdown policies](docs/getting-started/running-as-daemon.md#vm-policies),
[Prometheus](docs/tasks/prometheus.md), [VM backups over SSH, to S3 or to a directory](docs/tasks/offsite-backups.md)
and [Btrfs host backups and restore drills](docs/tasks/external-backups.md).
Monitoring and scheduled transfers are off by default.

## Upgrade a VM's kernel and modules

Install a complete new build in a **new image directory**, including `vmlinux`,
`rootfs-base.img`, and `manifest.txt`, then point the VM's image configuration at
that directory. Do not overwrite old image artifacts: existing VMs may still
reference them. Both builders produce SHA-256 entries binding the kernel and
base disk in the manifest. Older Arch builds without those entries must be
rebuilt. Deploy matching versions of `srv` and `srv-vm-runner` first.

After updating the existing image catalog entry, restart `srv.service` before
upgrading any guests. `srv` reads the catalog at startup.

Upgrade asks the running helper to authorize and resolve boot files using its
effective `--images-dir` and legacy boot configuration. An older helper without
this API rejects the upgrade before the active disk is changed. Private upgrade
and rollback kernels do not require a configured images directory.
If the guest uses a legacy kernel outside `SRV_IMAGES_DIR`, keep the runner's
configured kernel and initrd paths pointing to that exact old pair until the
upgrade has copied the old boot artifacts for rollback.

```bash
ssh srv stop demo
ssh srv upgrade demo
ssh srv start demo
```

`upgrade` copies only `/usr/lib/modules` from the configured base image into a
private copy of the VM disk, checks the filesystem, then switches to that disk
and a private kernel copy. Guest packages and data stay unchanged. Normal starts
keep the stored kernel/initrd paths; changing the configured default no longer
silently changes an existing Arch VM's kernel. The command supports stopped
VMs and Orbs with merged `/usr` and an initrd-free target image. Hydrate
and purge retained cold-storage state before upgrading.

For Orbs, use the same `upgrade NAME` command with the local instance name.
The configured image for that Orb supplies the kernel and modules; its instance
identity and other guest files are retained. Coordinate with the Orb provider
so it does not resume the instance during maintenance. This does not upgrade
the Amp CLI or register the Orb again.

To undo the latest upgrade:

```bash
ssh srv stop demo
ssh srv upgrade demo --rollback
ssh srv start demo
```

**Rollback keeps guest changes outside `/usr/lib/modules` and the current disk size.**
It restores the old kernel and optional initrd, and replaces `/usr/lib/modules`
on a copy of the current disk with the saved module tree. If preparation fails,
srv leaves the active disk in place. It never falls back to restoring the whole
disk. Stop the VM before requesting rollback. A failed boot does not trigger
an automatic restart or rollback.

After verifying the upgrade, permanently discard its rollback disk:

```bash
ssh srv upgrade demo --finalize
```

Finalization works on running (`ready`) and stopped VMs and Orbs. It leaves the
current disk and all boot files untouched, including kernels referenced by
retained backups. Repeating the command is safe, including after an interrupted
cleanup. Subsequent `--rollback` requests report `no kernel rollback available`
without fencing the VM. An incomplete upgrade must be rolled back before it can
be finalized. Only the latest upgrade's rollback disk is removed; older
generations are not swept. Reflinked disks share blocks, so freed space can be
much smaller than the disk's logical size.

Preparation failures leave the active disk and boot paths unchanged. Before
replacing the disk, srv durably records a pending upgrade. If the process or
host crashes during the disk/database switch, starts and disk-changing commands
remain fenced; `upgrade NAME --rollback` restores the old kernel and modules and clears the
fence. A failed rollback can be retried. Upgrade recovery lives in the instance
directory, separately from `backup list`; older generations remain there until
the instance is deleted, so retained backups can still reference their kernels.
The most recent upgrade is the rollback target. Include the instance directory
and database together in host snapshots; a guest disk alone is not a boot pair.

## Use Cases

- **Throwaway debug VMs** — spin up an isolated environment, break things, and delete it without affecting the host
- **[Self-hosted Amp orbs](docs/examples/amp-orbs.md)** — adapt Amp's native spawn/pause/delete jobs to existing srv lifecycle commands, including placement through `srv-front`
- **[Remote Amp runners](docs/examples/amp-runners.md) and sandboxed agent VMs** — run normal web- and mobile-controlled Amp threads in dedicated cgroup-limited microVMs with private Tailscale TCP/UDP access and scoped provider API proxies
- **Dev/test environments** — fast reflink-based clones from a single base image, with backup/restore for instant reset
- **Isolated workloads** — run services in separate microVMs with per-VM networking, auth, and resource limits

## Quickstart

1. Build the Arch base image artifacts:

```bash
sudo OUTPUT_DIR=/var/lib/srv/images/arch-base ./images/arch-base/build.sh
```

If your host is not Arch and does not provide `pacstrap`, use the documented `podman` workflow in [`images/arch-base/README.md`](images/arch-base/README.md) instead of running the builder directly on the host.

2. Build the pinned Firecracker and jailer pair as a regular user, then install the systemd assets. See [build prerequisites](docs/getting-started/install.md#install-and-configure).

```bash
make firecracker
sudo ./contrib/systemd/install.sh
sudo tee /etc/sysctl.d/90-srv-ip-forward.conf >/dev/null <<'EOF'
net.ipv4.ip_forward = 1
EOF
sudo sysctl --system
sudoedit /etc/srv/srv.env
sudo ./contrib/systemd/install.sh --enable-now
```

3. Validate the host end to end:

```bash
sudo ./contrib/smoke/host-smoke.sh
```

The installer copies the pinned static pair into `/usr/local/bin`. Firecracker 1.17 and 1.18 reject Async with discard. Check `SRV_FIRECRACKER_BIN` and `SRV_JAILER_BIN` in existing environment files before restarting. Resume and cleanly stop any suspended guests you need to preserve first: the new build cannot resume 1.17 RAM snapshots.

The prepared-host systemd path is the one the repo currently validates. Manual foreground runs are still useful for development, but they are not the documented production path.

## Common Commands

```bash
# create
ssh srv new demo
ssh srv new demo --cpus 4 --ram 8G --rootfs-size 20G
ssh srv new demo --integration openai

# integrations
ssh srv integration list
ssh srv integration add http openai --target https://api.openai.com/v1 --bearer-env SRV_SECRET_OPENAI_PROD
ssh srv integration enable demo openai
ssh srv integration list-enabled demo
ssh srv integration inspect openai

# inspect and logs
ssh srv list
ssh srv status
ssh srv inspect demo
ssh srv -- --json list
ssh srv -- --json status
ssh srv -- --json inspect demo
ssh srv logs demo
ssh srv logs demo serial
ssh srv logs demo firecracker
ssh srv logs -f demo serial
ssh srv logs -f demo firecracker

# lifecycle
ssh srv stop demo
ssh srv start demo
ssh srv restart demo
ssh srv delete demo

# host-local snapshot barrier
ssh srv status
ssh srv snapshot create

# stopped-VM backups
ssh srv backup create demo
ssh srv backup list demo
ssh srv backup delete demo <backup-id>
ssh srv restore demo <backup-id>

# stopped-VM transfer between hosts
ssh srv export demo | ssh srv-dr import

# resize while stopped
ssh srv stop demo
ssh srv resize demo --cpus 4 --ram 8G --rootfs-size 20G
ssh srv start demo
```

Local backups restore in place on the original stopped VM, not a new VM with the same name. An admin can instead use [backup create and restore with `--store`](docs/tasks/offsite-backups.md) to recover a generation as a new stopped VM.

`export | import` is the portable stopped-VM path. It streams a tar artifact with a versioned manifest, the writable `rootfs.img`, and any present serial or Firecracker logs. When a log is larger than `256 MiB`, export sends only its newest `256 MiB`. Import recreates the VM under the same name on the destination host, creates destination-local runtime paths and network allocation, leaves the VM stopped, and keeps the source guest's last-known Tailscale metadata as cached state.

Because the guest's durable Tailscale identity lives in the copied rootfs, treat this as cutover or move semantics, not cloning semantics: do not boot the source and imported copies at the same time.

Imports allocate a fresh local instance ID and retain the source ID in the import
receipt. Reimporting a deleted instance never clears its old runtime deletion fence.

Optional [cold storage over SSH](docs/reference/operations.md#optional-cold-disks-over-ssh)
can evict a stopped VM or Orb's local disk after verified remote publication:
`ssh srv disk offload demo`, `disk status demo`, `disk hydrate demo`, and
`disk purge demo`. Start hydrates the entire disk before booting. Cold storage is
disabled by default; it is not a substitute for backups.

`snapshot create` briefly blocks SSH commands, checkpoints SQLite, flushes the filesystem, and creates a bundle of readonly root and disk subvolume snapshots with a manifest under `SRV_DATA_DIR/.snapshots/<timestamp>`. Running guests are crash-consistent per disk only. Stop writers before capture if disks must agree. See [host snapshot bundles](docs/tasks/host-snapshots.md) for backup and restore requirements.

`status` is an admin-only host summary. It reports instance counts plus host CPU, memory, and disk headroom. CPU is intentionally advisory so hosts can be overcommitted; memory uses reservation budgets. Disk uses measured physical usage and available space with a 1 GiB runtime floor, not virtual rootfs reservations (the existing `DISK RSV` label is retained). `FS SPACE` includes backups, reflink divergence, logs, and unrelated data. Shared reflink extents contribute once to filesystem usage, while divergence and new metadata consume additional space. Bulk import/receive/hydration admission additionally checks an estimated payload under a host lock; neither this estimate nor the runtime floor guarantees physical fit. See [disk admission and migration](docs/getting-started/multi-host.md#enable-native-transfer).

## Host Requirements

- Linux host (kernel 5.10.51 or newer) with cgroup v2, `/dev/kvm` and `io_uring` available to the jailed Firecracker process
- IPv4 forwarding enabled on the host, for example `net.ipv4.ip_forward=1`
- `SRV_DATA_DIR` must be a dedicated btrfs subvolume root with its own UUID (not top-level ID 5) for all VMs and Orbs, with every base rootfs image on the same btrfs filesystem
- `btrfs-progs` installed and `user_subvol_rm_allowed` enabled so the unprivileged service can delete subvolumes it owns; no new capabilities are granted to the main `srv` process
- Orb runtime and jail directories must be in the same subvolume (not merely the same filesystem), because the Orb socket is hard-linked; disk, kernel, initrd, and logs are bind-mounted by the runner
- Tailscale installed and working on the host
- Tailscale OAuth client credentials with permission to mint auth keys for the configured guest tags
- `ip`, `iptables`, `cp`, `e2fsck`, and `resize2fs` available on the host
- Static Firecracker and jailer pair from `make firecracker`

VM and Orb disks live at `SRV_DATA_DIR/instances/<name>/disk/rootfs.img` in dedicated
disk subvolumes. Legacy stopped instances migrate automatically on start with a
durable journal. Non-btrfs hosts need an offline move before upgrade; see the
[storage migration runbook](docs/reference/operations.md#storage-layout-migration).

## Key Configuration

Core environment variables live in [`contrib/systemd/srv.env.example`](contrib/systemd/srv.env.example).

- `TS_AUTHKEY` or `TS_CLIENT_SECRET` / `TS_CLIENT_ID`: control-plane Tailscale credentials
- `TS_TAILNET`: tailnet name used for guest auth-key minting
- `SRV_ALLOWED_USERS`: optional comma-separated Tailscale login allowlist
- `SRV_ADMIN_USERS`: optional comma-separated Tailscale login list with cross-instance visibility and management rights
- `SRV_BASE_KERNEL`: Firecracker guest kernel image
- `SRV_BASE_INITRD`: optional initrd image
- `SRV_BASE_ROOTFS`: base guest rootfs image stored on the same btrfs filesystem as `SRV_DATA_DIR`
- `SRV_IMAGES_FILE`: optional JSON image catalog for `new --image NAME`; Arch remains the default. See [image configuration](docs/reference/configuration.md#guest-artifacts) and the [Debian 13 basic image builder](images/debian-base/README.md).
- `SRV_GUEST_AUTH_TAGS`: comma-separated tags applied to guest auth keys
- `SRV_GUEST_USER_AUTH_TAGS`: optional comma-separated `tailscale-login=tag:name` mappings that replace the default tags based on the verified VM creator
- `SRV_DATA_DIR`: host state directory, default `/var/lib/srv`
- `SRV_JAILER_BASE_DIR`: base directory for jailer workspaces, default `SRV_DATA_DIR/jailer`
- `SRV_VM_PIDS_MAX`: maximum tasks allowed in each VM cgroup, default `512`
- `SRV_OUTBOUND_IFACE`: optional override for the host interface used for NAT
- `SRV_ZEN_API_KEY`: optional OpenCode Zen API key for the host-side guest gateway
- `SRV_ZEN_BASE_URL`: optional upstream OpenCode Zen base URL, default `https://opencode.ai/zen`
- `SRV_ZEN_GATEWAY_PORT`: TCP port exposed on each guest's host/gateway IP for the Zen proxy, default `11434`
- `SRV_INTEGRATION_GATEWAY_PORT`: TCP port exposed on each guest's host/gateway IP for generic HTTP integrations, default `11435`
- `SRV_SECRET_*`: host-managed secret env vars referenced by integrations; raw secret values are meant to stay in `/etc/srv/srv.env`, not in SSH command arguments

## Validation

For a repeatable end-to-end validation pass on a prepared host, run:

```bash
sudo ./contrib/smoke/host-smoke.sh
```

That harness validates the systemd-managed `srv`, `srv-net-helper`, and `srv-vm-runner` units, confirms the SSH control surface is reachable, creates a real guest, waits for `inspect` readiness, polls for a real guest SSH session after each ready transition, verifies `list`, exercises a full stop/backup/start/restore cycle, proves restore actually rolls the guest rootfs back, checks the live per-VM cgroup limit files, and finally deletes the guest while confirming TAP, jailer, and cgroup cleanup.

When debugging a failed host run, start with `ssh srv inspect <name>`, then compare the newest lines from `ssh srv logs <name> serial`, `ssh srv logs <name> firecracker`, and `journalctl -u srv-vm-runner`.

## Architecture Notes

- `tsnet` joins the tailnet as `srv` and exposes the control API on tailnet TCP port `22`.
- `gliderlabs/ssh` handles `exec` requests and rejects shell sessions.
- SQLite stores instances, events, command audits, and authz decisions.
- Reflinks clone the base rootfs for fast per-instance writable disks.
- A root-only network helper owns TAP and iptables mutations, while a separate root-owned VM runner invokes Firecracker through the official jailer, drops the microVM process to `srv-vm:srv`, and places each VM into its own cgroup v2 leaf.
- The control plane mints a one-off Tailscale auth key for each guest and injects it through Firecracker MMDS metadata.
- When provider API keys such as `SRV_ZEN_API_KEY` or `SRV_DEEPSEEK_API_KEY` are configured, `srv` also binds per-instance HTTP proxies on that instance's host/gateway IP and forwards `/v1/...` requests to the upstream provider APIs with host keys injected. The proxies only serve requests from that instance's guest IP, and guest bootstrap writes both `/root/.config/opencode/opencode.json` and Pi config under `/root/.pi/agent/` so the preinstalled `opencode` and `pi` CLIs target those per-VM gateways by default without storing the real provider keys inside the guest.
- Generic HTTP integrations use a separate per-instance host-side gateway on `SRV_INTEGRATION_GATEWAY_PORT`. Admins define integrations once, reference only host env secret names such as `SRV_SECRET_OPENAI_PROD`, enable them per VM, and guests reach them under `/integrations/<name>/...` on their gateway IP without learning the underlying credentials.
- `snapshot create` is an admin-only control-plane barrier; while it is active, all other SSH commands are rejected until the local readonly snapshot bundle has been created.
- Existing guests retain their stored kernel and initrd paths on start or restart. Use [`upgrade`](#upgrade-a-vms-kernel-and-modules) to switch the kernel and modules together.
- Rootfs changes only affect newly created guests after you rebuild the base image artifacts and refresh `SRV_BASE_ROOTFS`.

The current Arch guest image expects a boot-time service that reads MMDS, sets the hostname, starts `tailscaled`, manages the root account's default OpenCode and Pi configs for per-VM provider gateways when enabled, and runs `tailscale up --auth-key=... --ssh` on the first authenticated boot only.

## Docs

- [Multi-host operations](docs/getting-started/multi-host.md): [direct migration between hosts](docs/getting-started/multi-host.md#migrate-without-srv-front), plus optional `srv-front` for combined listings and automatic placement
- [`docs/reference/operations.md`](docs/reference/operations.md): backup, restore, rebuild, upgrade, rollback, and host hardening
- [`contrib/smoke/README.md`](contrib/smoke/README.md): smoke-test prerequisites, behavior, overrides, and artifacts
- [`docs/cheatsheet.md`](docs/cheatsheet.md): operator command reference
- [`docs/examples/amp-orbs.md`](docs/examples/amp-orbs.md): native self-hosted Orb dispatcher, opt-in guest preparation, provider setup, and current limitations
- [`docs/examples/amp-runners.md`](docs/examples/amp-runners.md): overview of self-hosted Amp runners, inherited Amp thread features, Tailscale services, and Orb differences
- [`docs/examples/ai-coding-agent.md`](docs/examples/ai-coding-agent.md): detailed agent VM and bundled Amp runner workflow
- [`docs/networking/integrations.md`](docs/networking/integrations.md): host-managed HTTP integrations and per-VM gateway behavior
- [`images/arch-base/README.md`](images/arch-base/README.md): guest image builder and overlay details
- [`contrib/systemd/install.sh`](contrib/systemd/install.sh): one-shot installer for the supported host path

When regenerating the single-page manual with `go run ./cmd/srv-manual docs manual.html`, the generator classifies fenced blocks as `Command`, `Output`, `Diagram`, or `Example`. If a block needs an explicit manual label, place an override comment immediately before it:

````md
<!-- srv-manual:block=diagram -->
```text
┌──────────────────────────┐
│        srv process       │
└──────────────────────────┘
```
````

Supported override values are `command`, `output`, `diagram`, and `example`.

For local manual generation, `make manual` writes `manual.html` in the repo root. For GitHub Pages, `make pages-build` writes the same self-contained handbook to `dist/index.html`, and [`.github/workflows/deploy-manual.yml`](.github/workflows/deploy-manual.yml) publishes that artifact through the native GitHub Pages workflow on pushes to `main`.

## Non-Goals For Now

The [storage and migration plan (German)](docs/plans/storage-und-migration.md) covers Btrfs disk pre-copy and future work on LVM root filesystems and DRBD.

- Each `srv` remains a single-host control plane; optional `srv-front` routes commands and selects a host for new VMs.
- Distributed scheduling, automatic rebalancing, and shared VM storage are out of scope.
- High availability or control-plane replication is out of scope for now.
- A web UI is out of scope for now; SSH remains the control interface.
- Pre-copy moves disks. It does not transfer live RAM or running processes.
