# Scrape srv with Prometheus

The exporter is off by default. Set `SRV_METRICS_ADDR=127.0.0.1:9464` in
`/etc/srv/srv.env` and restart the control plane. Leave the variable empty to
disable it. The listener serves plain HTTP without authentication. It exposes
all non-deleted instances, including Orbs, regardless of SSH visibility. Use
loopback or restrict access to trusted scrapers.

For Prometheus on the same host, add this job under `scrape_configs`:

```yaml
- job_name: srv
  scrape_interval: 30s
  static_configs:
    - targets: ['127.0.0.1:9464']
```

Check `GET /metrics` with `curl -fsS http://127.0.0.1:9464/metrics` on the
host. A concurrent scrape, inventory or event query failure, or an expired
eight-second collection budget returns HTTP 503. Missing live measurements
are omitted, not reported as zero. No guest agent or Wazuh enrollment is needed.

## Monitor local and HA storage pools

Load [pools.rules.yml](../../contrib/prometheus/pools.rules.yml) under `rule_files`.
Use a 30-second scrape interval and job `srv` or `srv-ha`. Keep expected targets
configured: the rules can identify a removed target from history for one hour.
Test with `promtool test rules contrib/prometheus/pools.test.yml`.

Every 30 seconds srv asks the local runner for one report, even if the exporter
is off. Scrapes and admin `status` read the cache. `srv_pool_report_up` reports
host-wide success. `srv_pool_expected_resources` counts resources after alias
resolution. `pool` is the alphabetically first configured alias. `resource` is
`vg` for thick storage, `data` or `metadata` for thin storage, or `snapshot`
for the highest active classic COW percentage in a VG. A full VG alone does
not imply that a thin pool is full.

Check `srv_pool_up` and `srv_pool_last_success_timestamp_seconds` first. A failed
query or a report aged 60 seconds suppresses capacity values. `srv_pool_level`
reports 0 normal, 1 warning (70%), 2 critical (85%), 3 stop advised (90% used
or projected, or below reserve), 4 unsafe, 5 measurement unavailable. These are lab thresholds.
Check the runner and LVM before acting on missing or unsafe measurements.
At level 3 inspect the affected resource. The runner independently checks
[pool reserves](volumes.md#pool-reserves) before allocating space. Its decision
does not wait for an alert or its recovery window. Local virtual thin volumes
can still overcommit. No rule stops guests or deletes data. Alerts clear after
five minutes with three percentage points of margin.

`srv_pool_used_percent` shows physical usage. Except for snapshots, compare
`srv_pool_size_bytes`, `srv_pool_free_bytes` and `srv_pool_promised_bytes`.
The latter includes potential rewrites of thin LVs. `srv_pool_allocatable_bytes`
is the rounded balance for **that resource** after commitments and the
[minimum reserve](volumes.md#pool-reserves). Check both thin resources.
`srv_pool_reserve_bytes` is absent when unconfigured. This triggers a separate
warning and disables forecasting for that resource.

Prometheus uses the faster decline in physical free space over 15 minutes or
two hours. It warns below 24 hours to reserve and pages below two hours.
`srv_pool_epoch_timestamp_seconds` starts a new window after restart, a failed
measurement, replacement, resize or reserve change. Missing or repeated samples invalidate
the affected window. Route `SrvPoolCritical`, `SrvPoolStop`, `SrvPoolUnsafe`
and collection failures to the on-call operator. Test delivery separately.

## Managed DRBD pairs

Use a separate job named `srv-ha` with **both data hosts** as static targets.
Keep those targets during maintenance. The witness and the isolated maintenance
service do not run an exporter. Monitor the witness independently. If you use
service discovery, also alert on each expected target disappearing: `up == 0`
only catches a target that Prometheus still knows about.

Load [ha.rules.yml](../../contrib/prometheus/ha.rules.yml) under `rule_files`.
Test it with `promtool test rules contrib/prometheus/ha.test.yml`. Route
critical alerts outside the pair. Use the [incident matrix](drbd-ha.md#ausfall--und-abbruchmatrix)
for every alarm. An alert disappearing because its source failed is not recovery.

| Alarm | Where to start and when to clear |
| --- | --- |
| `SrvHAScrapeMissing` | Check host power, maintenance marker, listener and target list. Clear after both expected scrapes return HA series. A timeout is never fencing evidence. |
| `SrvHAObservationMissing` | Check SQLite, the local runner socket, DRBD and pool. Clear after fresh complete inventory and matching journals. A resource can be absent during provisioning or teardown. |
| `SrvHAUnsafe` | Freeze changes. Save both `ha status NAME` reports, host inventory and audit. Clear only when one owner, current boot receipts, direction, quorum and unsuspended I/O agree. Confirm externally if a host is unavailable. |
| `SrvHARedundancyLost` | Compare local disk, data peer and witness separately. Clear after all volumes are current and both links established. Resync temporarily reduces redundancy. |
| `SrvHARecoveryRequired`, `SrvHANoProgress` | Read `ha operation ID` and inspect each volume. Check for an expected operator wait before retrying. Clear on confirmed completion or, for a stall, renewed progress on every affected volume. |
| `SrvHABackupAttention` | Read `backup schedule` on the owner. Check policy, store identity, due slot and restore receipt. `maintenance_required` means a stopped-only backup is due. `live_guest_required` means a live policy is waiting for the running owner. A restore test alone needs neither action. |
| `SrvHABackupRecovery` | Check guest writes and the local snapshot journal. See the [recovery matrix](drbd-ha.md#ausfall-und-abbruchmatrix). Clear only after confirming thaw or guest exit and snapshot removal. |
| `SrvHAPublicationPending` | A local publication receipt has remained outstanding for two minutes. Check the writer and store lock, including manual destinations and former owners. Never force an unlock based on this alarm. |
| `SrvHAPoolReserve` | Check `lvs` data and metadata usage on both hosts. Clear after restoring measured headroom. |
| `SrvHABackupReserve` | Compare the lowest recorded snapshot reserve with the peak write rate times remaining upload time. Supply `srv_ha_backup_reserve_bytes` per `job,instance`. The recorded minimum can stay low until cleanup. Check the local journal before another capture. |

The thresholds for idle time, pool reserve, backup age and backup reserve have no universal
default. After measuring normal waits, throttled resync and peak allocation,
provide recording rules `srv_ha_idle_limit_seconds`, `srv_ha_pool_reserve_bytes`, `srv_ha_backup_age_limit_seconds` and `srv_ha_backup_reserve_bytes`
with one sample per `job,instance`, for example `up{job="srv-ha"} * 0 + N`
with the measured value in place of `N`. Each alert needs its corresponding rule to fire.
Monitor thin metadata separately. `srv_ha_pool_free_bytes` reports allocatable
data bytes and disappears when the runner cannot confirm capacity.

`srv_ha_backups` counts local jobs by phase. `srv_ha_backup_max_duration_seconds` and `srv_ha_backup_min_reserve_bytes` summarize open runner receipts. `srv_ha_tested_backup_max_age_seconds` measures the oldest tested recovery point across observed owners, not the time since the last drill. Missing samples do not imply a recent backup. Check `ha status NAME` for individual values. The coverage cache refreshes every five minutes.

`srv_ha_backup_max_age_seconds` reports the largest age of the latest confirmed backups across observed owners. Compare `backup_age_seconds` in `ha status NAME` with the tested recovery point to see whether drills lag behind backups. Pending publication can leave the current age unknown.

`srv_ha_resources` counts each `backup_full_scan_*` reason once per binding, even if several disks fell back. A first capture or owner change can legitimately report `backup_full_scan_no_parent`. `SrvHABackupFallback` flags an unusable index, an index size limit or an unclassified reason. Check the manifest for the affected disk. Older manifests can omit the reason, so absence does not prove a delta. For `backup_cleanup_pending`, inspect the runner journal and pool reserve before retrying.

The scrape reads local bindings and cached inventory. With the exporter enabled,
srv refreshes HA inventory every 15 seconds with a three-second timeout.
Only the background sampler updates this cache. When a binding changes, srv
waits for a matching observation before comparing roles and receipts.
`srv_ha_bindings_up` and `srv_ha_inventory_up`
report query success. A failed runner does not suppress ordinary VM series.
Use `time() - srv_ha_inventory_last_success_timestamp_seconds` for the age of
the last successful host query. `ha status NAME` tracks the last complete
observation of that resource separately. Before
first success the timestamp is absent. `srv_ha_bindings{role}` counts active
bindings by local DRBD role or `unknown`. `srv_ha_resources{reason}` counts affected
local bindings per category, including open phases (`pending`, `running`,
`awaiting_proof`, `recovery_required`). A VM may have several reasons. Do not
sum the two hosts to count VMs. Only nonempty categories appear.

`srv_ha_resync_max_idle_seconds` tracks the longest wait for a new low in
remaining KiB on any syncing volume. `srv_ha_operation_max_idle_seconds` tracks
open operations since a step change or progress. Both start at first observation
and reset on service restart. Missing counters do not mean zero remaining.
The [backup schedule](offsite-backups.md#schedule-backups-and-retention) runs
independently. With HA enabled, a background reader checks shared
receipts every five minutes with a 30-second budget. Failed, missing, older
than six minutes or pre-handoff results mean `backup_unknown`. No scrape
contacts peers or backup stores. A receipt is not a new check of chunk contents.

Forward structured `HA audit` events to storage outside both hosts. Correlate
`origin`, `actor`, `action`, `name`, `operation`, `generation` (0 if unknown)
and `reason`. A peer actor identifies the calling node. `ok` means the request
was handled, not necessarily completed. Check the accepting journal, especially
after `reply_failed`. Keep proof material and credentials out of incident notes.

## Per-VM series

`vm` is the instance name. Counters can reset when a VM, TAP or cgroup is
recreated. Use `rate(srv_vm_cpu_seconds_total[5m])` for cores consumed or
`increase(srv_vm_unexpected_restarts_total[1h])` for recent automatic restarts.

| Series | Meaning |
| --- | --- |
| `srv_vm_state{vm,state}` | One sample with value 1 for the current stored lifecycle state, not a guest health probe. |
| `srv_vm_unexpected_restarts_total` | Persisted `auto-restart` events for the current instance ID, excluding manual restarts. |
| `srv_vm_vcpus`, `srv_vm_memory_configured_bytes` | Configured guest resources, including stopped instances. |
| `srv_vm_runner_metrics_up` | For instances with a recorded Firecracker PID, 1 if the runner returned CPU and memory metrics, 0 on failure. |
| `srv_vm_cpu_seconds_total` | Host CPU time used by the VM cgroup, summed across cores. |
| `srv_vm_memory_current_bytes`, `srv_vm_memory_limit_bytes` | Cgroup usage (including cache and VMM overhead) and finite limit, not guest free memory. |
| `srv_vm_network_receive_bytes_total`, `srv_vm_network_transmit_bytes_total` | Guest direction: host TAP transmit and receive respectively. |
| `srv_vm_disk_read_bytes_total`, `srv_vm_disk_write_bytes_total`, `srv_vm_disk_reads_total`, `srv_vm_disk_writes_total` | Bytes and operations charged to the VM cgroup by host block device (`device` = major:minor). Stacked devices can account for the same I/O at multiple layers. |
| `srv_vm_disk_average_latency_seconds` | Per-device moving average from `io.stat` field `avg_lat`, converted from microseconds. |
| `srv_vm_io_stall_seconds_total` | Cgroup PSI `io.pressure` time with at least one task stalled on I/O (`some`), **not** request latency. |

### Disk accounting prerequisites

The control plane must be able to read `/proc/<Firecracker PID>/cgroup` and
the VM's cgroup v2 files under `/sys/fs/cgroup`. For `io.stat`, delegate `io`
in `srv-vm-runner.service` alongside `cpu memory pids`. The runner must enable
`+io` in `cgroup.subtree_control` at the delegated root, `firecracker-vms`,
`firecracker-pools` and each pool before launching VMs. Without that controller
the byte and operation counters may be absent even when PSI is available.

Many kernels and SSDs do not report `avg_lat`. The series only appears when
the kernel supplies it. This measures host block I/O, not guest read/write
latency or percentiles. The exporter does not change `io.latency` policy or
estimate latency from throughput, stall time or scrape duration.

## Native migration

These series cover the whole host. They have no VM, peer or token labels.
Counters reset when the control plane restarts. Use
`rate(srv_migration_sent_bytes_total[5m])` on the source for bytes per second.
Adding the receiver's rate would count the same stream twice.

| Series | Meaning |
| --- | --- |
| `srv_migration_transfers_active` | Local base and disk send or receive calls in progress, including time inside the runner. |
| `srv_migration_transfers_queued` | Base and disk transfers waiting for a service instance lock. Excludes runner queues and scheduled timers. |
| `srv_migration_sent_bytes_total`, `srv_migration_received_bytes_total` | Btrfs stream bytes written by the source or read by the destination, including retries and partial transfers. Excludes metadata, probes and SSH overhead. |
| `srv_migration_full_scans_total{reason="source_snapshot"}`, `srv_migration_full_scan_bytes_total{reason="source_snapshot"}` | Fresh rootfs hashes and logical bytes hashed during successful source snapshot preparation. Omitted until the runner reports a scan. Cached manifests don't count. |
| `srv_migration_precopy_jobs` | Source journals still in use, including jobs between rounds. Excludes cleanup. |
| `srv_migration_oldest_confirmed_snapshot_age_seconds` | Time since the oldest active job's last confirmation, measured from confirmation rather than snapshot creation. Omitted if no active job has a confirmed generation. |

For one VM, run `srv inspect NAME` on the source. A `migration-round` event
records each confirmed round and its downtime estimate when available.
`migration-cutover` records the coordinator's measured time from source
preparation through successful target start. It does not measure guest
readiness. A missing report does not mean zero downtime.

## Host storage

`srv_btrfs_physical_free_bytes` covers the entire Btrfs filesystem containing
the srv data directory. It sums device capacity assigned to Btrfs via
`BTRFS_IOC_DEV_INFO` and subtracts data, metadata and system `disk_used`
from sysfs, including redundant copies. This includes unused space inside
allocated chunks. Missing devices or incomplete accounting suppress the series.

Use `srv_btrfs_available_bytes` (`statfs` available blocks) for space usable
by the service. RAID profile, metadata needs and reservations can make this
smaller than raw free space. Neither value guarantees that a write will fit.
