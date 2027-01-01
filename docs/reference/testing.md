# Testing

srv separates fast correctness checks, generated lifecycle models, process-crash
matrices, fuzzing, and mutation checks. Use the narrowest tier that exercises the
changed boundary.

## Fast

```bash
go test ./...
go vet ./...
gofmt -l cmd internal test
```

Branch pushes and pull requests run formatting, vet (including the QEMU build
tags), build, coverage and race checks. They do not boot VMs. At 01:43 UTC,
`Nightly Go tests` runs the generated lifecycle models, fuzzing and mutation
audit. Both nightly workflows also support **Run workflow** in GitHub Actions.

The default suite covers the store, provision, service, vmrunner, nethelper,
config, front, and CLI packages. It needs no root, no KVM, and no network.

CI instruments `./internal/...` across all test binaries. The job summary
shows statement coverage by package. Pull requests compare against the base
commit on the same runner and list newly skipped tests separately. If the base
checkout or test run fails, CI warns and reports current coverage alone. A coverage
drop or a new skip calls for review; neither imposes a percentage gate.

## Race

```bash
GORACE=atexit_sleep_ms=0 go test -race -count=1 -timeout=15m ./...
```

`cmd/srv-orb-dispatch` re-execs the race-instrumented test binary for every fake
SSH call. Disabling the race runtime's atexit sleep keeps that harness inside the
package timeout; without it the package can exceed the default limit.

## Generated lifecycle model

```bash
go test ./internal/store -run '^TestLifecycleStateMachine$' -count=1
```

Hegel generates up to 15 operations per case over a fresh SQLite store: create,
admit fresh/same/changed requests, begin/finish starts and bound cache stops,
begin/commit cleanup, reserve/fresh/existing/collision imports, create an import
instance, finalize, and interrupt. An independent model tracks instance state,
request binding/phase/exit, fence, cache-stop binding, cleanup receipt, and import
receipt. A SQLite trigger injects binding-write failure during generated cache
stops. Generation is derandomized, and eligible IDs are sorted for replay and
shrinking.

The store model remains sequential. A separate service property test generates
groups of `inspect`, `stop`, `delete`, `migration prepare` and resume commands
with a foreign request ID. It queues them behind a runner RPC barrier, then
queues duplicate retries behind the original retry.
It checks the actual command handlers and SQLite, including absence of conflicting
fences and exactly one successful retry. It does not enumerate all schedules.

Other tests queue a start behind cleanup, migration preparation, or cold
offload. They check that the start sees the new fence or disk state. The
provisioner tests also try to import a name during deletion and delete a pool
while the runner is resizing it.

```bash
go test ./internal/service -run '^TestConcurrentCacheStopLifecycle$' -count=1
```

Use `HEGEL_STATISTICS=1` and `go test -v` to see the percentage of cases that
exercised each event. The fast profile runs 40 store cases and 20 service
cases with up to four contenders and four duplicate retries.

The storage models check generated operations against expected data or ownership:

| Model | What must hold |
| --- | --- |
| `TestRestoreStateMachine` | An interrupted restore blocks start. Recovery keeps the generation chosen by SQLite, even after a second interruption. Retrying cleanup preserves newer writes. |
| `TestVolumeStateMachine` | Volume changes respect the pre-copy fence across reopens, revoke migration start grants and preserve data and runner claims across release failures. |
| `TestMigrationStateMachine` | At most one host can start the guest. Live rounds preserve the confirmed parent across lost acknowledgements and database reopens. A stale commit cannot override an abort or a failed budget check. |
| `TestBackupGCStateMachine` | Purging one VM or expiring a generation keeps every referenced object readable. A successful sweep removes unreachable objects. |
| `TestHAStateMachine` | Interrupt switches, recoveries and live rejoins at journal boundaries on both hosts. Reopen both databases twice. At most one host owns the VM. A pending live rejoin preserves the original process but blocks a restart after guest exit. |
| `TestHAPreCopyStateMachine` | Roll either journal back and replay abort twice. In both directions reopen the source twice at `stopping`, `stopped`, `finalizing`, `verified` and `committing`. Recovery must preserve the receipt, block automatic starts and reject rollback after the decision. |
| `TestHABackupStateMachine` | Interrupt capture and cleanup at eleven boundaries. Replay recovery twice. An empty snapshot inventory alone cannot prove that the guest resumed writes. |
| `TestHAPublicationStateMachine` | Interrupt publication at five boundaries. Reconcile the journal against the actual manifest bytes and replay the same policy slot without publishing twice. |
| `TestPoolStateMachine` | Reopen the journal and block ledger at seven points on both Thick and Thin. Charge each confirmed LV once and refuse ambiguous ownership after a crash or alias change. |

The models use small local files, SQLite and a simulated block runner. They
exercise operation order. QEMU covers real device access, process death and
network failures separately.

The Nightly Go tests workflow uses its run ID as the seed. Each model runs
500 cases. The job fails if a model fails, runs fewer cases or misses a
required event, including any of the seven restore cuts. Its `lifecycle-replay`
artifact records the seed, event frequencies and Hegel's minimized example
on failure. To repeat the inputs, use the same revision and seed:

```bash
SRV_LIFECYCLE_SEED=20261211 go test -v -count=1 -timeout=55m \
  ./internal/{store,service,provision,offsite,vmrunner} \
  -run '^Test((Lifecycle|Restore|Volume|Migration|BackupGC|HA|HABackup|HAPublication|HAPreCopy|Pool)StateMachine|ConcurrentCacheStopLifecycle)$'
```

The seed controls generated inputs, not goroutine scheduling. The workflow
also accepts a seed when started manually.

## Provision policy matrix

```bash
go test ./internal/provision -run '^Test(HA)?ProvisionPolicyMatrix$' -count=1
go test ./internal/service -run '^TestBackupScheduleHA(Window|LivePolicy)$' -count=1
```

Exhaustively combines migration phase (none/preparing/prepared/completed/aborted),
import receipt (none/importing/imported), and cleanup fence (none/fenced). It
asserts `PrepareMigration` and `DeleteWithProof` outcomes, file removal,
tombstones, and receipts. Interrupted `preparing` retries are exercised with the
matching token/target and with a changed binding. The preparing/prepared/completed
plus importing combinations are unreachable through the public import path and are
skipped.

`TestHAProvisionPolicyMatrix` exercises the owner, the former owner on standby
with its original LV claims, and an unbound LVM control. It checks RAM save,
cache and discard, root and volume growth, attach, detach, fsck, kernel upgrade,
cold storage, migration, local backup, restore and deletion. A refusal must name
the relevant HA restriction and leave the VM, volumes and binding unchanged.
The control must reach the normal result using runner doubles. Scheduler tests
check that the standby cannot claim the next backup slot.

## HA acceptance

Use one unchanged checkout and record the revision, local diff, kernel, DRBD
and Firecracker versions with the logs. Run the Go suite, vet, race detector,
the eleven nightly models with a recorded seed, `python3 test/mutation_audit.py`,
`go test -tags srv_qemu_ha_runner ./test/qemu` and
`promtool test rules contrib/prometheus/ha.test.yml contrib/prometheus/pools.test.yml`.
The capacity guest needs `dm_snapshot`, ext4, `mkfs.ext4` and `fsfreeze`. The HA cluster
checks cached pool measurements on both data hosts. Check the event coverage
in the nightly workflow. `TestHAStateMachine` reopens both stores twice and
checks journal ownership and pending fences. It cannot prove a kernel decision.
`TestHABootRequiresFenceAndOwnership`, `TestHABootDriveOrder` and
`TestHARetiredStandbyFence` check runner access and disk selection. Run those
fence tests and `TestHAStartFenceRestartAndStaleDatabase` on the proposed
previous build too. A version without those checks is not a rollback target.
`TestPowerOffOnce` checks the persistent marker and fresh observation. The
takeover cluster checks promotion recovery, guest writes and the actual disk
contents. A missing observation is not a successful check.

The nested CI jobs and local drills share [ha-matrix.sh](../../test/qemu/ha-matrix.sh).
With the QEMU prerequisites below, set `kernel`, `modules`, `fc` (Firecracker
binary), `guest_kernel` and `upgrade_kernel` to absolute paths. Use a fresh directory per attempt:

```bash
set -euo pipefail
out=$(mktemp -d)
echo "$out"
base=(--kernel "$kernel" --modules "$modules" --busybox /bin/busybox)
nested=("${base[@]}" --firecracker "$fc" --guest-kernel "$guest_kernel")
check() {
  local name=$1
  shift
  python3 -Bu test/qemu/run.py "$@" --logs "$out/$name" 2>&1 | tee "$out/$name.log"
}
# Disposable LVM PV, no DRBD or nested guest required. Compare the pool
# report with dmsetup and time 30 reports each at 1, 10 and 100 thin LVs.
# Then check a sparse 1 TiB pool and a separate pool above 90% metadata
# usage. The scratch filesystem must allow a sparse 1200 GiB file.
check capacity capacity "${base[@]}"
check lifecycle lifecycle "${nested[@]}" --upgrade-kernel "$upgrade_kernel"
check migration cluster "${nested[@]}"
check drbd drbd "${base[@]}"
check runner drbd-runner "${base[@]}"
check stress drbd-runner --init-stress 100 "${base[@]}"
check init-pilot drbd-runner --init-pilot 0 "${base[@]}"
check vm drbd-vm "${nested[@]}"
check precopy drbd-vm --precopy "${nested[@]}"
check rejoin drbd-vm --live-rejoin 0 "${nested[@]}"
check smoke drbd-vm --snapshot-load smoke "${nested[@]}"
check delta drbd-vm --snapshot-load delta "${nested[@]}"
check faults drbd-vm --snapshot-faults primary "${nested[@]}"
bash test/qemu/ha-matrix.sh ha-cluster "$out/cluster" "${nested[@]}"
for live in 0 1; do
  SRV_HA_LIVE_POLICY=$live bash test/qemu/ha-matrix.sh ha-restore "$out/restore-$live" "${nested[@]}"
done
```

Require 19 cluster passes (regular, reverse precopy, handoffs and eight scenarios in both directions)
and three passes per restore mode. Each matrix writes `results`, a driver log
per case and a separate directory of guest logs. Keep failed attempts. Check
`HA-DRAIN` against the ledger, not the sum of successive `HA-TX` counters.
For timeouts correlate `HA-TIME`, serial logs and `diagnostics.log` before
retrying. A successful restore proves the recorded backup cut, not the last
write before failover. QEMU cannot certify [physical fencing or authorize a pilot](../tasks/drbd-ha.md#vom-labor-zum-einzelpilot).

### Pool capacity and alert delivery (6.6.6)

On an 8 GiB host, run the mutation audit separately from QEMU. Check the
workload cgroup's `memory.events` and the guest serial logs if a backup
misses its thaw deadline. In one concurrent run the guest reported an RCU
stall and waited 102 s for DRBD metadata. The same S3 test passed in isolation
with unchanged deadlines. Do not count a missing thaw receipt as success.

In `cluster`, look for `PRESSURE target=b` for both data and metadata,
`PRESSURE neighbor` with an advancing counter, `PRESSURE source=a` and
`PRESSURE before-freeze`. In `reverse precopy`, expect six `PASS HA pressure`
lines: before and during enable on A, then before and during disable on each
owner. The 1280 MiB pool leaves room for the initial return cut. Filling it
before the copy starts would only test admission. Both live takeover runs
must report `PASS HA resync pressure` before the final cluster result.

Run `capacity` on a disposable guest. It calls `lvextend --usepolicies` directly:
the 128 MiB pool must stay blocked with autoextend disabled, fail to extend
with no free extents and admit the same write after growing to 192 MiB.
The independent pool must remain writable throughout. This tests the LVM
policy action, not whether `dmeventd` is running on a particular host.
The metadata fixture used 936 of 1024 metadata blocks with 192512 of 524288
data chunks in use. The sparse 1 TiB geometry check is not a 1 TiB load test.

Each arm writes 128 × 64 KiB on fresh ext4, freezes, snapshots, thaws and
overwrites the same offsets, with `fsync` after each write. Monitoring runs
back-to-back to expose contention. The guest checks that reports overlap
registry acquisition, writes, snapshot creation and thaw. The counters exclude
the two untimed forecasts. One KVM run on Linux 6.12.122 gave:

| Monitoring | Reports | LVM calls incl. snapshot | Max registry wait | fsync p95 / p99 | Freeze through thaw |
| --- | ---: | ---: | ---: | ---: | ---: |
| Off | 0 | 1 | 7.1 µs | 18.96 / 23.84 ms | 233.65 ms |
| Continuous | 42 | 127 | 5.7 µs | 23.11 / 27.14 ms | 238.32 ms |

Both arms sampled the same peak increases. Before and including the cut,
data grew by 8,585,216 bytes and metadata by 16 KiB against 128 MiB and
128 KiB forecast. After the cut they grew by 9,043,968 bytes and 4 KiB
against 256 MiB and 256 KiB. The test fails if either sampled increase
exceeds its own forecast. These timings describe one virtualized run, not
a latency guarantee or the cost at the usual sampling interval.

With `prometheus` on `PATH`, run `python3 -u test/pool_alerts.py`. Prometheus
2.53.3 delivered the firing alert to the loopback receiver 41.747 s after
the simulated threshold crossing. It delivered the resolution 341.743 s
after the first healthy scrape, including 329.996 s until the first scrape
that cleared the five-minute hold. The fixture simulates the sampler and
implements the Alertmanager receive API. Check actual LVM sampling, routing
and pager latency separately on the deployment hosts.

For the [pre-copy recovery drill](../tasks/drbd-ha.md#antwortverlust-oder-neustart-bei-pre-copy),
match the original commit ID and requested round to the interrupted job in
`reverse precopy.log`. Check both directions, the rejected abort after the
decision and the unchanged guest PID after replay. In `handoffs/ha-bench.jsonl`,
require all four runs and both disk comparisons per run. Record blocked
requests separately from measured outages. Review ownership and measurement
independently on the same revision. After changing the implementation, rerun
the acceptance suite before using the results for a release decision.

`drbd-vm --precopy` runs three fresh clusters: a complete copy and a copier
SIGKILL after the first changed block of live round one or two. Require all
three runner passes per cluster. Compare the final source digest with both
`pilot-verify` results after DRBD shutdown. `SRV_HA_PRECOPY=1` selects the
reverse `ha-cluster` case alone. It repeats both kills and a complete copy
on A and again after switching to B. Expect `PASS ha-cluster reverse precopy`.
`HA-PRECOPY` reports logical bytes written, not bytes scanned or network
traffic. Neither pilot publishes the targets or boots them.

For a paired handoff measurement, run `python3 -Bu test/qemu/run.py ha-cluster
"${nested[@]}" --ha-bench smoke --logs "$out/bench-smoke"` with a new output directory.
The smoke test exercises both directions and both methods once. `quick` runs
all 32 combinations once (384 MiB and 8 GiB, four loads, both directions and
both methods). Treat its timing fields as individual samples. `small` and
`8192` each run 80 fresh clusters, alternating the order of offline and pre-copy
over five repetitions. `all` runs both sizes. Recompute the results with
`python3 -B test/qemu/ha_bench.py "$out/bench-smoke/ha-bench.jsonl"`.
Both commands reject insufficient writer load. Only five complete, valid
pairs produce medians. A single run reports the individual measurements.

Use `--ha-bench latency` to isolate the 8 GiB pre-copy enable case with
256 MiB of acknowledged writes. It runs once, with the same guest checks and
both byte comparisons as `quick`. Match `HA handoff` entries by operation ID
on host A. The live round and preflight precede the stop. The runner's
`HA runner timing` step `target-verification` is part of `final`, not additional
downtime. Byte counts describe the logical round, not physical disk traffic.
Use `HA runner timing` to split the final copy into source preparation,
block processing and cleanup. These steps are inside `copy-total`; do not
add them to the service timings. The `SRV_HA_PRECOPY=1` cluster checks
source reads separately from DRBD sectors: after the live cut it changes
one 4 MiB block each on detached Thick and Thin volumes, blocks `lvcreate`,
and injects a malformed delta on a different Thin disk. The sealed receipt
must show a full source read for Thick and the fallback disk, but only
4 MiB for the healthy Thin delta. The lifecycle test also substitutes
incorrect Thin IDs before comparison and before the final receipt.

Both return methods use the same backup store. Pre-copy needs a live policy
for its snapshot hook. The offline baseline uses a stopped-only policy so a
scheduled live backup cannot freeze the writer during the measurement.

`max_http_gap_s` covers the largest gap between successful responses across
the whole run, including preparation. Require a successful baseline before
the operation, at most 1.5 seconds between probes (including failed probes)
and at most 1.5 seconds between successes on the same boot. The old boot must
respond within 1.5 seconds before `handoff_at` (commit or stop) and within
1.5 seconds of a refusal. Older recordings without `handoff_at` cannot prove
this coverage. Repeat those runs before using them for acceptance. `http_s` runs
from the last successful sample on the old boot to the first on the new boot.
It includes the measurement hook that takes Thin snapshots
before launch. `total_s` ends at that first new HTTP response. `command_total_s`
ends when the command returns, which can precede application readiness.
The byte comparison runs after boot, outside that gap. Network
and disk counters cover both outer data hosts, including control traffic and
the live rounds. They do not measure physical writes on bare metal. A refused
commit has no downtime sample.

Each overload pair uses the first full pre-copy round as its reference rate.
For the 8 GiB enable pair, QEMU caps writes to host B's replication PV at
24 MiB/s for both methods. The cap covers initial resync and replication.
The guest writes to host A without a cap during pre-copy.
For both reverse overload runs, QEMU caps writes to host A's Btrfs disk at
10 MiB/s so the guest can outpace the local candidate copy. This also limits
host journal writes on that disk. The guest's Thin pool uses a separate
uncapped device. These runs measure overload, not normal handoff performance.
The writer must sustain a higher confirmed rate through drain. Successful
HTTP probes must stay within 1.5 seconds of each other, even during a snapshot.
The same limit applies to write progress outside confirmed `FROZEN` to
`THAWED` intervals. The report retains the raw gap and includes the entire
freeze in throughput and availability measurements. Rewriting the same 256 MiB can produce
more traffic than the copy rate while the dirty set stays small. Only the
commit decision tells you whether srv refused the handoff for that reason.

Before the reverse pilot, the same case exercises live enable over SSH.
A busy detached thick LV must block both plan and enable. The test interrupts
allocation on each data host, initial resync and copy, drops a prepared reply,
and restores older SQLite state on either host. Each abort must preserve the
guest start receipt, restore the original LV inventory and release both pool
reservations and the source filesystem reservation. The scheduled case checks
the job key in each registry and measures the eight-second minimum pause from
the first confirmation to the second copy start on the source clock.
Manual rounds compare the
Primary with the retained root and database cuts and two detached volumes,
including a Thin discard. DRBD sector counters must cover the verified bytes.
Stop and SIGKILL during disable must leave the start fence in place until an
explicit abort. Require `PASS ha handover a enable` and `PASS ha handover b
disable`. The former exercises the stopped return after a live preparation,
the latter uses the new owner after a switch. Check the guest PID on budget
refusal and on commit replay, then verify both journals and the acknowledged
payload in a fresh isolated restore before purging the retired set.
For both directions, verify the root and database writes acknowledged after
the last live capture. Lose the enable acknowledgement after the runner sealed
the final disks. Restart the source controller twice. Neither an abort nor a
different commit ID may displace the original receipt. Disable must reject an
ID already used on the peer. Expect eleven `HA-PRECOPY lost progress` lines.
First roll back the source's
transition to `committing` after the peer has bound the decision. Two aborts
must leave the job at `verified` without creating an abort receipt. Both
hosts must refuse starts. Then interrupt release, restore, demotion and each
node's `down` and `retire`. Retry the same commit after each interruption,
using a commit ID equal to the runner's normal abort ID. Finally, interrupt
publication after the last retirement checkpoint. Change the local root disk,
verify that replay refuses to boot, then restore the original bytes and retry.
The stopped A→B takeover case interrupts a disable preparation on A. Check
that the returning host reports `recovery_required` before rejoin and
`aborted` afterwards.

## Process-crash matrices

- `internal/store`: SIGKILL at every scripted lifecycle boundary, reopen, and
  exact durable-prefix checks. Bootstrap admission must persist the generation
  and request together. Pool growth reserves memory before the runner call;
  shrink releases it only when the matching request finishes. A provisioner
  test cancels the database write after runner success, reopens the store,
  and retries the original shrink.
- `internal/vmrunner`: SIGKILL while holding the name lock, SIGKILL after the
  accepted receipt is durable, receipt-scan recovery, and a started receipt whose
  runtime cannot be verified.
- `internal/nethelper`: setup/cleanup failures at every command, retry
  idempotence, missing-state tolerance, and existing-rule skipping.
- `internal/provision`: import staging/commit-failure, cleanup admission window,
  and missing-rootfs start refusal. Seven subprocesses run `RestoreBackup` and
  die by SIGKILL during cloning (with and without volumes), after preparation,
  after publishing just the serial log or all files, after exchanging volume trees and after SQLite
  commits. Recovery runs twice and checks the disk, both logs, data volume,
  instance metadata and cleanup. The lifecycle guest repeats this on Btrfs.

These cover process crashes, not power-loss durability or fsync ordering.

### Bound Orb pause recovery

| Fault boundary | Injection | Expected result |
| --- | --- | --- |
| SQLite admission, binding commit, terminal receipt | SIGKILL after each scripted step; trigger aborts the binding insert inside the transaction | Admission alone is cancelled; the binding and `executing` survive together; `done` does not reopen. |
| Service before runner RPC | Trigger rejects `stopping`; run startup sweep, inspect a halted serial log, and try other stops | No plain or competing stop is sent; explicit recovery uses the same request and managed start. |
| Delete while the bound stop still owns a live VM | Reject shutdown, then issue `delete` | No cleanup fence is committed; the original stop can still resume. |
| Migration while the bound stop still owns a live VM | Reject shutdown, then prepare with no migration or with an aborted migration | No `preparing` record is committed, and the original stop can still resume. |
| Runner shutdown rejected, then VM exits independently | Firecracker fixture rejects shutdown; the test kills the subprocess and reads the start receipt | The start receipt can close, but does not prove the stop. |
| Shutdown acknowledged without exit | Firecracker fixture acknowledges the first shutdown but exits only on the next request | The first attempt times out without killing the VM; the same bound retry reissues shutdown. |
| Runner confirms action, but cleanup fails | Fake cgroup fails removal; a fresh runner reloads the receipt | Original stop can finish on the same host boot. An unclosed receipt from a previous boot cannot prove exit. |
| RAM capture or graceful shutdown succeeded, reply lost | Repeat the same bound request, then try a different stop ID | Only the original ID can obtain the completed stop's proof. |
| Service after runner proof | Helper rejects network cleanup; triggers reject `stopped` or `done` writes | No premature terminal receipt; a retry can finish with the same proof. |
| Immediate cold offload with cache opt-in | Run the service fault sequence with immediate offload enabled | The binding survives without RAM capture; offload begins only after `done`. |
| Dispatcher after a lost reply with a restarted Orb | Backend fixture publishes the original terminal receipt and presents a running Orb on inspect | Plain pause completes the original request; snapshot pause reports a conflict. Neither stops the successor. |

The Service tests run the actual command handler, provisioner, and SQLite with
Unix-socket helper doubles. Runner tests use real receipts, pidfds, and a VMM
subprocess fixture. They do not simulate power loss, all kernel I/O errors, or
real Firecracker end to end.

## QEMU integration tests

At 02:17 UTC, `Nightly QEMU` runs `net`, `durability`, `btrfs`, `front` and
`drbd` on GitHub-hosted runners using software emulation.
Failed jobs upload the guest serial logs. The Btrfs job runs the coldstore
tests as root in its Debian container, then runs `TestBtrfsTwoFilesystems`
inside QEMU so only the guest needs to mount disks. `TestSQLiteFullBtrfs`
fills a disposable guest disk, checks that an audit write returns `SQLITE_FULL`,
then frees space and verifies that the same store can write again. It also
checks recovery of a committed WAL transaction after a process crash.
The guest tests payload locks and migration snapshots as root, volume transfers
across filesystems, metrics, subvolume operations as UID 1000
and jail cleanup in isolated mount namespaces. The harness requires a PASS
line for each test and each unsafe lock path case.

The same workflow runs `backup`, `lifecycle`, `orb-cold`, `cluster`,
`drbd-vm`, `ha-cluster` and `ha-restore` one at a time on a dedicated runner, only on the default branch.
The `release-gate` job fails if either matrix fails or skips. A manual run on
the default branch builds a Linux amd64 `srv` archive for the tested SHA only
after the gate passes. Scheduled runs check the gate without building an
archive. The workflow does not publish releases or restrict manual Git tags.

The `backup` suite uses two QEMU hosts to test offsite VM backups. It boots
restored guests from S3 and native SSH stores and checks the same marker on
the root disk and data volume. It also checks the initial and incremental
RAW uploads to the SSH store and scheduled captures on SSH and S3.
The `cluster` suite moves a scheduled VM between hosts, checks slot replay
and boots restores from both sides of the migration on a clean host.

The `lifecycle` suite compares each restored Thin generation against direct
reads of the stopped VM's LVs. Set `SRV_QEMU_OFFSITE_100G=1` for a sparse
100 GiB volume. Each `OFFSITE-THIN` line separates capture, full source read
and restore verification. The verifier streams into SHA-256, so it needs no
100 GiB temporary file. A scheduled restore test writes and rereads a file.

To enable nested tests:

1. Provision isolated, disposable Linux x64 GitHub Actions runners with label
   `srv-kvm`, Docker, nested KVM and enough RAM for four 1536 MiB guests plus
   the build. Restrict the runner group to this repository's `qemu.yml` on
   `main`. Do not use a production machine for this public repository.
2. Place the Firecracker CI kernels `vmlinux-6.1.141` and `vmlinux-6.1.155`
   in `/opt/srv-ci/`. Run `make firecracker` and copy the entire directory
   `build/firecracker/<revision>-x86_64` under `/opt/srv-ci/`. Refresh it
   when `contrib/firecracker/revision` changes. CI mounts this directory
   read-only and checks the binary hashes before each test.
3. Set the repository Actions variable `SRV_NESTED_KVM` to `true` and run
   **Nightly QEMU** on `main`. Check the `capacity` job and both `ha-restore` modes as well as the cluster jobs.

To run the software-emulated suites locally:

```bash
python3 test/qemu/run.py all --kernel /path/to/vmlinuz \
    --modules /path/to/lib/modules/KERNEL_VERSION --busybox /path/to/busybox
```

Run `net`, `durability`, `btrfs`, or `front` instead of `all` for a single suite.
The harness uses x86-64 QEMU with TCG, a matching Linux kernel and module tree, static BusyBox,
Go, `kmod`, and Python 3. Durability also needs `mke2fs`; networking copies
`ip`, `iptables-nft` (with Debian's amd64 xtables library layout), and `nft`
into the initramfs with their libraries. The Btrfs suite needs `zstd`, GNU `cp`,
`losetup`, `mkfs.ext4`, `setpriv`, `unshare`, `mountpoint`, `curl`,
OpenSSH (`ssh`, `sshd` and `ssh-keygen`), a guest kernel with
Btrfs and loop-device support, and `btrfs-progs` 6.10.1 or newer (or a
backport of the [reverse-receive fix](operations.md)). The harness copies
`btrfs` from `PATH`. Use `--logs DIR` to keep the guest console output. The host
needs neither root nor KVM. QEMU has no external NIC.

- **DRBD (separate `drbd` mode, not part of `all`):** Use the same command with
  a module tree containing DRBD 9 and its TCP transport. The `drbd` CI job builds
  the pinned driver for the guest kernel. The host also needs `drbd-utils`,
  `mkfs.btrfs`, and `sqlite3`. No DRBD resource or module runs on the host.
  The [quorum test](../../test/qemu/drbd-quorum.sh) starts two data hosts with
  two volumes each and a diskless witness on a private Ethernet hub. With the
  witness offline, partitioning the data hosts must block both direct writes
  until reconnect. The test checks both writers and reads back both volumes.
  In reverse order, after killing B and writing with the witness, A retains
  quorum even after losing the witness on the pinned driver. This measures
  block I/O, not permission to start another VM. The test also disconnects
  only the data link while both hosts can reach the witness. Check the disk
  state independently of quorum: B can report `Outdated` with quorum. The
  guest runs the same inventory reader as srv, unprivileged on the witness.
  `go test ./internal/service -run 'TestHA|TestWitness'` exercises the SSH
  exchange with simulated WhoIs and runner responses. `TestHACoordination`
  runs both SQLite journals and the witness SSH handler, including lost
  replies during initialization, copying and standby confirmation.

  The separate `drbd-runner` job also needs `lvm2` and `thin-provisioning-tools`.
  It drives the runner HTTP handlers on three disposable guests. A copies
  two Btrfs images and two managed LVs (Thin and detached Thick) to a Thick
  replica on A and a Thin replica on B. The test changes every DRBD volume,
  verifies the changes after reverse copy and checks that purge leaves the
  original LVs in place. It also checks a repeated bootstrap, a local start
  with stale state and a substituted replica LV. A second cluster interrupts
  the reverse copy after one block and checks both start paths after reload.
  The `witness-loss` case disconnects the witness after configuration. Both
  data hosts must reject `link` and remain isolated secondaries with unchanged
  generations. The source must also reject bootstrap.

  For the initialization stress test, run `drbd-runner --init-stress 100`
  with the same kernel, module and BusyBox arguments on a KVM host. This
  replaces the usual cases. Each round reserves a new resource and request ID
  in the same three guests, enables four volumes, restores them and purges the
  replicas. The test checks initial generations and sector counts before
  bootstrap and reads `/dev/kmsg` through synchronization. A wrong first
  capacity, a later resize, a reset of `u_size` or a log overrun fails the run.
  This detects logged transitions only. The nightly `drbd-vm` job runs three
  rounds. The `drbd-runner` job tests the log parser against kernel messages.

  For the offline baseline, use `drbd-runner --init-stress 5`. Each resource
  produces four `HA-OFFLINE` lines in `runner-a-stress.log`. `synced` spans
  bootstrap, the rejected replay and A's wait for synchronization. `copy`,
  `restore` and `retire` cover individual runner calls. `ns` is elapsed time
  in nanoseconds. All other counters are bytes: logical disk size, `eth0`
  transmit traffic and combined reads and writes on A's `vda` and `vdb`.
  Use only complete rounds after all three guests report `SRV-PASS`.

  `drbd-runner --init-pilot 0` runs the blank-replica fault cases and a clean
  Thin/Thin copy on KVM in the nightly `drbd-vm` job. It hides `dmsetup` on
  each data host in turn and injects a buffered write while DM still reports
  zero mappings. Each fallback must synchronize and pass a full zero read on
  both hosts before any guest copy. Unexpected fallbacks fail the benchmark.
  Use `--init-pilot 5` for five paired runs
  per combination of Thin/Thin, Thick/Thick and Thick/Thin with dense and
  sparse sources. Each case boots three new guests. The source writes 1 MiB
  per disk in the sparse fixture, but the runner still copies all 56 MiB.
  Neither method grants ownership. The test shuts down DRBD before hashing
  both backing sets independently. The witness never reads guest data.

  In `runner-{a,b}-pilot-*.log`, `HA-PILOT` uses the same counter units as
  `HA-OFFLINE`. `zero` times only BLKZEROOUT within `allocate` (which includes
  flush). `pilot-proof` checks flushed Thin mappings or reads the entire
  Thick payload before attach. `proof-scan` counts logical scan bytes (0 for
  Thin, 56 MiB for Thick), separately from device reads. `pilot-arm` includes
  the durable fence, `pilot-init` ends at synchronization on A, `pilot-copy`
  includes the Primary readback, and `pilot-verify` includes LV identity checks
  and a complete local index rebuild. B's `pilot-peer-init` and `pilot-peer-copy`
  counters bracket the corresponding operation on A, including the serial
  control round trip. Use `pilot-peer-total` for continuous target I/O from
  before bootstrap through final sync. Do not add B's durations to A's.
  Compare like windows within the pilot:
  `--init-stress` also measures the runner's HTTP and replay checks. A and B
  perform proofs and final verification sequentially. Do not count these
  windows as VM downtime or extrapolate QEMU throughput to physical disks.

  Use a fresh `--logs DIR` for each run. `timings.log` records elapsed host
  time for each runner action, including the wait for its final marker. In
  the serial logs, `HA-TIME` pairs show the guest's handler and SSH timings.
  For a missing `owned` marker, look for the last unmatched `begin`: the
  stale-start check, read, comparison, write or fsync may still be pending
  after the HTTP handler returns.

  On failure the DRBD suites and `ha-cluster` collect `diagnostics.log`
  before stopping QEMU (stderr without `--logs`). It includes host and
  cgroup counters, QEMU process stats and a request over a separate serial
  port for each guest's CPU, memory, disk and DRBD state. All guests share
  four seconds to respond. A missing response is not a DRBD verdict.
  `run.py` admits one concurrent multi-guest suite per four CPUs and 8 GiB
  of RAM, with a minimum of one. It accounts for CPU affinity and visible
  cgroup v2 limits. A queued run fails after two hours without a slot.
  Slots apply within one Linux network namespace. Keep CI jobs in separate
  containers on the same runner serialized.

  `drbd-vm` runs the round trip with a Firecracker guest through the HA runner
  start and stop endpoints and checks the guest write after reverse copy.
  Its `live-owner` case kills A, starts the guest on B after takeover and
  boots A in maintenance. The test relays live evidence between runners
  and requires A and the witness to confirm standby before B finishes with
  the original process. It checks a host mount, foreign openers, stale start
  evidence, a mode change and an empty delta on the detached disk. Neither
  a preflight sample nor another operation's grant may open either path on A.
  The test recreates B's handler after reservation, rejects a concurrent
  release and repeats connect and finish. While the detached disk is in
  `SyncSource`, B must resume the operation and the guest must acknowledge
  a new write. After B stops the guest and demotes, A reads every sequence
  through that acknowledgement from both the root and data disks.
  Both tests switch to B, reboot all three kernels, recover B and switch
  back to A. Neither test uses a tailnet.

  Run `drbd-vm --snapshot-load smoke`, `drbd-vm --snapshot-load delta` and
  `drbd-vm --snapshot-faults primary` separately with the same kernel and
  Firecracker arguments. CI runs all three. `delta` compares two local stores
  at each of five Thin cuts on the Primary. The full scan runs first. The
  second store uses `thin_delta` after thaw, except for the initial copy.
  `PILOT` lists bytes in root, database and detached archive order. Reads
  count snapshot bytes requested by the writer, excluding restore checks
  and kernel readahead. Uploads count new compressed chunks, excluding indexes
  and manifests. `read_us` spans the first through last snapshot read.
  `after_data_us` ends when the store returns. The driver estimates `last_ms`
  from the serial markers and these durations. `last_ms` and `commit_ms` start
  at each mode's `CAPTURE`. Only `held_ms` starts at the cut and includes
  the preceding full scan and restore for delta. Compare bytes, not cold-cache
  throughput. Per-mode `ack_ms` covers external transaction gaps overlapping
  the capture, including index reads and mapping comparisons. The overall series
  also includes verification, test writes and restore boots.
  Each delta restore must match the three guest-visible ranges byte for byte
  and boot with the external sequence and token.

  The 8 GiB lab run is required for HA delta release acceptance, separately from CI. Use `check delta8 drbd-vm --snapshot-load delta --delta-gib 8 "${nested[@]}"` with the setup above. Reserve at least 80 GiB in the scratch filesystem. The size applies to the detached archive, not the root or database. Thin and Thick each run seven cuts: baseline, unchanged, aligned 4 MiB, discard, 256 MiB, scattered writes and full overwrite. Thick runs only the full scan. `INDEX-GET` and `INDEX-PUT` report index bytes, `COMPARE-US` measures mapping comparisons and `META-IO` counts thin metadata reads and writes in bytes, including concurrent guest activity. Keep the serial logs for failed runs too.

  `--delta-gib 100` and `--delta-gib 1024` are separate hardware trials. The scratch space check (eight times the archive size plus 16 GiB) is a minimum, not a guarantee of sufficient memory or runtime. Do not extrapolate throughput from nested QEMU.

  The directory live-policy case builds srv and its runner with
  `srv_qemu_ha_capture`. Match `HA-THAW`, `HA-READ`, `HA-CHUNKS`, `HA-CLEANUP`,
  `HA-RELEASED` and `HA-PUBLISHED` by manifest in each data host's serial log.
  Check `HA-WINDOW` for the same manifests: the first scans on A and B
  must report `measured_bps=0`. After restart, A must report the sum of its
  first scan's `HA-READ` logical bytes divided by `HA-PUBLISHED` elapsed time
  in seconds, allowing for microsecond truncation. These small disks should
  report `minutes=30`. Crash the runner after the first Thin slot and check
  that Firecracker keeps the same PID. The manual successor must report `mode=delta`
  with zero archive bytes and changed root and database blocks. For each disk,
  `HA-READ` compares bytes returned by snapshot `ReadAt` calls with payload
  bytes written to the stream, excluding framing. On B, `charged` must match
  the reads at 8 MiB/s and the last full read must take at least 14 seconds
  from the cut. `HA-CHUNKS` counts successful
  chunk PUT bytes directly. The delta must upload new chunks for root and
  database and none for the archive. Sum each counter across the three disks.
  Both totals must match `HA-PUBLISHED` and the manifest's
  `source_bytes` and `uploaded_bytes`, including the slot after retention.
  The delta keeps the base's full-read times and the next scan uses the original rate.
  `TestHAReadWindow` covers larger inputs and
  the exact two-hour boundary. `TestHACaptureStreamWindow` advances a test
  clock past 30 minutes and checks the journal and stream deadline together.
  The runner times the confirmed freeze and cleanup separately. Read, release
  and publication times share the recorded cut as their origin. `HA-RESERVE`
  reports the minimum observed free metadata and data blocks, with 100 ms
  between polls. Shorter dips can escape sampling. Both the directory case
  and reverse pre-copy must report `PASS ha-thin-reference` after checking
  the snapshot pair across a runner restart and rejecting a foreign snapshot.

  For directory, SSH and S3, the first `thin_delta` invocation makes the guest
  overwrite and sync both markers after thaw, before the first payload read.
  Verify that the running guest retains those writes. Advance the policy clock until the Thin base
  expires but the delta remains. Stop the data hosts, run vacuum on the
  isolated restore host and compare all three restored disks with the delta
  cut. Check the pre-cut markers on root and database against the restored
  files, excluding writes acknowledged after thaw. Require `PASS ha-delta-restore`
  and `PASS ha-live-restore` after separate SQL boots.
  `TestHAReferenceRecovery/comparison` checks that recovery releases a proven
  metadata hold once before deleting any LV and never attempts to release
  unknown holds. On reserve loss during or after `thin_delta`, the runner must
  wait for the reader to exit, release each hold and remove its receipt before
  recovery runs. If the release fails, two recovery passes must leave the
  attempt count at one. The confirmed parent must survive.

  For the lab runs replace `smoke` with `5` or `80` (GiB of seeded data).
  Allow 448 GiB free in `/var/tmp` and enough physical space on the host.
  Each run uses three disks totaling 100 GiB before DRBD metadata. For each
  backend (Thin, Thick) and write delay (100 ms, zero), the pilot takes 100
  snapshots, streams the first set through the full offsite writer and
  compares all three restored SHA-256 digests before boot. It also reconstructs
  the expected 4 KiB overwrites from the seeded data and journal, matches the
  journal tokens to external ACKs and checks the detached archive marker.
  Large streams must see a guest ACK between progress reports. The zero-delay
  case also restores a stopped backup. Across both fills this gives 800 cuts,
  eight live restores and four stopped controls. Add `--snapshot-endurance`
  to each large run for five live restores and one stopped control per case
  (48 restores total). Smoke still restores both cuts and a stopped control
  per case on smaller disks.
  The pilot measures native snapshots; `ha-cluster` tests the srv coordinator.
  `RESTORE` reports verification and the control boot separately from store
  purge and removal of the restored images. `seconds` excludes both cleanups.
  Timing arrays report median, p95, p99 and maximum. `fsync_ms` covers the
  random 4 KiB overwrite. External ACK gaps include the SQLite and RAW journal
  commits and the configured delay. One second is a reference, not a deadline.

  `ha-cluster` exercises the SSH commands over a private test tailnet without
  srv-front. Two VMs move in opposite directions. The test compares guest
  writes against an external ledger, races a start against a handoff, drops
  replies, restarts the hosts and restores a backup under a different name.
  The default case disconnects only the owner's DRBD link to the witness.
  A fresh start must fail on the witness check and leave the guest stopped.
  After reconnecting both volumes the same owner must start the same
  generation with the previous ledger intact.
  It also checks target rejection, a reboot before receipt confirmation,
  an old database after purge and scheduled backups across re-enablement
  and a second handoff. Before the first reboot the driver reserves a standby,
  rejects a competing switch, kills the owner and waits for its process to exit.
  A separate management node runs `srv-fence` with a simulated power probe
  over pinned SSH. The standby must reject the admin node, replay and guest
  start even after accepting a check-only proof. The default run cancels it.
  CI repeats the suite with `SRV_HA_TAKEOVER=a-b` on a fresh standby and
  `SRV_HA_TAKEOVER=b-a` after a handoff. A → B loses the reply after the
  runner records Primary. Two reconciliations must not repeat promotion.
  B → A interrupts promotion while still Secondary. Only a fresh probe can
  resume the same operation. Both cases leave the old owner off, check the
  new generation and backup series, and compare both disks with the ledger
  on an isolated restore and again after explicitly starting the VM.
  After stopping the guests, the harness blocks both resources on the
  surviving node and the witness. It checks the simulated power probe before
  and after a maintenance boot, opens one resource at a time, and checks a
  planned switch back and both guests' ledgers. The second VM keeps its owner
  and generation through the rejoin. The driver interrupts the second DRBD
  connection and checks that stale boot receipts on either surviving node
  prevent further connection attempts. It rolls back SQLite with the runner
  at `connecting`, `standby` and `owned`, then retries the same request.
  A new request ID must leave both completed bindings intact. After maintenance,
  even the displaced owner's old database must not permit a start. A → B also
  changes one disconnected block and checks that srv refuses to connect and
  leaves the altered bytes intact before the test restores the original block.
  Use the same kernel, DRBD modules and Firecracker arguments as `drbd-vm`,
  plus the OpenSSH tools from `cluster`.

  Two `ha-restore` CI jobs each run `ha-cluster` once per `SRV_HA_RESTORE` value.
  Leave takeover, live rejoin and fault overrides unset. Both runs switch from A
  to B, power off B and take over on A. With `SRV_HA_LIVE_POLICY=1`, the test
  checks that a covered slot never freezes the guest twice and that a new slot
  waits for the missing replica to rejoin. On Thin it checks the inactive LVs
  after runner restart, rejects foreign descendants and altered tags, replaces
  the reference set and verifies removal on switch and isolated rejoin.
  The directory test compares each index hash with the decrypted manifest,
  replays the owner request and checks that stale capture and rejoin requests
  leave the reference intact. The isolated importer checks that policy expiry
  and vacuum remove both scheduled parents' private indexes and unreferenced
  chunks. It restores the manual and scheduled Thin successors and the later
  full backup, compares all three disks with their source snapshots and boots
  each VM to check SQLite. A manual parent has no policy and remains protected.
  The default run advances the guest clocks by 31 days.
  The scheduler must reuse each published slot, expire the old backups and
  run the next restore test. The importer starts with an empty disk and a new
  network after both data hosts and the witness have shut down.

  | Value | Root placement | Additional checks |
  | --- | --- | --- |
  | `directory` | Thin → Thick | Local directory copy, shared 9p archive, missing mount and wrong store ID |
  | `ssh` | Btrfs → Thin | Manual local backups survive enable and disable without extra generations. Purge adds one verified backup. Interrupted upload and import, lost manifest acknowledgement |
  | `s3` | Thick → Btrfs | VersityGW, rejected request, short read, missing index and writer crash before manifest publication |

  The driver records the detached volume's digest before enabling HA. For a live
  restore, the reference hashes cover the guest-visible bytes of each source
  snapshot before removal, excluding DRBD metadata. After an
  interrupted SSH import, the destination must have no VM, instance directory
  or extra LV before retrying the same name. The S3 test removes the stale
  lock in the disposable gateway only after the writer disconnects and all
  cluster nodes are off. See [S3 recovery](../tasks/offsite-backups.md) for
  the operator checks required on a shared store.

  Use `ci-setup.sh ha-restore` for the gateway and SQLite dependencies. The
  directory case needs QEMU virtfs and the `9p` and `9pnet_virtio` modules.
  `restore-to-sql` starts after `backup restore-test`. It includes the import,
  pre-boot disk checks, Firecracker startup and verification of the SQLite
  transactions against the driver's log. The test guest has no login keys.

  The remaining cases use two QEMU guests on a private socket link with Protocol C,
  Single-Primary and `quorum off`, as in the [failover runbook](../tasks/drbd-failover.md).
  The harness records SQLite commits over serial and kills the primary QEMU
  process. With synchronised disks, B must recover every acknowledged value and
  commit a new one while A is offline. A then boots from its original disk as
  an unmounted Secondary. After resync, B unmounts and demotes. A takes over,
  reads the complete journal (including B's write), and commits another value.
  A forensic guest without a network link checks the full journal on a copy of A's disk.
  Four more runs cover replacement and failure cases:
  - **Replacement after losing A's disk:** B stays Primary while a fresh A joins
    with an empty disk as an unmounted `SyncTarget`. B receives the token before
    A boots and commits it on observing `SyncSource`. B checks its role in the
    resync before and after the ACK; its DRBD event stream through demotion must
    show one uninterrupted resync. After full resync and a
    planned handoff, A must read that commit and accept another. An isolated
    guest checks all five acknowledged values on a copy of the replacement disk.
  - **Link loss without a crash:** B observes a DRBD disconnect event and remains
    unmounted. A acknowledges a solo write, stays Primary and reconnects. Only
    after resync and planned demotion of A does B take over. Its isolated disk
    must contain the solo write as well as a subsequent write on B.
  - **Link loss followed by a crash:** after A acknowledges a solo write, the
    harness kills A and boots it from its original disk with no replication NIC.
    Both nodes must stay disconnected, Secondary and unmounted. Separate offline
    inspections must find the solo write on A and only the earlier commits on B.
  - **Missing evidence:** the fixture stops its `drbdsetup events2` observer
    while the disks are current, then kills A. B stays passive even though its
    disk still reports `UpToDate` and a later offline inspection finds all rows.

  These are storage tests. The disconnect notification comes from a test
  observer; the harness plays the manual operator. They do not certify a
  monitoring deployment, automatic promotion policy, physical power loss,
  fencing hardware, or Firecracker guest recovery. For the service-level checks,
  see the [disposable two-host pilot](../tasks/drbd-pilot-test.md).
- **Frontend:** Run `srv-front` and two `srv` processes in one guest, with
  separate Btrfs subvolumes and pinned SSH host keys. A client on a local test
  tailnet runs `node list` over SSH. Both backends must return their own hostnames;
  `--host b` must return only the second. Only the client's tailnet login has
  admin access. No external tailnet credentials or nested Firecracker VMs are used.
- **Btrfs:** Mount two disposable virtio disks in the guest. Run the cold-store
  send/receive tests with and without zstd, including incremental restore and
  checksum rejection. Run the migration preflight against a store on the source
  filesystem and a store on the other disk; only the first may pass. This suite
  uses the guest kernel's Btrfs implementation and does not launch Firecracker.
- **Durability:** Record the guest's block writes and flushes over NBD. For each
  checkpoint, start a new guest with a disk rebuilt through the last flush.
  Check the SQLite request and its binding across admission, execution, and
  completion, and verify the runner's accepted and closed start receipts. A
  deliberately unflushed raw write disappears in flush-only replay but survives
  full replay.
  In disposable source copies, `PRAGMA synchronous = OFF` failed at admission
  (no new flush), and removing the runner's post-rename directory sync failed
  when the accepted receipt was missing after reboot.
- **Networking:** Run the real nethelper with Linux TAPs, network namespaces,
  and iptables-nft. Exercise permitted and denied packet flow, NAT, and cleanup
  isolation. Check that an orphan firewall rule blocks absence proof and that
  retrying an old cleanup receipt preserves a reused TAP's policy.

### VM lifecycle with nested KVM

Run `lifecycle` separately from `all`. QEMU needs access to `/dev/kvm` and
nested virtualization. Use the Firecracker and jailer pair from `make firecracker`
and two guest kernels with different releases. Both need virtio PCI, IP
autoconfiguration, ext4 and XFS built in. The test ran with the Firecracker CI
kernels 6.1.141 and 6.1.155. The outer kernel needs cgroup v2, Btrfs, KVM, TAP, dummy and loop
support. Install `iproute2`, `e2fsprogs`, `losetup`, GNU `cp` and the Btrfs
tools described above. For the mixed-volume phases install `lvm2`,
`thin-provisioning-tools` and `xfsprogs`. The outer kernel needs `dm_thin_pool` and `dm_snapshot`.

```bash
python3 test/qemu/run.py lifecycle --kernel "$QEMU_KERNEL" --modules "$MODULE_DIR" \
    --busybox /usr/bin/busybox --firecracker "$FIRECRACKER" \
    --guest-kernel "$VMLINUX_A" --upgrade-kernel "$VMLINUX_B" --logs /tmp/srv-life-logs
```

The mixed-volume host uses two disposable virtual disks for RAW and LVM.
It fills a separate thin pool past 90%, runs the pool watcher and checks that
the reference LV disappears while the published backup stays readable. It also
interrupts a real metadata reservation and checks recovery twice.
`TestQEMUMigrationSnapshots` discards an extent on the thin origin and checks
that the next migration delta clears only that extent. On a thick LV it fills
the COW area after the last read and requires the runner to reject the snapshot.

Each guest checks ext4 growth, its filesystem UUID and a random payload after
moves through Btrfs and the other pool. The lifecycle runner independently hashes
each pinned snapshot before release. The test compares every published image
with that digest, including live, zero-write, discard and rewrite generations.
`LV-BACKUP` reports payload bytes read before the independent check, time in
`thin_delta` and time inside the comparison callback under the registry lock.
The latter excludes lock acquisition and registry loading. The test deletes
both parents, restores an older generation onto a fresh LV and boots it.
For each of the nine Btrfs, thin and thick export/import pairs, it deletes the
source before importing and checks the filesystem UUID and payload in the guest.
A full VG must leave the original bootable. Deletion must leave only the
thin pool. The provision tests inject lost replies during allocation, copy,
release and growth. The `orb-cold` suite boots twelve Orbs from one shared base
and reports filesystem usage and mean time to readiness as `ORB-SHARED`.

Its Firecracker guest mounts an XFS LV, an ext4 thin LV, a raw device and a
Btrfs-backed image. It checks persistence and growth, then boots after volume
and VM restores. The test releases a RAW claim with the alias configuration
offline, then restores the VM over a managed LV and a new RAW claim. It checks
that the LV stays in its pool and the RAW disk can be claimed again without changing its
bytes. It takes live thick and thin snapshots, checks exclusions, boots a VM
restored onto new LVs and an explicitly selected RAW disk, and compares both
snapshots after changing one 4 KiB block without a mirror. It also boots the
exported VM on a host without the block devices.

For both thick and thin roots, the runner suspends a Firecracker guest with
one thin and one thick data LV. The test checks all three LVM permissions,
removes protection from one disk and expects resume to fail. It checks the
resumed VMM's memory mapping, then simulates an interrupted unlock and boots
with `--discard-state`. A clone boots after the template source has been deleted.
The test checks both data LVs across kernel upgrade and rollback. A fresh host
restores live and stopped guests from offsite VM backups. It checks
the stopped disks byte for byte and reads a generation marker on each live disk.

To measure the cost of keeping a thin snapshot, run `test/qemu/thin_bench.sh`
with an unpacked kernel tree, a directory of Debian packages (see the script)
and `64K` or `256K`. Each guest runs with a snapshot, twice without one, then
with one again. Compare the individual runs: 4,096 random 4 KiB writes with
`fio`, then 8,192 PostgreSQL transactions across four clients. Host contention
affects both throughput and tail latency. These numbers are not CI thresholds.

The next guest checks files on the root disk and two data volumes before reporting
ready. The test switches kernels, fails guest bootstrap and rolls back. It kills
Firecracker, restarts `srv` during backoff and restarts the runner before draining
the host. A 20-second guest flush distinguishes forced stops from clean shutdowns.

The source host boots again from the same Btrfs disk. After a live VM
backup and restore, the test interrupts a portable migration, boots the source
again and retries. The second host checks the migration receipt and volume
checksums, including a detached RAW device, before booting. After migration
completes, the test deletes the source VM and checks that another VM can claim
the RAW device with its contents unchanged. The hosts use an isolated TCP link
and preconfigured TAPs. This suite skips frontend SSH routing, NAT and systemd
unit ordering.

### Native migration with and without the frontend

`cluster` runs four QEMU hosts with separate Btrfs disks on a private Ethernet
hub. The storage host runs the SSH cold store, test tailnet and SSH client.
The frontend routes commands to two independent `srv` hosts, each with its own
network helper, runner and jailed Firecracker guests. No external tailnet or
host network bridge is involved.

`COLD-ROOT` covers all nine Btrfs, thin and thick source/destination pairs.
For both LV types the test interrupts a hydration, then corrupts a second
unpublished replacement to exercise readback. `LV-HYDRATE-BOOT` requires a
fresh LV UUID, the original disk digest and a successful guest boot.

The two backends use asymmetric transfer limits. The `TRANSFER capped` line reports the first payload size and elapsed time for a delegated migration capped at 4 MiB/s. The test checks the cap again in the persisted job. On kernels with the I/O controller, `IO-PROBE` checks the configured write limit and the bytes charged to a disposable helper cgroup. The probe never moves a guest or the runner.

Without the frontend, the driver stops a live receive helper while it holds the storage locks. It waits for a backup to stage its root image before starting a cold migration. The cutover must finish within 60 seconds without the driver releasing the helper. The test then retries the same pending generation, verifies the backup and inspects the migrated VM.

Run `go test -race ./internal/{transfer,vmrunner,provision,service,offsite,coldstore} -run 'Transfer|ColdAndPreCopyMigrationOverSSH|SSHRemoteBudgetWait|Pipeline|ColdHydrateCutover|BackupJob'`. The SSH test sets the sending and receiving host limits in turn, with no job cap, and counts the payload at both ends. The runner writes and verifies three images under a virtual clock. Two pools share a disk budget while the third uses the default group. These tests use temporary files rather than physical LVs.

`TestTransferQuotaLifetime` checks the last millisecond of a quota and a failed refill. `TestTransferQuotaThroughput` bounds both elapsed time and the number of requests for 4096 writes. Run `go test ./internal/vmrunner -run '^$' -bench BenchmarkTransferUnix -benchmem` to compare disabled, unrelated and active limits with 1, 4 and 16 jobs. The benchmark sends quota requests over a Unix socket and discards the payload. Compare time per 32 KiB write across runs. Use the cluster test to measure migration throughput.

Use the `lifecycle` prerequisites, one guest kernel, the `net` firewall tools
and modules, OpenSSH client and server tools, `zstd`, `setpriv` and `fallocate`.
Allow 1536 MiB per QEMU host plus room for the build. Run separately from `all`:

```bash
python3 test/qemu/run.py cluster --kernel "$QEMU_KERNEL" --modules "$MODULE_DIR" \
    --busybox /usr/bin/busybox --firecracker "$FIRECRACKER" \
    --guest-kernel "$VMLINUX_A" --logs /tmp/srv-cluster-logs
```

To compare migration sources, append `--migration-bench 3 250` to that
command. This runs only the benchmark, with three repetitions per case and
a 250 ms pause after each guest write cycle. Repeat with `3 75` for more
frequent writes. Run one cluster at a time on an otherwise idle host.

Each VM uses the same backend for an 80 MiB root and a 16 or 64 MiB data
volume, plus a local volume backup. The source rotates between Btrfs, Thin
and Thick. All cases use a Btrfs target, 8 MiB/s, `--prepare` and an immediate
`migrate commit` (two live rounds and a final delta). The benchmark checks
the guest data, source fence and cleanup just like the regular cluster run.
`LOAD` reports completed write cycles per second up to the last source probe.
The delay follows synchronous writes, so compare the observed rates too.
`WARM` reports the guest HTTP gap and total command time. `BENCH` reports
source runner calls as `tool:count:seconds` (10 ms clock resolution), then
the median and nearest-rank P95 by case. With three samples P95 is the maximum.
These small guests measure fixed costs, not production database throughput.

For the sparse Thin comparison, use `--migration-bench 5 250 --migration-large 8192 --block-verify alternate`. This alternates full and incremental verification with an 80 MiB Btrfs root and an 8 GiB Thin data LV without a backup slot. Use `--migration-large all` to add 256, 1024 and 4096 MiB cases. Compare medians; use at least 20 repetitions before reporting P95.

Use `--migration-bench 1 250 --migration-large 102400 --block-verify incremental` for the 100 GiB Thin case. The test creates sparse raw files in `/var/tmp` and resizes the guest staging filesystems between 24 GiB and 256 GiB. It checks interrupted live receive, refusal before shutdown, ordinary commit with enough room, local return and direct sparse commit. `PACK-MATCH` compares full pack hashes independently of the production index. `SPARSE-IO` reports sampled growth and device I/O, not an exact peak. The regular cluster also exercises local return and a fresh direct commit on small disks.

The `btrfs` suite also runs `TestBtrfsIndexedMigration` across two filesystems. It checks 100 incremental generations against full reads, verifies inherited deadlines and exercises receipt recovery. The cluster's shadow runs compare local send counts against the number of successor generations. The first generation uses a full scan on each side.

For a faster check, run `go test ./internal/service -run TestColdAndPreCopyMigrationOverSSH`.
It uses real SSH and SQLite with a simulated runner. It checks owner permissions,
timer restart, coordinator identity, budget refusal with delayed acknowledgements,
cleanup after a failed target start and a stale start against a reused name. The
`btrfs` suite requires the `TestNativeMigrationFilesystemIntegration/pre-copy`
subtest to pass. It compares whole disk contents after incremental sends,
including overwritten regions, punched holes and truncation.

The cluster test compares source NIC bytes for two migrations from the same image.
The second transfer must skip the shared base. The guest checks its data by
printing SHA-256 digests and a boot ID on each boot. The suite also exercises
return migration with a volume, pooled and fixed memory, migration from cold
storage, placement, duplicate names, capacity limits and a backend that dies
during creation.

The staged frontend case checks three distinct generations, including a fresh
live delta during commit. The delegated case checks that the source timer
advances after the frontend disconnects and the next session can commit.
The direct case runs with the frontend down. It
interrupts live sync, checks the source boot ID and retries the pending round.
The harness also kills the source daemon after it records a new generation
but before it deletes the previous parent. Two more syncs must advance the
journal while the guest keeps writing. The test checks timer progress, refusal
of a 1 ms budget, cleanup of journals and snapshots, and rejection of a replayed
start. A separate Go test varies the write rate under the same 25 s budget
to exercise both decisions without relying on host speed.

The harness compares the writer's last digest from the source serial log
with the data read on the target's first boot. It compares independent hashes
of both full root disks before boot for a stopped VM and live migrations
with and without a shared base. The crash case hashes the attached volume,
its backup slot and a detached volume before and after recovery. The guest
must read the shutdown marker written to the volume after the last live sync.
The harness interrupts a one-shot job and
overlaps sync with commit. Cold, one-shot and staged runs with a cached base
use the same guest writer. Source events must match the confirmed rounds
and record one successful cutover.
Cold must send at least 8 MiB. Each pre-copy final stream must stay below
4 MiB and half the cold stream. Compare the guest probe gap, phase times and NIC bytes from those runs.
The gap includes probe latency. A single run does not establish a speedup.

The `PRECOPY-ROOT` cases pair each source root (Btrfs, thin, thick) with each data backend. The data backend also selects the target root. Extra disks arrive as images. Before boot, the test compares full hashes of the root, database, backup slot and, where present, WAL and detached archive. It exhausts the source VG during WAL snapshot creation, retries the pending generation and checks that the backup and migration parents remain distinct. The `thin-cold` and `thin-live` runs use the same writer and 8 MiB/s cap. `THIN-LIVE` reports the stream duration, estimate and measured HTTP outage separately.

The receiver pauses after 256 KiB so the harness can fill the target, cut
connectivity or kill the frontend, source or target. After each host crash
the harness restarts all four hosts from disk. It checks the source fence,
discards the incomplete transfer on the destination and explicitly aborts
before restarting the source. Another test stops the router after it validates
the import receipt, before it sends `migration complete`. The harness kills
all four hosts and reboots them from disk. It matches the receipt to the source
fence, replays preparation and completion, checks that the source cannot start
and compares the root and volume digests after booting the target. A separate
client disconnect tests loss of the reply. These are operator recovery steps, not
automatic retries. See [migration recovery](../getting-started/multi-host.md#interrupted-migrations).

For a replicated disk rather than a migration, run the separate
[DRBD Firecracker takeover test](../../test/qemu/drbd-vm.md). It verifies
SQLite commits on both the original Btrfs image and a separate replicated
data volume. The second run includes a diskless witness and compares the
root disk marker across the restart. In both cases the harness confirms
that the primary QEMU process has exited before authorizing promotion.
The same suite runs [eleven history controls](../../test/qemu/drbd-vm.md#can-the-standby-identify-a-missing-write).
After fencing A it requests normal promotion on B, checks the kernel decision
and compares both replicas byte for byte. Cases include an outstanding write,
one-way network loss and a paused standby. Two cases repeat the promotion
request after rebooting B and the witness.

For the separate [live rejoin pilot](../../test/qemu/drbd-vm.md#live-rejoin-pilot),
append `--live-rejoin 0` to the `drbd-vm` command for the fault matrix or
`--live-rejoin 5` for the matrix and 20 benchmark runs. Use a separate log
directory and run one cluster at a time. The pilot drives DRBD directly.
The `ha-cluster` takeover runs exercise the SSH API. Run each direction
(`SRV_HA_TAKEOVER=a-b` and `b-a`) both with the default stopped rejoin and
with `SRV_HA_LIVE=1`. The live cases require new guest acknowledgements
during a throttled resync. They restore the owner's pre-reservation database,
then restore `reserved` during sync and after completion. Each replay checks
the original start receipt and rejects a stale witness boot. `--live` alone
must not call `drbdsetup connect`. The test compares both disks with the
guest ledger after switching back. The second VM uses stopped rejoin.

Two SSH sessions prepare different takeover IDs for the same VM. Only one
may create a reservation. On the management guest, two `srv-fence power-off`
processes race against a simulated switch that logs the action but loses its
reply. Including a retry, the log must contain exactly one action. The driver
separately kills and reaps the owner. After the crash, srv must reject a proof
issued before a service restart, a wrong asset, an old observation and a
probe without a restart interlock. The harness hides the witness runner
socket between challenge and confirmation while DRBD still has quorum.
The driver kills srv after challenge consumption, then either before promotion
(stopped) or after the runner persisted promotion (live). It also kills srv
after ownership commits, during guest startup before the ready nonce and
after readiness. Reconciling twice must preserve the stopped state or the
running PID. Retrying startup must finish the same guest boot.
After switching back, the test compares every logical byte of both stopped
VMs across hosts and checks the third backup against the original series.

Run each `SRV_HA_FAULT` case separately in both takeover directions. Leave
`SRV_HA_LIVE_EXIT` unset. These cases end without a completed rejoin.

| Fault | `SRV_HA_LIVE` | Required outcome |
| --- | --- | --- |
| `partition` | `0` | Stop the witness event reader before disconnecting the data link. The primary acknowledges writes on both disks, then crashes. The standby refuses a takeover challenge and guest start before and after the witness reboots. |
| `device` | `0` | A full thin pool blocks planning. After freeing space and enabling HA, detach only the standby data disk between challenge and confirmation. The current root disk alone must not permit promotion. |
| `stale` | `0` | Outdate only the attached data disk after challenge issuance. Both volumes retain quorum and the root stays current. The target must reject the proof and remain Secondary. |
| `owner-loss` | `1` | Kill the new primary during `SyncTarget`. The secondary must reject start and takeover after restarting srv. After removing the maintenance marker, the runner must refuse normal startup twice without changing the rejoin record. |

With `SRV_HA_LIVE=1`, set `SRV_HA_LIVE_EXIT=isolated` to stop the guest
before connecting. The test rejects an early connect and a stale witness,
restores both databases and repeats the stopped check with the original ID.
It also claims a DRBD device through device-mapper and invalidates the
witness boot receipt between the two connects. Neither may go unnoticed.
Set `SRV_HA_LIVE_EXIT=syncing` to stop the guest during `SyncTarget`.
The test restores `reserved`, disconnects each side of the data link and
replays `connecting` after the returning host reached `standby`. CI runs both
cases in both directions and compares both disks with the guest ledger.

### Orb cold storage across host restarts

Use the same nested KVM setup with one guest kernel that supports virtio-vsock.
Install OpenSSH client and server tools, `zstd` and Python 3 with `AF_VSOCK`
support. The harness copies the local Python interpreter and standard library
into a small ext4 guest image to run the repository's Orb agent.

```bash
python3 test/qemu/run.py orb-cold --kernel "$QEMU_KERNEL" --modules "$MODULE_DIR" \
    --busybox /usr/bin/busybox --firecracker "$FIRECRACKER" \
    --guest-kernel "$VMLINUX_A" --logs /tmp/srv-orb-logs
```

The Orb writes 8 MiB of random data before a cache stop. The test calls the
retention sweep just before and at the deadline instead of waiting an hour.
It cuts the SSH upload and then fills the second host's disposable Btrfs disk.
Both failures must leave the local disk byte-for-byte intact. A successful retry
must remove the local disk and cached RAM.

Both QEMU hosts boot again from their respective disks. The test cuts the
first download and checks that the Orb stays stopped without a partial rootfs.
On retry the guest must report the original SHA-256 digest and a new boot ID.

## Firecracker and Btrfs recovery

Run on a disposable Linux host with root, systemd, `/dev/kvm`, Btrfs and
loop-device support, `btrfs-progs`, and `iproute2`. Supply a compatible static
Firecracker and jailer, and the prepared Orb kernel and rootfs from the
[Orb setup guide](../examples/amp-orbs.md). Build all three srv binaries from the same
checkout:

```bash
go build -o /tmp/srv-vm-runner ./cmd/srv-vm-runner
go build -o /tmp/srv-cold-store ./cmd/srv-cold-store
go test -c -o /tmp/srv-service.test ./internal/service
sudo python3 test/firecracker_orb_ram_cache.py \
    --runner /tmp/srv-vm-runner --cold-store /tmp/srv-cold-store \
    --firecracker /path/to/firecracker --jailer /path/to/jailer \
    --kernel /path/to/vmlinux --rootfs /path/to/rootfs.img \
    --service-recovery /tmp/srv-service.test
```

The harness kills a process running the real service command handlers at two
barriers: after `done` but before delivering the reply, and after the runner
returns bound stop proof but before the service finishes the stop. A fresh
process opens the same database, runs the startup receipt sweep, and either
reads `done` without the runner or resumes the original `executing` request.
Both cases then offload and hydrate the Btrfs disk, boot without cached RAM,
and check the file written before the stop. Tailnet command delivery, network
cleanup, and SSH transport to cold storage are fixtures; Firecracker, the
guest agent, SQLite, and Btrfs send/receive are real. The test does not contact
an installed srv.

## Fuzzing

```bash
go test -run='^$' -fuzz='^FuzzSetupHandler$' -fuzztime=20s ./internal/nethelper
```

Targets:

| Package | Targets |
| --- | --- |
| `internal/provision` | portable manifest validation, portable TAR parsing, block target retries, interrupted kernel upgrades and rollbacks |
| `internal/nethelper` | setup HTTP handler |
| `internal/storage` | mountinfo line parsing, mountinfo unescaping |
| `internal/service` | command request, import options, size, integration gateway path |
| `internal/config` | provider base URL, guest auth tags, machine shape |
| `internal/vmrunner` | start-result validation, start-response validation, stop retries, cold disk recovery, thin backup promotion |

A returned error is a normal result only when the target's contract expects one;
a panic, hang, or violated contract fails. The committed seeds run in the normal
`go test` tier.
The nightly workflow discovers every fuzz target in the six packages above,
checks that all 19 required targets are present, and runs each for two minutes.
On failure, download the package's `fuzz-*`
artifact and restore its contents under that package's `testdata/fuzz/`.

## Mutation audit

```bash
python3 test/mutation_audit.py
```

The audit copies the worktree, verifies the unmodified focused tests pass, then
disables one durable guard at a time. Each mutant must trigger its expected
assertion in the named test. An unrelated failure, surviving mutant, missing
anchor, build/setup failure or timeout
fails the audit. Store checks cover pool resize request IDs, cache-stop commands,
cleanup fences and TAP identity, deleting-state commits, request rebinding,
begin-phase gating, import collisions, and the phase and publication of import
receipts. Migration mutants change the confirmed parent, ignore the downtime
budget or projected writes, keep a terminal fence active, skip grant revocation on volume writes
and let another peer consume the start grant. The audit also checks
migration and deletion policy and verifies that
only srv's explicit create refusal (exit status 3) releases a `creating` fence
in the dispatcher. HA backup mutants skip LV cleanup, ignore a changed policy
or manifest, bypass the owner and thaw checks, or accept a stream without a
release receipt. The original worktree is not modified.

## Benchmarks

```bash
make bench
```

Benchmarks cover store reads/list/admission and service parsing. They are not a CI
gate; run them when changing those paths.

### Offsite resource benchmarks

Run these separately from the Go suite. The largest index case writes two
256 MiB objects under `TMPDIR`. Allow at least 2 GiB of free RAM and use a
separate process per measurement: Linux reports peak RSS for the process.

```bash
GOMAXPROCS=2 go test ./internal/offsite -run '^$' -bench '^BenchmarkS3Presence$' -benchtime=1x -benchmem -count=3
for size in 1TiB limit; do
  for op in encode parent; do
    GOMAXPROCS=2 GOMEMLIMIT=1400MiB go test ./internal/offsite -run '^$' \
      -bench "^BenchmarkIndexRAM$/$size$/$op$" -benchtime=1x -benchmem
  done
done
```

The S3 fixture counts HEAD requests against a local HTTP server. The 20 ms
cases delay each response. Both benchmarks use synthetic indexes without disk
payload. `B/op` counts cumulative allocations, `peak-RSS-KiB` includes setup.

For local disk usage, prefix the [lifecycle command](#vm-lifecycle-with-nested-kvm)
with `SRV_QEMU_IMAGE_COW=1`. This selects only the disposable Btrfs host.
Compare the `OFFSITE-COW` rows in `cow.log` against `stage=empty`. The test
fully rewrites a 32 MiB image before each backup, switches from one store to
two staggered stores, verifies every restore and deletes the VM. The counter
excludes metadata and the stores themselves.

## Known limits

- QEMU durability covers a flush-prefix loss model on ext4. It does not cover
  torn writes, other filesystems, or storage that violates flush guarantees.
- QEMU networking uses iptables-nft and a disposable guest topology, not every
  firewall backend or production network topology.
- The service concurrency model covers contention around a bound cache stop,
  not arbitrary goroutine schedules or every lifecycle command.

`TestDeleteProofQuiescesGatewaysBeforeReceipt` requires both established tunnels
and CONNECT requests still dialing at deletion to close without bytes. An
ordinary dial failure without cancellation still returns HTTP 502.
