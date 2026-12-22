# Multi-host frontend

`srv-front` provides one SSH endpoint in front of independent `srv` hosts. It
keeps only a static host configuration and its own Tailscale/SSH identity, not a
VM registry. It can run on a small separate Linux server without KVM,
Firecracker, a reflink filesystem, or the srv helper services.

Each backend still owns VM state, permissions, admission, images, pools, and
backups. An unavailable frontend does not stop VMs; direct backend SSH remains
available. There is no HA failover, replication, or automatic rebalancing.

For migration alone, skip frontend setup and [configure the two hosts](#migrate-without-srv-front).

## Configure trust and start the frontend

Upgrade the backends to a version supporting forwarding, placement, and
migration before adding them. Give each backend a distinct `SRV_HOSTNAME`
(for example `srv-a`, `srv-b`); the frontend can take the friendly name `srv`.

Build and install the separate binary:

```bash
go build -o srv-front ./cmd/srv-front
sudo install -m 0755 srv-front /usr/local/bin/srv-front
sudo install -m 0644 contrib/systemd/srv-front.service /etc/systemd/system/
```

Create `/etc/srv-front.json` with explicit allowed user logins and pinned backend
host keys. Addresses must include the SSH port:

```json
{
  "hostname": "srv",
  "data_dir": "/var/lib/srv-front",
  "listen_addr": ":22",
  "allowed_users": ["alice@example.com", "ops@example.com"],
  "hosts": [
    {"name": "a", "address": "srv-a:22", "host_key": "ssh-ed25519 REPLACE_WITH_HOST_A_PUBLIC_KEY"},
    {"name": "b", "address": "srv-b:22", "host_key": "ssh-ed25519 REPLACE_WITH_HOST_B_PUBLIC_KEY"}
  ]
}
```

Obtain each public host key through a trusted administrative connection, not
an unauthenticated first-use network scan. Each upgraded backend logs its public
key at startup. Read the `public_key` value from its service journal:

```bash
sudo journalctl -u srv -b --no-pager | grep 'ssh host key'
```

Copy the `ssh-ed25519 ...` value without the surrounding log-field quotes.
Only the **public key**, never `/var/lib/srv/state/host_key`, goes into the frontend
configuration. Changing a backend key requires updating its pin.

Put the frontend's node-join credentials in `/etc/srv-front.env` (root-readable,
mode 0600). `TS_AUTHKEY`, `TS_CLIENT_ID`, `TS_CLIENT_SECRET`, `TS_CONTROL_URL`, and
`SRV_ADVERTISE_TAGS` are supported. Use a dedicated frontend node identity; it
does not need credentials for creating guest nodes. Restrict tailnet access so
the frontend can reach the configured backend SSH ports and intended users can
reach the frontend. For cold migration, each source backend must also be able
to resolve and reach the destination's configured SSH address and port.

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now srv-front
sudo journalctl -u srv-front
```

The frontend logs its stable Tailscale node ID at startup. Configure that exact
ID on **each backend** in `/etc/srv/srv.env`:

```bash
SRV_TRUSTED_FRONTENDS=nREPLACE_WITH_FRONTEND_STABLE_NODE_ID
```

Restart each backend after updating its configuration. This trust is powerful:
the frontend can assert user identities, including administrators. Protect its
state directory and credentials accordingly. Re-enrolling it as a new node
requires updating the backend trust entries.

The frontend resolves the original user with Tailscale `WhoIs`; tagged client
nodes cannot impersonate human users. Backends accept forwarding only from the
configured stable node IDs, then apply their usual `SRV_ALLOWED_USERS`,
`SRV_ADMIN_USERS`, and per-instance ownership checks. Audit records retain the
user identity, actual frontend peer address, and forwarding node ID. No SSH
username grants delegation rights. A trusted frontend itself may be tagged.

## Commands and placement

```bash
ssh srv node list
ssh srv -- --json node list
ssh srv list
ssh srv status
ssh srv -- --json list
ssh srv new demo --ram 8G --rootfs-size 20G
ssh srv new other --host b
ssh srv inspect demo
ssh srv stop a/demo
ssh srv logs -f a/demo serial
ssh srv pool list --host a
```

`node list` shows one row per configured server: running/total VMs, allocated
vCPUs versus CPU budget, one-minute load average, RAM reservations versus their
budget, and measured disk usage and available filesystem space. These are allocations and
capacity, not instantaneous CPU/RAM utilization percentages. Unreachable or
unauthorized hosts remain visible with an error rather than disappearing. Use
`node list --host a` to query just one host; `status` gives more detail.

`node list`, `list`, and `status` query hosts concurrently and label their results.
`node list` and `status` require backend admin access. With `--json`, aggregate responses contain
a `hosts` array with `host`, `data`, and optional `error`. Partial failures retain
successful results, print errors, and exit nonzero. Host-local operations such
as pools, integrations, and raw imports require `--host`.

For [offsite backups](../tasks/offsite-backups.md), `backup create NAME --store STORE`
runs on the VM's host. Use `--host` for `backup status` and `backup watch` on the
host that started the job. Select a backend with `--host` for `backup verify`,
`backup restore-test`, `backup vacuum` and `backup restore` (the destination).
For `backup list NAME --store STORE`, specify `--host` or use `HOST/NAME` so the
frontend can find the store even after the VM has been deleted.

Short VM names resolve only when all hosts answer and exactly one active source
matches. Use `host/name` or `--host` when ambiguous or when another host is down.
Completed migration sources remain visible but are excluded from short-name
resolution. Keep guest names unique within the tailnet; the frontend does not
reserve names globally or rewrite guest DNS names. Interactive `top`/PTY sessions
must go directly to a backend.

Automatic `new` placement asks each backend whether the requested image, shape,
pool, and integrations fit. It ranks eligible hosts by remaining RAM budget,
then remaining disk space, then host name. RAM includes VM overhead; disk checks
measured available filesystem space against a 1 GiB runtime floor, not virtual
rootfs reservations.
CPU remains advisory, consistent with srv's existing overcommit policy.

Preflight does not reserve capacity. The selected host still performs normal
admission. A failed create is **not retried on another host**: after a network
failure the original create may already have succeeded. Inspect that host before
retrying. `--host` bypasses automatic selection, not backend permissions or
admission checks.

## Migrate without srv-front

`srv` on the source can coordinate cold migration, pre-copy, scheduled sync
and cutover. Neither host needs a frontend or a `SRV_TRUSTED_FRONTENDS` entry.
First [enable native transfer](#enable-native-transfer) on both hosts. Allow
the source's tsnet node to reach the destination's SSH port.

For a migration from `srv-a` to `srv-b`, use the values logged by each `srv`
at startup. Verify the node ID and public key on the respective hosts.

1. On `srv-b`, set `SRV_MIGRATION_SOURCES` to the stable Tailscale node ID
   logged as `migration source identity` by `srv-a`. Separate multiple IDs
   with commas. Do not add the node as a provider or trusted frontend.
2. On `srv-a`, set `SRV_MIGRATION_HOSTS_FILE=/etc/srv/migration-hosts.json`.
   Create this administrator-controlled file with the destination's public
   SSH host key. Do not list the source itself.

   ```json
   [
     {"name":"b", "address":"srv-b:22", "host_key":"ssh-ed25519 REPLACE_WITH_PUBLIC_KEY"}
   ]
   ```

3. Restart `srv` on both hosts. Configure the reverse direction separately
   if needed. Run the commands on the source:

   ```bash
   ssh srv-a migrate demo --to b --prepare --sync-interval 5m --max-downtime 30s
   ssh srv-a migrate status demo
   ssh srv-a migrate commit demo
   ```

**Trust only hosts you administer.** A listed source can assert user identities
for incoming migrations and send native Btrfs streams. The destination checks
its own user policy and ownership. It rejects unrelated forwarded commands,
including exports and deletes. For a running VM, the destination grants the
source node and original login one start attempt within five minutes of
import. If that attempt fails or expires, verify source completion and the
destination receipt before starting the VM directly on the destination.

If you also use `srv-front`, set `"source_migrations": true` on its `srv-a`
host entry to forward `migrate` to that backend. The source resolves `--to`
using its own file and rejects a different destination key for the same
alias. Without this setting the frontend keeps its existing
coordination path, which does not run timers. In the examples below, replace
`ssh srv migrate a/demo` with `ssh srv-a migrate demo` for direct access.

## Cold migration

```bash
ssh srv migrate a/demo --to b
```

Before stopping or fencing the source, the coordinator checks destination placement,
both runners and the direct SSH route from source to destination. The source
uses the destination address and host key pinned by the coordinator.
If the route check fails, correct DNS, tailnet access or the host key and retry.

For an LVM root, use `ssh srv migrate a/demo --to b --cold --storage fast` with a destination pool alias, or `--storage btrfs` for an image. Without a live migration option, an explicit storage target selects a full portable transfer after shutdown, including when moving a Btrfs root to LVM.

For Btrfs migration without `--storage`, the source runner takes a readonly disk snapshot after preparation. The source
sends the Btrfs streams and VM metadata directly to the destination. The coordinator
passes a one-use ticket for each connection, not the disk contents. No additional
host-to-host SSH key is needed.

An offloaded source disk is automatically hydrated on the source host during
preparation, before taking the transfer snapshot. Allow local space for the full
disk and time for the download; this is not a direct cold-store-to-destination
transfer. The migration fence prevents retention from offloading it again.
If hydration fails, the source stays fenced in `preparing`; resolve the storage
error and retry preparation with the same token, target and memory-policy flags.

If the disk has a known readonly image base, the destination receives that base
once, then receives each VM using `btrfs send -p BASE SNAPSHOT`. A matching stored
base is reused by its UUID and exact manifest, not by an image name or a content
hash alone. Independently created, byte-identical bases with different UUIDs are
not interchangeable Btrfs parents. Unknown lineage falls back to a full Btrfs
send, not a tarred rootfs. Concurrent first arrivals are safe, although they can
send redundant base traffic; duplicate publication consumes the stream and
retains the existing immutable base.

The destination verifies the received UUID, rootfs size and SHA256 before
publication, creates a writable snapshot for the VM, and imports its metadata
and logs using the existing archive framing (without rootfs bytes). This stream
also carries attached and detached [volumes](../tasks/volumes.md) and their local
backup copies in full. RAW and LVM devices arrive as images, not device bindings.

A root-owned receipt binds this writable incarnation to its retained original base so onward
and return migrations can remain incremental. The existing SQLite import receipt
still fences incomplete imports. Only after the destination commits does the
coordinator complete the source and start the destination if the source was
previously running. Snapshot cleanup follows the start attempt so it cannot
delay boot or use up the start grant. An already stopped VM stays
stopped. `migrate` reports text and progress, and rejects `--json` before doing
any work. Downtime includes hashing, transfer and startup.

### Copy disks while the VM runs

```bash
ssh srv migrate a/demo --to b --pre-copy
ssh srv-a migrate database --to b --pre-copy --storage fast
```

Upgrade both backends, both runners and any coordinating frontend together.
The preflight requires peer-bound disk receipts before shutdown.
Use pre-copy on a ready VM.
Ordinary `migrate` and explicit `--cold` use cold migration.
With `--pre-copy` alone, shutdown follows the first successful pass.

For an LVM root, choose the destination pool or `--storage btrfs` explicitly as an admin on both hosts. `--storage` selects the root only. Additional volumes arrive as images, including attached and detached volumes and their local backup slots. Use `--cold` for RAW devices. The runner cannot snapshot them safely while the VM runs.

For a Btrfs root without volumes migrating to Btrfs, the source sends the usual read-only rootfs snapshot. For a mixed VM, the runner stages all disks in a single private Btrfs image on each host. Budget space for the confirmed image and its successor. Unchanged blocks share space between generations. The first transfer does not reuse a cached base image. Thin pools can use `thin_delta` with temporary migration snapshots independent of the backup setting. Thick snapshots and file images need a full comparison. The guest continues to use its original devices.

For `--max-downtime` with an LVM destination, configure disk read and write limits on the target. The estimate includes reading the staged root, writing the LV and reading it back. Missing rates or a change in limits stop the operation before shutdown. Without a budget you can migrate to an uncapped pool. Finish or abort outstanding jobs and verify cleanup before downgrading either runner. Older runners cannot preserve the migration snapshots in the block registry.

The destination verifies each generation but cannot boot it. A first-pass transfer failure
does not request shutdown. The source checks the VM ID and start request
again before fencing. It then stops the guest and sends a final Btrfs delta
against that snapshot. Only the stopped generation can be imported.

For Thin deltas the runner compares two inactive snapshots, then activates the new one to read changed ranges. For Thick it takes a COW snapshot during each live round. After shutdown it opens the original LV exclusively for a full comparison. If another process holds an exclusive claim, the migration stops.

The source checks for a 1 GiB floor in addition to staging space before each live snapshot. Before stopping a mixed VM it checks the final image size, thin pool pressure and thick snapshot space again. This check
does not reserve space for guest writes or Btrfs metadata. Even a one-shot
transfer records its job in SQLite and blocks conflicting lifecycle changes.
If a live pass fails, use `migrate status`, then `sync` and `commit` or
`abort` with the original coordinator and login. With a legacy Btrfs-only peer, volumes and backup copies still move in full after shutdown. Both passes hash the complete snapshot, so a small delta does
not guarantee less downtime. Progress timings measure command phases, not
application readiness. A failed cutover requires the same recovery checks
as cold migration. A coordinator crash can leave private pre-copy snapshots;
keep the pre-copy token for inspection. Never boot an intermediate snapshot.

### Stage a migration across SSH sessions

Use `--prepare` instead of `--pre-copy` to choose when to stop the VM:

```bash
ssh srv migrate a/demo --to b --prepare
ssh srv migrate status a/demo
ssh srv migrate sync a/demo
ssh srv migrate commit a/demo
```

Specify the destination root storage and any target RAM policy on `--prepare`. The source saves them in SQLite
with the destination host key, VM and start IDs, and generation tokens.
The target checks import permissions against the VM's original owner. Admin
rights on the source do not grant admin rights on the target. Before copying
and again before shutdown, the target checks space for the rootfs, volume
images, volume backup slots and 256 MiB per existing log, just as import does.
The downtime estimate uses actual log lengths up to that limit. The check
does not reserve space.
`--prepare` sends the first generation and leaves the guest running.
Run `sync` as often as needed. Each round sends changes since the last
confirmed snapshot. Both hosts retain that snapshot until the source records
the new confirmation. Jobs do not expire automatically.

`status` shows the confirmed generation and time. If `pending` contains a
token after a disconnect, run `sync` to finish that round. A retry can resend
the snapshot from the beginning. `retired` means cleanup of the previous
generation is due. The next sync retries cleanup before taking a snapshot.

`commit` ends periodic sync and requires a confirmed generation without a
pending transfer. It sends a fresh live delta and checks the original VM
start and any saved budget before stopping the guest for the final delta.
After shutdown begins, use [migration recovery](#interrupted-migrations) on failure.

### Migrate a sparsely allocated disk set

New packed jobs on compatible hosts show `sparse-live=true`. Live rounds
check the writes they make. A 100 GiB Thin volume can fit in a smaller
staging area, but scattered writes, metadata and Btrfs zero writes all cost
space. `full-cutover` reports a point-in-time space check on each host.
It does not reserve space. A plain `commit` still requires room for a full
final pack. A standalone Btrfs root keeps its native snapshot path.

If a local reboot is acceptable, choose `ssh srv-a migrate commit demo --sparse`
or `ssh srv migrate commit a/demo --sparse` through the original coordinator.
This uses the last live delta to estimate the final write budget. The VM
runs until shutdown. No RAM snapshot or Firecracker pause is involved.
If shutdown writes exceed the budget, the source can boot again from its
original disks, including those writes. The target cannot import the private
pack before the source releases it.

After a disconnect, run `ssh srv-a migration status demo` on the source:

- For `stopping`, `sealed` or `returning`, use `ssh srv-a migration return demo TOKEN` as a source admin. If the stop or boot is uncertain, leave the fence in place. If the return boot failed, `migration return demo TOKEN --repair` requires the runner to confirm the attempt is absent and the VM idle. Repair leaves the source stopped for a manual start.
- For `released`, **do not start the source**. Check the destination receipt and follow [migration recovery](#interrupted-migrations), even if the release command timed out.
- For `aborted`, check the source with `inspect` and retry any cleanup listed by `migrate status`. Start a fresh job for the next attempt.

Keep both services and runners on compatible versions until cleanup finishes.

### Verify packed disks during pre-copy

Set `block_verify` in `volumes.json` on each runner. The default, `full`,
reads the whole disk set on every round. Use `shadow` first to compare the
incremental result with a full scan. Choose `incremental` on both hosts to
read only affected 4 MiB blocks after the first full check. The receiver
uses its own local Btrfs send stream to find those blocks. It needs Btrfs
checksums, CoW and `btrfs send --proto 2 --no-data`. Upgrade senders and
receivers before migrating: new transfers use protocol 2 with payloads,
while only the local comparison omits data. Use Linux 6.0 or newer and
btrfs-progs with protocol 2 support. Leave the private snapshots
under srv's exclusive control. Unchanged blocks can go unread until the
next full check. Keep `full` if you need every block read before boot.

New jobs use `full` if either host lacks support or requests `full`.
Otherwise `shadow` takes precedence over `incremental`. The job keeps its
original mode. Cold migration and single-root native Btrfs transfers keep
their existing checks. For a thin LV, automatic indexed migration runs a
live delta before shutdown even without a downtime budget.

Each runner schedules a full check independently of periodic sync and
`srv-front`. Set `max_full_verify_age` to a positive duration (default
`168h`), optionally under `pool_options.<pool>` to override it. The shortest
applicable local limit wins. Syncs inherit the last full check time.
Run `ssh srv-a migrate status demo` to see both deadlines, or
`ssh srv-a migrate verify demo` to check the confirmed generation now.
Use the original coordinator and login. An expired check blocks cutover.
After a successful `verify`, srv discards any unfinished round. Run `sync`
to take a new snapshot from the confirmed parent. If the first snapshot
expired before confirmation, abort the job and start a new one.
If a hash differs, keep the source and investigate before rebuilding the job.

The source reserves an extra minute for publication. The target starts its
own one-minute timer when it finishes receiving the final disk. A retry
cannot extend this window. If it expires, follow migration recovery.

### Schedule syncs or set a downtime budget

Choose one of these commands for a ready VM:

```bash
# Sync every five minutes. Only an explicit commit can stop the guest.
ssh srv-a migrate demo --to b --prepare --sync-interval 5m --max-downtime 30s
# Start now and cut over automatically if the estimate fits.
ssh srv-a migrate demo --to b --max-downtime 30s
```

`--sync-interval` requires `--prepare` and accepts 1s to 720h. The source
stores the timer in `state/precopy.db` under its data directory. It runs
one background transfer at a time and counts the interval from the end of
each round. Closing SSH or restarting `srv` preserves the schedule.
`migrate status demo` shows the next attempt. Retries start at 30s and
double until the fifth failure pauses the timer. Fix the cause and run
`ssh srv-a migrate sync demo` with the original login to resume. This also
restores a missing timer if the source crashed during registration. If a
scheduled sync finds a stopped guest or a different boot, it pauses on that
attempt. Abort the job and run `--prepare` again once the VM is ready.

If the original login or coordinator is permanently lost, a source admin
can run `ssh srv-a migration cancel-precopy demo JOB_ID` directly on the
source. Get the exact job token with `ssh srv-a migrate status demo`, even
if the source has no outbound migration hosts file. Cancellation releases the
live fence and disables scheduled sync. It preserves the cleanup journal
and remote snapshots for the original peer. It cannot override a cutover.

`--max-downtime` allows up to five live deltas per cutover attempt. The
source uses the last stream size and measured transfer and verification
times. It counts the gap from the previous confirmation to the next request
plus the previous transfer through receiver verification. If the timing is
missing or inconsistent, only the gap counts. A delayed first capture cannot
make a busy guest appear quiet. Retries cannot refresh the throughput
estimate. For at least 1 MiB of remaining files it requires a
confirmed stream of at least 1 MiB within the past minute. Small writes can
fit in SSH buffers, so the estimate prices extra bytes using the full time
to acknowledgement. It counts snapshot setup separately when the timings allow it. It includes comparison time, logs and any remaining offline copies, adds 50% to transfer time and reserves
15s for shutdown, import and boot. An LVM destination also needs a local root copy and readback. The target reads the entire disk set again
before publishing it. The estimate charges one additional measured round for
that read. **The budget gates
shutdown; it cannot guarantee when the application will be ready.**

If the estimate is missing, stale or too high, the guest stays online.
There is no cold fallback. Check `migrate status a/demo`, retry `commit`
when load drops, or `abort` and prepare again to change the budget.

Before cutover, `ssh srv migrate abort a/demo` cancels the job without
stopping the guest. If the target is unreachable or its key changed, the
source releases the live migration lock and remembers the cleanup tokens.
You can prepare a new migration immediately. If you lost the abort reply,
`migrate status a/demo` lists pending cleanups alongside the active job.
Retry `migrate abort a/demo --job-id ID` when the original target returns.
Use the same coordinator and login that received the transfer.
The job ID selects only that cleanup, even if the VM name has since been reused.
Cleanup never releases a stopped migration fence. While staging,
`restart` is refused before shutdown. If the guest stops independently,
you can start it again, but must abort the old job and prepare a new one.

### Limit transfer traffic

Set these independently in each host's `/etc/srv/srv.env`. Omit any limit to leave that resource unrestricted. Upgrade both binaries first. Restart `srv-vm-runner` and then `srv` during a maintenance window after changing the settings or the [disk groups](../tasks/volumes.md#share-transfer-limits-between-pools). The service checks its host settings against the runner at startup.

```ini
SRV_TRANSFER_NETWORK_SEND=500MiB/s
SRV_TRANSFER_NETWORK_RECEIVE=300MiB/s
SRV_TRANSFER_DISK_READ=800MiB/s
SRV_TRANSFER_DISK_WRITE=500MiB/s
SRV_TRANSFER_CONCURRENCY=3
```

Use a positive integer followed by `B/s`, `KiB/s`, `MiB/s` or `GiB/s`. With these settings on both hosts, a migration can send at most 300 MiB/s sustained because the receiver has the lower limit. To give one migration a lower ceiling, run:

```bash
ssh srv migrate a/demo --to b --prepare --bandwidth 80MiB/s
ssh srv migrate status a/demo
```

The job keeps its network ceiling through scheduled rounds, manual sync and commit. A cold or one-shot migration also accepts `--bandwidth`. Both hosts must support the option. The cap applies to payload bytes, excluding SSH framing and control messages. Each migration stream starts with 100 ms of job credit, capped at 128 KiB and rounded down to whole bytes with a minimum of one byte. At high rates it can accumulate up to 5 ms of credit (at most 4 MiB) to compensate for timer delays.

The runner shares host and disk group credit across streams. It charges both limits before issuing a quota. The first request covers one read or write. Busy streams can request up to 25 ms of traffic in advance, capped at 4 MiB. Host and group buckets hold the larger of this amount and the initial job credit at their respective rates. For example, a 100 MiB/s host limit allows a 2.5 MiB burst. With only a concurrency limit, a stream can request up to 4 MiB.

Streams can spend a quota for at most 100 ms after issue, even if a higher-priority job arrives. Unused bytes expire without a refund. Short streams can therefore achieve less than the configured rate. If the runner disconnects, the next refill fails. Directions without a rate or concurrency limit skip the scheduler.

`SRV_TRANSFER_CONCURRENCY` counts jobs receiving byte grants, so more SSH connections can stay open. The runner reclaims idle slots after 100 ms. A cutover can take a lower-priority slot immediately. Next come restores, manual transfers, scheduled syncs and automatic backups. Waiting requests gain one priority level per second and can reclaim a busy slot after five seconds. Priority never overrides a rate cap or an exclusive storage lock. Allow for slower transfers when setting the downtime budget and cold-storage timeout.

Before stopping the source, the coordinator reserves the destination through the target start attempt. Another cutover, an import, a restore, a local block backup or a cold hydration can prevent the reservation. Retry when the operation finishes. The destination admits only the matching migration through the reservation. If a control connection drops before the coordinator verifies the import receipt, the transfer stops. After verification the coordinator still attempts completion and start.

The destination runner cancels competing live Btrfs receives so they can release their storage locks. The source VM of each interrupted pre-copy keeps running. Run `migrate sync` through the original coordinator to retry the pending generation. The retry sends that generation from the beginning.

### Enable native transfer

Upgrade `srv` and `srv-vm-runner` on both hosts, and `srv-front` if used, before
migrating any VM. Direct transfers do not fall back to the old frontend relay.

Set `SRV_MIGRATION_STORE` in each backend's `/etc/srv/srv.env`, then restart its
runner. The directory must already exist on the **same Btrfs filesystem as that
host's instances**. The directory and every ancestor must be root-owned,
nonsymlink directories, not writable by group or others. Use a separate private
directory, not the service-writable data tree or a remote coldstore namespace.
The runner also accepts `-migration-store`. An empty setting disables native
migration; a capability refusal occurs before source preparation.

Use a consistent Btrfs mount-path view for the data directory and migration store.
With btrfs-progs 6.17.1, accessing an image-base parent through a bind-mount alias
while accessing the source snapshot through the original mount can fail with
`ERROR: not on mount point`, despite matching filesystem UUIDs. For a new host,
use, for example, `SRV_DATA_DIR=/srv-btrfs/srv` and
`SRV_MIGRATION_STORE=/srv-btrfs/private/srv-migration`. These may be different
subvolumes. The capability check verifies filesystem identity, not compatibility
of mount aliases with incremental send. Do not relocate existing instances by
changing `SRV_DATA_DIR`: their stored paths are absolute.

This is an explicit trust grant: a configured trusted frontend can authorize native
streams to a privileged receiver. Btrfs receive is **not** safe for malicious
streams. Trust the frontend and every participating source host; isolate them
from untrusted users and machines. Public `import` still accepts portable
file archives only, and users cannot invoke the internal `migration-disk`
command through the frontend or directly on a backend.

Bases remain in the private store for reuse; there is no automatic expiry or
cache sweeper. The temporary received VM object is removed after its writable
clone and SQLite import receipt are durable. Failed/interrupted transfers and
failed cleanup can leave objects or source snapshots for explicit administrator
recovery. Do not share this store with remote offload operations or delete a base
still needed by migrated guests. This change does not add a space-reservation
ledger. One srv per host serializes its portable imports, native receives and
cold hydrations using the installer-provisioned `SRV_DATA_DIR/.host-locks/payload.lock`.
Admission measures available space after acquiring this lock, requiring the
1 GiB runtime floor plus the announced payload (logical sizes of the rootfs,
volumes, volume backup copies and logs
where applicable). Create, grow, start, backup and template operations check only
the floor; virtual disk sizes are not lifetime space reservations.

Local Btrfs subprocesses inherit held locks so a surviving storage writer keeps
them after its parent dies. SSH transport processes do not retain these file
descriptors; remote coldstore operations use their own namespace lock and
tombstones. Independent forced-command coldstore uploads and other external
writers are outside host-payload serialization. Neither the estimate nor Btrfs
CoW guarantees fit: metadata, guest writes and unrelated writers can still cause
ENOSPC. Upgrade srv and its runner together; older runners are rejected when
they cannot report journal presence or serialized receive support.

Cold payload stages live under `SRV_DATA_DIR/.cold-staging`, on the data
filesystem; the existing root-only journal remains in the runner receipt tree.
Old stages there block operations rather than being silently ignored. Resolve
them before upgrading; moving `SRV_DATA_DIR` is not a recovery procedure.

For pooled VMs, explicitly select an existing destination pool or convert to fixed
memory. A fixed-memory VM can also be assigned to a destination pool:

```bash
ssh srv migrate a/demo --to b --pool shared
ssh srv migrate a/demo --to b --fixed-memory
```

Pools are host-local memory reservations and shared limits, not shared disks.
Pool IDs are never copied and pools are never created automatically. The target
pool must support this VM's guest-visible RAM; it is charged once at host level,
not again for every member. This does not guarantee spare memory under concurrent
pool usage. The source pool stays allocated until an operator removes it.
Without an explicit policy, pooled migration is rejected before stopping the VM.
Raw imports of pooled exports likewise require `import --pool NAME` or
`import --fixed-memory`. Upgrade both backends: pooled exports use a format that
older importers reject instead of silently changing the memory policy.

VMs with enabled integrations remain blocked: credentials, gateway routes, and
bindings are host-local and are not part of the artifact. An administrator must
configure the intended integration on the destination, disable every source
binding, migrate, and explicitly enable the destination bindings:

```bash
ssh srv integration disable demo openai --host a
ssh srv migrate a/demo --to b
ssh srv integration enable demo openai --host b
```

Expect integration-dependent workloads to be unavailable during this sequence.
The destination must have a compatible kernel/initrd under the same image name;
its rootfs template is not used for migration. Matching names do not prove kernel
compatibility; operators must deploy compatible image versions. Per-VM backups
are not copied.

The source is retained and fenced, not automatically deleted. After verifying
the destination, explicitly delete the completed source:

```bash
ssh srv delete a/demo
```

Deleting a completed source removes its local copy without revoking the shared
guest Tailscale identity. Never start both copies: the rootfs contains the same
durable guest identity.

### Interrupted migrations

There is no automatic rollback or automatic resumption. Keep the reported source,
target, and migration token. Inspect both hosts directly:

```bash
ssh srv-a -- --json migration status demo
ssh srv-b -- --json migration receipt demo
ssh srv-b inspect demo
```

An unknown target outcome must leave the source fenced. A successful import is
recorded durably on the destination. Only after verifying the destination receipt
belongs to the intended transfer may an operator complete the source and start
the destination. A completed source cannot be aborted.

For staged migrations, completion also retires the live job. If the coordinator
lost the reply or failed during cleanup, use `ssh srv-a migrate abort demo
--job-id TOKEN` with the **completed** migration token even if you already
deleted the source. This removes live snapshots and cleans up the final source
snapshot. This command cannot undo the migration or start the source. If the
target failed to boot, fix the target and start it there.

| Source phase | Destination observation | Safe next action |
| --- | --- | --- |
| No migration record | No transfer started | Inspect both hosts before issuing a fresh migration. |
| `preparing` | Stop not yet confirmed | Keep source fenced. Resolve its stop failure, then repeat `migration prepare NAME TARGET TOKEN` directly with the same token and memory-policy flags. Do not export yet. |
| `prepared` | Missing or `importing` receipt | Keep source fenced. Inspect partial destination disks and the native store. Use a deliberate portable export/import recovery with the selected memory policy, or follow the abort procedure below. Do not issue another frontend migration over an uncertain transfer. |
| `prepared` | `imported`, with matching token and source instance ID | Complete the source with `migration complete NAME TOKEN`. Confirm any pending backup series before starting the destination. |
| `completed` | Matching committed import | Never abort or restart the source. Retry `migrate confirm-series NAME` on the original source coordinator if confirmation is pending. Delete the source only after verification. |
| Any active phase | Unreachable host or mismatched receipt | Stop recovery actions until the outcome is established. Neither a timeout nor a same-name VM is proof of this transfer. |

Recovery mutations go directly to the backends; `srv-front` intentionally has no
automatic recovery loop. `migration status` records the selected memory policy.
When manually resuming a transfer, pass that same policy to `import`. After abort,
any fresh migration needs a new token.

To abandon a never-started import with an unconfirmed backup series, stop the
coordinator and verify directly that the source has **not** completed. Match
the token and destination instance UUID against the target receipt. As an admin
on the destination, `migration discard-target NAME TOKEN UUID --confirm-source-not-completed`
destroys that import and its volumes. Verify deletion and follow the remaining
abort checks below. If you cannot establish the source outcome, keep the fence.
If the source was permanently lost, recover an isolated new VM from offsite
instead of granting ownership to an unconfirmed import.

If abandoning an incomplete migration, an administrator must first establish
that **all destination copies of the guest identity are destroyed**, including
saved transfer artifacts that might be booted. For native transfers this includes
the immutable VM object keyed by the migration token in `SRV_MIGRATION_STORE`,
not just the VM directory. The existing local-admin `srv-cold-store --root DIR
--discard TOKEN` command can fence and discard that object; this is destructive
and is not a substitute for checking which transfer it belongs to. A shared base
does not contain that VM's identity and should be retained. Source export
snapshots under `sources/<name-hash>/<token>` can be explicitly removed after the
outcome is resolved. Then the explicit recovery command
on the source removes the fence without starting the VM:

```bash
ssh srv-a migration abort demo TOKEN --confirm-destination-destroyed
```

This releases the active pre-copy fence too. For a staged or one-shot job,
use the original coordinator and login to run `migrate status demo` and
`migrate abort demo --job-id TOKEN` to remove retained snapshots. Qualify
the name as `a/demo` when using the frontend.

This confirmation is an operator assertion, not a distributed proof. Do not use
it merely because the destination is unreachable. Preserve the source until the
outcome is understood; do not manually edit migration database rows.
