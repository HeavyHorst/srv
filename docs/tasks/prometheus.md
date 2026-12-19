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
