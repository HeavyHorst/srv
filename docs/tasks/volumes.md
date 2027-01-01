# VM data volumes

A volume is an extra writable disk owned by one VM. The VM owner or an admin can list volumes while the VM runs. Stop the VM before changing disks or policies. Saved RAM, unfinished migrations and pending recovery can block changes. Native Orbs do not support volumes.

## Share transfer limits between pools

Add these optional fields to the root-owned `/etc/srv/volumes.json` on a VM host. The runner reads the limits at startup. Existing string mappings work unchanged.

```json
{
  "pools": {"fast": "vg0", "thin": "vg0/pool"},
  "devices": {"db": "/dev/vdb"},
  "io_groups": {
    "default": {"read": "800MiB/s", "write": "500MiB/s"},
    "production": {"read": "1500MiB/s", "write": "800MiB/s"}
  },
  "pool_options": {
    "fast": {"io_group": "production"},
    "thin": {"io_group": "production", "incremental_backup": true}
  }
}
```

`fast` and `thin` share the production budget. Btrfs, raw devices and pools without a group share `default`. An omitted group rate adds no restriction to the [host limits](../getting-started/multi-host.md#limit-transfer-traffic). Assign all aliases of the same pool to the same group. An unknown pool or group, conflicting aliases or an invalid rate prevents runner startup.

## Pool reserves

In `pool_options`, set `min_vg_bytes` for thick pools and `min_data_bytes` and
`min_metadata_bytes` for thin pools. Use positive integer byte counts and the
same settings for every alias of a target. To leave a minimum unset, omit it.
The runner rounds up to VG extents, thin chunks and 64-byte mapping units,
respectively. Size each minimum for the largest measured growth during alert
delivery and operator response, plus space to finish cleanup.

The runner rejects new allocations that would leave less than the minimum or
use 90% or more of a resource. Check thin data and metadata separately. A full
VG does not block writes to an existing healthy thin pool. HA backups also
keep at least 16 MiB and 10% of the free entry budget. The larger reserve wins.

Local thin data volumes can still overcommit virtual space. On the configured
HA pool, even a local allocation must leave room to rewrite existing thin LVs.
The [monitor](prometheus.md#monitor-local-and-ha-storage-pools) shows this
worst case on all pools. The runner reads LVM again for each decision.
Upgrade the runners on both data hosts before the services. Older runners
cannot confirm HA admission or check grouped LV snapshots before guest freeze.

### Respond to space pressure or uncertain recovery

A capacity refusal blocks new allocation, not status queries, stopping a guest,
thaw, confirmed cleanup or recovery. Recovery that needs more space must prove
an existing reservation or pass a fresh capacity check. A refusal does not mean
that an existing guest has stopped writing. Do not automatically shut down
guests or delete backups to clear it.

1. Record the rejecting host, pool alias and underlying VG or thin pool from
   `/etc/srv/volumes.json`, the VM and disk IDs, operation ID, timestamp and full
   error. Use `ssh srv volume list demo` to check the disk bindings. Postpone
   new backups, imports, moves and other allocating jobs on that target,
   including jobs using another alias of the same pool.
2. On the affected host, read `sudo vgs` and
   `sudo lvs -a -o vg_name,lv_name,lv_size,data_percent,metadata_percent`.
   Check VG extents, thin data and thin metadata separately, alongside the
   [pool monitor](prometheus.md#monitor-local-and-ha-storage-pools). Spare VG
   extents are not yet free space inside a thin pool. From an independent
   client, commit an application write in the guest and read it back. A
   successful write does not clear an admission refusal or prove spare capacity.
   For DRBD disks, also follow the [HA pressure procedure](drbd-ha.md#platzdruck-und-wiederanlauf).
3. Distinguish a transient refusal from contradictory evidence. A busy lock or
   an unavailable measurement calls for another observation after the cause
   clears, not deletion. After a crash between allocation and receipt, compare
   the journal and claims with device UUIDs, tags and ownership before doing
   anything to the LV. At restart, srv identifies transient write reservations
   by the file locks actually held and reconciles persistent jobs from journals.
   A missing reply, an old marker or a matching LV name never proves an orphan.
   If identities, ownership or receipts disagree, keep new work on that target
   blocked, preserve all copies and records, and ask the storage operator to
   reconcile them. Repeated retries are not a repair for contradictory evidence.
4. The storage operator may release only space whose ownership and completed
   cleanup are confirmed, or extend the affected storage under the site's LVM
   procedure. Preserve required backups and unresolved allocations. External
   LVM autoextend can buy time, but competes with thick LVs for free VG extents.
   srv does not run `lvextend`; it counts an extension only after a confirmed
   new measurement. Never stop DRBD replication or count it as released space.
5. Measure again after the intervention. Check the guest write probe and, for
   HA, both data hosts and DRBD state. Read the existing operation first, then
   use that operation's documented retry or recovery procedure. Let srv check
   capacity again; do not lower reserves or remove locks to force progress.
   With a peer down, old measurements cannot authorize a new two-sided
   reservation. Emergency takeover still follows the HA fencing procedure.

## How transfer budgets work

The runner and service share logical transfer budgets. A backup from `thin` to a local image consumes production reads and default writes. Verification consumes reads. A local copy uses no network budget. The offsite VM backup timer uses `--automatic` for low priority.

`srv-store` and `srv-cold-store` require a reachable runner with transfer support. Upgrade the vault commands before the source. On a dedicated vault without a runner, set `SRV_TRANSFER_STANDALONE=1` in the command environment and leave `SRV_VM_RUNNER_SOCKET` unset. This makes each process enforce its own environment limits, so two concurrent sessions can use twice the configured rate. Never give a vault account access to the privileged runner just to enable metering.

Disk rates count image bytes and Btrfs stream bytes. A reader can fetch one buffer (up to 128 KiB per stream) before it gets credit to deliver those bytes. A reflink or snapshot alone consumes no stream budget. The kernel can read ahead, cache data, or write extra CoW metadata. These limits do not set physical device `io.max`, limit live guest I/O, or control DRBD replication.

## Add a disk

```bash
ssh srv stop demo
ssh srv volume create demo projects --size 20GiB
ssh srv volume list demo
ssh srv start demo
```

By default, `create` formats a sparse image on btrfs as ext4 and attaches it for the next boot. Use `--fs xfs` for XFS. You can write `20GiB` instead of `--size 20GiB`. A bare number means MiB. The minimum is 16 MiB and the size must be a multiple of 512 bytes. The filesystem tools may require more space, especially for XFS. IDs match `^[a-z][a-z0-9-]{0,30}$`. You can attach up to eight volumes per VM.

Inside the guest, run `lsblk -f` to identify the new filesystem. Mount it by UUID, for example with `mount UUID=<uuid> /mnt/projects` after creating the mount point. Don't format it again. The host never mounts the guest filesystem. The runner orders volumes by ID, so device names can change when you attach or detach another disk. Use `nofail` for optional entries in `/etc/fstab`.

## Configure block storage (host admin)

The host still needs a btrfs data root. To offer logical volumes (LVs), install LVM2 and prepare a volume group or thin pool. Install the host filesystem tools for the formats you offer (`mkfs.ext4` or `mkfs.xfs`). Configure only the pools and raw devices you intend to make available in `/etc/srv/volumes.json`:

```json
{
  "pools": {"fast": "vg", "thin": "vg/pool"},
  "devices": {"db": "/dev/vdb"}
}
```

`fast` allocates a regular LV in volume group `vg`. `thin` uses its existing thin pool `pool`. Monitor thin-pool data and metadata usage on the host. The `db` alias grants a guest **read/write access to the whole device**. Verify the device identity first. Use a dedicated unmounted disk, never a host system disk or storage shared with another workload. The SSH command accepts aliases, not host paths.

**Thin pools must zero newly allocated chunks.** Run `lvs -o lv_name,lv_attr vg/pool` and check that the eighth character of `Attr` is `z`. Keep zeroing enabled. Without it, a partial write can leave data from a previous allocation visible to a guest and its backups.

`lvchange --zero y vg/pool` affects future allocations only. It **does not sanitize existing chunks**. If the pool previously ran without zeroing, review the affected volumes and backups before use. For a clean start, copy only trusted files to fresh volumes on a zeroing pool, not whole disk images.

`btrfs` is reserved for image targets and cannot be an LVM pool alias. Omit `--storage` when creating an image. Use `btrfs` as the target for restore or to cancel a pending move.

Keep the policy and its parent directory root-owned and not writable by group or others. The runner keeps trusted claims in `/var/lib/srv-block`, outside the VM data tree. Keep that directory private to root. Don't edit claims, repoint an alias or reuse a claimed disk, even while detached. If a claim no longer matches its device, stop the VM and reconcile the host inventory before proceeding.

For production, use a persistent path such as `/dev/disk/by-id/...` and a device with a stable serial number, WWID or device-mapper UUID. For a partition, srv also checks the starting sector and length. If the disk has no stable identifier, srv only recognizes it until the host reboots or the disk is reconnected. The jail filesystem must allow device nodes. The guest kernel needs the driver for the chosen filesystem.

To attach a whole RAW disk for the first time, use a disk without partitions. The guest can partition it after attachment. Keep host automount disabled for those partitions. srv refuses to open the whole disk while the host is using a partition, and you cannot assign a partition of a claimed disk to another VM.

## Attach or grow a block volume

Only admins can change block volumes. Owners can still manage ordinary images on the same VM. With `demo` stopped:

```bash
ssh srv volume create demo logs 20GiB --storage fast --fs xfs
ssh srv volume attach demo database --device db
ssh srv volume list demo
ssh srv volume grow demo logs --size 40GiB
```

`--device` binds a **new** ID to the existing disk without formatting it. To reattach a detached disk, omit `--device`. `grow` accepts a larger total size, not an increment. It works only on an LV with no `volume backup` copy. Take a VM backup before growing it. After boot, verify the disk with `lsblk -f` and grow the filesystem inside the guest: `xfs_growfs /mnt/logs` for mounted XFS, or `resize2fs /dev/<guest-disk>` for ext4.

## Choose what to back up

An admin can set `--backup` when creating a disk or binding a raw device, or change it later with the VM stopped:

```bash
ssh srv volume create demo data 500GiB --storage fast --fs xfs --backup snapshot
ssh srv volume attach demo scratch --device db --backup exclude
ssh srv volume policy demo data --backup offline
ssh srv volume policy demo data --backup default
ssh srv volume list demo
```

| Policy | Local and offsite VM backups |
| --- | --- |
| `snapshot` | Capture a running VM using Btrfs or a temporary LVM snapshot. Unsupported on RAW. |
| `offline` | Require a stopped VM even for a detached disk. Read block devices directly. |
| `exclude` | Omit this disk and its local backup slot. Arrange separate recovery before using this option. |
| `default` | Use `snapshot` for images and LVM, `offline` for RAW. |

Exclusion does not erase older backups or prevent an explicit `volume backup`, export or migration. A local VM restore keeps volumes absent from that backup. A fresh restore cannot recreate excluded disks. Check guest mount dependencies before booting. Policies stay local: set them again after import or migration.

LVM snapshots require `dm_snapshot` for thick LVs and `dm_thin_pool` for thin LVs. Leave free VG space for a thick snapshot (25% of the origin, rounded by LVM). Monitor thin pool capacity and metadata. A failed snapshot aborts the backup. Each disk has its own capture time. Stop the guest for consistency across disks, or use a database-aware backup.

Local VM backups keep one read-only reference snapshot per tracked thin LV. Install `thin_delta` from `thin-provisioning-tools` and `dmsetup` on the runner host. srv clones the previous immutable image and reads changed ranges. If the base is unavailable or comparison fails, expect a full read. Each backup remains readable after you delete older generations.

Set `incremental_backup` to `false` for a pool to avoid holding references between runs. This also disables tracking for aliases of that pool. Thick and untracked LVs use a full comparison.

New local VM backups store a complete SHA-256 index for each disk (32 bytes per 4 MiB block). This is independent of the migration setting `block_verify`. A tracked LV can reuse hashes from a verified local backup until `max_full_verify_age` expires (default `168h`). Deleting older backups does not remove hashes from the backups you keep.

Run `ssh srv backup verify-local NAME BACKUP-ID` to read every indexed disk and compare it with the saved hashes. Restore also checks all indexed blocks, even after a recent verification. A failed or interrupted scan invalidates inherited verification receipts. A successful scan refreshes only that backup. Older backups without indexes still use their original restore path. Before downgrading srv, make sure the version you plan to run can read the backups you need.

At 90% data or metadata usage the runner refuses new thin captures on the local VM backup path and tries to release idle references. This provisional threshold does not guarantee enough headroom. Monitor the pool independently: guest writes can exhaust it between the runner's one-minute checks.

[Offsite backups](offsite-backups.md) read the device or its snapshot directly and upload missing chunks. Independent volume backup slots contain their own sparse images. Allow space for each copy and for staging replacements.

## Back up and restore

```bash
ssh srv stop demo
ssh srv volume backup demo projects
ssh srv volume list demo
# Later, with demo stopped:
ssh srv volume restore demo projects
```

Each volume has **one local backup**. Another `backup` replaces that copy. An admin can also run `volume backup` on a running VM's LV unless its policy is `offline`. `restore` replaces the current disk contents and keeps the backup. Neither command changes the attachment state.

`volume restore` replaces a block binding with an ordinary image. The runner removes the managed LV or releases the raw device without writing to it. Restoring a whole VM with any block volumes, even detached ones, requires an admin.

A [VM backup](backup-and-restore.md) saves the system disk and all included attached and detached volumes. Restoring replaces the contents and attachment state of each saved ID, even if you deleted and reused that ID. It recreates missing volumes and keeps volumes added under new IDs. It leaves each independent `volume backup` copy alone. A kernel rollback does not rewind the data volumes.

## Restore to a specific disk

Local VM restore keeps the current pool of each managed disk. Reserve space for both the old and replacement LVs until srv verifies the new disks and commits the switch. Use `--storage POOL` for the system disk and repeat `--volume-storage ID=POOL` for data disks. `btrfs` selects an image. RAW bindings default to images.

```bash
ssh srv restore demo "$BACKUP" --volume-storage data=fast --volume-storage logs=thin
ssh srv backup restore "$ID" demo-recovery --store remote --volume-storage data=fast --wait
ssh srv volume move demo data --storage fast
```

The last command moves an existing image, for example after `volume restore`. It does not copy from an existing block binding. The target must match the image size exactly, including any LV extent rounding. Local VM restore commits image and LV changes together. Offsite restores place data volumes separately after import. If a placement fails, keep the VM stopped and retry that ID with `volume move` and the original target.

**`--volume-storage data=raw:db --confirm-raw-overwrite` destroys the old contents of the configured device.** The same confirmation is required for `volume move demo data --storage raw:db`. Verify the host alias first. An interrupted write may leave partial data on RAW. srv keeps the source image and never resumes an overwrite on startup.

To cancel an interrupted conversion while srv still has the original image, run `ssh srv volume move demo data --storage btrfs`. This keeps the image even if the RAW device is offline. It cannot undo writes to the device. Once srv removes the image, retry the original target to finish the move.

## Move or suspend a VM

[Export and import](export-import-vm.md) and [offline migration](../getting-started/multi-host.md) carry all volumes, including detached disks and their local backup copies. Block volumes arrive as images, not host device bindings. Upgrade the destination first. Older readers reject the new archive version. Historical VM backups stay on the source host.

With a RAW device attached, use a normal shutdown. Resume requires the same disks in the same order. srv keeps managed LVs read-only while [RAM is saved](instance-lifecycle.md#save-ram-before-stopping). Do not change permissions or write to these disks outside srv.

## Detach or delete

```bash
# With demo stopped:
ssh srv volume detach demo projects
ssh srv volume attach demo projects

# To permanently remove both the disk and its local backup:
ssh srv volume detach demo projects
ssh srv volume delete demo projects --confirm
```

Detaching leaves the disk with its VM. `volume delete` removes the image or managed LV and the local backup. For a raw device it removes the backup and releases the binding, **not the data on the device**. Ordinary VM deletion still requires you to remove all volumes explicitly. After a completed migration you can delete the fenced source VM and its volume copies together. An admin must do this if the source has block volumes.

You can detach and delete a raw binding even if the device is offline or its alias has been removed from the host configuration.

If the runner stops responding during a block operation, keep the VM stopped and check the existing operation and disk identities before repeating the same command with the same arguments. If the evidence disagrees, use the pressure and recovery procedure above instead of retrying. On startup, srv cancels unpublished allocations and retries pending releases. It blocks boot while cleanup is pending. If srv cannot confirm a VM restore or reports an unexpected staging entry, preserve the operation marker and both disk copies for offline inspection. Do not remove the LV by hand.

### Recover an uncertain thin metadata reservation

If srv reports an ambiguous metadata reservation or cannot confirm a release, keep `/var/lib/srv-block/metadata-<pool-uuid>.json` intact on the runner. `Root: "-"` means srv cannot prove ownership. A held root number can be reused and does not identify its owner.

1. Pause backups and other metadata tools for this pool. Wait for outstanding comparisons to finish. Verify the pool and metadata mapper UUIDs against the marker with `dmsetup info -c -o name,uuid`.
2. Check `dmsetup status --noflush <mapper>-tpool`, using the marker's `Mapper`. The field after data usage is the held root. If it is `-`, retry the backup. srv clears the marker after verifying that no root is held.
3. If a root is held, have its owner release it. Only if you independently confirm an abandoned srv reservation and exclude other users should a storage admin run `dmsetup message <mapper>-tpool 0 release_metadata_snap`. Verify the root is now `-` before retrying. If ownership or identity is unclear, leave the hold and marker alone and escalate to the storage admin.
