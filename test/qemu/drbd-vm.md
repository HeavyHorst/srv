# HA runner boot and Firecracker recovery after DRBD primary loss

Run from the repository root on x86-64 with nested virtualization and access
to `/dev/kvm`. Each QEMU host uses KVM, two vCPUs and 1536 MiB. Three-node
cases include a diskless witness. The hosts communicate over
private virtio-net links backed by Unix sockets.
Only the disposable hosts load DRBD and format block devices.

See [ci-setup.sh](ci-setup.sh) for the Debian 12 packages and DRBD 9.2.21
module build. Run that script only inside a disposable container.
The outer kernel needs `kvm_amd` or `kvm_intel`. With extracted packages,
place `drbd.ko`, `drbd_transport_tcp.ko` and, if built, `handshake.ko` in
`$root/lib/modules/$release/updates/`, run
`depmod -b "$root" "$release"` and put the extracted tools on `PATH`.
Do not load the modules on the runner. Supply the patched static Firecracker
binary with its matching `jailer` alongside it and an uncompressed guest
vmlinux with built-in ext4, devtmpfs, virtio-pci and virtio-mmio.

```sh
python3 test/qemu/run.py drbd-vm --kernel "$QEMU_KERNEL" --modules "$MODULE_DIR" \
  --busybox /bin/busybox --firecracker "$FIRECRACKER" \
  --guest-kernel "$VMLINUX_A" --logs /tmp/srv-drbd-vm-logs
```

## Live rejoin pilot

Append `--live-rejoin 0` to the command above to run the isolated fault
matrix instead of the regular suite. Use `--live-rejoin 5` to follow it with
five rounds of four measurements each. Keep the serial logs. The pilot needs
DRBD 9.2.21 and a static BusyBox with `blkdiscard`. The regular suite
exercises live rejoin through the runner API in `live-owner`. The SSH
command still requires a stopped guest.

The driver kills and reaps the original QEMU owner before normal promotion
in both directions. The old host reuses its two disks with no connections.
The driver checks effective conflict options and feeds real `get-gi` output
and dirty counts into `CheckHALineage`. A guest commits a random token to
both ext4 journals, overwrites hot blocks and reports each commit after two
`fsync` calls. The observer checks progress between samples of `SyncSource`
and `SyncTarget`, then compares the two devices by SHA-256 after guest stop
and boots the other replica to verify the journal. The pre-crash observation
is a prefix: commits can land after the last serial read.

The two takeover runs also cover discard and rewrite outside the filesystems,
a broken data link, a broken witness link and witness reboot. Separate runs
stop the guest or kill either data host mid-sync. A rebooted host attaches
in isolation, with no automatic promotion. Another control delays the peer's
UUID packet on the private QEMU link until the first 4 KiB write changes the
owner generation. This deliberate kernel experiment starts with identical
disks. It does not authorize a live connection for unverified equal generations.
Wrong bitmaps and swapped volumes are synthetic inputs to the Go checker.

Each `RESULT` line compares a clean standby detach and reattach against a
4.3-second baseline on the same owner. `size` is MiB written per disk before
the trial. `delta_kib` also includes filesystem activity. `read` and `tx`
are byte deltas on the owner's backing devices and network interface.
`resync_s` starts at connect. `restart_s` includes the harness and journal
replay until the first new ACK. `gap_ms` uses the guest's monotonic clock
within one boot. `p99_ms` uses the slower `fsync` of each transaction. For
a stopped trial `load` measures the new boot, not the outage.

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

## Can the standby identify a missing write?

`drbd-vm` also starts eleven fresh three-node clusters. Each starts with
the same synchronized root and data images. A
probe guest boots a separate scratch root so that mounting ext4 cannot change
the replicas. It writes a random UUID at 80 MiB on one DRBD volume, beyond
the test filesystem, and acknowledges it over serial only after `fsync`.
Only the driver sees this acknowledgement. It kills A, verifies the fence,
then lets the readers on B and the witness report their observations.
After both snapshots, B requests `drbdadm primary pilot` without force.
The test checks the resulting role. A refusal must report missing quorum or
missing current data. A successful promotion must leave both devices current
with quorum and the resource unsuspended. No guest writes on B in these cases.

| Case | Fault before the crash | Expected difference on B |
| --- | --- | --- |
| `synced` | None | None, including the acknowledged UUID |
| `split` | A drops traffic to B but retains its witness link | Data UUID missing |
| `idle` | Disconnect B, then isolate A from the witness. No probe write. | None |
| `root` | Same sequence as `idle`, then write on A | Root UUID missing |
| `data` | Same sequence as `idle`, then write on A | Data UUID missing |
| `reverse` | B drops traffic to A instead of A dropping traffic to B | Data UUID missing |
| `inflight` | A drops traffic to B and submits a write while DRBD still reports `Established`. Require a pending request on the data volume before the guest ACK. | Data UUID missing |
| `swing` | Isolate B, let A write with the witness, then reconnect B after A dies | Data UUID missing |
| `paused` | Suspend B's entire QEMU process until after A writes and dies | Data UUID missing |
| `owner-cut` | Only A loses its witness link. A and B stay synchronized. | None |
| `witness-first` | Disconnect the witness, write on the pair, kill A and wait for B to lose quorum before returning the witness | None |

After QEMU exits, the driver compares every byte of both exposed volumes,
excluding internal DRBD metadata. It checks the UUID on A and requires the
original zero bytes on B for each missing write. Only `synced` and `owner-cut`
should have both `UpToDate` and quorum on both devices and allow promotion.
This checks the observed DRBD
behavior, not a sufficient condition for production takeover.

`history-CASE-quorum-*.log` preserves the boot IDs of both readers, the
initial state and the final `events2 --now` snapshots. The reader on B
pauses during the fault. The witness reader exits before `idle`, `root` and
`data` and pauses in the other cases. Numbered lines show local delivery
order, not a cluster sequence number. A missing suffix need not produce a
`skipped` event. The test compares the final snapshots of `idle`, `root`
and `data` on each surviving node.

Two additional fresh clusters repeat `synced` and `root` without a promotion
attempt before reboot. The driver checks the full payloads again and verifies
that B and the witness stayed Secondary in `history-preboot-*.log`. It then
reboots B with those disks and a fresh diskless witness. `reboot-*.log` must
show new boot IDs, matching final snapshots and a refusal to promote in
both cases. These reboot results apply to this membership history, not
every boot: DRBD can restore previously held quorum from metadata.
