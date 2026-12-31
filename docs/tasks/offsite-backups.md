# Back up individual VMs over SSH, to S3 or to a directory

Use `ssh srv backup create NAME --store STORE` as an admin. Without `--store`, `backup create` makes a [local backup](backup-and-restore.md). Give each VM backup store a dedicated directory or bucket prefix. Keep it separate from [cold disks](../reference/operations.md#optional-cold-disks-over-ssh), which use Btrfs send/receive and different SSH commands.

One generation covers the root disk, included data volumes and any database dump. Recovery needs its manifest and every object it references, but no earlier generation. A directory on the same host does not protect against host loss.

- srv pins Btrfs images by reflink. Btrfs, LVM and RAW disks share desync chunks of 1 MiB. The index is `rootfs.caibx` for a root disk and `volume-ID.caibx` for a data disk. Only missing chunks need uploading. LVM Thin and Btrfs can also skip unchanged source reads.
- Application dumps and disks above the classic index limit use parts of up to 16 MiB before zstd compression. srv checks each part and the complete payload during recovery. Old image backups remain readable.

## Configure the store on the srv host

Create `/etc/srv/backup-stores.json` as a regular file owned by the service user with mode `0600`. The SSH client selects an alias and never supplies storage credentials. Replace the placeholders before use:

```json
{
  "remote": {
    "endpoint": "https://s3.example.org",
    "region": "us-east-1",
    "bucket": "vm-backups",
    "prefix": "production",
    "access_key": "REPLACE_ME",
    "secret_key": "REPLACE_ME",
    "encryption_key": "REPLACE_WITH_BASE64_KEY"
  },
  "local": {"directory": "/mnt/backup/srv"}
}
```

Generate a separate key per store with `openssl rand -base64 32`. Keep a copy outside the host and bucket. **Losing the key loses the backups.** To change keys, start a new store. Encryption is optional for directories and required for S3 and SSH. srv encrypts parts, chunks and manifests with XChaCha20-Poly1305. Indexes and object names can expose sizes, volume IDs, hashes and repeated content. Share a store only within one trust boundary.

Create the bucket first. Grant list, read, write and delete access for a dedicated prefix. Use a strongly consistent endpoint that honors conditional PUT (`If-None-Match: *`, HTTP 412 on conflict). Supply `session_token` for temporary credentials. Do not expire current objects by age: a new backup can reference an old chunk. For directories, use a private filesystem with reliable `flock` and check that any external mount is present before starting the job.

## Use an SSH store

On the storage host, use an unprivileged `vault` account with OpenSSH and a dedicated directory on durable storage. Build the helper from the same checkout as srv. For example:

```sh
CGO_ENABLED=0 go build -o srv-store ./cmd/srv-store
install -m 0755 srv-store /usr/local/bin/srv-store
install -d -o vault -m 0700 /storage/srv-vms
```

Keep the helper and `authorized_keys` outside the store. Use a separate SSH key for each directory and role. Add this line to the account's `authorized_keys`, replacing the public key:

```text
restrict,command="SRV_TRANSFER_STANDALONE=1 /usr/local/bin/srv-store vms /storage/srv-vms full" ssh-ed25519 REPLACE
```

Use `SRV_TRANSFER_STANDALONE=1` only on a dedicated vault without a runner. On a VM host, omit it so all sessions share the runner's limits. SSH keepalives let throttled transfers wait for credit. The client stops an individual store request after six hours even if the SSH connection still responds.

The server chooses the directory and permissions. `read` can list and retrieve objects. `append` adds permission to create new objects, but cannot replace or delete existing ones. `full` also permits replacement, deletion and maintenance. Use `full` for automatic vacuum. Keep a protected copy outside the reach of any key with `full` access.

On the client, replace the `remote` entry in `/etc/srv/backup-stores.json` with this object:

```json
{
  "ssh": "vault@srv-cold-01",
  "store": "vms",
  "identity_file": "/etc/srv/vms_ed25519",
  "known_hosts": "/etc/srv/vault_known_hosts",
  "encryption_key": "REPLACE_WITH_BASE64_KEY"
}
```

Use absolute paths, mode 0600 and an SSH private key without a passphrase. Verify the host key independently and pin it in OpenSSH `known_hosts` format. The Go client connects directly to `user@host` or `user@host:port` (bracket IPv6 addresses). It does not use `ssh_config` or an agent. The `store` value must match the forced command. The local alias for `--store remote` can differ.

Backup and maintenance operations hold an exclusive directory lock over one SSH connection. Local maintenance uses the same lock. The migration identity probe can read only the two store markers and needs no lock. A busy store rejects a second locked operation. After a disconnect, let the server process exit and retry the operation. Configure `ClientAliveInterval` and `ClientAliveCountMax` in sshd to detect unreachable clients. Never remove individual chunks to free space.

Upgrade the SSH store helper before the data hosts. `backup schedule` and HA monitoring use `srv-store-v1 NAME observe` to read store markers, manifests and restore-test receipts without taking the publication lock. An older helper rejects this request. The schedule then reports an inventory problem and HA reports `backup_unknown`. Neither retries with an exclusive lock. Retention previews still need the lock.

All three SSH roles can run `restore-test`. Only `full` can issue or revoke a receipt for the latest generation. A successful test with a restricted key does not authorize expiration.

## Create and check a backup

```sh
ssh srv backup create mysql01 --store remote --wait
ssh srv backup list mysql01 --store remote
ssh srv backup verify ID --store remote --wait
ssh srv backup restore-test ID --store remote --wait
```

Replace `ID` with the `backup-id` from create. Without `--wait`, long operations return a job ID. Run `ssh srv backup status JOB` or `ssh srv backup watch JOB`. The server keeps up to 128 jobs in memory. After a restart, use `list` even if the VM has been deleted. Use `ssh srv -- --json backup list mysql01 --store remote` for automation.

Create publishes the manifest last. It checks for existing parts and chunks without downloading them. `verify` reads the entire backup and validates hashes. `restore-test` also reconstructs each payload, syncs it and reads it back. Allow space for the largest disk or dump in the srv daemon's temporary directory (`TMPDIR`). Neither command boots the VM or tests a database. Each desync index is limited to 256 MiB (about 6.4 TiB of disk data).

## Choose the consistency level

The default live capture uses Btrfs reflinks and [LVM snapshots](volumes.md). Disks can reflect different instants. Stop the VM for RAW devices or volumes with the `offline` policy. `exclude` omits the volume entirely. Block devices stream directly without a local image copy.

For a running VM, add `"freeze_command": ["/usr/local/libexec/freeze-vm"]` to its store and request `--freeze`. Build `CGO_ENABLED=0 go build ./cmd/srv-backup-freeze` for the guest architecture and install the binary in the guest under `/usr/local/bin`. The host hook runs as the srv user. For example, with a trusted SSH alias for the guest and a restricted guest account allowed to freeze the listed filesystems:

```sh
#!/bin/sh
set -eu
case "$SRV_BACKUP_VM" in
  mysql01) exec ssh -T -o BatchMode=yes mysql01-freeze /usr/local/bin/srv-backup-freeze /data / ;;
  *) exit 1 ;;
esac
```

List each filesystem once, with root last. The helper needs `CAP_SYS_ADMIN`. Preserve stdin and stdout for the `FROZEN` / `THAW` / `THAWED` handshake. srv pins the disk views before thawing and transfers data after thaw. The guest watchdog starts thawing after 15 seconds; the host limits the hook to 25 seconds. Missing acknowledgements fail the backup. If the helper is killed with SIGKILL or a kernel operation hangs, check the guest and thaw affected mounts manually.

Filesystem freeze does not flush application buffers. For a logical database backup, configure `"dump_command": ["/usr/local/libexec/dump-vm"]`. This host command receives `SRV_BACKUP_VM` and must write a nonempty dump to stdout and exit successfully. It runs before disk capture, so the dump has its own recovery point. VM restore does not replay it.

### Live backups on a DRBD Primary

Use an initialized store with `store_id` and a trusted HA hook on the owner. For example, configure `"freeze_command": ["/usr/local/libexec/freeze-ha", "--ha-v1"]`. The hook must check the VM name and use a fixed guest connection. For `mysql01` with root and one attached `db` disk mounted at `/data`, it can run:

```sh
#!/bin/sh
set -eu
test "$SRV_BACKUP_VM" = mysql01 && test "$1" = --ha-v1 || exit 1
exec ssh -T -o BatchMode=yes mysql01-freeze /usr/local/bin/srv-backup-freeze --ha-v1 mysql01 @root=/ db=/data
```

Run `ssh srv backup create mysql01 --store remote --freeze --wait` on the healthy Primary. List attached disks in guest order. srv includes detached volumes in the backup without asking the guest to freeze them. Both replicas must be current and the witness connected. Use the same srv and runner build and the HA-aware guest helper. A legacy hook cannot authorize this operation.

The guest resumes writes before comparison and upload. Allow enough pool space for a complete rewrite. The backup timestamp marks the disk cut, when the read deadline starts. If publication is unconfirmed, keep the reported ID and follow the [HA recovery procedure](drbd-ha.md#ausfall-und-abbruchmatrix) before retrying.

On Thin, the first live backup reads every guest disk. On the same running VM, srv can compare the next cut with the confirmed local snapshots using `thin_delta`. It reads changed 4 MiB blocks, including blocks affected by discards. Each backup has its own complete index. A new owner, a guest restart, a missing matching reference or a full read at least seven days old requires another full scan. Only full scans train the read deadline. Thick and stopped HA guests always use full scans.

On Thin, the Primary can keep one inactive, read-only snapshot per disk across all stores. It consumes pool space as the guest overwrites data. Set `"incremental": false` on the store to skip retention on the next live capture. Thick keeps no reference. The runner can discard references under pool pressure or before a switch. Restores never need them. Do not activate, retag or delete these LVs manually: an unexpected descendant or identity change blocks HA operations.

Plan for a **30-minute first scan** on each host. After a confirmed scan lasting at least one second, srv remembers the logical bytes per second from cut through publication for seven days. The sample applies to the same host, pool, store UUID and destination type (local or remote). A new owner cannot use the previous owner's sample.

With a recent sample and a compatible runner, srv allows 30 to 120 minutes. It uses the slowest of the measured rate, the pool read limit and the destination limit (directory writes or SSH/S3 sends), adds 25% to the estimated time and rounds up to whole minutes. Without a sample or with an older runner, the window stays at 30 minutes. Progress never extends it.

If a known limit or measurement rules out completion, srv reports the required rate before running `dump_command` or freezing the guest. The scheduler waits five minutes before retrying the same blocked slot under unchanged conditions. An already published slot needs no new scan. To establish a first measurement for a large guest, back up a smaller HA guest on the same host and pool to the same store.

For scheduled live backups, configure `"freeze": true` and the same `--ha-v1` hook on both data hosts **before enabling HA**. Changing an existing policy or its hook changes the binding and can prevent a switch. Test the manual command first. A stopped owner can confirm an existing live slot, but cannot fill a new one. For a manual backup while stopped, omit `--freeze`. Policies without freeze still require a stopped owner for a new capture. The scheduler never starts or stops a guest.

`stop NAME` interrupts an upload. After a restart, srv checks outstanding publications under the store lock. It never resumes a partial disk stream or removes a stale S3 lock automatically. A confirmed slot follows the VM to its new owner. Restore tests and retention run separately without freezing the guest. A failed drill prevents expiration. In `backup schedule`, compare `tested-backup` (the capture time of the tested generation) with `restore-test` (when the test ran) and `last` (the newest upload).

For the first HA rollout, [test manual capture and rollback](drbd-ha.md#live-backups-im-labor-einführen-und-zurücknehmen) on a disposable VM before binding a scheduled policy. A restore test alone cannot establish guest bootability or application consistency. Keep the original host and its replica inaccessible to the recovery guest.

## Restore to a new VM

Configure the same store and key on the recovery host. Choose an unused name:

```sh
ssh srv backup restore ID mysql-recovery --store remote --wait
```

For an LVM root, specify a destination pool (`--storage fast`) or choose an image (`--storage btrfs`). srv imports a stopped VM with image data volumes by default. To move a restored data disk to a pool, add `--volume-storage db=fast`. Allow space for the staged images. [RAW targets](volumes.md#restore-to-a-specific-disk) require `--confirm-raw-overwrite` and destroy existing target contents. If placement fails after import, inspect the stopped VM and finish with `volume move`.

A renamed Tailnet VM uses host networking. Guest disks still contain the original credentials and application identities. Isolate the clone before booting it and check the recovered service before directing traffic to it.

`backup restore` restores disks only. To recover the dump, copy the store to a private directory on the recovery host. For encrypted stores, set `SRV_STORE_ENCRYPTION_KEY` to the original base64 `encryption_key` on that host. Leave it unset for plaintext stores.

```sh
umask 077
SRV_TRANSFER_STANDALONE=1 srv-store --extract-dump /recovery "$ID" > database.dump.tmp && mv database.dump.tmp database.dump
```

Wait for the command to succeed before importing the dump. A failed check can leave a partial file.

## Choose how to back up Btrfs images

For non-HA guests with a configured `store_id`, srv defaults to incremental reads for Btrfs and Thin. Without it, srv reads all disks in full. For HA, see [live backups on a DRBD Primary](#live-backups-on-a-drbd-primary). Upgrade the runner, backend and recovery tools on every participating host first. Test a restore before changing retention.

| `image_mode` | What srv reads | What the store keeps |
| --- | --- | --- |
| `full` (default without ID) | Entire image | desync chunks and index |
| `delta` (default with ID) | First the entire image, then changed 4 MiB blocks | desync chunks, complete index and verification hashes |

For `delta`, initialize the store as described below. Use a Btrfs filesystem for the instance directory and its parent, with Linux 6.0 or newer and btrfs-progs supporting `send --proto 2 --no-data`. The runner compares two read-only snapshots locally after thaw. No send stream goes to the store. Budget for old extents retained by one reference per disk and store plus a candidate during capture. After migration or loss of the local reference, expect a full read. A restore never needs that reference.

To stop comparing snapshots, let running jobs finish and set `"image_mode": "full"`. The hourly cleanup removes local image references for disabled or removed stores. Keep a valid stores file (use `{}` when retiring the last store). Old parts and new chunks coexist until retention removes unused objects, so allow space for both. The 256 MiB index limit covers about 5.33 TiB per disk with verification hashes or 6.4 TiB without them. Above the first limit srv falls back to full reads, above the second to parts. Dumps always use parts.

## Schedule backups and retention

Upgrade all readers, backends, runners, migration coordinators and SSH store helpers first. Stop the old timer and exclude old writers and cleanup jobs from this store. Use an SSH `full` role for policy maintenance. **Do not initialize a store until you have checked its mount or bucket prefix.** Initialization writes a random identity and protects the store from blanket expiration. It leaves existing generations intact.

1. Run `ssh srv backup init --store remote` once. On each backend add the returned UUID as `"store_id"` to the `remote` entry. Repeat the command to verify the same store on every host. A second independent local directory is not a shared store.
2. On Thin, the first run reads each disk in full and keeps a read-only local reference. Subsequent runs use `thin_delta` and read only the affected 4 MiB blocks, including discards. Set `"incremental": false` to disable this independently of Btrfs. Migration, missing references, invalid deltas or a seven-day-old full read can require another full scan. Check `source_bytes`, `uploaded_bytes` and `fallback` in `--json backup list NAME --store remote`.
3. Install `/etc/srv/backup-policies.json` as a private regular file (0600) on each backend. Its presence enables the scheduler. This example backs up normal VMs daily, captures `db` every six hours with the configured freeze hook and skips `scratch`. Orbs never participate.

```json
{
  "default": "daily",
  "policies": {
    "daily": {"store":"remote", "every_hours":24, "keep_days":30, "restore_test_days":7},
    "database": {"store":"remote", "every_hours":6, "keep_days":90, "restore_test_days":2, "freeze":true}
  },
  "overrides": {"db":"database", "scratch":"exclude"}
}
```

Run `ssh srv backup schedule` directly on the backend. The scheduler checks inventory about once a minute and processes one VM at a time. Slots start at multiples of `every_hours` since the Unix epoch. After downtime, srv catches up only the current slot. The store serializes publication per series and slot. A busy VM, uncertain ownership, cold disk, saved RAM or unmet volume or hook requirement can defer the backup. srv never stops a VM for this job. A configured dump runs for every new capture.

Schedule status and HA monitoring can see a new manifest before its restore test finishes. Neither provides an atomic snapshot. A later manual backup can block expiration without making the scheduled backup due again.

`ssh srv backup schedule --dry-run` checks replacement data and previews expiration. A scheduled restore test writes and rereads one temporary disk at a time, including the first run. Allow space for the largest disk in the service's temporary directory. The test does not boot a guest. Expiration requires a current successful test and a full check of the replacement. srv retains the newest generation, generations without the matching policy fingerprint and backups of VMs no longer scheduled. Check for retained history after changing policies. `purge` remains a separate administrative decision.

For ordinary VMs, srv groups maintenance by store and sweeps unused objects once per batch. For HA, srv locks one VM at a time so a planned handoff cannot overlap a restore test or cleanup. It verifies the runner before cleanup and checks local ownership and policy before each deletion. If store maintenance fails, srv retries it after 15 minutes or at the next slot, whichever comes first. A maintenance retry in the same slot skips the completed upload.

If a running VM requires a maintenance window or a live policy needs a running guest, srv can still test an existing backup. It waits five minutes before checking the same blocked slot again. A change of owner, guest state, policy or slot, or a pending publication journal for this series and store, bypasses that delay.

Migration requires both hosts to agree on the store identity, alias, policy and hooks. Each host uses its own credentials. Only a confirmed migration carries the series forward. A pending migration start grant defers scheduled capture. Restores and names reused after deletion start new series. When retrying a direct migration, repeat the original storage selection, including `--storage` if specified.

If confirmation was interrupted after source completion, keep the source record and retry `ssh srv migrate confirm-series NAME` on the source coordinator (or `migrate confirm-series SOURCE/NAME` through the original frontend). This checks both records without importing or starting the guest again.

To roll back scheduling, remove the policy file from all participating hosts and let active jobs finish. Set `incremental` to `false` and `image_mode` to `full` for future full captures. Keep compatible readers for v2 generations. Do not restart an older vacuum against this store.

### Legacy timer for unmanaged stores only

Set up a noninteractive SSH admin alias with a pinned host key for the timer user (root by default). Point `SRV_ADMIN` **directly at the srv backend** that hosts every VM in `BACKUP_VMS`. The example script does not pass `--host`, which `srv-front` requires for `restore-test` and `vacuum`. List at least one VM in `/etc/srv/offsite.env`:

```ini
SRV_ADMIN=srv
BACKUP_STORE=remote
BACKUP_VMS="mysql01 web01"
KEEP_DAYS=30
```

Add `FREEZE=--freeze` only if every listed VM supports it. From the repository root:

```sh
install -Dm755 contrib/backup/srv-offsite.sh /usr/local/libexec/srv-offsite.sh
install -m644 contrib/backup/srv-offsite.service contrib/backup/srv-offsite.timer /etc/systemd/system/
systemctl daemon-reload
systemctl start srv-offsite.service
systemctl enable --now srv-offsite.timer
```

The timer runs daily at 04:00 UTC with up to 15 minutes of jitter. It creates and restore-tests each backup in sequence, then runs vacuum. Any failure stops the run. Monitor `journalctl -u srv-offsite.service` and alert on failed runs.

**Retention applies to the whole store**, including VMs absent from the timer. Preview it with `ssh srv backup vacuum --store remote --keep-days 30 --dry-run --wait`. The minimum is seven days. Vacuum retains the newest generation per VM UUID even after deletion or name reuse, verifies the replacement before expiring older generations and removes unreferenced parts, indexes and chunks. Remove `--dry-run` to apply it.

**On versioned S3 buckets, `vacuum` and `purge` perform logical deletion.** S3 adds delete markers. srv does not delete version history. Previous versions remain recoverable through S3 and can still incur storage charges. To reclaim space, set a lifecycle rule on the backup prefix to expire **noncurrent versions** after your recovery window and clean up expired delete markers. Never apply age-based expiration to current objects.

## Delete all offsite backups for one VM

Unlike `vacuum`, `backup purge` can remove **the last generation** from srv. Treat this as irreversible: srv cannot restore a purged generation. It affects only the selected store and instance UUID. Local backups and backups of other VMs with the same name stay intact. Through the frontend, add `--host HOST` to each command.

As an admin, run `ssh srv backup list mysql01 --store remote`. If the name was reused, check which VM you intend to purge. Copy the **Instance UUID** from the last column (`instance_id` in JSON), not the backup ID from the first column. Replace `UUID` below and preview the deletion:

```sh
ssh srv backup purge --store remote --instance-id UUID --dry-run --wait
```

Check the backup IDs in `expired`. The object counts cover unreferenced objects in the store. Chunks still in use by other backups remain. The preview does not reserve the list: confirmation also deletes matching generations created since the preview.

If a purge stops after removing the manifests, retry it with the same UUID. Even when `expired` is empty, the command checks the whole store for unreferenced parts, indexes and chunks.

To proceed, replace `--dry-run` with `--confirm`:

```sh
ssh srv backup purge --store remote --instance-id UUID --confirm --wait
```

## Recover an interrupted operation

After an SSH disconnect, srv takes a new store lock and checks the exact manifest, sync and all referenced objects, including chunks inherited by an empty delta. It never resends the manifest. After a restart, `resolved HA publication` reports `published=true` for an exact match or `published=false` for confirmed absence. A missing index or chunk keeps the publication pending.

The journal alone cannot confirm a local Thin snapshot. Replaying a published slot skips capture. At the next new cut the runner discards any unconfirmed candidate and reads the disks in full. To [return to full scans](drbd-ha.md#live-backups-im-labor-einführen-und-zurücknehmen), set `"incremental": false` on both hosts. For an interrupted ownership transfer, follow [migration recovery](../getting-started/multi-host.md#interrupted-migrations) before allowing another writer.

Retry a busy VM or store later. After a crash or uncertain S3 write, the prefix may retain `.lock`. Stop all clients and timers sharing the prefix, confirm no requests are still in flight, then remove only that stale S3 object. Never remove a directory lock file while it may be held. List and verify the latest generation before retrying: an unlock error can follow a successful upload or import. Check for an existing stopped destination before repeating a restore.
