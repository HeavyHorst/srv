# Configuration reference

srv is configured through environment variables, read from `/etc/srv/srv.env` by the systemd units.

## Provider service owners

Provider nodes can have a fixed, non-human owner identity, including tagged
Tailscale nodes. This is opt-in and uses **stable Tailscale node IDs**, never
hostnames, tags, SSH usernames, Dispatch parameters or Amp member IDs.

```sh
SRV_PROVIDER_NODES='{"nPROVIDER1":"amp-dispatch","nPROVIDER2":"amp-dispatch"}'
SRV_ALLOWED_USERS='alice@example.com,service:amp-dispatch'
```

`srv --provider-nodes '{"nPROVIDER1":"amp-dispatch"}'` overrides the environment
value. The JSON object maps each node ID to a service name matching
`[a-z0-9][a-z0-9_-]{0,63}`. The resulting owner is `service:amp-dispatch`;
values cannot be human logins. Configured nodes use this owner even if their
WhoIs profile belongs to a human/admin. Unconfigured tagged nodes remain denied;
unconfigured ordinary user nodes keep normal user authentication.

For `srv-front`, add the same mapping to its static `--config` JSON:

```json
{
  "provider_nodes": {"nPROVIDER1": "amp-dispatch", "nPROVIDER2": "amp-dispatch"},
  "allowed_users": ["alice@example.com", "service:amp-dispatch"]
}
```

These are additional fields, not a complete frontend config. Configure the
mapping on each backend too: forwarded service owners must be explicitly known
there. Existing frontend trust (`SRV_TRUSTED_FRONTENDS`) still applies, and
frontend and backend allowlists still apply. Provider nodes must **not** be
trusted frontends; backend configuration rejects overlap. Trust only the actual
srv-front node, which authenticates the original peer and forwards its owner.
As before, a trusted frontend is a security boundary that can assert identities.

The `service:` namespace is reserved: direct human profiles cannot claim it and
`SRV_ADMIN_USERS` cannot contain it (startup fails). Service owners receive normal
owner-scoped operations, never admin privileges or another user's instances.
Multiple nodes mapped to the same name intentionally share ownership; use separate
names for isolation. Dispatch supplies no Amp member ID, so this provides **no
per-human Amp ownership**. Removing a mapping revokes that node's service identity
after restart, but does not delete or reassign existing instances. Rotate node IDs
explicitly; do not grant a tag-wide wildcard. Protect configuration as admin-owned.

Host-local `project-template create NAME ID`, `project-template delete ID`, and
`new NAME --template ID` require explicit `--host HOST` through srv-front. Template
creation and use must target the same backend; automatic template placement is
rejected.

## Tailscale credentials

| Variable | Required | Description |
|----------|----------|-------------|
| `TS_AUTHKEY` | Yes* | Tailscale auth key for the control-plane node. After first start, tsnet state usually persists, but keeping this configured is the simplest setup. |
| `TS_CLIENT_ID` | Yes | Tailscale OAuth client ID for minting guest auth keys |
| `TS_CLIENT_SECRET` | Yes | Tailscale OAuth client secret for minting guest auth keys |
| `TS_TAILNET` | Yes | Tailnet name used for API operations |

Use either `TS_AUTHKEY` or `TS_CLIENT_ID`/`TS_CLIENT_SECRET` for the control-plane node. The OAuth flow is preferred for guest auth key minting.

## Core settings

| Variable | Default | Description |
|----------|---------|-------------|
| `SRV_HOSTNAME` | `srv` | Tailscale hostname for the control plane |
| `SRV_LISTEN_ADDR` | `:22` | Tailnet TCP listen address for the SSH API |
| `SRV_TAILSCALE_PORT` | `0` | Embedded Tailscale UDP transport port (0 selects automatically). Use a distinct fixed port from host tailscaled when applying an inbound firewall. |
| `SRV_DATA_DIR` | `/var/lib/srv` | State directory; must be a btrfs subvolume root on the same filesystem as every base rootfs image. |
| `SRV_NET_HELPER_SOCKET` | `/run/srv/net-helper.sock` | Unix socket for the privileged network helper |
| `SRV_VM_RUNNER_SOCKET` | `/run/srv-vm-runner/vm-runner.sock` | Unix socket for the Firecracker VM runner |
| `SRV_FIRECRACKER_BIN` | `/usr/bin/firecracker` | Path to the Firecracker binary |
| `SRV_JAILER_BIN` | `/usr/bin/jailer` | Path to the jailer binary |
| `SRV_RAM_CACHE_SIZE` | `0` (disabled) | Runner setting. Host limit for RAM kept by `stop --cache-state`, for example `64G`. The runner evicts the least recently saved images to stay within it. See [the RAM cache for pauses](../examples/amp-orbs.md#optional-ram-cache-for-pauses) |

## Optional DRBD inventory

Before binding a VM, follow the [three-node HA runbook (German)](../tasks/drbd-ha.md)
to check failure domains, backup store identity, fencing and isolated boot.
The two-node shared host mount procedure does not apply to these resources.

Set `SRV_HA_FILE` (or `--ha-file`) to the same JSON file on both data hosts
and the diskless witness. Leave it unset to run a normal VM host without HA.
Each `SRV_HOSTNAME` must match its own `name`. Array order fixes DRBD node IDs:
the two data hosts are 0 and 1, the witness is 2. Replace the example IDs and
public keys with the identities of the embedded srv nodes, not host tailscaled
or the system SSH server.

`SRV_HA_PRECOPY_ADMISSION` (`--ha-precopy-admission`) controls **new** pre-copy
jobs on each data host. `both` (default) permits either direction, `enable`
only moves into HA, `disable` only moves out of HA, and `none` closes both.
Both data hosts must admit the direction. The setting belongs to `srv`, outside
the topology JSON, so changing it leaves the topology digest intact.
See [draining pre-copy jobs](ssh-commands.md#move-a-running-vm-to-or-from-ha-with-pre-copy).

```json
{
  "data": [
    {"name":"a", "node_id":"id-a", "address":"a:22", "host_key":"ssh-ed25519 <key-a>", "replication_ip":"10.8.0.1", "pool":"thin"},
    {"name":"b", "node_id":"id-b", "address":"b:22", "host_key":"ssh-ed25519 <key-b>", "replication_ip":"10.8.0.2", "pool":"thick"}
  ],
  "witness": {"name":"w", "node_id":"id-w", "address":"w:22", "host_key":"ssh-ed25519 <key-w>", "replication_ip":"10.8.0.3"},
  "port_min": 7789, "port_max": 7899, "minor_min": 0, "minor_max": 255
}
```

Install `drbd-utils` and load DRBD 9 (at least 9.2.21) on each node. Use runner block pool aliases
on the data hosts. `address` is the tailnet SSH endpoint. `replication_ip` is
the address on the protected storage network. Planning counts available ports
and minors within the inclusive ranges on each host. These counts reflect
kernel state only. Inactive configuration files may refer to the same numbers.
Planning does not test storage network reachability or allocate devices.

Run the same `srv` binary on the witness with its own persistent state directory.
Inventory needs tsnet, SSH and permission to read `drbdsetup events2 --now`
and the local TCP tables. The witness needs no Btrfs, KVM, LVM or VM database.
For provisioning, run `srv-vm-runner` on **all three hosts** with the same
`SRV_HA_FILE` and local `SRV_HOSTNAME` as `srv`. On the witness the helper
serves only the HA endpoint. Keep the topology file under root control and
the jailer base directory persistent. The runner stores its independent
journal and generated configurations in `.ha-v1` there. The kernel's
`drbdadm` callbacks must see that directory and the same hostname as the
runner. Do not rename the machine or change the topology while bound.

For a new witness, generate a private Ed25519 SSH key without a passphrase at
`$SRV_DATA_DIR/state/host_key` as the service user (mode 0600). Pin its public
key in the file. If the stable node ID is unknown, use a temporary unique ID
for the first enrollment. srv joins the tailnet and refuses to serve with an
ID mismatch. Read the assigned ID from the tailnet administrator console,
update all three files and restart with the same `state/tsnet` directory.
Only the two configured data nodes may query the witness. See the
[HA commands](ssh-commands.md#drbd-inventory-and-planning).

To enable [takeover preparation](ssh-commands.md#prepare-an-emergency-takeover),
set `management_node_id` to the stable tailnet ID of an independent management
machine and add a distinct immutable `asset` to each entry in `data`. Use the
exact chassis IDs known to the power controller. Leave all three fields out to
disable this feature. They are part of the topology digest: configure them
before `ha enable`. Do not edit the topology of an existing binding in place.
Only the management machine needs the power hooks. Restrict access to that
machine: srv trusts its node identity to attest power and restart inhibition.

## Optional cold storage

See [cold-disk setup and recovery](operations.md#optional-cold-disks-over-ssh).
Keep these settings consistent between srv and the runner; only the runner reads
the SSH credentials. Neither daemon formats storage or configures the remote host.

| Variable | Default | Description |
|----------|---------|-------------|
| `SRV_COLD_STORAGE_HOST` | empty (disabled) | Trusted SSH hostname/IP, optionally prefixed `root@`; dedicated forced-command namespace per backend |
| `SRV_COLD_STORAGE_KEY` | empty | Root-owned SSH identity file with no group/other permissions, with protected root-owned ancestors |
| `SRV_COLD_STORAGE_KNOWN_HOSTS` | empty | Root-owned pinned host-key file, with protected root-owned ancestors |
| `SRV_COLD_STORAGE_AFTER_STOP` | `false` | Set to `true` to attempt eviction after a successful explicit stop; errors retain local data and do not fail shutdown |
| `SRV_COLD_STORAGE_RETENTION` | `0` (disabled) | Offload disks after this duration continuously stopped, e.g. `48h` for two days; requires a cold-storage host |

The runner's `--cold-storage-timeout` defaults to `6h`, including checksum verification;
the remote helper's `--timeout` must also cover the operation. Leaving after-stop off
permits manual `disk offload` when the host is configured. Before changing or
removing the host, hydrate and purge its cold generations.

## Guest artifacts

| Variable | Default | Description |
|----------|---------|-------------|
| `SRV_BASE_KERNEL` | (required) | Path to the Firecracker guest kernel image |
| `SRV_BASE_ROOTFS` | (required) | Path to the base rootfs image. Must be on the same btrfs filesystem as `SRV_DATA_DIR`. |
| `SRV_BASE_INITRD` | (empty) | Optional initrd image path |
| `SRV_IMAGES_FILE` | (empty) | JSON image catalog; also available as `--images-file`. Read at service startup. |
| `SRV_IMAGES_DIR` | `SRV_DATA_DIR/images` | Runner's trusted boot-artifact directory; also available as runner `--images-dir`. |

For example, `/etc/srv/images.json` can register Debian alongside the existing
Arch defaults:

```json
{
  "debian-13": {
    "kernel": "/var/lib/srv/images/debian-base/vmlinux",
    "rootfs": "/var/lib/srv/images/debian-base/rootfs-base.img"
  }
}
```

Set `SRV_IMAGES_FILE=/etc/srv/images.json` in the service environment. Upgrade
both `srv` and `srv-vm-runner`, then restart both services; an old runner rejects
image-aware starts rather than silently using its global kernel. Paths must be
absolute; `initrd` is optional. Selected kernels/initrds must resolve within
`SRV_IMAGES_DIR`, except the exact legacy configured kernel/initrd pair and
private boot artifacts created by `upgrade` under that instance's directory.
Keep this tree and its ancestors root-owned and not writable by the srv service
or guests; do not store secrets in it. Symlinks escaping the tree are rejected.
Every base rootfs must be reflink-cloneable into `SRV_DATA_DIR`. Names use lowercase letters,
digits, dots, underscores and hyphens, starting with a letter or digit. Unknown
names are rejected before creating a VM.

`ssh srv new demo --image debian-13` selects Debian; omitting `--image` selects
`arch`. The `arch` entry falls back to `SRV_BASE_KERNEL`, `SRV_BASE_INITRD` and
`SRV_BASE_ROOTFS` unless explicitly defined in the catalog. These legacy variables
are not needed when all required paths are supplied by catalog entries.

The selected image and boot paths are stored with the VM. All guests keep
their saved kernel/initrd paths across starts, even if the catalog changes or
the entry is removed. Keep those artifacts available and use versioned paths
when replacing kernels. Use `upgrade NAME` on a stopped VM to install the
configured image's kernel and modules together; `upgrade NAME --rollback`
restores the pre-upgrade kernel and entire disk, including guest data. See the
[upgrade procedure](../../README.md#upgrade-a-vms-kernel-and-modules) for build
manifest and recovery requirements. Changing the catalog alone does not change
an existing writable rootfs. `inspect` and JSON responses expose `image`; older
VM records are treated as `arch`.

Portable exports preserve the image name. To import a named image on another
host, register that name with a compatible kernel/module build first; imports
use the destination's boot paths. Older exports without an image name use Arch.
Non-Arch exports use format version 2, so older servers reject them instead of
importing them as Arch; Arch exports remain compatible with format version 1.

## Guest defaults

| Variable | Default | Description |
|----------|---------|-------------|
| `SRV_VM_VCPUS` | `1` | Default vCPU count for new VMs |
| `SRV_VM_MEMORY_MIB` | `1024` | Default memory in MiB for new VMs |
| `SRV_VM_PIDS_MAX` | `512` | Maximum tasks in each VM cgroup |
| `SRV_GUEST_AUTH_TAGS` | (required) | Comma-separated tags applied to guest auth keys |
| `SRV_GUEST_USER_AUTH_TAGS` | — | Optional comma-separated `tailscale-login=tag:name` mappings; a matching creator's tag replaces `SRV_GUEST_AUTH_TAGS` |
| `SRV_GUEST_AUTH_EXPIRY` | `15m` | TTL for one-off guest auth keys |
| `SRV_GUEST_READY_TIMEOUT` | `2m` | Time to wait for a guest to join the tailnet |

User tag mappings are matched case-insensitively against the login returned by Tailscale `WhoIs`; callers cannot request arbitrary tags. For example:

```bash
SRV_GUEST_AUTH_TAGS=tag:microvm
SRV_GUEST_USER_AUTH_TAGS=rene@example.com=tag:rene
```

VMs created by `rene@example.com` receive only `tag:rene`; unmapped creators continue to receive `tag:microvm`. Every configured tag must exist in the tailnet policy and be assignable by the OAuth client used by srv.

## Networking

| Variable | Default | Description |
|----------|---------|-------------|
| `SRV_VM_NETWORK_CIDR` | `172.28.0.0/16` | IPv4 network reserved for VM `/30` allocations |
| `SRV_VM_DNS` | `1.1.1.1,1.0.0.1` | Comma-separated guest nameservers |
| `SRV_OUTBOUND_IFACE` | auto-detected | Optional override for the host interface used for NAT |
| `SRV_EXTERNAL_UPLINKS` | empty | Comma-separated host interfaces through which external-only guests may forward; empty refuses external-only guests |
| `SRV_EXTERNAL_DENY_CIDRS` | empty | Additional IPv4 CIDRs external-only guests must not reach, in addition to private and special-purpose ranges |

## Authorization

| Variable | Default | Description |
|----------|---------|-------------|
| `SRV_ALLOWED_USERS` | (empty) | Comma-separated Tailscale login allowlist. Empty means allow all tailnet users. |
| `SRV_ADMIN_USERS` | (empty) | Comma-separated Tailscale logins with cross-instance visibility and management rights |

## Provider gateways

| Variable | Default | Description |
|----------|---------|-------------|
| `SRV_ZEN_API_KEY` | (empty) | OpenCode Zen API key. When set, enables per-VM Zen gateways. |
| `SRV_ZEN_BASE_URL` | `https://opencode.ai/zen` | Upstream Zen API base URL |
| `SRV_ZEN_GATEWAY_PORT` | `11434` | TCP port for each VM's Zen gateway proxy |
| `SRV_DEEPSEEK_API_KEY` | (empty) | DeepSeek API key. When set, enables per-VM DeepSeek gateways. |
| `SRV_DEEPSEEK_BASE_URL` | `https://api.deepseek.com` | Upstream DeepSeek API base URL |
| `SRV_DEEPSEEK_GATEWAY_PORT` | `11436` | TCP port for each VM's DeepSeek gateway proxy |

## HTTP integrations

| Variable | Default | Description |
|----------|---------|-------------|
| `SRV_INTEGRATION_GATEWAY_PORT` | `11435` | TCP port for each VM's host-side integration gateway |
| `SRV_AMP_CONNECT_GATEWAY_PORT` | `3128` | Per-VM HTTP CONNECT gateway for public HTTPS destinations on port 443; private, local, and special-use networks are blocked |
| `SRV_SECRET_*` | (empty) | Host-managed secret env vars referenced by integration definitions for bearer auth, basic auth passwords, or env-backed headers |

The `SRV_SECRET_*` entries are a naming convention rather than a fixed list. They are meant to live in `/etc/srv/srv.env` so the SSH control surface only ever receives secret names such as `SRV_SECRET_OPENAI_PROD`, not the raw credential values.

## Alternate Tailscale endpoints

| Variable | Default | Description |
|----------|---------|-------------|
| `TS_CONTROL_URL` | (Tailscale default) | Alternate Tailscale coordination server (e.g. Headscale) |
| `TS_API_BASE_URL` | `https://api.tailscale.com` | Alternate Tailscale API base URL |
| `SRV_GUEST_TAILSCALE_CONTROL_URL` | (same as `TS_CONTROL_URL`) | Alternate control URL injected into guest bootstrap |

## Misc

| Variable | Default | Description |
|----------|---------|-------------|
| `SRV_LOG_LEVEL` | `info` | Log level |
| `SRV_EXTRA_KERNEL_ARGS` | (empty) | Additional kernel arguments appended to the guest boot line |
| `SRV_JAILER_BASE_DIR` | `SRV_DATA_DIR/jailer` | Base directory for jailer workspaces. Must be in the same subvolume as Orb runtime directories. |

## Path constraints

All VMs and Orbs require btrfs storage:

- `SRV_DATA_DIR` — a btrfs subvolume root, not an ordinary directory on btrfs
- `SRV_BASE_ROOTFS` and catalog base rootfs images — on that same btrfs filesystem
- `instances/<name>/disk` — a dedicated subvolume containing `rootfs.img`
- `SRV_JAILER_BASE_DIR` — jailer workspaces in the same subvolume as the instance runtime directories (outside `disk`)

Install `btrfs-progs` and enable `user_subvol_rm_allowed` on the mount. This
[btrfs mount option](https://btrfs.readthedocs.io/en/latest/btrfs-man5.html#btrfs-specific-mount-options)
allows owners to delete their subvolumes; appropriate ownership and directory
permissions are still required. Do not grant new capabilities to the main `srv`
process. The privileged runner bind-mounts disk, kernel, initrd, and log files
into the jail. Only the Orb socket is still hard-linked between runtime and jail;
hard links cannot cross subvolume boundaries even on the same filesystem. They
also cannot cross mount boundaries: shortening only the jailer path through a
bind-mount alias fails with `EXDEV`, even when both paths report the same Btrfs
subvolume ID. Keep the effective jailer path inside the data root through the
same mount view as `instances`, outside the per-instance `disk` subvolumes.

Host-side clients dial `SRV_JAILER_BASE_DIR/<firecracker binary name>/<vm name>/root/firecracker.sock`
and `SRV_DATA_DIR/instances/<vm name>/firecracker.sock` (plus `orb.vsock` for Orbs) by
absolute path, and Unix socket paths are limited to 107 bytes. With the binary named
`firecracker`, the default `SRV_DATA_DIR/jailer` is too long for 60-character Orb names;
`SRV_JAILER_BASE_DIR` must then be at most 12 bytes (9 bytes for 63-character names).
The Orb dispatcher generates 60-character names; srv accepts names up to 63
characters. Check the complete paths, not only the data directory or VM name.
The VM runner rejects overlong socket paths before launching anything.

Set `SRV_JAILER_BASE_DIR` in the shared environment for both `srv` and the runner. Reserve this directory for the jailer and include its `.start-receipts` directory in recovery plans.

One verified layout for a data root at `/var/lib/srvorb` is:

```ini
SRV_DATA_DIR=/var/lib/srvorb
SRV_JAILER_BASE_DIR=/var/lib/srvorb/j
SRV_FIRECRACKER_BIN=/opt/srvorb/bin/fc
```

Here `j` is an ordinary directory in the data-root subvolume, not a separate
subvolume or bind mount. `fc` must be a regular, root-owned executable copy of the
static Firecracker binary from `make firecracker` (root:root, mode 0755), with identical
bytes. Do not use a symlink: the jailer canonicalizes its executable path, while
srv derives the workspace from the configured executable basename. The jailed
API socket path is 103 bytes for a 60-character name and 106 for a 63-character
name. This is an optional layout, not a requirement to rename every installation's
Firecracker. Refresh and verify the copy whenever upgrading Firecracker, keeping
the matching jailer version.

Choose the base and executable name before the first start. Start receipts and
lifecycle locks live under the base, and workspace lookup depends on the executable
basename. Changing either on a populated host requires the stopped-boundary
[upgrade procedure](operations.md#jailer-path-and-custom-unit-upgrades); a new,
empty namespace is not proof that the old runtime has been cleaned up.
