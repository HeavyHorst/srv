# Off-host backups and restore drills

Run `srv backup` locally on Linux. It works without starting another daemon.
`ssh srv backup create NAME` still creates a local backup of one VM. The
[optional timers](../../contrib/backup/) use the same `srv` binary to back up
the whole host daily and test recovery weekly. Neither timer starts by default.

`srv backup run` requests `ssh srv snapshot create` on the active host. Once
the snapshot barrier lifts, it sends the read-only bundle over SSH. The first
run sends a full backup. By default six incremental runs follow, then another
full backup. `--full-every 1` forces a full backup. Each incremental stream
uses `btrfs send -p` against the last acknowledged snapshot of the same source
subvolume UUID. New or replaced disks travel in full. Volumes and legacy disks
travel in `root.send`. See [host snapshot limits](host-snapshots.md) for cold
disks, guest consistency and excluded host configuration.

The vault stores `backup.json`, streams and any database dump as private files.
It rereads the files and checks a SHA-256 receipt covering the manifest, parent
receipt and file hashes. It syncs and publishes the directory before replying.
Only then does the source save its new checkpoint and remove the preceding
job snapshot. Manual snapshots stay intact. Each side locks its own directory;
overlapping jobs fail rather than wait.

## Configure two independent hosts

Install matching `srv` binaries at `/usr/local/bin/srv` and OpenSSH on both
hosts. The source and recovery host need `btrfs-progs` (tested with 6.14).
The upload account only writes ordinary files. It needs neither Btrfs nor root.

1. On a separate host outside the source storage and DRBD failure domain,
   prepare encrypted storage with space for full backups. Create a dedicated
   unprivileged account and a private directory `/backup/srv-a` (0700, owned
   by that account, no symlinks). Use a separate directory and key per source.
   Configure its upload key in `authorized_keys` with this prefix, followed by
   the public key on the same line:

   ```text
   restrict,command="/usr/local/bin/srv backup store /backup/srv-a"
   ```

   Do not grant the uploader shell, readback or deletion access. Keep software
   and account configuration outside the writable archive. Monitor free space,
   use quotas and retain protected offline copies under separate administration.
   SSH encrypts transport only. Both endpoints and the source streams must be
   trusted; the receipt is not a signature.
2. On the source, configure root's SSH aliases `srv` (admin on this srv) and
   `srv-vault` (restricted upload account on the independent host). Use distinct
   keys, `IdentitiesOnly yes`, and verify and pin both host keys out of band.
   Use a root-only `/etc/srv/backup.env` (0600) with the actual absolute data
   path, without symlinks:

   ```ini
   SRV_DATA_DIR=/var/lib/srv
   SRV_ADMIN=srv
   BACKUP_HOST=srv-vault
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

For a manual run use `srv backup run /var/lib/srv-backup /var/lib/srv srv srv-vault`.
Use the same private state directory that systemd created, outside the data tree.
If the local base disappeared, srv starts a full chain. If the vault lost a
parent, investigate first, then force a new full backup with `--full-every 1`.
Incomplete older chains block retention until an administrator repairs or moves
them out of the archive together with their dependents.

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
restrict,command="/usr/local/bin/srv backup admin-source /var/lib/srv-backup /var/lib/srv srv srv-vault"
```

On the trusted recovery host, restrict each public key separately. The reader
can export **any VM** in this archive. The optional maintenance key allows
deletion under the configured retention policy. Leave it off production hosts
if only the recovery timer should prune backups. Never reuse the upload key.
Use the isolated scratch filesystem described below. Keep the archive and
its producers trusted: `btrfs receive` runs as root.

```text
restrict,command="/usr/local/bin/srv backup admin-recovery /backup/srv-a /scratch"
restrict,command="/usr/local/bin/srv backup admin-maintenance --keep-daily 7 --keep-weekly 4 --keep-monthly 12 /backup/srv-a /scratch"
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

srv checks every generation back to the full backup. It receives the shared
root streams (including all volume files) and the selected VM's disk lineage
on scratch. Only the selected VM travels to the target. It keeps its name,
owner, root disk, attached and detached volumes and their local backup slots.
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
BACKUP_ARGS="--full-every 7 --hook /usr/local/libexec/postgres-dump.sh"
```

This dumps one database, not cluster roles, configuration or WAL for
point-in-time recovery. Back those up separately as needed.

## Test recovery before deleting backups

Run maintenance only on an isolated, trusted recovery system with exclusive
access to the archive and a separate disposable Btrfs filesystem mounted at
its top level. **Never receive untrusted Btrfs streams as root.** Maintenance
trusts the local archive and its producers. If you cannot trust them, leave
the timer disabled. Keep independent offline copies. Allow space for the
whole received chain and the reconstructed tree.

```sh
srv backup list /backup/srv-a
srv backup maintain /backup/srv-a /mnt/drill
```

The second command previews the IDs that would expire. By default srv keeps
the newest point in each of the last 7 populated UTC days, 4 ISO weeks and
12 months, plus every ancestor those points need. A count of zero disables
one interval. At least one interval must remain positive.

With `--apply`, srv verifies the latest chain, restores it to a private
temporary directory, checks the disks, volumes and SQLite database, then
removes the test tree. If any of these steps fail, no backup expires. Otherwise
srv removes expired generations newest first. This drill does not boot guests
or import application dumps. Test those separately.

For automatic maintenance, set `/etc/srv/backup-maintain.env` (root, 0600):

```ini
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

At setup, after changes and regularly, copy the selected generation and **all
its parents** (follow `parent=` in `srv backup list` back to depth 0) into a
private `/recovery` directory on an isolated host. Keep the generation directory
names unchanged. Get `ID` and `RECEIPT` from the
independent log. Keep inputs immutable during verification and recovery.
Use a fresh disposable Btrfs filesystem mounted at its top level at `/mnt/drill`
with no competing writers. Never receive untrusted streams as root.

```sh
set -eu
bundle=/recovery/$ID
srv backup verify /recovery "$ID" "$RECEIPT"
srv backup restore-test /recovery "$ID" "$RECEIPT" /mnt/drill
srv backup restore /recovery "$ID" "$RECEIPT" /mnt/drill/trial
```

`verify` also works on the archive host. `restore` repeats verification,
receives each stream, checks **Received UUID** and read-only status, and
rebuilds `trial/data` with writable instance disks, immutable template,
backup and image-base disks and a fresh `.snapshots`. It checks component
images and SQLite `integrity_check` before publishing. Received read-only
copies remain beside `data`. No service starts and no live tree is replaced.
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
directory; treat it as unconfirmed. Never restore `.incomplete-*`. Inspect
both hosts before retrying with a fresh snapshot. Inspect abandoned local
snapshots and any `.incomplete-*`, `.expired-*` or `.srv-restore-*` directories
after a crash. Do not remove the active checkpoint's local snapshot.
Follow [Btrfs cleanup guidance](host-snapshots.md#retention-failures-and-confidential-data)
for local and recovery subvolumes.

Run `go test ./internal/hostbackup` for local tests. The QEMU Btrfs suite
also exercises full and incremental streams, corrupted parents, retention and
byte-for-byte recovery on two filesystems with a simulated SSH transport.

For a two-host test with real SSH, use the separate `backup` mode. It needs
nested KVM, OpenSSH client and server tools, a static BusyBox, `mkfs.ext4`,
`mkfs.btrfs` and a Firecracker guest kernel with virtio-mmio and ext4 built in.
The two QEMU hosts communicate over an isolated link. After a full backup,
Firecracker writes a random marker to both disks. The test cuts the next SSH
upload after 1 MiB, then fills the disposable vault so the next write runs out
of space. After each failure it checks that the source checkpoint is unchanged,
the vault still verifies the original backup and no partial upload remains.
Once space is available, the source retries from the original base. The SSH
API verifies the chain, tests recovery, runs maintenance and refuses to replace
the existing VM. After simulated local loss, it restores the VM and boots it
to check both markers. The source then powers off. The vault restores the
chain, checks a 16 MiB payload by SHA-256 and
boots Firecracker directly to check both markers. This skips the srv VM runner.

```sh
python3 test/qemu/run.py backup --kernel "$QEMU_KERNEL" --modules "$MODULE_DIR" \
  --busybox /usr/bin/busybox --firecracker "$FIRECRACKER" --guest-kernel "$VMLINUX"
```
