# Running as a daemon

srv is designed to run as a set of systemd services on a prepared host. The installer sets up three units that must all be active for the control plane to function.

## Systemd units

| Unit | Purpose |
|------|---------|
| `srv.service` | The main control-plane process. Joins the tailnet via tsnet and exposes the SSH API on port 22. |
| `srv-net-helper.service` | Root-only helper that owns TAP device creation, iptables MASQUERADE, and FORWARD rules for guest NAT. |
| `srv-vm-runner.service` | Root-owned process that invokes Firecracker through the jailer, drops to `srv-vm:srv`, and manages per-VM cgroup v2 leaves. |

## Common systemd commands

```bash
# Check status
sudo systemctl status srv srv-net-helper srv-vm-runner

# View logs
sudo journalctl -u srv -f
sudo journalctl -u srv-vm-runner -f

# Restart all services
sudo systemctl stop srv srv-net-helper srv-vm-runner
sleep 5
sudo systemctl start srv-vm-runner srv-net-helper srv
```

!!! warning
    `srv-vm-runner.service` must keep `User=root`, `Group=srv`, `Delegate=cpu memory pids io`, `DelegateSubgroup=supervisor`, and a group-accessible socket under `/run/srv-vm-runner/`. Do not add `NoNewPrivileges=yes`: the jailer must drop privileges and `exec` Firecracker on real hosts.

## VM policies

Run `ssh srv policy demo` to see the policy and any pending restart. Set it with
`ssh srv policy demo --restart on-failure --shutdown-timeout 120s`. These settings
belong to the local VM record, not the image or a portable export. They do not
apply to Orbs. Change the timeout while stopped. It accepts whole seconds from
1s through 300s, defaults to 10s and takes effect at the next start.

| Restart mode | After a runtime exit | When srv starts |
| --- | --- | --- |
| `startup-only` (original default) | Stay offline | Recover previously active VMs |
| `no` | Stay offline | Stay offline |
| `on-failure` | Restart unless the serial log ends with a recognized guest halt | Recover previously active VMs |
| `always` | Restart even after a guest halt | Recover previously active VMs |

An explicit `srv stop` cancels pending retries in every mode. Changing the policy
does not start a stopped guest. The 30-second reconciliation sweep checks for
exits. Failed boots and repeated crashes back off for 30, 60, 120, 240 and then
300 seconds between attempts. After ten minutes without an attempt the next
retry delay resets to 30 seconds. The control plane persists the deadline in
SQLite. The runner must confirm that the previous runtime has gone away.
This does not monitor services inside the guest. A shutdown without a recognized
serial marker looks like a crash to `on-failure`.

## Host reboot recovery

When `srv-vm-runner.service` stops, its systemd `ExecStop` drain discovers running fixed and pooled Firecracker VMs, asks up to eight guests at a time to shut down cleanly, and falls back to terminating guests that do not exit. The runner budgets 12 minutes for drain, the client waits 13 minutes and the unit allows 14 minutes. Stop large fleets in batches before reboot if more than 16 guests might each need five minutes. Drain cleans runtime cgroups and sockets without changing the control plane's desired instance state.

When `srv` comes back under systemd, it tries to restart previously active instances unless you set `--restart no`.

Check `journalctl -u srv-vm-runner` if a service stop reports a drain failure. After the timeout, systemd still terminates processes left in the unit cgroup; the next control-plane startup reconciles persisted state.

## Environment file

Configuration lives in `/etc/srv/srv.env`. See the [configuration reference](../reference/configuration.md) for every variable.

If `/etc/srv/srv.env` already exists before an upgrade, the installer keeps it by default. After upgrade, verify that `SRV_FIRECRACKER_BIN` and `SRV_JAILER_BIN` still point at the intended static binaries.

## Upgrading

For an existing pre-subvolume installation or customized systemd stack, first
read [storage layout migration](../reference/operations.md#storage-layout-migration)
and [jailer/custom-unit upgrade checks](../reference/operations.md#jailer-path-and-custom-unit-upgrades).
In particular, an ordinary Btrfs directory is not converted by the installer,
and a short jailer bind-mount alias cannot publish Orb socket hard links.

1. Stop writers and verify your [rollback plan](../reference/operations.md#upgrade-and-rollback).
2. Build and install the new `srv`, `srv-net-helper`, and `srv-vm-runner` binaries.
3. If you also refreshed Firecracker, verify `/etc/srv/srv.env` still points at the correct binaries.
4. Restart:

    ```bash
    sudo systemctl stop srv srv-net-helper srv-vm-runner
    sleep 5
    sudo systemctl start srv-vm-runner srv-net-helper srv
    ```

5. Run the smoke test:

    ```bash
    sudo ./contrib/smoke/host-smoke.sh
    ```

See the [operations reference](../reference/operations.md) for full upgrade and rollback procedures.

## Smoke test as a validation gate

The smoke test is part of the supported workflow after install, restore, and upgrade — not an optional extra:

```bash
sudo ./contrib/smoke/host-smoke.sh
```

Overrides:

- `ENV_PATH=/etc/srv/srv.env.alt` — alternate environment file
- `SMOKE_SSH_HOST=srv-test` — alternate control-plane hostname
- `INSTANCE_NAME=smoke-manual` — force a predictable instance name
- `KEEP_FAILED=1` — leave a failed instance intact for debugging
- `READY_TIMEOUT_SECONDS=300` — override guest-ready timeout
