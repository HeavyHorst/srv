# Backup and restore

srv provides in-place backup and restore for VMs. This is useful for checkpointing VMs before risky changes and rolling them back when something goes wrong.

For individual VMs over SSH, in an S3 bucket or in a directory, see [VM backups with `--store`](offsite-backups.md).
For scheduled replication of all VMs and volumes to a separate host, see
[incremental host backups and restore tests](external-backups.md).

## Create a backup

```bash
ssh srv backup create demo
```

This saves the rootfs and all [included data volumes](volumes.md#choose-what-to-back-up), including detached disks, under `SRV_DATA_DIR/backups/demo/<backup-id>/`.

Stop the VM if any included disk uses `offline` or RAW. Images and LVM support online snapshots by default. Each disk is crash-consistent and may need journal replay. Writes can occur between the individual snapshots.

## List backups

```bash
ssh srv backup list demo
```

Each backup has a unique ID and timestamp.

## Delete a backup

```bash
ssh srv backup delete demo <backup-id>
```

This permanently removes the selected backup. The VM may be running or stopped.

## Restore from a backup

```bash
ssh srv restore demo <backup-id>
```

Stop the VM first. Restore replaces the rootfs and every saved volume by ID, including its attachment state. Disks added under other IDs and independent volume backup copies survive. Older rootfs-only backups leave all volumes untouched.

An admin must run `restore` if the VM has a managed root or any block volumes, even detached ones. srv restores managed disks to fresh LVs in their current pools. It releases RAW devices without writing to them unless an admin [selects and confirms a RAW target](volumes.md#restore-to-a-specific-disk).

Use `--storage fast` to change the root pool and `--volume-storage db=fast` to place a data volume. If you deleted a backed-up LV, specify its destination explicitly. Use `--volume-storage db=btrfs` to restore it as an image. Keep enough free space for the old and new disks until the restore commits.

## Full workflow

```bash
# Create and configure a VM
ssh srv new demo
ssh root@demo  # install packages, configure services

# Checkpoint before risky changes
ssh srv stop demo
ssh srv backup create demo
ssh srv start demo

# ... make changes that break things ...

# Reset to the checkpoint
ssh srv stop demo
ssh srv backup list demo
ssh srv restore demo <backup-id>
ssh srv start demo

# Verify the restore worked — the VM should be back to the checkpoint state
```

## Constraints

- **Restore requires stopped**: restoring onto a running VM is not supported
- **Stopped recommended for backup**: backing up a stopped VM produces a fully safe, clean-filesystem snapshot. Backups of running VMs are crash-consistent only
- **In-place only**: backups are tied to the original VM record. They cannot be restored onto a newly created VM that reuses the same name
- **Single host**: backups live on the same host. For cross-host migration, use [export/import](export-import-vm.md)

## Backup storage

Backups are stored under:

```
SRV_DATA_DIR/backups/<name>/<backup-id>/
```

Snapshots and reflinks share unchanged blocks. Monitor free space as the live disks diverge from their backups.
