# DRBD real-system pilot

Run [`test/drbd_pilot.py`](../../test/drbd_pilot.py) from a **third Linux Tailnet client**, not from A or B. It tests the [manual runbook](drbd-failover.md); it is not a failover controller or a CI job. Do not point it at an installed shared system. A successful storage-only QEMU run does not count as this pilot.

## Prepare the disposable site

- Use two isolated systemd machines with KVM available to Firecracker, matching srv/runner/jailer/Firecracker binaries, guest kernel and image, numeric IDs and service configuration. Follow the runbook for single-primary DRBD 9 Protocol C, quorum off, auto-promote off, disconnect on conflict, a `noauto` Btrfs subvolume at `/var/lib/srv`, and the mount-assert drop-ins on **both** hosts. Use one resource named `srv`, one volume and one peer. Keep all three units disabled everywhere. Confirm that nothing else can mount or promote. A starts mounted, B starts passive. Do not install or repair the stack during a test.
- Give the test actor full inventory visibility. Create exactly two disposable VMs: one running app VM and one deliberately stopped VM. Confirm they are real Firecracker VMs on the expected machine, not test doubles. Record CLI inventory, guest identity, image versions and effective unit and DRBD configuration outside both hosts. The [Firecracker recovery fixture](../reference/testing.md#firecracker-and-btrfs-recovery) exercises real guests, but its local transport stand-ins are not sufficient here.
- Put the test application **inside the running guest**, reached via its usual Tailnet name with verified HTTPS. Its `GET /health` returns `ok`; `PUT /receipts/<token>` commits the supplied text token to that guest's replicated persistent disk and returns the token only **after** durable commit (e.g. SQLite with `synchronous=FULL`). `GET /receipts/<token>` must read the stored value or return 404 for a missing key. No echo handlers, caches, client retries on writes, shared external databases, proxy fallback or alternate healthy replica. Verify the missing-key and durable-write behavior when commissioning the app. Limit the writer to this disposable pilot tailnet.
- Use pinned keys from trusted provisioning for both unique management addresses and the stable logical srv name. No SSH aliases that change destination, prompts, key enrollment or trust-on-first-use. The pilot uses standard port 22, agent/default key, and its own known-hosts file. Check the machine IDs and map the immutable A asset ID to its management identity at the console. A and B must be different from each other and the client. Record the Tailnet node IDs/IPs for srv and the guest, and match them after handover; do not accept a newly enrolled node or replacement host key. Check the same guest is serving the receipt reads.
- Prepare independent BMC/hypervisor power control and a switch/hypervisor rule blocking **every** replication path without blocking management. Validate with the operator that power-off can be maintained despite restart policies/watchdogs. Run timestamped replication event capture with gap detection and disconnect alarms outside A and B; keep clocks synchronized. The driver's before/after samples are **not** a continuous history. A last green sample is not permission to promote.
- Client needs Python 3.9+, OpenSSH and curl. Hosts need util-linux, DRBD utilities, Python 3.9+, systemd with `busctl --json=short`, cgroup v2 and a dedicated sudo-capable pilot account. Use the stock runner under `system.slice`. Root must see all host PIDs and their `/proc/PID/exe` and `/proc/PID/cgroup`, not a container PID namespace. The driver uses `sudo -n` only on the explicitly named machines. Keep the credentials and evidence outside DRBD. No tool installs, new credentials, network rules or DRBD changes are performed by the driver.

Example private client configuration; replace every example value from the pilot inventory:

```json
{
  "a": "pilot@mgmt-a.example.invalid", "a_id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "b": "pilot@mgmt-b.example.invalid", "b_id": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
  "srv": "srv.pilot.example.invalid", "known_hosts": "/secure/pilot/known_hosts",
  "srv_node_id": "nExampleSrv", "app_node_id": "nExampleGuest",
  "firecracker_bin": "/usr/bin/firecracker", "guest_ready_seconds": 180,
  "device": "/dev/drbd0", "fsroot": "/@srv", "running": "canary", "offline": "parked",
  "app": "https://canary.pilot.example.invalid", "a_asset": "pilot-chassis-A",
  "fence_probe": "/secure/pilot/read-fence-status"
}
```

The client needs `tailscale whois --json`; pin the provisioned `Node.StableID` for each endpoint. Every application check verifies the IDs for all addresses returned by client DNS.

Set `firecracker_bin` to the actual runner executable setting (`SRV_FIRECRACKER_BIN`) and `guest_ready_seconds` to srv's effective guest readiness timeout in seconds (`SRV_GUEST_READY_TIMEOUT`, rounded up). Verify both settings on both hosts before the drill. The binary must be present outside DRBD on both hosts and must not change during a run. Root scans actual executable links, checks the content of matching jailer copies against this binary, and reads populated `firecracker-vms` and `firecracker-pools` cgroups independently. A passive host must have neither a matching process nor any populated guest group. On the active host both inventory entries must have kind `vm`; only the canary's inspected Firecracker PID may exist, in exactly its own named cgroup. An empty cgroup is not a running VM.

### Fencing from the independent client

For `crash`, `solo` and `gap`, build `go build -o srv-fence ./cmd/srv-fence` and install it on the independent Linux client in a trusted directory on `PATH`. Keep the configuration, executables and their parent directories under operator control. The driver passes `asset` (from `a_asset`), `fence_probe` and optionally `fence_command` and `state_dir` to `srv-fence` on stdin. Use absolute paths without shell arguments. Both executables receive only the immutable asset ID. Keep management credentials in the hooks' private configuration. The probe needs read-only access.

Without `fence_command`, the operator powers off A and inhibits restart manually. To let the driver do this instead, add `"fence_command": "/secure/pilot/power-off"` and `"state_dir": "/var/lib/srv-fence"` to the site file. Create that directory on persistent storage, owned by the operator running the tool, mode `0700`. Use the same directory and asset ID for every VM and every run on the independent client. **This shuts down the whole host, including unrelated VMs.**

After explicit confirmation, `srv-fence power-off ASSET` checks that the host is on and durably creates `ASSET.power-off` in `state_dir` before calling the command once. The command must wait for shutdown and inhibit restart. Its output cannot prove the fence, so the tool invokes the independent probe again. Each hook has 45 seconds. The marker remains even on error or timeout. Stop and use only `check-off` to reconcile an uncertain outcome. Never change directories or clear the marker to retry. Only after reconciling all affected VMs and completing host recovery may the operator archive the marker to authorize a future incident. Planned handovers use neither hook.

For an independent read-only check, only `asset` and `fence_probe` are required. The asset argument must match the configuration. Use `-blocked` before `check-off` or `check-on` to also require replication isolation during rejoin.

```sh
srv-fence check-off pilot-chassis-A <<'JSON'
{"asset":"pilot-chassis-A","fence_probe":"/secure/pilot/read-fence-status"}
JSON
```

`fence_probe` must query current independent power, reboot inhibition and replication ACL state over authenticated management APIs (not SSH, ping, guest reports or a cached file). Return nonzero on uncertainty; output one JSON object of at most 4096 bytes, without credentials, for example:

```json
{"asset":"pilot-chassis-A","power":"off","restart_inhibited":true,"replication_paths_blocked":false,"observed_unix":1900000000.0}
```

`observed_unix` is the actual Unix observation time in seconds. Preserve fractional seconds: the observation after `power-off` must not predate the command's return, even within the same second. If the source only reports whole seconds, wait for the next second and take a fresh reading. Never round up or restamp cached data. `srv-fence` rejects observations older than 30 seconds, future timestamps, wrong assets and inconsistent values. The probe must not change power or policy. Promotion remains manual. Without a real probe and independent replication history do **not** run the crash takeover. A positive power check says nothing about missing writes.

## Run one scenario at a time

Use an interactive terminal and a new evidence file for each run:

```sh
umask 077
SRV_DRBD_DISPOSABLE_PILOT=YES python3 test/drbd_pilot.py standby \
  --config /secure/pilot/site.json --evidence /secure/pilot/standby-01.jsonl
```

Each checkpoint names an action. Perform only that action (or authorize it if the driver says “Authorize” and performs it), enter an independent log/ticket reference, then type `CONFIRM`. For promotion/mount the **operator** executes the runbook; keep services off until the separate start checkpoint. Abort with Ctrl-C on uncertainty. No automated cleanup, resume or rollback follows a failure. Before each subsequent run, return to a known A-active/B-passive baseline using a separate planned handover, or reprovision fresh disposable disks. Never reuse a divergent pair by just reversing the names.

| Scenario | Evidence required to pass |
| --- | --- |
| `standby` | B boot ID changes. Secondary/UpToDate, no data mount or guest runtime, all units disabled and off. Each start must fail. Both units must have exactly one effective assert, the positive mount assert for `/var/lib/srv`. New PID 1 journal records must attribute the `start` job result `assert` to the requested unit, or show `dependency` for srv and `assert` for its required runner with the network helper active. Generic failure text is not proof. Clean up any network helper. |
| `restart` | Separate main-PID SIGKILL of srv, then runner on A. Each gets a new PID and increased systemd restart counter **without manual start**. All units active, runner Unix socket accepts connections, pinned srv CLI and guest HTTPS respond, acknowledged writes survive and new writes succeed. B stays passive. A failed recovery fails the test; do not promote B. |
| `planned` | External start list recorded before stopping guests. Both hosts confirmed synchronized and Secondary after A unmounts. B mount source/FSROOT/rw checked before services. Both VMs initially stopped; start only the listed canary, read earlier receipts, write/read a new one. Reboot former primary A and verify a connected passive standby with B still active. |
| `crash` | With a running guest, hard-fence A and inhibit restart. Require live fence proof **and** operator-reviewed history covering the last possible writes. Normal promotion only. B must recover the previously running guest without a manual guest start, leave the parked guest off, and serve acknowledged and new data. Afterward, rehearse ambiguous rejoin: block links **before boot** and prove that state from outside. Boot isolated A; check both sides remain disconnected, A unmounted and passive, B serving. Leave paths blocked pending data-authority decision. |
| `partition` | With A still on, disconnect replication only. Record alarm, acknowledge a solo guest write; B remains passive. Only here restore the known-good A-source link and wait for full resync. |
| `solo` | After the same split and a confirmed solo write, hard-fence A. B's local UpToDate is insufficient: record the STOP/escalation and verify B still passive. Preserve both copies. |
| `gap` | Interrupt external event capture after green, then hard-fence A. Despite positive power-off proof and B locally UpToDate, record STOP/escalation and verify no takeover. Keep both copies. |

## Interpret results

For both handovers the driver checks all three units are off and the privileged runtime scan is empty **twice on B**: after promotion while still unmounted, and after verifying the mount before authorizing service start. A planned guest start is sent only once, with the configured readiness budget plus 60 seconds for SSH and lifecycle overhead. If the reply times out or fails, the driver records the uncertain outcome, tries read-only `inspect` and a host runtime scan, and stops. Do not issue another start based on the missing reply. Reconcile the PID, cgroup, application and journal before deciding what to do. A crash drill never sends a guest start.

The external JSONL includes command results, timestamps, acknowledged tokens, subsequent reads, referenced decisions and the first verified healthy time. Compare it with console/power events to measure actual fault-to-client recovery; the reported checkpoint interval includes operator time. Archive external monitoring (including gap and alarm), unit journals, console IDs, client identity observations, receipts and evidence references together. Inspect for transient mounts, guest starts, wrong-direction resync or simultaneous writers **between** samples. Record missing receipts as data loss, not as a successful restart. Keep backups independent of either host.

`PASS` for `solo`/`gap` means the **operator refused** takeover and the driver observed a passive B, not that production automation enforced a refusal. No scenario authorizes `--force`, discarding a copy or reconnecting an ambiguous peer. If either history is unclear, retain isolation and preserve both disks for a separate recovery decision. A future approved return uses the runbook and a new evidence record. No real-site acceptance is claimed by adding this test.
