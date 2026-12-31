# SSH command reference

All srv commands are invoked through the SSH surface. The service treats SSH as command transport only — there is no shell session.

## Syntax

```bash
ssh srv <command> [args]
```

For machine-readable output, use `--json` with supported non-streaming commands such as `list`, `inspect`, `status`, `integration ...`, and `pool ...`. With OpenSSH, terminate local option parsing first:

```bash
ssh srv -- --json list
ssh srv -- --json inspect demo
ssh srv -- --json status
```

## Discover commands and permissions

```bash
ssh srv help
ssh srv help volume create
ssh srv -- --json help | jq -r '.commands[] | select(.allowed) | .synopsis'
ssh srv -- --json help backup create
```

Text and JSON use the same catalog. Each entry reports its syntax, purpose,
`admin_only`, `allowed` for the caller and `supports_json`. These are command
permissions. Individual resources, options, host configuration and VM state
can impose further restrictions. Asking for help never runs the command.

On `srv-front`, `help` explains routing. `--json help` includes frontend rules
and each backend's catalog in `hosts[].data` or an error in `hosts[].error`.
Use `help volume --host HOST` or `--json help --host HOST` for one backend.

## Instance commands

| Command | Description |
|---------|-------------|
| `new <name>` | Create a new VM |
| `new <name> --image <name>` | Select a configured guest image, e.g. `debian-13` (default: `arch`) |
| `new <name> --image <name> --template <id>` | Clone an owner-scoped prepared project template; requires explicit `--host` through srv-front |
| `new <name> --integration <name>` | Create and enable one or more existing integrations (admin only) |
| `new <name> --guest-network host` | Create a VM that does not join the tailnet and is reached by SSH from the host; see [Guests without Tailscale](../networking/overview.md#guests-without-tailscale) |
| `new <name> --guest-network external-only` | Create a VM that does not join the tailnet and may only reach the internet through `SRV_EXTERNAL_UPLINKS`; see [External-only guests](../networking/overview.md#external-only-guests) |
| `new <name> --cpus <n>` | Create with custom vCPU count |
| `new <name> --ram <size>` | Create with custom memory (`2G`, `512M`, or MiB integer) |
| `new <name> --pool <name> --ram <size>` | Create a pooled-memory VM in an existing memory pool |
| `new <name> --rootfs-size <size>` | Create with custom rootfs size |
| `new <name> --storage <pool>` | Admin: create with a managed ext4 root LV. `create` is an alias for `new`. |
| `disk move <name> --storage <pool>` | Admin: move a stopped VM's system disk to a pool or back to `btrfs`. |
| `list` | Show visible VMs (all for admins, own for regular users) |
| `orb list` | Show visible Orbs only |
| `list --all` | Show both workload kinds, still subject to ownership rules |
| `orb new <name> --image <name>` | Create an Orb with a prepared Orb image; uses host vsock instead of guest Tailscale enrollment |
| `inspect <name>` | Show VM details and event history |
| `logs <name>` | View serial log (default) |
| `logs <name> serial` | View serial log |
| `logs <name> firecracker` | View Firecracker VMM log |
| `logs -f <name> [serial\|firecracker]` | Follow log output |
| `top [--interval <duration>]` | Watch live per-VM CPU, memory, disk, and network usage; run with `ssh -t` and press `q` to exit |

## Lifecycle commands

Lifecycle commands work for both VMs and Orbs. Names share one namespace per
backend; the image name does not determine the workload kind. Existing instances
remain VMs. See [Amp orbs](../examples/amp-orbs.md) for bootstrap and optional
project networking. `orb bootstrap <name>` is a streaming provider command:
credentials are JSON on stdin, never command arguments; it does not accept `--json`.

| Command | Description |
|---------|-------------|
| `start <name> [--discard-state]` | Resume saved RAM automatically; optionally discard it and cold boot. Also rechecks readiness in `awaiting-tailnet` / `awaiting-guest`. Guests without Tailscale never resume saved RAM and refuse `stop --save-state` |
| `stop <name> [--save-state \| --cache-state]` | Graceful shutdown by default. `--save-state` must save RAM and device state for one resume, or fail. `--cache-state` saves them only if the host RAM cache has room; srv may discard that image later and boot from disk |
| `restart <name>` | Stop and start a VM |
| `fsck <name>` | Force-check and repair the rootfs of a stopped VM |
| `delete <name>` | Delete an instance's runtime, network, and local/cold disk allocation |
| `delete <name> --expect REQUEST_ID UUID CREATED_AT BACKEND_ID IMAGE` | Delete the exact expected incarnation; return its durable JSON cleanup receipt |
| `cleanup-receipt REQUEST_ID` | Read the stored cleanup receipt without executing deletion |
| `cleanup-receipt --instance UUID` | Read the deleted incarnation's receipt as its original owner or an administrator, without knowing the deletion request ID |

Deletion uses the same durable workflow for VMs and Orbs. It drains gateways,
stops the runtime, removes any remote cold disk without hydration, and only marks
the instance deleted after cleanup succeeds. Once cleanup has begun, a failure
leaves it `deleting`; background reconciliation or another `delete` resumes the
same request. A preflight rejection need not change the instance's state. All backups
(including legacy Orb backups) and project templates are
retained. A fresh `delete NAME` selects the current incarnation: automation replaying
an old request after name reuse must use `delete NAME --expect …` instead. Bound
deletion and receipt queries require an explicit `--host` through srv-front.
If an interrupted import leaves an `importing` receipt, the destination owner or
an admin can delete the partial destination even if a volume is incomplete.
Check `migration receipt NAME` on the destination first. Deleting it does not
remove a separate [migration stage](../getting-started/multi-host.md).

The former `delete-proof` command is no longer accepted; there is no alias.
The updated runner and network helper are required; drain old helper work during
the coordinated upgrade described in [Orb deletion](../examples/amp-orbs.md#authoritative-native-orb-deletion).

### Manual deletion

Here `srv-a` is a direct backend SSH endpoint. These commands actually delete the
active environment; substitute the intended instance name. No preceding `stop`
or `disk hydrate` is required. Cold storage holds the offloaded active disk, not
an independent backup, so deletion removes it too.

```bash
# Normal VM
ssh srv-a delete demo

# Orb: the same command, not "orb delete"
ssh srv-a delete dev-orb
```

Successful text output for `demo`:

```text
deleted: demo
state: deleted
```

Repeat `delete demo` to resume an incomplete deletion. It reports an error if the
instance is already deleted. If the name has been reused, however, it selects the
new instance. Use bound deletion for delayed jobs and automated retries.

For an Amp-managed Orb, manual SSH deletion discards compute, not the Amp thread.
The next Amp `spawn` retrieves the exact instance's cleanup receipt and creates
fresh compute with a new name and UUID. No provider-side `retire` command is
needed or accepted. Pause without deletion still retains the workspace. See
[discard compute and continue the same thread](../examples/amp-orbs.md#discard-compute-and-continue-the-same-thread).

### Bound deletion and retries

`delete NAME --expect REQUEST_ID UUID CREATED_AT BACKEND_ID IMAGE` deletes only
the expected incarnation and returns a JSON cleanup receipt without needing
`--json`.

| Argument | Source and meaning |
|----------|--------------------|
| `NAME` | `.instance.name` from JSON `inspect` |
| `REQUEST_ID` | A new UUID for this deletion request; keep it unchanged on retry |
| `UUID` | `.instance.id`, the instance UUID, not the request UUID |
| `CREATED_AT` | `.instance.created_at`, preserving the returned timestamp |
| `BACKEND_ID` | `.instance.backend_id`, the backend SSH host-key fingerprint, not a frontend host name |
| `IMAGE` | `.instance.image` |

Prepare the request once, using local `jq` and `uuidgen`. Keep these files until
the operation is resolved. Do not overwrite them or repeat this preparation when
retrying: a fresh inspection could select a replacement instance.

```bash
ssh srv-a -- --json inspect demo > demo-before-delete.json &&
  uuidgen > demo-delete-request.txt
```

Execute the following Bash script to submit or retry the saved request. It stops
if the saved inputs cannot be read:

```bash
set -e
request=$(cat demo-delete-request.txt)
name=$(jq -er '.instance.name' demo-before-delete.json)
id=$(jq -er '.instance.id' demo-before-delete.json)
created=$(jq -er '.instance.created_at' demo-before-delete.json)
backend=$(jq -er '.instance.backend_id' demo-before-delete.json)
image=$(jq -er '.instance.image' demo-before-delete.json)

ssh srv-a delete "$name" --expect \
  "$request" "$id" "$created" "$backend" "$image"
```

Use the same authenticated user and exactly the same arguments on every retry.
A mismatched identity is rejected. An incomplete request resumes; a completed
request returns its stored receipt without deleting a later same-name instance.
This replay contract applies to deletion, not to all start/stop operations.

### Query completion after a lost reply

```bash
ssh srv-a cleanup-receipt "$(cat demo-delete-request.txt)"
```

This only reads the receipt; it does not execute deletion. A receipt establishes
completion. An error means no receipt could be retrieved, not that deletion had
no effects. If needed, resubmit the original bound request above.

For manual deletion, or when another administrator performed deletion, query by
the **original instance UUID saved before deletion** instead:

```bash
ssh srv-a cleanup-receipt --instance "$(jq -er '.instance.id' demo-before-delete.json)"
```

This lookup is available to the deleted instance's original owner and current
administrators, even after name reuse. It does not grant the new same-name
instance's owner access to the old receipt. Request-ID lookup still requires the
user who owns that deletion request. Neither lookup starts or retries deletion.

The backend's bound-deletion and receipt handlers return exit code 75 for handled
errors, including an uncommitted receipt or mismatched request. Do not interpret
that code as proof that nothing changed. Transport and frontend errors may use
other exit codes.

### Deletion through srv-front

Here `srv` is the frontend and `a` is its configured backend name. For preparation
through the frontend, replace the direct `inspect` command above with:

```bash
ssh srv -- --json inspect demo --host a > demo-before-delete.json &&
  uuidgen > demo-delete-request.txt
```

For manual deletion, submission using the saved variables above, or receipt lookup:

```bash
ssh srv delete demo --host a

ssh srv delete "$name" --host a --expect \
  "$request" "$id" "$created" "$backend" "$image"

ssh srv cleanup-receipt "$(cat demo-delete-request.txt)" --host a
ssh srv cleanup-receipt --instance "$id" --host a
```

These are alternative operations, not a sequence to run together. Bound deletion
and receipt lookup require explicit `--host`; `a` does not replace `BACKEND_ID`.
When using the bound frontend example, load the saved variables but replace the
direct `ssh srv-a delete` line with the frontend submission line.

## Cold disk commands

| Command | Description |
|---------|-------------|
| `disk status <name>` | Inspect local/remote disk residency without contacting remote storage |
| `disk offload <name>` | Upload and evict a stopped instance's disk after verified remote publication |
| `disk hydrate <name>` | Restore/recover a stopped disk without booting |
| `disk purge <name>` | Delete a retained remote generation; requires a valid local disk |

Supports `--json` and backend-qualified names through srv-front. Mutations on
native Orbs require admin access. `start`, migration preparation, export,
backup/restore, template creation, resize and fsck hydrate automatically when
needed. Offline commands still require a stopped instance; migration can stop
the source itself. See
[configuration, outage behavior and recovery](operations.md#optional-cold-disks-over-ssh).

## Resize command

| Command | Description |
|---------|-------------|
| `resize <name> --cpus <n>` | Resize vCPUs on a stopped VM |
| `resize <name> --ram <size>` | Resize memory on a stopped VM |
| `resize <name> --pool <pool>` | Assign a stopped VM or Orb to an existing memory pool, or switch pools |
| `resize <name> --fixed-memory` | Remove a stopped VM or Orb from its memory pool |
| `resize <name> --rootfs-size <size>` | Resize rootfs (stopped VM, grow-only) |

All flags can be combined except `--pool` and `--fixed-memory`, which are mutually exclusive. Omitted flags keep the current value.

For pooled VMs, `resize --ram` keeps the VM in the same pool unless `--pool` or `--fixed-memory` is also supplied. The VM or Orb must be stopped, and the final guest-visible RAM must fit within the target pool's reservation when using a pool. Both `resize --pool` and `resize --fixed-memory` without `--ram` preserve the current RAM size. Fixed-memory host capacity is checked on the next start; leaving a pool does not delete it or release its reservation.

## VM system disks

VMs default to Btrfs. Orbs always share their Btrfs base. For a VM, use a pool
alias from the runner's `/etc/srv/volumes.json`. `--pool` still selects RAM.
The guest sees the same ext4 filesystem on `/dev/vda` after a move. Data volumes
do not move. `inspect` shows the active pool as `rootfs-storage`.

Stop the VM before moving, growing or checking the filesystem. LV growth and
`fsck` require admin access. Sizes must match whole VG extents. Thin pools need
zeroing enabled and space for the copy, including metadata. Keep room on Btrfs
for staging when creating a VM or moving back.

After an interruption repeat `disk move` with the same target, or `resize` with
the same size. Before the switch, selecting the source pool cancels the move.
After the switch, retrying only releases the old disk. If creation stopped during
conversion, finish the move and start the existing VM.
If ext4 repair fails during growth, leave the VM stopped. Have the host admin
repair the verified LV offline, then retry the same resize. Never shrink the LV
or clear the pending operation by hand.

Local VM restore keeps the current root pool. For managed roots, specify `--storage`
on import, offsite restore and cold migration. Choose a destination alias or
`btrfs`. Pre-copy still requires an image root. Cold hydration needs the
original pool mapping. See [backup space and restore targets](../tasks/volumes.md#restore-to-a-specific-disk).

## VM data volumes

Stop the VM before changing a [volume](../tasks/volumes.md). Owners can manage
image files. Only admins can change block volumes, including detached ones.

| Command | Description |
|---------|-------------|
| `volume list NAME` | List disks, attachment state and backup slots, even while running. |
| `volume create NAME ID [--size] SIZE [--storage POOL] [--fs ext4\|xfs] [--backup POLICY]` | Format and attach an image (default ext4) or an LV in an admin-selected storage pool. |
| `volume attach NAME ID [--device ALIAS [--backup offline\|exclude]]` | Reattach a disk, or bind a new ID to a configured raw device without formatting it. |
| `volume policy NAME ID --backup snapshot\|offline\|exclude\|default` | Admin: set the volume's backup policy. RAW does not support snapshots. |
| `volume move NAME ID --storage POOL [--confirm-raw-overwrite]` | Admin: place an image on a managed LV or explicitly overwrite `raw:ALIAS`. |
| `volume grow NAME ID --size SIZE` | Increase an LV's total size. Requires an empty backup slot. Grow the filesystem inside the guest. |
| `volume detach NAME ID` | Keep the disk and its binding but omit it from the next boot. |
| `volume backup NAME ID` | Replace the disk's one local backup. LVM supports online capture unless set to `offline`. |
| `volume restore NAME ID` | Restore as an image, releasing any block binding. |
| `volume delete NAME ID --confirm` | Remove a detached image or LV and its backup. For a raw device, delete the backup and release the device without erasing it. |

## Backup commands

| Command | Description |
|---------|-------------|
| `backup create <name>` | Back up the VM and included volumes. Stop the VM first for consistency across disks. |
| `backup list <name>` | List backups for a VM |
| `backup create NAME --store STORE [--freeze] [--wait]` | Admin: [back up one VM over SSH, to S3 or to a directory](../tasks/offsite-backups.md). |
| `backup list NAME --store STORE` | Admin: list generations, logical sizes, uploaded bytes and instance UUIDs. |
| `backup restore ID NEWNAME --store STORE [--storage POOL] [--volume-storage ID=POOL]... [--confirm-raw-overwrite] [--wait]` | Admin: restore to a new stopped VM. |
| `backup verify ID --store STORE [--wait]` | Admin: check each disk and dump against the manifest. |
| `backup restore-test ID --store STORE [--wait]` | Admin: reconstruct and reread each disk and dump in temporary storage. |
| `backup vacuum --store STORE --keep-days N [--dry-run] [--wait]` | Admin: expire old backups and prune unreferenced objects. Minimum 7 days, always keep the newest per VM UUID. |
| `backup purge --store STORE --instance-id UUID (--dry-run \| --confirm) [--wait]` | Admin: [preview or delete all offsite generations](../tasks/offsite-backups.md#delete-all-offsite-backups-for-one-vm) for one instance UUID, including the last. Leaves local backups untouched. Requires `--host HOST` through the frontend. |
| `backup status JOB`, `backup watch JOB` | Admin: inspect or wait for a recent job on this host. |
| `backup delete <name> <backup-id>` | Permanently delete a backup |
| `restore <name> <backup-id> [--storage POOL] [--volume-storage ID=POOL]... [--confirm-raw-overwrite]` | Restore a stopped VM. Block volumes and storage selection require admin access. |

Backup and restore commands support normal VMs only. Orbs reject these
commands, including for admins. Old Orb backups remain untouched even when the Orb
is deleted; clean them up manually if desired. Project templates remain supported.

## Project templates

| Command | Description |
|---------|-------------|
| `project-template create <name> <id>` | Save an immutable, identity-cleaned copy of your stopped VM |
| `project-template verify <name> <id>` | Verify an existing template belongs to the stopped source; never recreate a missing template |
| `project-template delete <id>` | Delete a template in your owner namespace; does not delete VMs created from it |

These commands support `--json` and require explicit `--host` through srv-front.
Unlike backups, templates create new identities rather than restore an existing
VM. Templates outlive their source VM. See [Amp orbs](../examples/amp-orbs.md#project-snapshots)
for storage, security and retention requirements.

## Transfer commands

| Command | Description |
|---------|-------------|
| `export <name>` | Stream a stopped VM as a tar artifact to stdout |
| `import` | Read a tar artifact from stdin and recreate the VM |
| `import --storage <pool>` | Admin: choose a root LV pool or `btrfs`. Required for a managed-root export. |
| `import --pool <name>` | Import into an existing destination memory pool |
| `import --fixed-memory` | Explicitly import with fixed memory, including pooled exports |

Usage: `ssh srv-a export demo | ssh srv-b import`

Pooled exports require an explicit destination memory policy. For coordinated
cold migration, host-qualified names, and `node list` across servers, see the
[multi-host frontend](../getting-started/multi-host.md).

## DRBD inventory and planning

Connect directly to a [configured data host](configuration.md#optional-drbd-inventory).
These commands work without `srv-front`. Takeover and rejoin require direct
admin access. Use the [three-node HA runbook (German)](../tasks/drbd-ha.md)
for prerequisites, stop conditions and the witness outage drill.

```sh
ssh a help ha
ssh a ha status
ssh a -- --json ha plan pg --to b
ssh a ha status pg
```

Admins can read the three nodes' inventory and plan placement. A successful
command returns a report even when `blockers` is nonempty. Check that array
before using the estimate. Missing observations block planning. `warnings`
describe existing DRBD resources, which may belong to other applications.
Quorum alone does not prove that a replica has current data.

Each data host reports `estimated_bytes`. srv adds 16 MiB plus 1/1024 of
each disk's logical size for metadata, then rounds each disk up to that
host's allocation unit. A stopped VM needs a runner check for stale runtime
state and missing or replaced LVs. Planning reports
a required stop without stopping the VM. It neither reserves capacity nor
creates a resource. Downtime is unknown. Owners can run `ha status NAME` for
their own VM without querying peers. A matching DRBD resource name alone
never establishes a binding. Admins can inspect a local journal entry with
`ha operation ID`.

For bound VMs, `ha status NAME` includes `health`: local DRBD role, `issues`,
inventory age since last success (absent before first success), elapsed time
since first observing the current step and time without observed progress.
Each volume shows data-peer replication and remaining KiB (`unknown` when
missing). During resync, `without_progress_seconds` is per volume. These
timers restart with the service. The [HA alerts](../tasks/prometheus.md#managed-drbd-pairs)
use the same local observations. A clear report never grants a start right.

### Provision and retire a replica set

These admin commands run on the source host. Stop the VM first. Supply a
different UUID for each command and save it before starting the operation.

```sh
ssh a -- --json ha enable pg --to b --request-id "$enable_id"
ssh a ha operation "$enable_id"
ssh a ha disable pg --pool local --generation 1 --request-id "$disable_id"
ssh a ha purge "$resource_id" --generation 1 --request-id "$purge_id"
```

Neither `enable` nor `disable` creates a local backup. Keep an independent,
tested backup. `enable` records the request ID and leaves the originals intact.
Once HA owns the disks, never boot those originals directly.
The peer reserves the VM name, subnet, MAC address, tailnet node ID (if any)
and backup series until `disable` retires the replicas. Both data hosts
allocate fresh LVs. The witness stores no guest data.
After the first sync the source copies and reads back every disk, including
detached volumes. Budget for the full logical size, including holes. Only the
current owner can start the VM. A normal `start` requires the same host boot,
a synchronized set and a connected diskless witness. A running VM with two
current, connected data replicas can keep writing without the witness.
Do not stop it to test a restart during an outage.

Use fixed memory and matching boot files, network settings and policies.
Raw devices, excluded disks, local integration bindings, Wazuh enrollment and
freeze policies without an explicit `--ha-v1` hook block enablement. While bound, srv blocks
local backups, storage changes, RAM snapshots, policy and integration changes,
and automatic restarts. Replication does not protect against accidental deletion.

`disable` overwrites the local originals from the current Primary, verifies
the result and retires the replicas. `purge` requires the same stopped VM. It
creates and verifies a fresh local backup before deleting any replicas.
Both the local inventory and the backup must match
the retired disk IDs and sizes, including detached volumes. Local writes after
`disable` are allowed. Run `purge` before resizing or removing any disks.
Use the resource ID from `ha operation`, not the VM name.

If the standby previously ran this VM, its local disks are stale. It keeps
the name and blocks local starts even after `purge`. You can enable HA again
for the same VM with matching disks. The standby checks its local disk IDs
and bindings before accepting the new resource. It never boots those originals.

After a disconnect, query `ha operation` on the accepting host. Reusing the
same request ID returns the receipt, without repeating the write. If the
local backup failed before replica deletion in `purge` (`failed`), correct the
backup problem and use a new request ID. If the phase is `recovery_required`,
preserve the journals, originals and replicas.
Compare all three nodes before manual repair. Never force another promotion
or remove a start fence to bypass an incomplete copy.

### Move a running VM to or from HA with pre-copy

Connect directly to the current host as an administrator. Enable pre-copy
copies a running VM to new DRBD replicas. The original VM keeps writing
to its local disks until an administrator issues `ha commit`. This is a
disk-only handoff: the guest shuts down and boots again on the same host.

Before a planned withdrawal, finish or abort open jobs. Set
`SRV_HA_PRECOPY_ADMISSION=none` on both data hosts and restart the `srv`
controllers one at a time. Keep the current runners, topology and journals.
A restart marks interrupted jobs `recovery_required` and stops scheduled
syncs. Check `ha operation ID` again. Abort reversible preparations at their
current round. If the peer has already committed, retry only the original
commit with its original request ID and round. If recovery cannot confirm
the previous step, leave both sides fenced. Do not downgrade while jobs
remain unresolved. Existing HA sets and offline commands stay available.

```sh
ssh a -- --json ha plan pg --to b --pre-copy
ssh a ha enable pg --to b --pre-copy --request-id "$job"
ssh a -- --json ha sync "$job" --round 0 --request-id "$first"
ssh a -- --json ha sync "$job" --round 1 --request-id "$second"
ssh a ha operation "$job"
ssh a ha commit "$job" --round 2 --request-id "$commit_id"
```

For the reverse direction, replace the enable command with
`ha disable pg --pool local --generation 1 --pre-copy --request-id ID`.
Use the current HA generation. Reverse sync requires a freeze-enabled backup
policy with a trusted `--ha-v1` hook. It copies private Primary snapshots
after thaw, without publishing a backup. Each round reads all source blocks
and verifies the whole candidate. Only changed blocks need rewriting.
Round zero means no copy has run. The plan
estimates one full source read, up to one full target write and one full
readback per disk. These are logical bytes, not network traffic or measured
downtime. A local I/O limit would not throttle DRBD replication.

Save a different UUID for each action. Pass the last confirmed round to
`sync`, `commit` and `abort`. Repeating a successful sync with the same ID and round
returns its original receipt. `disks` reports source reads, target writes and
verified readback bytes. The first enable sync includes DRBD initialization and
checks the entire disk set. Later rounds can skip unchanged Btrfs and thin
blocks. Thick snapshots still require a full source read.

In either direction, add `--sync-interval 5m` before `--request-id` to start the first
copy automatically and wait at least five minutes after each confirmation.
Omit it for manual sync only. `--max-downtime 1m` compares the estimate at
`round_confirmed_at` with a one-minute budget. The estimate needs two rounds
and includes a 15-second allowance for shutdown, handoff and startup. It is
not a measured readiness time. Neither option stops the VM. After at least
one sync, `ha commit` measures a fresh round. If the estimate is missing,
not converging or over budget, the guest stays up. Read the updated round
before retrying with a new ID. After shutdown, verification takes priority
over the budget. Enable confirms both standbys before granting ownership.
Disable checks the stopped Primary, restores the fenced local disks and
retires all replicas before local startup. Purge remains a separate command.

With an explicit budget, srv requires the first full round's timing even
when later rounds copy nothing. Enable estimates the final round from the
fresh live round, including source reads, writes and changed-block readback.
Upgrade the source daemon and runner together. If the runner cannot confirm
incremental verification, the daemon refuses the stop.

Only srv may manage the prepared devices. After the first full readback,
enable reuses the verified index for unchanged target blocks, including at
handoff. It flushes and rereads every changed block through DRBD. A missing
parent proof, changed device identity or interrupted write blocks handoff.
Silent damage to an unchanged block after its last read may go undetected.
Use offline enable if every target byte must be read after shutdown.

Disable budgets for eight full reads and a possible full rewrite of the
original disks. For managed LVs, configure both read and write limits for
the original storage pool or host. Without them, srv cannot estimate the
restore from the temporary files' throughput and refuses a budgeted stop.

Enable probes the three hosts before starting a round. The probes share a
20-second timeout. After a connection failure the scheduler waits at least
30 seconds or the configured interval, whichever is longer. A rejected probe
or changed boot ID puts the job in `recovery_required`. Other VMs can still
start their rounds.

A `running` preparation blocks backups, migration, storage
changes and restarts. A plain `stop` still works and leaves the reservation in
place. **Abort explicitly** to release it. There is no automatic expiry.
`ha abort` can interrupt a sync for the same job and round. It waits for
outstanding storage operations before teardown. If the round completed in
the meantime, read `ha operation JOB` and use the newly confirmed round.

After a disconnect, check `ha operation JOB` and the request ID. If an abort
was interrupted, replay that abort first, even if the source shows `verified`.
For a lost commit reply at `finalizing`, `verified` or `committing`, repeat
the exact commit request with the original round, even if the fresh sync
advanced the job. If the disable runner reports `interrupted HA return; abort required`
at `finalizing`, check the original HA owner and abort the unsealed copy
at the current confirmed round. Keep both sides fenced if in doubt. Once
the enable runner seals its final copy, it refuses teardown. For disable,
the peer can already have accepted the decision while the source still
shows `verified`. In that case `ha abort` refuses to cancel. Retry the same
commit. Never start the old source manually.
If the receipts disagree, keep both sides fenced. A completed
commit records the disk handoff. Replaying it never boots a second guest.
If enable reports incomplete activation, replay the same commit even if
the source already shows `completed`. This lets the witness and peer accept
takeover only after the source has recorded ownership. Check the guest state
before issuing a separate start.
Check `inspect NAME` separately if the original start response was lost.

To abandon a preparation before the decision, run
`ha abort JOB --round N --request-id ID`. For an interrupted abort,
use the original administrator and replay the abort with
the same abort ID if one was already issued. Both hosts must acknowledge it.
Once replica setup starts, the witness must also confirm teardown. A dirty
round cannot resume. Keep the original disks and abort the job explicitly.
If the source has lost the job record, preserve both runner journals and
restore the matching database before retrying. Never downgrade either host
with an open reservation.

If the owner fails during a disable preparation, follow the normal fenced
takeover procedure. Rejoin the old owner in maintenance mode. The preflight
leaves the reservation intact. During isolation, srv checks the takeover and
the original VM, disks and generation before it closes the interrupted job
as `aborted`. Do not clear the old owner's journal or start the VM there.

### Switch owners or recover after a reboot

Run `switch` on the current owner. Both data hosts and the witness must be
reachable. Use the current generation from `ha status NAME` and a fresh UUID.

```sh
ssh a -- --json ha status pg
ssh a ha switch pg --to b --generation 1 --request-id "$switch_id"
ssh a ha operation "$switch_id"
ssh b ha operation "$switch_id"
ssh b -- --json ha status pg
```

B first checks the guest configuration, disks and available memory. It reserves
RAM before A stops the guest. If B rejects preparation, A retains ownership.
The switch stops a running guest, demotes A, then lets B promote only after
it reads A's durable release over a separate authenticated connection. B boots
the guest once. A stopped guest stays stopped. Generation 2 now belongs to B.
For a switch receipt, `source` names the new owner and `target` the old one.
If A reports `recovery_required` at `released`, repeat the exact command on A.
This only checks B's receipt. It cannot promote, start or switch back.
Confirm the receipt before requesting `recover`, `disable` or another switch
on B, even if B has rebooted.

After a host reboot, stop the guest if needed and run the following on the
last confirmed owner. This retains the generation and leaves the guest stopped.
It cannot take over for an unreachable peer or repair an interrupted switch.

```sh
ssh b ha recover pg --generation 2 --request-id "$recover_id"
ssh b start pg
```

For [live offsite backups](../tasks/offsite-backups.md#live-backups-on-a-drbd-primary),
run `backup create NAME --store STORE --freeze --wait` on the healthy Primary.
Both hosts must resolve the same policy and initialized store for scheduled
backups. A freeze policy waits for a running guest. Other policies wait for a
stopped guest. The scheduler never changes guest state. Each capture reads
the full logical contents of every disk, including detached disks. The store deduplicates chunks
in the same backup series across switches. Restore under a different name.
The new VM stays stopped and uses `external-only` networking. Check credentials
on the copied guest disks before starting it. The restore does not scrub them.

### Prepare an emergency takeover

**Keep the former owner powered off until the isolated rejoin procedure.**
Rejoin is manual. An explicit rejection of normal DRBD promotion is a stop
condition, not a lost reply. Preserve both copies and investigate.
Use a disposable cluster to rehearse it. Configure [both assets and the management
node](configuration.md#optional-drbd-inventory) before binding the VM. Connect
directly to the standby as an administrator. Use the current generation and a
fresh UUID. Repeating the same preparation keeps the original reservation.

```sh
id=$(uuidgen)
ssh b -- --json ha takeover pg --prepare --generation 7 --request-id "$id"
ssh b ha operation "$id"
```

Preparation reserves memory and blocks competing transitions. It checks the
local disks, boot configuration, backup policy and the witness without calling
the owner. The inventory lists only guests known to the standby. **Powering off
the owner affects every guest on that machine.** Preparation never calls a
power hook. Follow the [independent fencing procedure](../tasks/drbd-pilot-test.md)
only with explicit authorization for the entire host.

On the independent manager, add the standby's `address` (host:port) and pinned
SSH `host_key` to the probe configuration. Keep clocks synchronized and return
fractional Unix seconds from the probe. Once the owner is off and restart is
inhibited, use the same operation UUID:

```sh
srv-fence confirm rack-a pg "$id" < fence.json
ssh b ha operation "$id"
```

Both runners must see the owner disconnected. The manager requests a single-use
challenge, probes the asset again and submits the observation over SSH stdin.
The challenge expires after 30 seconds or on daemon restart. If the reply is
lost, check the operation. A fresh `confirm` only repeats the read-only probe.
Never retry the power hook. `proof_checked` records a past observation, not a
start grant. The phase remains `awaiting_proof` and the generation stays at 7.
`ssh b ha takeover pg --cancel "$id"` restores the previous standby reservation.
It cannot clear the external fence, rearm the hook or power on the owner.

### Promote a fenced standby

`confirm` is optional. To transfer ownership, run `takeover` on the independent
manager. This requests a separate challenge and probes the power state again.
It never runs the power hook. The 30-second window starts when B issues the
challenge, after SSH setup and preflight.

```sh
srv-fence takeover rack-a pg "$id" < fence.json
ssh b ha operation "$id"
ssh b ha status pg
```

B records generation 8 before asking DRBD for a normal promotion. B and the
witness must both see A disconnected. Every local volume must have quorum
and be `UpToDate`. A successful `owned` result leaves the guest stopped.
Run `ssh b start pg` explicitly. The runner checks the same boot, Primary
role and complete disk set again. The guest keeps its backup series.

If the reply is lost, inspect the operation first. For `recovery_required`
run `ssh b ha takeover pg --reconcile "$id"`. This checks an existing Primary
without issuing another promotion. If the runner still holds the original
Secondary and the witness agrees, a fresh `srv-fence takeover` with the same
ID can finish the attempt without incrementing the generation again. Never
force promotion. If the boot changed or the evidence conflicts, stop and
preserve both replicas.

`ha status pg` reports `takeover_status` when relevant: `history_missing`,
`stale_disk`, `fresh_proof_required`, `promotion_unconfirmed` or `rejoin_pending`.
These local observations are diagnostic only. Until rejoin, keep A fenced.
Do not attempt a normal handoff, reboot recovery or conversion to local disks.

### Return the old host as a standby

Use a direct admin connection to B. By default the VM must be stopped while
srv checks the disks and waits for resync. To keep an eligible guest running,
follow the same host isolation steps and use [live rejoin](#live-rejoin)
instead of steps 4 and 5 for that guest. B stays Primary in both modes.
The management commands below run on the independent management node. They
check your external controls. They do not install firewall rules, power on A
or send an authorization to srv.

1. While A is still off, run `ssh b -- --json ha rejoin --inventory`. Compare
   the list with your host inventory, including VMs B already owned. Resolve
   missing entries and unfinished operations before proceeding. Each active VM
   must have a confirmed owner on B. Skip `completed (retired)` entries: these
   fence old local disks even after purge. Keep automatic power-on disabled.
2. Block all A's DRBD paths at the network boundary, including the witness.
   Require `srv-fence -blocked check-off rack-a < fence.json` to succeed.
   Arrange an isolated boot with no guest network or external DRBD autostart.
   Set `/etc/srv/ha-maintenance` on A **before** any srv service starts. Use
   an empty root-owned regular file, mode 0600, in a root-owned directory
   with no group or world write permission. If isolation is uncertain, keep A off.
3. Boot A into maintenance. Require `srv-fence -blocked check-on rack-a < fence.json`
   and verify A has no active guests, guest interfaces or DRBD connections.
   Keep management connectivity. The runner, network helper and srv read the
   marker at startup. Only HA inspection, rejoin and cleanup of an old runtime
   are available. Removing the marker while they run does not change their mode.
4. For each VM, use its current generation on B and a separate request ID.
   Stop the VM if running. Save the ID before issuing the command.

   ```bash
   id=$(uuidgen)
   ssh b ha rejoin pg --generation 8 --request-id "$id"
   ssh b ha operation "$id"
   ```

   If the first reply is lost, query `ha operation` on B before retrying.
   At `reserved`, keep paths blocked and repeat with the same ID. Wait for
   `running (isolated)` or, after a controller restart on the same boot,
   `recovery_required (isolated)`. The next invocation can connect. Do not
   repeat it just to recover the reply. Both journals now block starts. A has
   attached its disks as Secondary without connecting. For each changed
   volume srv requires a direct DRBD bitmap relationship from B to A.
   If the generation IDs match or B reports zero out-of-sync blocks, srv
   compares the full contents. Allow for repeated full disk reads during
   both steps. A conflict leaves both copies intact.
5. Open only this resource's replication paths to B and the witness. Repeat
   the **same command with the same ID**. A checks the direction again before
   connecting. If sync takes longer than the wait window or a reply is lost,
   check `ha operation` and repeat with that ID on the same boots. Never use
   force or discard. On conflicting history, changed boots or a partial attach,
   keep the host isolated and investigate before any manual repair.
6. Require `completed (owned)` on B and `standby` on A for every active resource.
   Stop all three srv services on A, remove the marker, then restart the
   network helper, VM runner and srv on the same boot. The runner checks
   the saved inventory and synchronized volumes before enabling guest APIs.
   Only then release host-wide restrictions. Start stopped guests explicitly on B.
   A later move to A requires a separate `ha switch`.

### Live rejoin

Keep A in maintenance and its replication ports blocked as described above.
Use the same srv and runner version on both data hosts and the witness. Save
one request ID per VM. For a running guest on B:

```bash
id=$(uuidgen)
ssh b ha rejoin pg --generation 8 --request-id "$id" --live
ssh b ha operation "$id"
```

Only `isolated` authorizes opening this resource's paths to B and the witness.
Repeating `--live` alone never connects. At `reserved`, repeat it with the
same ID. If `needs_stopped_rejoin` occurs **before reservation**, confirm
there is no operation for that ID, keep A isolated and use the stopped
procedure with a new ID. Every disk, including detached disks, needs a direct
bitmap relationship and a positive delta. A conflicting history requires
manual investigation, even if the guest is stopped.

After opening only the approved paths, run:

```bash
ssh b ha rejoin pg --generation 8 --request-id "$id" --live --connect
ssh b -- --json ha status pg
```

While the journal says `connecting`, repeat the command with `--connect`
until it returns `completed (owned)`. A status of `syncing` describes the
current DRBD direction. `remaining_kib` is per volume; `unknown` is not zero.
Status does not advance the operation. On A the journal stays at `isolated`
while `rejoin_status` can already show `syncing` with `SyncTarget`.
After a service restart use the same ID, mode, administrator and host boots.
If B lost its reservation or reverted to `reserved`, repeat `--live` without
`--connect` first. It can recover an existing authorization from the runner
receipts. If it reports `connecting`, resume with `--live --connect`.
Finish with step 6 above.

#### If the guest stops during live rejoin

Check `ha operation "$id"` on B. Keep the same administrator, generation,
request ID and boots. Never start a replacement guest to finish the operation.

At `reserved` or `isolated`, keep A's replication paths blocked. If the guest
is still running and you need the stopped disk check, run `ssh b stop pg`.
If a service restart leaves the VM in `stopping`, repeat `ssh b stop pg`
without save or restart options. Wait for `stopped`, then run:

```bash
ssh b ha rejoin pg --generation 8 --request-id "$id" --live --stopped
```

This also recovers a missing SQLite reservation when B's runner still has
the original receipt. It never opens a connection. Wait for this command to
return `isolated` before opening the two paths. An older `isolated` result
from `ha operation` does not confirm the stopped check. Then repeat:

```bash
ssh b ha rejoin pg --generation 8 --request-id "$id" --live --stopped --connect
```

At `connecting`, including when a restored journal catches up to A, use
`--live --connect` until `completed (owned)`. Do not roll back, reattach a
disk or close connected paths. After a link failure, restore network access
and repeat the same command. A can reopen a missing path even if it already
reported `standby` before B recorded completion. If B's data path reports
`StandAlone`, investigate and restore it manually on B before retrying.
The guest stays stopped. Finish with step 6 above. A changed boot, a lost owner or an
uncertain replication direction requires manual investigation. Do not
force promotion or downgrade any node while the operation is pending.

## Admin and host commands

| Command | Description |
|---------|-------------|
| `pool create <name> --size <size>` | Admin-only create a reserved memory pool |
| `pool resize <name> --size <size>` | Admin-only shrink or grow a memory pool live, with usage checks before shrinking |
| `pool list` | Admin-only list reserved memory pools |
| `pool inspect <name>` | Admin-only show a memory pool and its member VMs |
| `pool delete <name>` | Admin-only delete an empty memory pool |
| `status` | Admin-only host capacity and allocation summary, including cached [LVM pool measurements](../tasks/prometheus.md#monitor-local-and-ha-storage-pools). `--json` adds `lvm.up` and `lvm.resources` with aliases, age, level and reason. A successful report without pools omits `lvm`. |
| `wazuh enable <name>` | Admin-only opt a tailnet VM in to Wazuh enrollment; VMs are opted out by default ([Wazuh agent](../../images/arch-base/README.md#wazuh-agent)) |
| `wazuh disable <name>` | Admin-only opt a tailnet VM out of Wazuh enrollment again |

`pool resize` sets the total reservation, not a size delta. The size must be
positive and at least as large as each member's configured guest RAM, not the
sum of their RAM. Growing also requires enough host reservation budget.
Shrinking releases reservation budget without changing VM RAM or membership.

Members may be running (`ready`) or stopped. Retry after any start, stop,
failure cleanup, or migration has finished. Before lowering a live cgroup limit,
srv requires the target to exceed its current usage by at least 256 MiB or 10%
of the target, whichever is larger. An unused pool with zero usage needs no
headroom. Missing or invalid usage readings reject the shrink. There is no
force option and no forced reclaim or balloon inflation.

The check is a snapshot: concurrent allocations and later workload growth can
still reach the new hard limit and trigger the OOM killer. A successful resize
does not guarantee that future workloads fit.

Growth reserves host budget before raising the live limit; shrinking releases
budget only after the runner durably confirms the lower limit. If a request's
outcome is unknown, srv keeps the reservation and a persistent pending operation.
Other resize targets, pool deletion, and new VM starts or assignments into that
pool are blocked until the outcome is resolved. Retry the same resize command
and target size, including after a control-plane restart.

Even a confirmed rejection of growth keeps the increased reservation: a runner
error does not always prove that the limit was unchanged. After fixing the
runner error, resize to the desired size again to apply it or recover the budget.

The runner stores operation receipts in `instances/.pool-resizes/`, including
rejections. Retries return the recorded result instead of changing the limit
again. Receipts survive pool deletion and runner restarts; do not remove them
while the host is in use. A confirmed rejection clears the pending operation,
so a later command can try again after usage falls. Repeating the current size
with no pending operation synchronizes the live limit. Both the control plane
and VM runner need the updated binary and the `/pool/resize` protocol.

## Integration commands

All integration commands are admin-only.

| Command | Description |
|---------|-------------|
| `integration list` | List configured integrations |
| `integration inspect <name>` | Show integration target, auth mode, header references, and timestamps |
| `integration add http <name> --target <url>` | Create an HTTP integration |
| `integration add http <name> --target <url> --header NAME:VALUE` | Add a static upstream header |
| `integration add http <name> --target <url> --header-env NAME:SRV_SECRET_FOO` | Add an env-backed upstream header |
| `integration add http <name> --target <url> --bearer-env SRV_SECRET_FOO` | Inject bearer auth from a host env var |
| `integration add http <name> --target <url> --basic-user USER --basic-password-env SRV_SECRET_BAR` | Inject basic auth from host-managed credentials |
| `integration delete <name>` | Delete an integration that is no longer enabled on any VM |
| `integration enable <vm> <name>` | Enable an integration for a VM |
| `integration disable <vm> <name>` | Disable an integration for a VM |
| `integration list-enabled <vm>` | List integrations currently enabled for a VM |

## Notes

- `new` accepts `--cpus`, `--ram`, `--pool`, and `--rootfs-size` in any combination that matches the memory mode contract
- `new --pool <name>` requires `--ram <size>` because guest-visible RAM stays explicit in pooled mode
- `new` and `orb new` exit with status 3 when admission refuses the create (host memory budget, pool size or disk floor) before anything is allocated; srv-front passes that status through and also uses it when no host is eligible. Other failures keep exit status 1
- `new` also accepts repeated `--integration <name>` flags; the create request fails if any requested integration cannot be enabled
- Fixed mode remains the default. Without `--pool`, `--ram` means guest-visible RAM; the hard per-VM host cgroup cap is that RAM plus `max(256 MiB, RAM/16)` Firecracker overhead reserve
- In pooled mode, `--ram` means guest-visible RAM while host reservation comes from the pool created with `pool create`
- Pool ballooning checks measured cgroup usage every five seconds. Above 80% of the pool limit, it requests bounded reclaim toward 75%. Reclaim and memory returns each have a separate pool-wide budget of at most 512 MiB or 5% of the pool per round, whichever is smaller, so donors cannot consume the budget needed to help a pressured guest. Below the trigger it holds targets, returning memory when a guest needs headroom and the pool has space below 90%. These thresholds are best-effort defaults, not OOM guarantees.
- Fixed VMs use free-page reporting without active balloon inflation. Pool VMs aim to retain guest headroom of at least 256 MiB or one eighth of guest RAM, and balloon targets are capped at half of guest RAM. Outstanding requests are tracked; stalled inflation is cancelled after 30 seconds without progress. After startup, pool resize, a target change or actual balloon progress, the runner observes for at least ten seconds before requesting further inflation. New inflation and memory grants wait until every current member's target and actual size have been observed; missing guest statistics do not count as free capacity.
- Balloon targets and actual balloon sizes are not measurements of host RAM saved: free-page reporting may already have released those pages. The pool's hard `memory.max` remains authoritative, with swap disabled. The runner logs `pool pressure without responsive safe balloon donors` when pressure persists without pending reclaim or a new safe request; inspect guest responsiveness, reduce demand or grow the pool rather than relying on ballooning to recover memory that every guest is actively using.
- `resize` requires the VM to be stopped; CPU and RAM may increase or decrease within limits, while rootfs is grow-only
- `resize --pool <name>` moves a fixed-memory or pooled VM or Orb into an existing pool; `resize --fixed-memory` switches back to fixed memory
- Stop the VM for `fsck`, in-place `restore` or a backup that includes RAW or `offline` volumes.
- Local backups restore only to the original VM record. `backup restore --store` creates a new stopped VM.
- Export requires the source VM to be stopped
- Import recreates the VM under the same name and leaves it stopped
- `top` refreshes continuously by default; use `ssh -t srv top --interval 2s` or similar to slow the redraw rate
- `inspect` shows `memory-mode` and whether host reservation is dedicated or shared via a pool
- `status` memory accounting now splits fixed reservations from pool reservations so pooled member VMs are not double-counted
- `top` shows live/configured RAM for every VM and appends the pool name for pooled rows
- Integration targets are intentionally narrow in v1: HTTP only, operator-managed, no guest-supplied raw secrets, and no automatic outbound interception
