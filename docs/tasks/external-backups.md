# Off-host backups and restore drills

Run `srv backup` locally on Linux. On a dedicated vault or recovery host without `srv-vm-runner`, run `export SRV_TRANSFER_STANDALONE=1` first. The [transfer limits](volumes.md#share-transfer-limits-between-pools) then apply per process. Upgrade the archive commands before enabling automatic uploads or remote VM restores on the source.

`ssh srv backup create NAME` still creates a local backup of one VM. The
[optional timers](../../contrib/backup/) use the same `srv` binary to back up
the whole host daily and test recovery weekly. Neither timer starts by default.

`srv backup run` requests `ssh srv snapshot create` on the active host. After
the barrier lifts, srv sends the sealed root and every disk component with
`btrfs send`. By default a full backup starts each chain of seven generations.
Set `--full-every 1` to always send a full backup. Incremental sends use `-p`
with the last acknowledged snapshot of the same source subvolume UUID. New or
replaced disks travel in full. Recovery needs the whole chain.

Legacy disks and included volumes travel in the root stream. The snapshot
already contains sparse `instances/NAME/volumes/ID/data.img` files for
captured RAW and LVM devices. The sender never opens live devices. A rewritten
image may transfer in full even when guest data changed very little.
Check [volume policies](volumes.md#choose-what-to-back-up) and
[host snapshot limits](host-snapshots.md) before enabling the timer.

The SHA-256 receipt covers the manifest, parent receipt and stream hashes,
including any application dump. The manifest publishes last. Only after
success does the source update its checkpoint and retire the preceding job
snapshot. Manual snapshots stay intact. Overlapping jobs fail rather than wait.

## Choose a destination

For the original SSH relay, pass a restricted vault alias to `run`. The vault
stores `backup.json`, `root.send`, disk streams and any application dump in
one directory per generation. Existing Btrfs archives, receipts and checkpoints
work without migration. Upgrade both endpoints before sending new manifests.

For direct uploads, pass an existing absolute directory (same format as the
relay) or the absolute path to a private JSON file as the last
argument to `run`. Use that same destination as `ARCHIVE` for list, verify,
maintenance and recovery. Keep the store outside the data tree and on storage
independent of the source. Dedicate an empty directory or S3 prefix to this
host. Never share it with VM backups or cold storage.

```sh
install -d -m 0700 /var/lib/srv-backup
srv backup run /var/lib/srv-backup /var/lib/srv srv /etc/srv/host-store.json
```

`/etc/srv/host-store.json` contains **one** store object, not a map of names.
Use mode 0600, owned by the backup operator, outside the snapshot. Keep
credentials off the command line and out of the srv service environment.
For an existing SSH server, use the [native SSH store](offsite-backups.md#use-an-ssh-store) with a dedicated host directory. Give the source an `append` key, recovery a `read` key and maintenance a `full` key. Use the same `ssh`, `store` and `encryption_key` in all three files, with different `identity_file` paths. Set `BACKUP_HOST=/etc/srv/host-store.json` on the source. The recovery and maintenance commands each take their own JSON path as `ARCHIVE`.

Keep the relay if the source must have **no read access** to old backups. Even an `append` client can read existing data. A relay alias continues to use `srv backup store`. Do not point an encrypted client at a plaintext archive. Start a fresh encrypted directory and retain the old archive and recovery configuration until the old backups expire.

For S3, supply a random 32-byte base64 encryption key and keep a copy offline.

```json
{
  "endpoint": "https://objects.example.org",
  "bucket": "backups",
  "region": "us-east-1",
  "prefix": "host-a",
  "access_key": "REPLACE",
  "secret_key": "REPLACE",
  "encryption_key": "REPLACE"
}
```

For a local object store, use `{"directory":"/backup/objects"}` with an optional
`encryption_key`. Always use the JSON file for this format. Protect
the filesystem and restrict the directory to the operator (0700). For S3 use
HTTPS and a service supporting conditional PUT. See [offsite backups](offsite-backups.md)
for lock recovery. Never remove `.lock` until all clients have stopped and
all pending operations have settled.

JSON destinations store the same send streams as ordered zstd parts.
`uploaded stream bytes` counts new parts, excluding metadata, protocol overhead
and downloads. The source reads back the parent chain and new streams. Budget
for that traffic, or use the SSH relay to keep verification on the vault.

After an interrupted object upload, `srv backup prune-orphans STORE_JSON`
removes unreferenced parts under the store lock. It requires maintenance access.
Use `maintain --apply` for regular retention and restore tests.

## Configure two independent hosts

Install matching `srv` binaries at `/usr/local/bin/srv` and OpenSSH on both
hosts. The source and recovery host need `btrfs-progs` (tested with 6.14).
The upload account only writes ordinary files. It needs neither Btrfs nor root.

1. For the optional SSH relay only, on a host outside the source failure domain,
   prepare encrypted storage with space for full backups. Create a dedicated
   unprivileged account and a private directory `/backup/srv-a` (0700, owned
   by that account, no symlinks). Use a separate directory and key per source.
   Configure its upload key in `authorized_keys` with this prefix, followed by
   the public key on the same line:

   ```text
   restrict,command="SRV_TRANSFER_STANDALONE=1 /usr/local/bin/srv backup store /backup/srv-a"
   ```

   Do not grant the SSH key shell, readback or deletion access. Keep software
   and account configuration outside the writable archive. Monitor free space,
   use quotas and retain protected offline copies under separate administration.
   SSH encrypts transport only. Both endpoints and the source streams must be
   trusted; the receipt is not a signature.
2. On the source, configure root's SSH aliases `srv` (admin on this srv) and
   optionally `srv-vault` (restricted upload account on the independent host). Use distinct
   keys, `IdentitiesOnly yes`, and verify and pin both host keys out of band.
   Use a root-only `/etc/srv/backup.env` (0600) with the actual absolute data
   path, without symlinks:

   ```ini
   SRV_DATA_DIR=/var/lib/srv
   SRV_ADMIN=srv
   BACKUP_HOST=/etc/srv/host-store.json
   BACKUP_ARGS="--full-every 7"
   ```

3. Install only on the active source. First test with disposable guests and a
   test destination. Starting the service creates a snapshot and transfers data.

   ```sh
   install -m 0644 contrib/backup/srv-backup.service contrib/backup/srv-backup.timer /etc/systemd/system/
   systemctl daemon-reload
   systemctl start srv-backup.service
   journalctl -u srv-backup.service
   srv backup status /var/lib/srv-backup
   ```

   Save each `stored ID RECEIPT` line in an independent, access-controlled log
   that survives loss of the source. After a successful restore drill, opt in
   with `systemctl enable --now srv-backup.timer` (daily 02:00 UTC plus up to
   15 minutes, missed runs catch up). Disable with `systemctl disable --now
   srv-backup.timer` before switching hosts. The timer won't start a second
   instance of the same running service. Allow for transfer plus reread within
   the eight-hour timeout. Alert on unit failure and missing daily receipts.

For SSH relay set `BACKUP_HOST=srv-vault` or run `srv backup run /var/lib/srv-backup /var/lib/srv srv srv-vault`.
Use the same private state directory that systemd created, outside the data tree.

If the local base snapshot is gone, srv starts a full chain. If the archive
lacks a parent, the incremental run fails and leaves the checkpoint unchanged.
This can happen when you point an existing JSON file at a fresh store: the
checkpoint tracks the file path, not its contents. Check the destination and
investigate missing data before forcing one full run with `--full-every 1`.
That starts a new chain but does not repair old ones. Missing parent manifests
block retention until you restore the chain or move it and all its dependents
out of the archive.

## Copy a restore point to an object store

This is optional. To start a new chain from an existing restore point, use a
fresh, isolated Btrfs filesystem. Only receive trusted streams. Supply the
receipt from the independent log and keep all parents available. Import the
read-only received components, not the writable `data` clone:

```sh
set -eu
srv backup restore /old "$ID" "$OLD_RECEIPT" /mnt/drill/legacy
srv backup import-bundle "$STORE_JSON" "/mnt/drill/legacy/$ID" "/old/$ID/backup.json"
# Record the new receipt from the stored line, then check the imported point.
srv backup verify "$STORE_JSON" "$ID" "$NEW_RECEIPT"
srv backup restore-test "$STORE_JSON" "$ID" "$NEW_RECEIPT" /mnt/second-drill
```

The original snapshot date still governs retention. Keep the old archive
until you have tested recovery of every point you need.

## Admin commands over SSH

The [SSH API](../reference/ssh-commands.md#external-backups-admin-only) uses
OpenSSH as the `srv` service user. Enable only the roles this host needs in
`/etc/srv/srv.env`. Restart `srv` after changing the environment. Callers must
be in `SRV_ADMIN_USERS` and, when set, `SRV_ALLOWED_USERS`.

```ini
SRV_BACKUP_SOURCE=backup-source
SRV_BACKUP_RECOVERY=backup-reader
SRV_BACKUP_MAINTENANCE=backup-maintainer
```

Define those aliases in `/etc/ssh/ssh_config.d/srv-backups.conf`. Use a
different private key for each role, readable only by the service account,
outside the data tree and `/home`. Pin the host keys independently. Example:

```sshconfig
Host backup-source
    HostName 127.0.0.1
    IdentityFile /etc/srv/keys/source
Host backup-reader
    IdentityFile /etc/srv/keys/recovery
Host backup-maintainer
    IdentityFile /etc/srv/keys/maintenance
Host backup-reader backup-maintainer
    HostName recovery.example.org
Host backup-source backup-reader backup-maintainer
    User root
    IdentitiesOnly yes
    UserKnownHostsFile /etc/srv/backup-known-hosts
```

On the active source, restrict the first public key in root's `authorized_keys`
to the following command. Append the public key on the same line. Use the
same paths, aliases and options as the timer, including any `--hook PATH`
before the state directory. The source needs its own OpenSSH server for this
loopback connection, separate from srv's tailnet listener.

```text
restrict,command="/usr/local/bin/srv backup admin-source /var/lib/srv-backup /var/lib/srv srv /etc/srv/host-store.json"
```

On the trusted recovery host, restrict each public key separately. The reader
can export **any VM** in this archive. The optional maintenance key allows
deletion under the configured retention policy. Leave it off production hosts
if only the recovery timer should prune backups. Never reuse the upload key.
Use the isolated scratch filesystem described below. Replace `/backup/srv-a`
in these and subsequent examples with the private store configuration path
when using a JSON destination. SSH callers cannot supply store paths.

```text
restrict,command="SRV_TRANSFER_STANDALONE=1 /usr/local/bin/srv backup admin-recovery /backup/srv-a /scratch"
restrict,command="SRV_TRANSFER_STANDALONE=1 /usr/local/bin/srv backup admin-maintenance --keep-daily 7 --keep-weekly 4 --keep-monthly 12 /backup/srv-a /scratch"
```

## Recover one VM

Choose a generation with `ssh srv external-backup list`. Compare its receipt
with the independent log before use. On a replacement host, configure the reader
for the original archive. The source need not be online.

```sh
ssh srv external-backup restore-vm "$ID" "$RECEIPT" mysql01
ssh srv inspect mysql01
ssh srv volume list mysql01
```

srv verifies the chain and reconstructs the shared root
(including all volume files) and the selected VM's disk
on scratch. Only the selected VM travels to the target. It keeps its name,
owner, root disk, included attached and detached volumes and their local backup slots.
Append `--volume-storage data=fast` to [place a recovered disk on LVM](volumes.md#restore-to-a-specific-disk).
The target must have a compatible image. For pooled memory, append `--pool POOL`
or `--fixed-memory`. The VM imports stopped. Review the target's restart and
shutdown policies and make sure the original VM cannot start before booting
the copy. Both disks may contain the same network identity as the original.

If the name is taken, use a clean host or save a portable artifact for later.
Check the command's exit status before using the file. Full host recovery stays
local so the API never accepts a filesystem destination.

```sh
umask 077
ssh -T srv external-backup export-vm "$ID" "$RECEIPT" mysql01 > mysql01.tar.zst
# Alternatively, on the recovery host without the srv API:
srv backup export-vm /backup/srv-a "$ID" "$RECEIPT" /scratch mysql01 > recovered.tar.zst
```

## Optional application dump

Running guests are crash-consistent per disk only. Stop or quiesce writers
throughout capture if the root disk and data volumes must agree.
The job runs one trusted,
root-owned executable **after** capture, outside the srv barrier. It must emit
one nonempty binary dump on stdout, diagnostics only on stderr, and fail with
a nonzero status on any error. A failed or empty dump prevents publication.
The dump has its own transaction time. Stop application writes throughout the
capture and dump if they must agree. Multiple databases need their own
consistency strategy and a hook that packages the dumps together.

For PostgreSQL install `postgresql-client` and the [example hook](../../contrib/backup/postgres-dump.sh)
as `/usr/local/libexec/postgres-dump.sh` (0700). Configure root's
`~/.pg_service.conf` entry `[orders]` with host, database, user and verified
TLS, and `~/.pgpass` (0600). Set in `backup.env`:

```ini
BACKUP_ARGS="--hook /usr/local/libexec/postgres-dump.sh"
```

This dumps one database, not cluster roles, configuration or WAL for
point-in-time recovery. Back those up separately as needed.

## Test recovery before deleting backups

Run maintenance only on an isolated recovery system with a disposable Btrfs
filesystem. Recovery runs as root and trusts the archive and its producers.
If you cannot trust them, leave the timer disabled. Keep independent offline
copies. Allow space for the received chain and application dump. JSON destinations
also need temporary space for the chain's uncompressed streams.

```sh
srv backup list /backup/srv-a
srv backup maintain /backup/srv-a /mnt/drill
```

The second command previews the IDs that would expire. By default srv keeps
the newest point in each of the last 7 populated UTC days, 4 ISO weeks and
12 months, plus all parents needed by those points. A count of zero disables
one interval. At least one interval must remain positive.

With `--apply`, srv verifies the newest generation, restores it to a private
temporary directory, checks the disks, volumes and SQLite database, then
removes the test tree. If any of these steps fail, no backup expires. Otherwise
srv removes expired generations and unreferenced parts under the same archive
lock. On versioned S3 buckets, `maintain --apply` and `prune-orphans` add
delete markers. Set a [lifecycle policy for noncurrent versions](offsite-backups.md#schedule-backups-and-retention)
to reclaim space. The drill does not boot guests or import application dumps.
Test those separately.

For automatic maintenance, set `/etc/srv/backup-maintain.env` (root, 0600):

```ini
SRV_TRANSFER_STANDALONE=1
ARCHIVE=/backup/srv-a
SCRATCH=/mnt/drill
RETENTION="--keep-daily 7 --keep-weekly 4 --keep-monthly 12"
```

Install the weekly timer only after a manual recovery test. It runs Sundays
at 12:00 UTC with `--apply`. Monitor `srv-backup-maintain.service` for failure
and the `restore-tested` receipt. Avoid overlap with uploads, including catch-up
runs after a reboot.

```sh
install -m 0644 contrib/backup/srv-backup-maintain.service contrib/backup/srv-backup-maintain.timer /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now srv-backup-maintain.timer
```

## Verify and restore offline

Stop all writers and copy the whole archive to a private `/recovery` directory
on an isolated host. For an object store, include `srv-store-v1`, manifests
and parts. Pass a private JSON file with `directory` set to `/recovery` and
the original `encryption_key` if configured, instead of the directory path.
Get `ID` and `RECEIPT` from the independent log. Use a disposable Btrfs mount
at `/mnt/drill`, mounted at its top level with no competing writers. Btrfs
resolves incremental parents across the entire filesystem. Never receive
untrusted streams or use the source filesystem for drills.

```sh
set -eu
bundle=/mnt/drill/trial
srv backup verify /recovery "$ID" "$RECEIPT"
srv backup restore-test /recovery "$ID" "$RECEIPT" /mnt/drill
srv backup restore /recovery "$ID" "$RECEIPT" /mnt/drill/trial
```

`verify` also works on the archive host. `restore` checks every stream against
the chain of receipts before `btrfs receive`, checks received UUIDs and
rebuilds `trial/data` with writable instance disks, immutable template,
backup and image-base disks and a fresh `.snapshots`. It checks component
images and SQLite `integrity_check` before publishing. The optional dump is
`trial/database.dump`. No service starts and no live tree is replaced.
Compare fixture checksums including legacy images and volumes, then follow
the [offline cutover steps](host-snapshots.md#restore-offline) on the isolated
host. Restore external configuration separately, preserve absolute paths,
boot test guests without duplicate network identities and check applications.

For the PostgreSQL example, use an isolated test cluster with required roles
and extensions. Require the dump and compare business data to a known marker:

```sh
pg_restore --list "$bundle/database.dump" >/dev/null
createdb orders_drill
pg_restore --exit-on-error --single-transaction -d orders_drill "$bundle/database.dump"
psql -X -v ON_ERROR_STOP=1 -d orders_drill -c 'SELECT count(*) FROM orders;'
```

Record the ID, receipt, recovered marker, guest health and elapsed recovery
time. A missing acknowledgement or final sync failure may leave a published
manifest; treat it as unconfirmed. Inspect both hosts before retrying with
a fresh snapshot. Inspect abandoned local snapshots and `.srv-restore-*` directories
after a crash. Do not remove the active checkpoint's local snapshot.
Follow [Btrfs cleanup guidance](host-snapshots.md#retention-failures-and-confidential-data)
for local and recovery subvolumes.

Run `go test ./internal/hostbackup` for local tests. The QEMU Btrfs suite
also exercises full and incremental sends, corrupted parent streams, retention and
byte-for-byte recovery on two filesystems with a simulated SSH transport.

For a two-host test with real SSH, use the separate `backup` mode. It needs
nested KVM, OpenSSH client and server tools, a static BusyBox, `mkfs.ext4`,
`mkfs.btrfs`, `zstd`, `losetup`, and the static `versitygw` binary on PATH
(see `test/qemu/ci-setup.sh` for the pinned version). Supply an outer kernel
with loop-device support, a matching `jailer` alongside the `--firecracker`
binary and a Firecracker guest kernel with virtio-mmio and ext4 built in.
The vault runs the native SSH helper and an S3 gateway. The test checks an unchanged VM on S3 and a single changed RAW chunk over SSH. It boots both restored copies and checks the disk hash after a Btrfs cold offload and hydration.
The two QEMU hosts communicate over an isolated link. After a full backup,
Firecracker writes a random marker to both disks. The test cuts the next SSH
upload after 1 MiB, then fills the disposable vault so the next write runs out
of space. After each failure it checks that the source checkpoint is unchanged,
the vault still verifies the original backup and no partial generation appears.
Once space is available, the source retries. The SSH API verifies the new
generation, tests recovery, runs maintenance and refuses to replace
the existing VM. After simulated local loss, it restores the VM and boots it
to check both markers. The test also checks that a second direct host backup over SSH or S3
does not re-upload a 16 MiB random payload. The source then powers off. The
vault restores the incremental generation and imports its received snapshots
and dump into a new object store. It restores that standalone full backup on
a separate Btrfs filesystem, compares the dump, checks the payload by SHA-256
and boots Firecracker directly to check both markers.

```sh
python3 test/qemu/run.py backup --kernel "$QEMU_KERNEL" --modules "$MODULE_DIR" \
  --busybox /usr/bin/busybox --firecracker "$FIRECRACKER" --guest-kernel "$VMLINUX"
```
