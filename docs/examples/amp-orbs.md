# Self-hosted Amp orbs on srv

`srv-orb-dispatch` connects [Amp's self-hosted orb provider](https://ampcode.com/docs/orbs/self-hosted)
to existing srv SSH commands. It works with one srv host or with `srv-front` for
automatic placement. It does not replace srv's control plane or the separate
[Amp runner plugin](amp-runners.md).

This is an initial integration: subprocess tests cover the dispatch contract,
but image boot and the Amp connection still need validation on a real srv host.

| Amp job | srv behavior |
| --- | --- |
| First `spawn` | Create an Orb, wait for its host-only vsock agent, start `amp orb bootstrap` as `user`. |
| Later `spawn` | Start the same stopped Orb, or reuse the running Orb; restart bootstrap with the fresh token. |
| `pause` | Shut the Orb down and keep its disk. With `SRV_ORB_RAM_CACHE=true`, also keep its RAM if the host's RAM cache has room. With `ORB_SNAPSHOT_ID`, never keep RAM, and publish an immutable prepared disk template. |
| `delete` | Remove the native Orb; retain any legacy backups, shared snapshots, project templates and the exact cleanup receipt. |

Orbs use the same Firecracker, capacity accounting and placement infrastructure
as VMs, but have a separate workload kind and default inventory:

```bash
ssh srv list              # ordinary VMs only
ssh srv orb list          # Orbs only
ssh srv list --all        # both, with their kind
ssh srv orb new demo --image amp-orb
```

Names remain unique across both kinds on each backend. Existing records remain
VMs; they are not inferred or converted from image names. Previously created
Tailscale-based Orbs need a deliberate rebuild rather than automatic adoption.

Orbs do not support individual backups or restore. `backup create`, `backup list`,
`backup delete` and `restore` reject Orbs, including for admins. Legacy backups
are left untouched by deletion and may be cleaned up manually if desired. A reused
name may also have backups of a former VM. Project templates and shared host
snapshots are unchanged.

Common `inspect`, `start`, `stop`, `delete` and capacity commands still
operate on both kinds. The same list separation applies through srv-front.

By default, an Amp pause shuts the Orb down and keeps only its disk. Wake uses
the existing `start` command and boots from that disk. There is no automatic
migration.

### Optional RAM cache for pauses

A provider can ask srv to also keep the RAM of a paused Orb, so that a wake
continues the running processes. This is off by default. Saved RAM is a cache:
srv can drop it at any time, and the Orb then boots from its disk.

To turn it on:

1. Upgrade `srv` and `srv-vm-runner` on every host to this release, and
   restart them.
2. Set a size limit on each host. Add `SRV_RAM_CACHE_SIZE=64G` (or
   `--ram-cache-size`) to the runner's environment and restart the runner. The
   default is `0`, which keeps no RAM. A zero in any unit, such as `0G`, also
   keeps none.
3. Upgrade the dispatcher, then set `SRV_ORB_RAM_CACHE=true` in
   `/etc/srv-orbs.env`. The dispatcher then pauses with `stop --cache-state`
   instead of a plain `stop`.

Keep this order. An older `srv` does not know `--cache-state` and rejects the
command, so every pause fails until `srv` is upgraded or `SRV_ORB_RAM_CACHE` is
removed.

Both settings are required. Without a host limit, `--cache-state` is a plain stop.

How the cache behaves:

- **Host limit.** The saved RAM of all paused Orbs on a host stays within
  `SRV_RAM_CACHE_SIZE`. Each image is as large as the Orb's configured RAM.
- **Eviction.** When a new image does not fit, srv deletes the least recently
  saved images first. An Orb that is busy at that moment is skipped.
- **Fallback.** If there is still no room, or the save fails for any reason, the
  pause is an ordinary shutdown that keeps the disk. The pause does not fail.
- **Wake.** `start` resumes from RAM if the image is still there and still
  matches the Orb, its disk and the installed Firecracker snapshot format.
  Otherwise srv discards the image and boots from disk. No operator step and
  no `--discard-state` is needed.
- **Cold storage first.** A cold-disk offload, including the
  `SRV_COLD_STORAGE_RETENTION` timer, discards the Orb's cached RAM and then
  offloads the disk. With `SRV_COLD_STORAGE_AFTER_STOP=true`, a pause does not
  save RAM at all, because the offload follows at once.
- **The disk is complete on its own.** Before srv pauses the VM, the guest
  agent flushes and freezes the Orb's filesystems. Every finished write is on
  disk before RAM is saved. Losing the image can lose running processes, never
  a file. The next `start` thaws the filesystems.
- **Clock.** A resumed guest continues at the wall-clock time of its pause.
  `start` sets it to the host's time before the Orb is ready, so running
  processes see the clock jump forward. An Orb with an older guest agent still
  starts, but its clock stays behind and srv logs a warning. Rebuild the image
  and create a new Orb to get the fix.

The freeze needs a guest agent from this release. An Orb with an older agent
rejects the request, and its pause is an ordinary shutdown. Rebuild the image to
use the cache. Project-snapshot pauses and guests without RAM-resume support
always shut down normally.

An explicit `srv stop <name> --save-state` is different. It must save RAM or
fail, and srv never evicts that image. See
[Save RAM before stopping](../tasks/instance-lifecycle.md#save-ram-before-stopping).

`test/firecracker_orb_ram_cache.py` checks the disk guarantee on real
Firecracker: it writes a file, pauses, evicts the RAM, offloads the disk, wakes
the Orb and reads the file back.

Every wake refreshes Amp bootstrap with the fresh token. The guest stops the
previous bootstrap and its descendants before starting the replacement. Prepared
images put bootstrap in `amp-control.slice` and set
`AMP_ORB_WORKLOAD_SLICE=amp-workload.slice`. The pinned official Amp runtime
provides an independent `amp-headless.service` and `amp-run-workload` launcher.
Workloads launched by that executor can remain in sibling scopes when srv
replaces bootstrap. Processes still owned by bootstrap are stopped.

This separation permits workload survival; it does not guarantee Amp session,
Terminal, or Desktop continuity. Killing a workload launcher forwards signals to
its scope. An executor restart or Amp's own cancellation can therefore stop its
workloads. Authenticated Amp behavior across fresh-token RAM resume still needs
the live validation below.

New orbs reuse a known `ORB_SNAPSHOT_ID` on its recorded backend; unknown IDs
fall back to the base image. Existing orbs retain their own disk and use Amp's
resume workflow.

## Project snapshots

Amp requests a snapshot by sending `pause` with `ORB_SNAPSHOT_ID`, then wakes the
same orb again. srv stops the source, reflink-clones its disk, sanitizes the copy,
and publishes it atomically in an owner-scoped template namespace. The source
disk remains unchanged. Snapshot pauses use disk-only stop. If the source is
already stopped with cached RAM, the
snapshot request leaves that RAM on the source. Templates never copy RAM.
A later new orb gets a clone of this prepared template
and fresh srv allocation, rather than a migration of the source VM. Templates
retain their workload kind: an Orb cannot clone a normal VM template or vice versa.

Templates are host-local. The dispatcher clones a ready snapshot on its original
host using its recorded image name, even after `SRV_ORB_HOST` or `SRV_ORB_IMAGE`
changes. Keep the old image name in that host's catalog while snapshots use it.
Version 3 templates include their own kernel and optional initrd.

When changing the default, set `ORB_IMAGE` and `SRV_ORB_IMAGE` to the same new
name. New orbs without a snapshot mapping use that default. If a mapping is
incomplete, the host is unavailable, the template is missing or its image differs
from the mapping, the dispatcher fails the job instead of starting a fresh disk.

Snapshot IDs are immutable: repeat requests from the same source reuse the saved
copy; another source cannot replace it. Templates survive source-orb deletion.
Back up both dispatcher mappings and backend templates. Restoring only one side
does not restore usable snapshots.

To preview old `ready` mappings, run the dispatcher as the provider user with
its existing `SRV_ORB_STATE_DIR` and `SRV_ORB_ENDPOINT`:

```bash
srv-orb-dispatch snapshot-gc --dry-run --older-than 720h
```

The JSON report includes the snapshot ID, template name, backend host (empty for
a direct endpoint), mapping modification time, and recorded times. `published_at`
is when publication was confirmed. `last_used_at` records an attempt to create a
new orb from the template, even if the create reply is lost. Waking an existing
orb does not count. Unknown times in legacy mappings remain `null`. Both the
mapping modification time and any recorded use must precede the cutoff. This is
a review list, not proof that Amp no longer requests the ID or that the backend
template still exists.
The command reads local dispatcher state only and does not lock, modify, or
delete mappings or templates. It never contacts the backend or Coldstorage.

Amp documents no snapshot-delete dispatch operation. To retire one ID, use the
same dispatcher binary, state directory, endpoint and SSH identity as the
provider. Update the dispatcher and backend before using these commands. Older
dispatchers do not recognize retired mappings; do not downgrade while such
mappings remain.

```bash
srv-orb-dispatch snapshot-gc --quarantine SNAPSHOT_ID
# Verify a fresh orb can run setup without the template before proceeding.
# To undo quarantine instead: srv-orb-dispatch snapshot-gc --restore SNAPSHOT_ID
srv-orb-dispatch snapshot-gc --delete SNAPSHOT_ID
```

Quarantine keeps the template but makes new orbs fall back to the base image.
After at least 24 hours, `--delete` first matches the template manifest on the
recorded backend to the source instance ID in the mapping. The original VM need
not exist. If the mapping has no source instance ID or the template cannot be
identified, it stays quarantined and can still be restored. Once deletion starts,
every attempt checks the authenticated owner, source instance and backend ID.
Restore is no longer allowed at that point. If a delete reply is lost, repeat
`--delete` for the same ID. Keep the retired mapping and lock: they prevent late
snapshot publication jobs from recreating the ID.
Existing orb disks, image bases and Coldstorage objects are not deletion targets.

### Automatic retirement (opt-in)

After updating the dispatcher and backend, set `SRV_ORB_SNAPSHOT_GC_OLDER_THAN=2160h`
(90 days, for example) in `/etc/srv-orbs.env`. Install the two units on the
provider machine and enable the daily timer:

```bash
sudo install -m 0644 contrib/amp/orbs/srv-orb-snapshot-gc.{service,timer} /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now srv-orb-snapshot-gc.timer
```

The timer uses the provider's account and state. A run does nothing if the
retention setting is empty or unset. Auto GC only quarantines `ready` templates
with a recorded source and publication time. Publication, the mapping's last
modification, and any recorded clone attempt must all be older than retention.
Legacy mappings without publication time and manual quarantines are left alone.
On a later run, after at least 24 hours in automatic quarantine, the same
owner/source/backend checks as manual deletion apply. Failed attempts can be
retried by subsequent runs. This is an age policy, not proof that Amp will stop
requesting the snapshot ID; new orbs may need to run setup again.

Use `journalctl -u srv-orb-snapshot-gc.service` to see transitions and failures.
Disable the timer or clear the setting to prevent future sweeps. To cancel a
running sweep, stop the service as well; a deletion that already started may
have completed. Use `--restore` as the provider user to recover quarantines that
have not entered deletion. Restored mappings become eligible again after the
retention period.

Backend commands, executed as the same srv owner, are:

```bash
ssh srv-front -- --json project-template create ORB_VM_NAME TEMPLATE_ID --host a
ssh srv-front -- --json orb new NEW_ORB_NAME --image amp-orb --template TEMPLATE_ID --host a
```

Use no `--host` when connecting directly to srv. Template creation requires a
stopped source. No RAM, running processes or terminal sessions are copied.

Backends need `debugfs` and `e2fsck` from e2fsprogs. Cleanup operates on the copied
ext4 disk in userspace; it never mounts the guest filesystem on the host.
It removes machine/Tailscale identities and named Amp authentication/session
files, while retaining prepared settings, skills, CLI binaries and project data.
Spaces and Unicode names are supported; ambiguous debugfs output and escape/control
characters in cleanup paths fail closed. Filesystem checks honor job cancellation.
Templates remain **confidential artifacts in the source's trust domain**:
removing active identity files is not secure erasure of free blocks/journals and
does not remove arbitrary project secrets. Do not distribute them as public images.

## Prepare an image

Build an [Arch](../../images/arch-base/README.md#optional-native-amp-orb-preparation)
or [Debian](../../images/debian-base/README.md#optional-native-amp-orb-preparation)
image with `SRV_AMP_ORB=1`. This adds `user:user`, passwordless sudo, Amp,
Node.js, Python, tmux, the Desktop stack and a narrow host-only bootstrap agent.
Orb builds omit Tailscale and mask native srv enrollment; ordinary image builds
retain their existing boot and enrollment behavior. Use an Orb-enabled kernel
with built-in virtio-vsock support and rebuild older Orb images for this transport.

New Orb images mount `/tmp` as executable tmpfs with a limit of 25% of guest
RAM. Files there consume memory as they grow and disappear on a cold boot.
For builds that need more temporary space, set `TMPDIR=/var/tmp` to use disk.
Existing Orbs and project templates keep their original mount configuration.

Both image builders include Docker and Compose v2; the supported command is
`docker compose`. Amp runs as `user` with passwordless sudo, not as root:
use `sudo docker compose` for daemon operations with the default root-owned
Docker socket. This is an access convention, not a privilege boundary against
the agent, which already has sudo. No Docker-group grant or socket-mode change
is required. Browser/test dependencies belong in the repository's `.agents/setup`.
Podman, Nix and legacy Compose v1 are not interchangeable provider contracts;
projects that need them must prepare and qualify those environments explicitly.

Register the prepared kernel/rootfs as `amp-orb` in
[`SRV_IMAGES_FILE`](../reference/configuration.md#guest-artifacts) on every
eligible backend. Keep any existing catalog entries. Example additional entry:

```json
{
  "amp-orb": {
    "kernel": "/var/lib/srv/images/amp-orb/vmlinux",
    "rootfs": "/var/lib/srv/images/amp-orb/rootfs-base.img"
  }
}
```

Check the configuration reference for the catalog's complete format. Do not use
the raw Amp OCI image as a Firecracker rootfs. In this adapter, `ORB_IMAGE` is an
explicit prepared **srv image name**, not an OCI URL. Set it in the provider's
environment as shown below, otherwise Amp supplies its default OCI URL and the
adapter rejects the job before creating a VM.

Desktop preparation copies `/opt/amp-wayland` from a checksum-pinned layer of
Amp's official amd64 image and installs its distro-specific runtime dependencies.
It needs build-time access to `us-central1-docker.pkg.dev` and blob redirects, but
no Docker daemon. The source digest is retained inside the guest at
`/opt/amp-wayland/srv-layer.sha256`. Bootstrap and login shells load the bundled
program paths from `/etc/amp-orb.env`. The bundled executables use private RPATHs
for their libraries; a global `LD_LIBRARY_PATH` would break newer distro clients.

The catalog name is your choice. If you register the image as `amp-orb-desktop`,
normal srv clients can use:

```bash
ssh srv orb new demo --image amp-orb-desktop
```

For the Amp provider, set both `ORB_IMAGE=amp-orb-desktop` and
`SRV_ORB_IMAGE=amp-orb-desktop`. srv-front already considers image availability
when placing new VMs. This is provider configuration, not a new per-thread Amp
image selector. Existing VMs keep their original rootfs; rebuild and create a
new orb to pick up Desktop support. With the optional RAM cache, RAM resume retains
Desktop processes only if their owning service and workload launcher survive the
fresh-token bootstrap cycle. Desktop continuity
still needs authenticated Amp validation.

### Executor and workload runtime

Both guest builders install selected executor and workload assets from Amp's
official runtime layer. The
[runtime installer](../../contrib/amp/orbs/install-runtime.py) defines the
checksum pin and asset allowlist, and verifies the layer before writing files.
It installs the executor, workload launcher, environment watcher, and their
systemd and sudo configuration. srv's vsock agent remains the sole bootstrap
owner. The installer excludes vendor bootstrap and unrelated image configuration.

Preparation enables the environment watcher. When Amp creates the executor
environment, the watcher starts the independent executor. Bootstrap runs in
`amp-control.slice`, while the executor launches workloads in
`amp-workload.slice`. Project templates clear the source thread's executor
environment and enabled executor link but retain the runtime and watcher.
Rebuild the image and create a new Orb to add this runtime to an existing
deployment.

The environment helper avoids restarting the executor when its environment is
unchanged, but the watcher can restart it when the environment changes. srv does
not alter this behavior or provide a token-refresh API. Live Amp validation must
establish whether a fresh bootstrap leaves the executor and its workload
launchers running.

## Provider machine and identity

Use a Linux machine with Amp, OpenSSH, network access to the control endpoint,
and a persistent local filesystem supporting `flock`, atomic rename and
`fsync`. It does not need KVM if the backends run elsewhere.

Give the provider a dedicated Tailscale node, optionally tagged, and explicitly
map its **stable node ID** to a service owner. For example, on srv backends:

```bash
SRV_PROVIDER_NODES='{"nPROVIDER1":"amp-orbs"}'
SRV_ALLOWED_USERS='service:amp-orbs'
```

Append to existing allowlists rather than replacing their entries. With
srv-front, also configure its `provider_nodes` map and `allowed_users` for the
same service owner; see [provider identities](../reference/configuration.md).
The frontend remains a separate trusted forwarding node, not a provider node.
Tags or SSH usernames alone never grant a service identity. Unconfigured tagged
clients remain rejected. Service owners cannot be configured as admins.

All orbs and project templates from this provider belong to `service:amp-orbs`,
isolated from normal users' VM ownership. The dispatch contract contains no Amp
member ID, so this does **not** separate members within one Amp workspace. Use
separate provider identities for separate trust domains. An existing untagged
user provider still works; switching its identity does not transfer existing
VMs or templates automatically.

Configure ACLs so the provider can reach:

- The srv or srv-front SSH endpoint, under the existing allowed-user rules.
- `ampcode.com` and `static.ampcode.com` for provider traffic and CLI updates.

Guests need outbound HTTPS/WSS to `ampcode.com`, `tunnel.ampcode.com` and
`static.ampcode.com`, plus their Git hosts and package registries. The dispatcher
uses the per-VM Amp CONNECT gateway reported by `inspect` when present; otherwise
bootstrap uses direct egress. The gateway's existing private-address restrictions
still apply. Private Git hosts or a private `AMP_URL` require an appropriate
network/proxy policy; this integration does not weaken it automatically.

Proxy bypass is provider configuration, not a security boundary. Bootstrap
writes a fixed bypass list for guest-local services, MMDS, the CGNAT range and
`.ts.net` tailnet MagicDNS names. To send additional destinations past the
gateway — an internal registry, a private DNS suffix — set
`SRV_ORB_PROXY_BYPASS` in the provider environment to a comma-separated list
of at most 512 characters including commas, with no separate entry-count limit.
Each entry is a hostname, an
IPv4 literal, or a leading-dot DNS suffix; an optional trailing dot (the FQDN
form) is accepted verbatim but only matches clients that compare the same
form. The entries are client-native `NO_PROXY` tokens, not a universal
matcher: label-boundary subdomain matching agreed across urllib, curl and
Go's `httpproxy` in the runs verified for this change, but apex handling does
not — urllib and curl match the bare apex host for a leading-dot entry while
Go's `httpproxy` does not, so configure the bare hostname (which matched apex
and subdomains in all three) when the apex itself must be covered. CIDR
support differs between clients:
Python's urllib ignores CIDR entries entirely (including the built-in CGNAT
entry), while Go honors them for IP literals. CIDR ranges and IPv6 literals
remain outside this field's supported syntax.
Repeated supported entries, including built-in hostnames and IPv4 literals,
are accepted and forwarded verbatim. Empty entries and an explicitly empty
environment variable are configuration errors; unset the variable for no additions.
The dispatcher validates the list before spawn creates or starts
compute; pause and delete remain available with an invalid list. The guest
independently re-validates every entry before consuming its guest-side generation and
appends the list to the unchanged built-in entries; unset keeps exactly the
built-in list, and repository setup must not be used to repair this provider
networking. Bypass only removes the gateway from the path: the guest still
needs actual routing to the destination.

Setting `SRV_ORB_PROXY_BYPASS` adds a `proxy_bypass` field to the bootstrap
payload. A new dispatcher with the variable unset, and an older dispatcher
against a new guest image, both keep working because the field is simply
absent; but a *set* variable needs the dispatcher, srv backend and orb guest
image upgraded together, since older components reject the extra field and the
bootstrap fails rather than silently dropping the destination.

Guests with the earlier bypass policy still reject repeated entries and lists
longer than eight entries. Update guest agents/images before using those newly
accepted configurations with an updated dispatcher. Otherwise bootstrap fails
after backend request admission, even though guest-side validation precedes
guest generation consumption. Existing accepted configurations remain compatible;
a backend that already supports `proxy_bypass` needs no change for this relaxation.
On the wire, an empty or absent `proxy_bypass` still means no additional destinations.

The control endpoint's SSH host key must be installed in the service user's
`known_hosts` through a trusted channel. Control connections use strict host-key
checking. The provider never connects to guest SSH: the authenticated backend
forwards bootstrap over a local Firecracker vsock endpoint. Its guest listener
accepts only host CID 2 and only ping/bootstrap requests, not arbitrary commands.
SSH username selection does not grant control-plane permissions.

### Optional project Tailscale

Guests do not require a Tailscale account, auth key or enrollment for readiness,
bootstrap, Terminal, Desktop or portals. The srv control plane and provider still
use Tailscale for their existing authenticated transport.

For project-specific tailnet access, follow
[Amp's Tailscale setup](https://ampcode.com/docs/orbs/customizing): install the
client in `.agents/setup`, then start/authenticate it in `.agents/resume` using
Amp OIDC and an ephemeral node. Tailscale is not preinstalled or masked; the
project owns its installation and lifecycle. Do not bake reusable credentials
into the image or snapshot.
Keep the Amp connection independent of project networking; avoid an exit node
and configure proxy bypasses for private destinations when necessary.

## Install and run

Build and install the adapter:

```bash
go build -o /tmp/srv-orb-dispatch ./cmd/srv-orb-dispatch
sudo install -m 0755 /tmp/srv-orb-dispatch /usr/local/bin/srv-orb-dispatch
```

Create a dedicated local account `srv-orbs` with home `/var/lib/srv-orbs`.
Install a current Amp CLI accessible as `/usr/local/bin/amp`; for self-updates,
keep its actual installation writable by this account. Configure its SSH trust
and test `ssh srv -- --json orb list` as that account before starting the provider.

Initialize a **new** empty dispatcher directory explicitly, using the same
endpoint and account as the service:

```bash
sudo -u srv-orbs env SRV_ORB_ENDPOINT=srv SRV_ORB_STATE_DIR=/var/lib/srv-orbs/dispatch \
  /usr/local/bin/srv-orb-dispatch init
```

Never initialize over lost provider state. Restore its backup instead. Update
srv, srv-front (when used), srv-vm-runner, srv-net-helper and the prepared guest
image together before enabling this protocol. Older components fail closed;
there is no fallback to ordinary `delete` or unbound bootstrap. Preexisting Orb
records without a backend bootstrap counter require deliberate retirement and
recreation, not a counter reset or automatic adoption. JSON inspection remains
available for diagnostics, omitting `bootstrap_generation` when its row is
missing; this does not initialize a counter or permit managed bootstrap.

Create a provider in **Amp workspace Settings → Orbs → Add Orb Provider**.
Store its token in `/etc/srv-orbs.env`, owned by root with mode `0600`. Copy the
non-secret settings from
[`srv-orbs.env.example`](../../contrib/amp/orbs/srv-orbs.env.example) and add
`AMP_ORB_PROVIDER_TOKEN` privately. Do not put tokens in shell arguments, Git,
images or thread messages.

```bash
sudo install -m 0644 contrib/amp/orbs/srv-orbs.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now srv-orbs
sudo journalctl -u srv-orbs -f
```

The service runs:

```bash
amp orb provider /usr/local/bin/srv-orb-dispatch
```

Select this provider in Amp's thread composer, or use:

```bash
amp -ox "Inspect this repository" --orb-provider YOUR_PROVIDER_NAME
```

### Configuration

| Environment variable | Default / meaning |
| --- | --- |
| `SRV_ORB_ENDPOINT` | `srv`; an OpenSSH destination/alias for a backend or srv-front. |
| `SRV_ORB_STATE_DIR` | Required absolute persistent directory. Example service: `/var/lib/srv-orbs/dispatch`. |
| `SRV_ORB_IMAGE` | `amp-orb`; prepared srv image for new VMs. |
| `ORB_IMAGE` | Set to the same prepared image name in the provider environment. |
| `SRV_ORB_HOST` | Optional srv-front host name; omit for automatic placement. Do not set for direct backend access. |
| `SRV_ORB_CPUS` | `2`; new VM vCPUs for jobs without `ORB_TYPE`. |
| `SRV_ORB_RAM` | `4G`; new VM memory for jobs without `ORB_TYPE`. |
| `SRV_ORB_TYPES_FILE` | Optional absolute path to the orb type resource map described below. |
| `SRV_ORB_POOL` | Optional existing memory pool for new VMs (`new --pool`); `SRV_ORB_RAM` stays the guest-visible RAM. Unset creates fixed-memory VMs. |
| `SRV_ORB_DISK` | `20G`; new VM rootfs size. |

Sizes are operator configuration. To support Amp orb types, set
`SRV_ORB_TYPES_FILE=/etc/srv-orbs/types.json` and create a JSON object whose keys
match the type names advertised by your Amp provider, for example:

```json
{
  "small": {"cpus": 2, "memory_mib": 4096},
  "large": {"cpus": 8, "memory_mib": 16384}
}
```

Amp supplies the selected name as `ORB_TYPE` on spawn. Before allocating a new
VM, the dispatcher validates every configured shape using srv's machine limits
and selects its CPU and memory values. A typed allocation fails if the file is
missing, malformed, or has an unknown type; it never falls back to the untyped
sizes. Jobs without `ORB_TYPE` use `SRV_ORB_CPUS` and `SRV_ORB_RAM`, without
reading the map. `SRV_ORB_DISK` and `SRV_ORB_POOL` apply to all types.

Changing these settings affects new allocations only. Existing VMs keep their
CPU, memory, disks, and placement; resume, pause, and delete do not read the type
map. Type selection does not resize an existing VM. The map need not retain old
type names to resume existing threads.
`AMP_URL`, when provided by Amp on spawn, is passed to bootstrap.

Only one provider installation may own an Orb ID. Do not run independent
providers with separate state directories against the same orbs. The dispatcher
serializes same-orb jobs with local file locks; it is not an HA controller.
Different orbs can run concurrently. Jobs time out after 270 seconds, including
lock waits, leaving time inside Amp's five-minute dispatch limit.

New Orb names use `orb-` plus 48 hex digits. With the default runner paths, the
jailed API socket is 106 bytes long, below Linux's 107-byte pathname limit.
Existing 60-character names and their provider records/locks are retained, not
renamed; keep their working shortened `SRV_JAILER_BASE_DIR` configuration until
their compute is deleted. Successors use the shorter names. Custom longer data
or jailer paths can still exceed the limit and are rejected before launch.
Do not mix dispatcher versions against the same state directory.

## Recovery and security

The state directory contains an identity/host mapping, operation phase and deletion
record. Bindings include the backend's own SSH host-key fingerprint, VM UUID,
creation timestamp, workload kind and image, not just a frontend placement label.
Back it up and keep it private. It never stores
the provider or orb tokens. The bootstrap token travels over control SSH stdin
and the host-only vsock channel,
briefly enters a root-only environment file under `/run`, and is removed after
systemd starts bootstrap. It remains in the bootstrap process environment;
root inside the VM is trusted. Guest bootstrap output is not relayed to provider
logs because it could contain credentials.

The srv daemon and dispatcher disable process dumpability. For the daemon this
also restricts ptrace and changes `/proc` ownership/access; debugging must account
for those effects. Both token-bearing
systemd units set `LimitCORE=0`. The example provider unit additionally refuses a
piped host `core_pattern`: not all external collectors honor the process limit.
This intentionally excludes a stock systemd-coredump configuration until the
operator supplies a reviewed no-dump policy; the integration does not change
host-wide core settings. Guest root and its configured collector are trusted;
the guest unit's limit is not a guarantee against a privileged piped collector.
The srv-front forwarding process, SSH client and Amp CLI remain part of the
trusted transport/runtime boundary. Avoid diagnostic dumps of those processes.

The adapter records `creating` **before** sending `orb new`. If the SSH response is
lost, a later job refuses automatic adoption or replay. It never automatically
retries a missing, uncertain create. The one exception is srv's explicit admission
refusal (exit status 3, for example a full host memory budget): nothing was
allocated, so the record returns to `new` and a later spawn or delete proceeds normally.
Only admission refusals qualify: host memory budget, pool lookup and pool size,
and the disk floor. Other errors before `orb new` reaches admission (invalid
size, unknown image, template mismatch, authorization) still exit 1 and fence.

Records fenced in `creating` before this rule existed are not healed by it. To
repair one, first confirm that `orb list` on every backend shows no VM with the
record's name, then stop the provider and remove both `<name>.json` and
`<name>.json.lock`. Removing only the `.json` is reported as a lost record. Initial discovery through srv-front requires
every host to answer; after placement is recorded, only the selected host is
queried, so an unrelated backend outage does not prevent wake-up.

An explicit `srv-orb-dispatch bind ORB_ID UUID`, under the provider's existing
configuration, can bind a visible native Orb on the **already recorded** host
with no import/migration history and bootstrap generation zero. A lost reply to
automatic frontend placement has no recorded host and cannot use this escape
hatch. Use a pinned host when deterministic create reconciliation is required.
`bind` checks the image saved before the create request. For an older `creating`
record without an `image` field, set `SRV_ORB_IMAGE` to the original image name
for the `bind` command only.

Missing dispatch records, counters or lock-associated records fail closed.
Do not delete or hand-edit JSON/lock files to release a fence, except for the
pre-refusal-rule `creating` repair described above. A VM found without
a record is not silently adopted: restore the state backup instead. An unknown
allocation that cannot satisfy these checks remains unavailable pending a
separate reconciliation design.

### Discard compute and continue the same thread

An operator can permanently discard an old Orb's compute and workspace without
requesting deletion of its Amp thread. Use the normal srv SSH API as the instance
owner or an administrator. Here `srv-a` is the direct backend endpoint:

```bash
ssh srv-a orb list
ssh srv-a -- --json inspect ORB_NAME
ssh srv-a delete ORB_NAME
```

Confirm that the name, backend and instance identity match the intended Orb.
Through srv-front, add `--host HOST` to select its backend. For delayed automation
or retries that must survive name reuse, use
[`delete NAME --expect …`](../reference/ssh-commands.md#bound-deletion-and-retries)
with the saved identity and request ID instead of bare deletion.

**Deletion destroys the Orb's disk, including uncommitted work.** Save any
required files first. Unlike `pause`, it does not preserve the workspace. This
SSH command makes no Amp API call: conversation history and attachments
already stored by Amp remain subject to Amp's own access and retention rules.
They are not a backup of the whole filesystem. Amp's UI may not immediately
reflect provider-side deletion. The next Amp `spawn` creates fresh compute for
the same thread; no separate authorization command is needed.

Manual SSH deletion leaves the dispatch record untouched. On the next Amp job,
the dispatcher queries the recorded backend for `cleanup-receipt --instance UUID`
when its managed VM is absent. Only the complete, matching receipt permits it to
record deletion and release pending work. The query uses the original instance
UUID, not a reused name; the original owner and administrators can read it even
when a different administrator performed deletion. Amp `delete` still records its
own deletion request before submission. Both paths save the authoritative receipt
before publishing the deleted state.
Individual backups, project templates and shared host snapshots remain outside
deletion scope.

Failed preflight is rechecked on retry; incomplete SSH deletion resumes under its
existing fence through srv background reconciliation or another `delete`.
For a lost reply, query `cleanup-receipt --instance UUID` or repeat the saved bound
request. An absent VM alone never reports success. The dispatcher creates nothing
until cleanup succeeds and its receipt is saved locally; lookup or persistence
failures can be retried. A pending Amp deletion can also be completed by a later
`delete` or `spawn`. Repeated Amp `delete` and `pause` after completed deletion are
no-ops until another spawn. A saved bound deletion for the old instance never
deletes the successor.

To continue the **same retained thread**, send a new message in Amp. Its `spawn`
supplies the fresh token. Following Amp's
[dispatch contract](https://ampcode.com/docs/orbs/self-hosted#dispatch-contract),
the dispatcher resumes an existing VM or creates a new one after confirmed
deletion. This applies after both manual SSH deletion and ordinary Amp deletion.

The dispatcher validates the completed deletion's full v3, v4 or v5 receipt,
then durably publishes one successor with a distinct srv name before attempting
creation. The new VM uses normal base-image or ready project snapshot selection,
gets a new instance UUID, and bootstraps with the new token. Amp runs repository
setup again when needed; prepared snapshots may skip setup. This does **not**
restore the discarded thread workspace's uncommitted changes. Subsequent
pause/wake retains the successor's own disk and follows normal resume behavior.

**Job-ordering limitation:** Amp's documented dispatch contract has no upstream
incarnation or sequence field. A local job that observed the old incarnation
before waiting for its lock is rejected after the switch; old identity-bound srv
commands cannot target the new name/UUID. But an old upstream job first delivered
after the switch is indistinguishable from a current job. Incoming Amp jobs are
treated as current instructions, not subjected to a locally unverifiable queue
drain requirement. This does not establish an upstream ordering guarantee or
protect against arbitrary upstream reordering.

The stable root record and lock select the current incarnation. Cleanup receipts
remain scoped to each incarnation's srv name and are not overwritten by its
successor. No predecessor archives are created or traversed; existing archives
are left untouched and are not required to operate a bound successor. A crash
before publication leaves the completed deletion current. A crash after
publication but before creation resumes the same successor. Unknown create
outcomes retain their existing fences and require reconciliation, not another
allocation. An unreachable backend is never treated as proof of absence.

A successor can consume a ready project template but cannot capture into its
predecessor's snapshot ID. New mappings bind snapshot authorship to the instance
UUID. Legacy mappings may only be completed by the original, non-replacement
incarnation; a successor must use a new snapshot ID for new content.

Do not remove provider records, manually remove disk files, or reuse the managed
instance name. File removal does not produce a cleanup receipt. There is no
automatic expiry, bulk deletion or recreation of unexpectedly missing managed
disks without a matching receipt.

**Upgrade:** the `retire` and `fresh-start` commands have been removed, without
aliases. External deletion reconciliation requires the updated srv backend's
`cleanup-receipt --instance UUID` query. Legacy
`retiring` records resume as pending deletion, and `retired` or `deleted` records
allow a later spawn only with a valid bound cleanup receipt. A legacy deletion
before any allocation needs no receipt. Previously published successors continue
without their predecessor archives. In particular, `deleted` no longer means a
permanent ban on future compute for that Orb ID. Older dispatcher versions retain
the old behavior; do not mix versions against the same provider state. See the
coordinated deletion-protocol upgrade below.

### Operation receipts and bootstrap generations

The dispatcher persists a fresh request ID before start, stop, bootstrap or
delete. Bound start/stop accept `--expect REQUEST UUID CREATED_AT BACKEND_ID IMAGE`;
unbound human start/stop commands retain their previous behavior. srv checks the
binding and admission under the instance lock. Repeating an admitted start/stop
request never reexecutes it. `operation-result REQUEST` only reads its stored result.
After a lost outer SSH reply, a matching `done` result is sufficient to recover.

Known start-validation failures, such as insufficient memory, produce a durable
`rejected` result with a nonzero exit code. The next spawn may clear that exact
bound attempt and submit a new request ID after the problem is resolved; it never
replays the rejected request. Generic helper, hydration, reconciliation or launch
failures are not classified as rejections. Existing `executing`/`interrupted`
records from older versions cannot be retrospectively classified from VM state.
Upgrade srv and the dispatcher together to use this result.

`srv-orb-dispatch cancel ORB_ID REQUEST` attempts cancellation of a pending
**start or stop**. srv takes the same instance lock and installs an exactly bound
cancel tombstone only if the request was never admitted. If the worker won the
race, cancel reports its actual phase and never overwrites it. No operator flag
asserts quiescence. Failed, executing or interrupted operations mean unavailable
pending later reconciliation, not safe to retry. A stopped/started observation
or srv reboot alone is insufficient: downstream runner work is not durably bound
to the ingress request at every crash boundary. Stop/start remain fenced, and
the dispatcher refuses delete while either is uncertain.

Bootstrap has a narrower recovery protocol. Before sending credentials the
dispatcher fsyncs its next generation and request ID. srv atomically consumes a
strictly increasing generation for the exact UUID/creation timestamp, together
with request admission. It holds the instance lock through the vsock exchange.
A new spawn may supersede an uncertain bootstrap with a **higher** generation;
an equal generation never executes again. Lower/missing/inconsistent provider
or backend counters fail closed, rather than catching up or resetting.
Pause remains refused while bootstrap is uncertain. Receipt-based deletion is
allowed without an intervening spawn, provided the normal cleanup proof succeeds.

The guest serializes generation check, consumption and effects with a lock in
`/run/srv-orb`. It first records `executing`, installs `KillMode=control-group`,
synchronously stops any old unit/job with systemd's replace job mode, and checks
inactive state, no queued job and an empty cgroup. A completed forced kill may
leave systemd's unit in failed state; only after checking no processes remain is
that bookkeeping cleared and inactive state checked again. Only then does it
write the new environment, start the unit, verify active, unlink the environment
file, record `done` and acknowledge the exact generation. Consuming a generation
is never reported as success. The acknowledgment certifies the old unit's
processes are gone and the replacement exec is active with new credentials;
**it does not certify Amp registration**.

The journal survives agent restarts within a guest boot and is never part of
disk templates. A guest reboot starts a new Firecracker process, discarding the
old guest's vsock/backlog and unit processes; srv's durable high-water excludes
older host-queued requests. This argument depends on that runtime boundary, not
on arbitrary state rollback. Deleting all `/run` journal state within a live
guest, restoring coherent old copies of all stores, or cloning backend host keys
is outside the supported recovery model. Preserve state and distinct host keys.
Partial journal loss refuses initialization. No reset/adoption command exists.
Old guests without the echoed generation acknowledgment are rejected.

### Authoritative native-Orb deletion

`delete NAME --expect REQUEST_ID UUID CREATED_AT BACKEND_ID IMAGE` supports both native
Orbs and ordinary VMs. Plain `delete NAME` and background recovery use the same
durable deletion engine. `cleanup-receipt REQUEST` reads the stored
result without invoking deletion. Both require an explicit `--host` through
srv-front. On a failed or lost reply, repeat the same deletion: the dispatcher
queries the receipt and, if missing, resubmits the original identity and request
ID. Never substitute a new ID or downgrade to plain `delete`.

The former `delete-proof` SSH command is removed, with no alias. Update the
dispatcher and other callers together with srv and srv-front. The durable
request format and existing receipts are unchanged, so the new syntax can resume
an already-admitted request using its original request ID and identity arguments.

New deletions publish v5 receipts with `gateways_absent: true`. After preflight
and durable cleanup admission, srv closes this instance's Amp CONNECT, provider
and integration listeners, cancels their upstream requests and upgraded streams,
and waits for admitted handlers (including pending dials) to finish. Gateway
reconciliation cannot reopen the fenced instance from stale inventory. A timeout
leaves cleanup fenced without a receipt; a preflight rejection leaves the live
gateways untouched. Neighboring instances' gateways remain available.
This proves absence of per-instance listeners and active handlers/streams, not
absence of every host socket: shared idle upstream transport pools are retained.

Upgrade srv, `srv-vm-runner`, `srv-net-helper`, its systemd unit and
`srv-orb-dispatch` together. Stop provider admission and srv first, then
stop/drain the old helpers and their children before starting the updated
services. Old unbound helper requests cannot be retrospectively fenced; do not
enable recovery while they can still run. The unit provisions
`/var/lib/srv-net-helper` for durable network deletion
records. Preserve it alongside the backend state; do not clear it or downgrade
to a helper that ignores incarnation fences. Manual installations must provision
this directory root-owned with mode 0700. The existing root-owned payload lock
must also be installed for storage deletion.

The dispatcher accepts v3, v4 and v5 receipts. Stored v2 receipts remain readable,
unchanged; they do **not** prove gateway quiescence and cannot finalize a
`deleting` dispatcher record under the new version. Already-finalized `deleted`
records backed by v2 receipts still make repeat delete a no-op but reject spawn;
that no-op does not upgrade the historical receipt. Do not rewrite receipts or
tombstones to bypass this distinction.
The existing coordinated runner/nethelper/guest-image protocol requirements still
apply; this change does not deploy or validate any installed host binary.

The backend fences ingress, drains gateways, stops the runtime, and removes cold
storage directly, without hydration. A remote-storage error leaves the instance
in `deleting` for retry. The runner durably fences the deleted incarnation before
proving runtime/jailer/cgroup absence through `cleanup-proof-v2`.
The exact recorded start receipt must be closed, and the runner
scans the entire name's receipt journal for corrupt identities or nonclosed
attempts. It checks for no live VM with that name, no jailer workspace or runtime
socket, and no delegated cgroup. This is name-scoped proof, not a separate
UUID-bound enumeration of every historical runtime path. A never-started instance
may have no start attempt: its exact durable deletion fence and vacant runtime
are still required. A missing expected attempt is not treated as absence.
Nethelper binds network
finalization to the incarnation, request and TAP/CIDR, fences late setup/cleanup,
and durably records completion after checking absence. A completed retry does no
more destructive work, even if another instance has since reused the network.
Mutating helper children retain the network lock until exit, including after a
helper crash. Missing/older helper endpoints and unreadable resources fail closed.

For both kinds, srv removes `instances/<name>` and fsyncs its parent, then atomically
commits the receipt, deleted tombstone and release of
the cleanup fence. Failed cleanup remains charged by the existing srv capacity
accounting. The same request can resume after timeout, service restart or partial
removal, including a missing disk or partially removed instance directory. Missing
owned trees are already complete; filesystem errors are not absence. Btrfs
children retain the existing payload lock so a retry cannot release the allocation
ahead of old filesystem work. Known preflight failures and startup-cancelled
admissions are rechecked; executing/interrupted cleanup requires its original
fence. Another request cannot take it over. Background reconciliation resumes
that same owning request. There is no added scheduler or independent slot counter.
Deletion retains all individual backups and v5 records `backups_absent: false`.
Ordinary VM deletion removes only the exact recorded Tailscale node, retaining the shared identity
for a completed migration source or an incomplete destination import.

`never-minted` is derived only for native Orbs with no enrollment-key row and no
node ID. It says nothing about project-managed Tailscale or external copies.
Project templates and shared host snapshots are neither scanned nor removed,
including copies of the Orb's disk/backups. v4 and v5 set `snapshots_absent: false`
and `retained_templates: null`: neither makes a copy-erasure or exhaustive template
inventory claim. Cold-storage cleanup must confirm remote absence; missing local
files alone do not establish it.
Receipt/request records survive name reuse. An uncertain bootstrap
can be deleted through this path: the runtime proof closes the guest work and
the backend tombstone prevents late host admission. A persisted start that never
reached the runner is resolved into a closed exact-attempt receipt, fencing its
late arrival. An outcome that remains unknown still blocks deletion.

Do not manually migrate, recreate or reuse managed orb names. A missing
managed disk without a committed cleanup receipt causes spawn to fail rather
than creating an empty replacement.
Migration state is rejected for operator recovery. After receipt-backed deletion,
a later Amp spawn can create a distinct successor for the same Orb ID. This does
not solve upstream reordering of jobs: the documented contract has no sequence
number.

For bootstrap errors, inspect the VM and run, through a trusted guest session:

```bash
systemctl status srv-orb-bootstrap.service
journalctl -u srv-orb-bootstrap.service
systemctl status srv-orb-guest.service
```

Treat journal contents as sensitive. No service is enabled at guest boot with an
old token: the next spawn supplies fresh credentials and restarts only bootstrap.

## Validate on a real host

Before relying on this provider, create a disposable Amp thread and verify:

1. The guest boots and registers with Amp without Tailscale or guest SSH;
   setup runs successfully. Verify separate VM/Orb lists and common capacity accounting.
2. Write a file and install a dependency; pause and wake the thread. Both survive.
   Verify `.agents/resume` behavior and fresh-token bootstrap.
3. Rebuild the prepared image with the runtime above. Start a long-running
   workload through Amp's executor,
   then pause and wake. Record its PID, `/proc/PID/cgroup`, and an in-memory
   counter before and after. Verify the workload scope is in `amp-workload.slice`,
   the counter continues, bootstrap receives a fresh token, and old bootstrap
   descendants stop. Inspect executor restarts and environment-watcher events
   with `journalctl -u amp-headless.service -u amp-headless-env.service` without
   printing environment contents or tokens. Open an Amp Terminal, Portal, and
   Desktop and verify reconnect/service startup. Do not assume old sessions survive.
   Repeat a project snapshot pause and verify the new thread
   gets prepared disk contents without the source's in-memory state.
4. With srv-front, take an unrelated backend out of service and wake the orb on
   its recorded healthy host.
5. Let Amp save a project snapshot; create a second thread from it. Verify prepared
   dependencies survive, setup is skipped, and machine ID and bootstrap credentials
   differ. If the project enables Tailscale, verify a fresh node identity too.
   Verify the original still wakes.
6. Delete the source thread, then create another from its snapshot. Verify the
   template survives while the source VM/disk is removed.
7. Under the configured service identity, verify foreign users' VMs are invisible
   and admin commands are rejected, both directly and through srv-front.
8. On a disposable retained thread, use SSH `delete NAME`, then send a new message.
   Verify the thread/history remain readable, the replacement has a different
   name/UUID and fresh bootstrap credentials, old
   disk-only files are absent, and repository setup or snapshot activation runs.
   Change a replacement file, pause/wake and confirm it survives. Repeat the cycle
   using bound deletion; replay its saved request after replacement and confirm
   it returns the old receipt without resetting the workspace. Then delete the
   thread and verify cleanup with all prior receipts retained.

Local automated checks:

```bash
go test ./cmd/srv-orb-dispatch ./internal/store ./internal/service ./internal/provision ./internal/front ./internal/vmrunner ./internal/nethelper ./internal/orbguest
# From the repository root, download the layer selected by the installer.
# The integration checks verify its checksum before installing it.
python3 - <<'PYTHON'
import runpy
import urllib.request

runtime = runpy.run_path("contrib/amp/orbs/install-runtime.py")
with urllib.request.urlopen(runtime["LAYER_URL"], timeout=60) as response:
	with open("/tmp/amp-runtime.tar.gz", "wb") as layer:
		layer.write(response.read())
PYTHON
AMP_RUNTIME_LAYER=/tmp/amp-runtime.tar.gz python3 -m unittest discover -s contrib/amp/orbs -p 'test_*.py'
# Disposable root/systemd Linux environment with Bash and sudo only:
sudo python3 contrib/amp/orbs/probe_guest_systemd.py --runtime-layer /tmp/amp-runtime.tar.gz
```

The Go dispatch tests use a subprocess SSH stand-in, not Firecracker or Amp.
The runtime tests install the real pinned layer into a temporary root, check the
allowlist and executable modes, reject a bad checksum before target writes, and
run the vendor environment helper with a systemctl stand-in. Set
`AMP_RUNTIME_LAYER` to include those integration checks; otherwise they are skipped.

The root probe exercises the real guest handler, systemd jobs, token-holding
descendants, and environment lifecycle over a socketpair. It runs the pinned
vendor workload launcher from an independent synthetic executor service. Only
the slice names are mapped to unique disposable units. It checks workload PID,
in-memory identity/counter, scope placement, and executor PID across bootstrap
replacement, lost replies, stale requests, and a killed handler's queued start.
It also checks old synthetic-token holders are gone. Cleanup stops the executor
and workload scopes and removes the probe's units.

These checks do not run authenticated Amp, actual vsock, Firecracker RAM
save/restore, Terminal, Portal, or Desktop. They do not establish that real Amp
leaves an executor running across a token change, or prove the guest-reset
runtime boundary. Run the disposable live cycle above before relying on session
continuity.
Provision tests additionally check real temporary
ext4 images, identity cleanup, retained settings/skills, immutable templates and
cancellation. Actual Amp setup-skipping still requires the live cycle above;
its internal completion-marker format is not a documented provider contract.
