# VM data volumes

A volume is an extra writable disk owned by one VM. The VM owner or an admin can list volumes while the VM runs. Stop the VM before any change. The runner must confirm that the VM is idle. Saved RAM, unfinished migrations and pending recovery can block changes. Native Orbs do not support volumes.

## Add a disk

```bash
ssh srv stop demo
ssh srv volume create demo projects --size 20GiB
ssh srv volume list demo
ssh srv start demo
```

`create` formats a sparse file with `mkfs.ext4` and attaches it for the next boot. A bare size means MiB. The minimum is 16 MiB and the size must be a multiple of 512 bytes. IDs match `^[a-z][a-z0-9-]{0,30}$`. You can attach up to eight volumes per VM.

Inside the guest, run `lsblk -f` to identify the new ext4 filesystem. Mount it by UUID, for example with `mount UUID=<uuid> /mnt/projects` after creating the mount point. Don't format it again. The host never mounts the guest filesystem. The runner orders volumes by ID, so device names can change when you attach or detach another disk. Use `nofail` for optional entries in `/etc/fstab`.

## Back up and restore

```bash
ssh srv stop demo
ssh srv volume backup demo projects
ssh srv volume list demo
# Later, with demo stopped:
ssh srv volume restore demo projects
```

Each volume has **one local backup**. Another `backup` replaces that copy. `restore` replaces the current disk contents and keeps the backup. Neither command changes the attachment state. Both stage a reflink before replacing the destination. If a sync error occurs after replacement, check the result before retrying.

A [VM backup](backup-and-restore.md) saves the system disk and all attached and detached volumes. Restoring it replaces the contents and attachment state of each saved ID, even if you deleted and reused that ID. It recreates missing volumes and keeps volumes added under new IDs. It leaves each independent `volume backup` copy alone. A kernel rollback does not rewind the data volumes.

A [host snapshot](host-snapshots.md) captures the volume images, their local backups and attachment markers in the data-root snapshot. Both kinds of backup capture disks separately. Stop the VM first if the data must match the rootfs at the same point in time.

## Move or suspend a VM

[Export and import](export-import-vm.md) and [offline migration](../getting-started/multi-host.md) carry all volumes, including detached disks and their local backup copies. Upgrade the destination first. Older readers reject the new archive version. Historical VM backups stay on the source host.

You can save RAM with volumes attached. Resume requires the same attached disks in the same order. If a disk changed while the VM was suspended, srv refuses to load the saved RAM.

## Detach or delete

```bash
# With demo stopped:
ssh srv volume detach demo projects
ssh srv volume attach demo projects

# To permanently remove both the disk and its local backup:
ssh srv volume detach demo projects
ssh srv volume delete demo projects --confirm
```

Detaching leaves the disk with its VM. Ordinary VM deletion still requires you to remove all volumes explicitly. After a completed migration you can delete the fenced source VM and its volume copies together.

If a host crash leaves an unexpected staging file or directory, srv refuses to use the volume tree. Have an administrator inspect the instance directory offline and preserve both images before resolving incomplete operations.
