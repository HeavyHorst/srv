# Firecracker recovery after DRBD primary loss

Run from the repository root on x86-64 with nested virtualization and access
to `/dev/kvm`. Both QEMU hosts use KVM, two vCPUs and 1536 MiB each. They have
separate temporary raw disks and a private virtio-net link over a Unix socket.
Only the disposable hosts load DRBD and format block devices.

See [ci-setup.sh](ci-setup.sh) for the Debian 12 packages and DRBD 9.2.16
module build. Run that script only inside a disposable container.
The outer kernel needs `kvm_amd` or `kvm_intel`. With extracted packages,
place the three built modules in `$root/lib/modules/$release/updates/`, run
`depmod -b "$root" "$release"` and put the extracted tools on `PATH`.
Do not load the modules on the runner. Supply a static Firecracker binary and
an uncompressed guest vmlinux with built-in ext4, devtmpfs and virtio-mmio.

```sh
python3 test/qemu/run.py drbd-vm --kernel "$QEMU_KERNEL" --modules "$MODULE_DIR" \
  --busybox /bin/busybox --firecracker "$FIRECRACKER" \
  --guest-kernel "$VMLINUX_A" --logs /tmp/srv-drbd-vm-logs
```

The test waits for DRBD protocol C replication to reach `Established` with
both disks `UpToDate`. Host A starts Firecracker on an ext4 image stored on
Btrfs on `/dev/drbd0`. Inside Firecracker, SQLite continuously commits random
UUIDs with WAL and `synchronous=FULL`. The guest prints an ACK after each
commit. The driver records these outside both hosts.

After 16 ACKs, the driver kills A without stopping the writer. **Peer loss
alone does not authorize promotion.** The driver must reap A with `SIGKILL`
and B must report the disconnect while still secondary and unmounted. Only
then does the driver authorize B to promote without force and boot from its
replica. The only forced promotion is the initial bootstrap of two blank disks.

`PASS` requires the recovered guest to pass SQLite's integrity check, return
every acknowledged UUID in order, and commit another write. A commit can
reach disk before its ACK reaches the driver, so extra trailing rows are valid.
`--logs` preserves `a.log` and `b.log` even on failure. This tests a single
host crash and cold boot, not simultaneous power loss, production fencing,
automatic failover or recovery of VM memory.
