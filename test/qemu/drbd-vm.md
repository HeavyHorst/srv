# HA runner boot and Firecracker recovery after DRBD primary loss

Run from the repository root on x86-64 with nested virtualization and access
to `/dev/kvm`. Each QEMU host uses KVM, two vCPUs and 1536 MiB. Three-node
cases include a diskless witness. The hosts communicate over
private virtio-net links backed by Unix sockets.
Only the disposable hosts load DRBD and format block devices.

See [ci-setup.sh](ci-setup.sh) for the Debian 12 packages and DRBD 9.2.16
module build. Run that script only inside a disposable container.
The outer kernel needs `kvm_amd` or `kvm_intel`. With extracted packages,
place the three built modules in `$root/lib/modules/$release/updates/`, run
`depmod -b "$root" "$release"` and put the extracted tools on `PATH`.
Do not load the modules on the runner. Supply the patched static Firecracker
binary with its matching `jailer` alongside it and an uncompressed guest
vmlinux with built-in ext4, devtmpfs, virtio-pci and virtio-mmio.

```sh
python3 test/qemu/run.py drbd-vm --kernel "$QEMU_KERNEL" --modules "$MODULE_DIR" \
  --busybox /bin/busybox --firecracker "$FIRECRACKER" \
  --guest-kernel "$VMLINUX_A" --logs /tmp/srv-drbd-vm-logs
```

## Runner round trip

The three-node test drives the production runner's HTTP handlers in process.
After `owned`, `/vm/start-ha-v1` launches a jailed Firecracker VM. Its guest
writes a fresh token to the root and both attached data disks, syncs and
acknowledges it over serial. A fourth disk must stay detached. The runner must
reject `restore` while the guest is running. After `/vm/stop`, the test checks
the writes on DRBD and compares all four restored local disks byte for byte.
`retire` and `purge` run on the witness, then B, then A.

The test also replays bootstrap, attempts local starts from a stale instance
identity and substitutes an LV with the same name, size and tags before purge.
A fresh three-node set hits a file size limit after restoring 4 MiB. Reopening
the runner twice must leave the start fence, primary and replicas intact.
The TCG `drbd-runner` suite runs these checks with host writes instead of
Firecracker. See `runner-*.log` in `--logs`.

## Crash and takeover

Both direct Firecracker cases wait for DRBD protocol C replication to reach `Established` with
all data replicas `UpToDate`.

1. Two hosts: Firecracker uses an ext4 image on Btrfs on `/dev/drbd0`.
2. Two data hosts and a diskless witness: Firecracker opens `/dev/drbd0`
   and `/dev/drbd1` directly. The guest writes a random marker on the ext4
   root and mounts the second ext4 disk at `/data` for SQLite. Host B must
   have quorum and current local data for **both** volumes before promotion.
   The witness stays secondary. Only the test driver authorizes the takeover.

Inside Firecracker, SQLite continuously commits random
UUIDs with WAL and `synchronous=FULL`. The guest prints an ACK after each
commit. The driver records these outside both hosts.

The driver builds `srv-fence` with Go on the test runner. Its test-only
probe checks the QEMU PID before booting the writer and after reaping A.
These processes have no restart supervisor. A PID check cannot establish
the power or restart policy of a physical host.

After 16 ACKs, the driver kills A without stopping the writer. **Peer loss
alone does not authorize promotion.** The driver must reap A with `SIGKILL`
and B must report the disconnect while still secondary and unmounted. Only
then does the driver authorize B to promote without force and boot from its
replica. Only the initial bootstrap of blank test devices uses `--force`.

`PASS` requires the recovered guest to pass SQLite's integrity check, return
every acknowledged UUID in order, and commit another write. A commit can
reach disk before its ACK reaches the driver, so extra trailing rows are valid.
The second case also compares the root marker before and after the crash.
`--logs` preserves `a.log`, `b.log` and the `quorum-*.log` files even on
failure. This tests a single
host crash and cold boot, not simultaneous power loss, production fencing,
automatic failover or recovery of VM memory.
