#!/usr/bin/env python3
"""Interactive, external witness for the disposable DRBD/systemd/Firecracker pilot."""
import argparse
import inspect
import json
import os
import re
import shlex
import socket
import subprocess
import sys
import time
import uuid
from pathlib import Path
from urllib.parse import urlsplit


UNITS = ('srv.service', 'srv-vm-runner.service', 'srv-net-helper.service')
DATA = '/var/lib/srv'


def need(ok, message):
    if not ok:
        raise ValueError(message)


def runtime_snapshot(binary, unit_group):
    # This function also runs on each pilot host (sent verbatim, with no shell interpolation).
    import hashlib
    import os
    from pathlib import Path

    if os.geteuid() != 0:
        raise ValueError('host-root process visibility required')
    binary = Path(binary)
    digest = hashlib.sha256(binary.read_bytes()).digest()
    root = Path('/sys/fs/cgroup')
    (root / 'cgroup.controllers').read_text()  # unified hierarchy, not a missing/empty mount
    processes = {}
    for entry in Path('/proc').iterdir():
        if not entry.name.isdecimal():
            continue
        exe = entry / 'exe'
        try:
            path = os.readlink(exe)
            if Path(path.removesuffix(' (deleted)')).name == binary.name or exe.samefile(binary):
                # Jailer may have copied the binary, so equal inode alone is insufficient.
                if hashlib.sha256(exe.read_bytes()).digest() != digest:
                    raise ValueError('unexpected executable contents: ' + path)
                processes[entry.name] = (entry / 'cgroup').read_text().strip()
        except (FileNotFoundError, ProcessLookupError):
            continue  # kernel thread, zombie or exited; permission errors must abort
    groups = {}
    for tree in ('firecracker-vms', 'firecracker-pools'):
        base = root / unit_group.lstrip('/') / tree
        if not base.exists():
            continue
        def fail(error):
            raise error
        for current, _, _ in os.walk(base, onerror=fail):
            group = Path(current)
            pids = (group / 'cgroup.procs').read_text().split()
            if pids:
                groups['/' + str(group.relative_to(root))] = sorted(pids)
    return {'processes': processes, 'groups': groups}


def check_guests(report, group, canary=None, pid=None):
    processes, groups = report['processes'], report['groups']
    if canary is None:
        need(not processes and not groups, f'expected no guest runtime: {report}')
        return
    need(len(groups) == len(processes) == 1 and str(pid) in processes, f'expected only canary PID {pid}: {report}')
    path, pids = next(iter(groups.items()))
    expected = re.escape(group) + r'/(?:firecracker-vms|firecracker-pools/[^/]+)/' + re.escape(canary)
    need(re.fullmatch(expected, path) and pids == [str(pid)] and processes[str(pid)] == '0::' + path,
         f'canary process/cgroup mismatch: {report}')


def refused_start(unit, journal):
    # Both units were verified to have exactly one assert: the positive DATA mount assert.
    jobs = {(e.get('UNIT'), e.get('JOB_RESULT')) for e in journal
            if e.get('_PID') == '1' and e.get('JOB_TYPE') == 'start'}
    direct = (unit, 'assert') in jobs
    dependency = (unit == UNITS[0] and (unit, 'dependency') in jobs and (UNITS[1], 'assert') in jobs)
    need(direct or dependency, f'expected mount assertion or runner dependency refusal for {unit}: {jobs}')
    return dependency and not direct


def snapshot(raw, role, link=None, peer=None):
    records = {}
    for line in raw.splitlines():
        fields = line.split()
        if len(fields) > 2 and fields[0] == 'exists' and fields[1] in (
                'resource', 'connection', 'device', 'peer-device'):
            need(fields[1] not in records, 'pilot expects one volume and one peer')
            records[fields[1]] = set(fields[2:])
    need('role:' + role in records['resource'] and 'disk:UpToDate' in records['device'], raw)
    if link == 'up':
        need({'connection:Connected', 'role:' + peer} <= records['connection'] and
             {'replication:Established', 'peer-disk:UpToDate'} <= records['peer-device'], raw)
    elif link == 'down':
        need(bool({'connection:StandAlone', 'connection:Connecting', 'connection:Unconnected'} &
                  records['connection']), raw)


class Pilot:
    def __init__(self, cfg, log):
        self.c, self.log = cfg, log
        self.receipts = []
        need(type(cfg['guest_ready_seconds']) is int and cfg['guest_ready_seconds'] > 0,
             'set guest_ready_seconds to the effective SRV_GUEST_READY_TIMEOUT in seconds')
        need(Path(cfg['firecracker_bin']).is_absolute(), 'need absolute SRV_FIRECRACKER_BIN')
        self.group = '/system.slice/srv-vm-runner.service'
        local = Path('/etc/machine-id').read_text().strip()
        ids = [cfg[n + '_id'] for n in ('a', 'b')]
        need(len(set([local, *ids])) == 3 and all(re.fullmatch('[0-9a-f]{32}', x) for x in ids),
             'need distinct external client and management machine IDs')
        names = [cfg[n] for n in ('a', 'b', 'srv')]
        need(all(re.fullmatch(r'(?:[\w-]+@)?[A-Za-z0-9][\w.-]*', n) for n in names) and
             len({n.split('@')[-1].lower() for n in names}) == 3, 'need three distinct SSH names')
        need(cfg['running'] != cfg['offline'] and all(re.fullmatch(r'[a-z0-9][a-z0-9-]*', cfg[n])
             for n in ('running', 'offline')), 'need two distinct guest names')
        url = urlsplit(cfg['app'])
        need(url.scheme == 'https' and url.hostname and not (url.username or url.query or url.fragment),
             'need verified HTTPS guest application')
        self.ssh_opts = ['ssh', '-F', '/dev/null', '-oBatchMode=yes', '-oConnectTimeout=5',
                         '-oStrictHostKeyChecking=yes', '-oGlobalKnownHostsFile=/dev/null',
                         '-oUpdateHostKeys=no', '-oUserKnownHostsFile=' + str(Path(cfg['known_hosts']).resolve(strict=True))]

    def note(self, action, **fields):
        record = dict(time=time.time(), action=action, **fields)
        print(json.dumps(record), file=self.log, flush=True)
        os.fsync(self.log.fileno())

    def gate(self, action):
        print('\nCHECKPOINT:', action, flush=True)
        evidence = input('Independent evidence reference (blank aborts): ').strip()
        need(evidence and input('Type CONFIRM to continue: ') == 'CONFIRM', 'checkpoint aborted')
        self.note('operator', checkpoint=action, evidence=evidence)

    def run(self, args, timeout=45, payload=''):
        p = subprocess.run(args, input=payload, capture_output=True, text=True, timeout=timeout)
        self.note('command', argv=args, rc=p.returncode, stdout=p.stdout, stderr=p.stderr)
        need(p.returncode == 0, p.stderr or str(args))
        return p.stdout.strip()

    def host(self, n, cmd):
        # Enforce identity in the same session even for an action following a reboot.
        return self.run([*self.ssh_opts, self.c[n],
                         f'test "$(cat /etc/machine-id)" = {self.c[n + "_id"]} && ( {cmd} )'])

    def cli(self, *cmd, timeout=45):
        return self.run([*self.ssh_opts, self.c['srv'], '--', *cmd], timeout=timeout)

    def runtime(self, n):
        script = inspect.getsource(runtime_snapshot) + '\nimport json, sys; print(json.dumps(runtime_snapshot(*sys.argv[1:])))'
        args = ['python3', '-c', script, self.c['firecracker_bin'], self.group]
        return json.loads(self.host(n, 'sudo -n ' + shlex.join(args)))

    def start_once(self):
        try:
            self.cli('start', self.c['running'], timeout=self.c['guest_ready_seconds'] + 60)
        except (ValueError, subprocess.TimeoutExpired) as exc:
            self.note('guest start outcome unknown; do not retry', reason=str(exc))
            for label, observe in [('inspect', lambda: self.cli('--json', 'inspect', self.c['running'])),
                                   ('B runtime', lambda: self.runtime('b'))]:
                try:
                    self.note(label, result=observe())
                except (ValueError, subprocess.TimeoutExpired) as error:
                    self.note(label + ' unavailable', reason=str(error))
            raise

    def fence(self, power, blocked=False):
        self.fence_hook('check-' + power, blocked)

    def fence_hook(self, action, blocked=False):
        asset = self.c['a_asset']
        cfg = dict(asset=asset, fence_probe=self.c['fence_probe'], fence_command=self.c.get('fence_command', ''),
                   state_dir=self.c.get('state_dir', ''))
        args = ['srv-fence', *(['-blocked'] if blocked else []), action, asset]
        proof = json.loads(self.run(args, timeout=150, payload=json.dumps(cfg)))
        need(proof['asset'] == asset and proof['power'] == action.split('-')[1], 'unexpected fence proof')

    def power_off(self):
        if self.c.get('fence_command'):
            self.gate(f"Authorize ONE hard power-off and restart inhibition for A ({self.c['a_asset']}) "
                      f"using {self.c['fence_command']}. This affects every VM on A.")
            self.fence_hook('power-off')
        else:
            self.gate('Hard power off A with independent BMC/hypervisor, disable auto-restart. Record '
                      'asset ID, timestamp, power-off confirmation and maintained fence; SSH failure is NOT proof.')
            self.fence('off')

    def disk(self, n, role, link=None, peer=None):
        snapshot(self.host(n, 'sudo -n drbdsetup events2 --now --color=never srv'), role, link, peer)

    def device(self, n):
        path = self.host(n, 'sudo -n drbdadm sh-dev srv')
        need(path == self.c['device'] and re.fullmatch(r'/dev/drbd[0-9]+', path), 'wrong DRBD device')
        return path

    def unmounted(self, n):
        # findmnt exit 1 also covers errors. Read the mount table affirmatively.
        mounts = self.host(n, 'findmnt -rnvc -o TARGET,SOURCE')
        device = self.device(n)
        need(device and mounts and not any(t == DATA or d == device for t, d in
             (line.split() for line in mounts.splitlines())), 'unexpected data mount')

    def passive(self, n, link=None, peer=None, helper=False, fresh_boot=False):
        self.disk(n, 'Secondary', link, peer)
        self.unmounted(n)
        self.stopped(n, helper, fresh_boot)

    def stopped(self, n, helper=False, fresh_boot=False):
        for unit in UNITS:
            props = self.host(n, f'systemctl show {unit} -p UnitFileState -p LoadState -p ActiveState '
                              '-p ExecMainStartTimestampMonotonic -p MainPID -p ControlPID -p Slice')
            need({'UnitFileState=disabled', 'LoadState=loaded'} <= set(props.splitlines()), props)
            if unit == UNITS[1]:
                need('Slice=system.slice' in props.splitlines(), 'runner outside expected slice')
            if fresh_boot:
                need({'ExecMainStartTimestampMonotonic=0', 'ActiveState=inactive'} <= set(props.splitlines()), props)
            if not (helper and unit == UNITS[-1]):
                need(bool({'ActiveState=inactive', 'ActiveState=failed'} & set(props.splitlines())), props)
                need({'MainPID=0', 'ControlPID=0'} <= set(props.splitlines()), props)
        check_guests(self.runtime(n), self.group)

    def mounted(self, n):
        self.disk(n, 'Primary')
        device = self.device(n)
        parts = self.host(n, 'findmnt -rnvc --mountpoint ' + DATA + ' -o SOURCE,FSTYPE,FSROOT,OPTIONS').split()
        need(len(parts) == 4 and parts[:3] == [device, 'btrfs', self.c['fsroot']] and
             'rw' in parts[3].split(','), 'wrong mounted device, subvolume or mode')

    def active(self, n):
        self.mounted(n)
        for unit in UNITS:
            self.host(n, 'systemctl is-active -q ' + unit)
        need(self.host(n, 'systemctl show srv-vm-runner.service -p ControlGroup --value') == self.group,
             'runner outside expected control group')
        self.host(n, 'sudo -n python3 -c ' + shlex.quote(
            'import socket;s=socket.socket(socket.AF_UNIX);s.settimeout(3);'
            's.connect("/run/srv-vm-runner/vm-runner.sock")'))
        self.cli('status')

    def identities(self):
        for endpoint, name in [('srv', self.c['srv'].split('@')[-1]), ('app', urlsplit(self.c['app']).hostname)]:
            ips = {row[4][0] for row in socket.getaddrinfo(name, None, type=socket.SOCK_STREAM)}
            for ip in ips:
                node = json.loads(self.run(['tailscale', 'whois', '--json', ip]))['Node']
                need(node['StableID'] == self.c[endpoint + '_node_id'], 'unexpected Tailnet identity: ' + name)

    def states(self, n, running):
        rows = json.loads(self.cli('--json', 'list', '--all'))['instances']
        need(len(rows) == 2 and all(r['kind'] == 'vm' for r in rows) and {r['name']: r['state'] for r in rows} ==
             {self.c['running']: running, self.c['offline']: 'stopped'}, 'unexpected guest inventory/state')
        report = self.runtime(n)
        if running == 'ready':
            inst = json.loads(self.cli('--json', 'inspect', self.c['running']))['instance']
            need(inst['kind'] == 'vm' and inst['name'] == self.c['running'] and inst['firecracker_pid'] > 1,
                 'wrong canary runtime identity')
            check_guests(report, self.group, self.c['running'], inst['firecracker_pid'])
        else:
            check_guests(report, self.group)

    def http(self, path, *args, expected=None):
        raw = self.run(['curl', '-q', '--silent', '--show-error', '--noproxy', '*', '-w', '\n%{http_code}',
                        '--max-time', '10', *args, '--', self.c['app'].rstrip('/') + path])
        body, _, code = raw.rpartition('\n')
        need(int(code) == expected if expected else 200 <= int(code) < 300, 'unexpected HTTP ' + code)
        return body.strip()

    def write(self):
        token = uuid.uuid4().hex
        self.http('/receipts/' + token, expected=404)
        need(self.http('/receipts/' + token, '-X', 'PUT', '--data-binary', token) == token,
             'missing durable application acknowledgement')
        self.receipts.append(token)
        self.note('acknowledged', token=token)

    def healthy(self, n):
        self.identities()
        self.states(n, 'ready')
        need(self.http('/health') == 'ok', 'app unhealthy')
        for token in self.receipts:
            need(self.http('/receipts/' + token) == token, 'acknowledged write missing: ' + token)

    def recover(self, n, since):
        deadline = time.monotonic() + self.c['guest_ready_seconds'] + 60
        while True:
            try:
                self.active(n)
                self.healthy(n)
                break
            except (ValueError, subprocess.TimeoutExpired):
                if time.monotonic() >= deadline:
                    raise
                time.sleep(2)
        self.note('first verified healthy', elapsed_since_fault_checkpoint_s=time.monotonic() - since)
        self.write()
        self.healthy(n)

    def scenario(self, mode):
        self.gate('Confirm disposable pilot ONLY, independent management identities, pinned SSH keys, '
                  'external client, fresh baseline and exclusive operator control; no shared hosts.')
        if mode == 'standby':
            self.passive('b', 'up', 'Primary')
            old = self.host('b', 'cat /proc/sys/kernel/random/boot_id')
            self.gate('Reboot only standby B via its management console. Wait for replication.')
            need(old != self.host('b', 'cat /proc/sys/kernel/random/boot_id'), 'no reboot')
            self.passive('b', 'up', 'Primary', fresh_boot=True)
            for unit in (UNITS[1], UNITS[0]):
                for guarded in UNITS[:2]:
                    obj = guarded.replace('-', '_2d').replace('.', '_2e')
                    props = json.loads(self.host('b', 'busctl --json=short get-property org.freedesktop.systemd1 '
                        f'/org/freedesktop/systemd1/unit/{obj} org.freedesktop.systemd1.Unit Asserts'))['data']
                    need([row[:4] for row in props] == [['AssertPathIsMountPoint', False, False, DATA]],
                         'pilot expects only the positive, non-trigger DATA mount assert')
                self.gate(f'Authorize one systemctl start {unit} on unmounted disposable B.')
                before = self.host('b', 'sudo -n journalctl -b -n0 --show-cursor --no-pager')
                cursor = re.search(r'^-- cursor: (\S+)$', before, re.M)
                need(cursor, 'could not capture journal position')
                self.host('b', f'sudo -n sh -c "! systemctl start {unit}"')
                journal = self.host('b', 'sudo -n journalctl --sync && sudo -n journalctl -b --no-pager -o json '
                                    '-u srv.service -u srv-vm-runner.service --after-cursor=' + shlex.quote(cursor[1]))
                if refused_start(unit, [json.loads(line) for line in journal.splitlines()]):
                    requires = self.host('b', 'systemctl show srv.service -p Requires --value').split()
                    need(set(UNITS[1:]) <= set(requires), 'srv does not require runner and network helper')
                    for required in requires:
                        if required != UNITS[1]:
                            self.host('b', 'systemctl is-active -q -- ' + shlex.quote(required))
                self.passive('b', 'up', 'Primary', helper=True)
            self.gate('Inspect journal for mount assertion failures; stop any started network helper.')
            self.passive('b', 'up', 'Primary')
            return

        self.active('a')
        self.disk('a', 'Primary', 'up', 'Secondary')
        self.passive('b', 'up', 'Primary')
        if mode in ('crash', 'solo', 'gap'):
            self.fence('on')
        self.healthy('a')
        self.write()
        self.healthy('a')
        old_boot = self.host('a', 'cat /proc/sys/kernel/random/boot_id')
        if mode == 'restart':
            for unit in UNITS[:2]:
                self.mounted('a')
                def prop(key):
                    return self.host('a', f'systemctl show {unit} -p {key} --value')
                pid, restarts = int(prop('MainPID')), int(prop('NRestarts'))
                need(pid > 1 and prop('Restart') == 'on-failure', 'unit not ready')
                self.gate('Authorize SIGKILL of ONLY the main PID of ' + unit + ' on A. No manual starts.')
                since = time.monotonic()
                self.host('a', f'sudo -n systemctl kill --kill-whom=main --signal=SIGKILL {unit}')
                self.recover('a', since)
                need(int(prop('MainPID')) not in (0, pid) and int(prop('NRestarts')) > restarts,
                     'no automatic process restart')
                self.passive('b', 'up', 'Primary')
            return

        since = time.monotonic()
        if mode == 'planned':
            self.gate('Save running guest start list; quiesce app and stop its VM, then stop units, '
                      'unmount and demote A per runbook. Do NOT promote B yet.')
            self.passive('a', 'up', 'Secondary')
            self.passive('b', 'up', 'Secondary')
        else:
            if mode in ('gap', 'solo', 'partition'):
                if mode in ('solo', 'partition'):
                    self.gate('Disconnect replication ONLY. Keep A live. Verify external disconnect alarm.')
                    self.passive('b', 'down')
                    self.disk('a', 'Primary', 'down')
                    self.write()
                    self.healthy('a')
                    if mode == 'partition':
                        self.gate('Confirm A alone wrote, then restore replication ONLY. Watch A source/B '
                                  'target and wait for completed resync. Never start anything on B.')
                        self.disk('a', 'Primary', 'up', 'Secondary')
                        self.passive('b', 'up', 'Primary')
                        self.healthy('a')
                        return
                else:
                    self.gate('Interrupt independent event capture after last green sample; leave writes possible.')
            self.power_off()
            self.passive('b', 'down')
            if mode in ('gap', 'solo'):
                self.gate('STOP takeover: evidence gap or known solo writes. Record owner escalation and '
                          'preservation of both copies. No promotion, mount, discard or service start.')
                self.passive('b', 'down')
                self.fence('off')
                return
            self.gate('Review independent timestamped replication/write-stop history through confirmed '
                      'fence. Abort if any uncertainty, gap or unreplicated write; attach evidence.')
            self.fence('off')

        self.gate('Manually perform ONLY normal promotion on B per runbook; do not mount or start. A stays excluded.')
        self.disk('b', 'Primary')
        self.unmounted('b')
        self.stopped('b')
        self.gate('Mount the prepared DRBD Btrfs subvolume on B per runbook; keep all services off.')
        self.mounted('b')
        self.stopped('b')
        if mode == 'crash':
            self.fence('off')
        self.gate('Confirm services remained off and checked device/subvolume. Start only srv.service on B. '
                  'Do not manually start any guest yet.')
        if mode == 'planned':
            self.active('b')
            self.states('b', 'stopped')
            self.gate('Authorize planned start-list guest only: ' + self.c['running'])
            self.start_once()
        self.recover('b', since)
        if mode != 'planned':
            self.gate('Ambiguous-rejoin drill: BEFORE boot independently block ALL replication paths '
                      'to fenced A, confirm boot guards; keep A powered off.')
            self.fence('off', blocked=True)
            self.gate('Manually boot isolated A. Leave all replication paths blocked.')
            self.fence('on', blocked=True)
            self.passive('a', 'down', fresh_boot=True)
            need(self.host('a', 'cat /proc/sys/kernel/random/boot_id') != old_boot, 'former primary did not boot')
            self.disk('b', 'Primary', 'down')
            self.gate('Record STOP decision with copies preserved while authority is ambiguous. '
                      'Keep links blocked; do not guess a resync direction.')
            self.passive('a', 'down')
            self.disk('b', 'Primary', 'down')
            self.fence('on', blocked=True)
            self.healthy('b')
        else:
            self.gate('Reboot demoted A only. No manual mounts or starts; wait for connected standby.')
            need(self.host('a', 'cat /proc/sys/kernel/random/boot_id') != old_boot, 'former primary did not boot')
            self.passive('a', 'up', 'Primary', fresh_boot=True)
            self.disk('b', 'Primary', 'up', 'Secondary')
            self.healthy('b')


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('scenario', choices=['standby', 'restart', 'planned', 'crash', 'partition', 'solo', 'gap'])
    p.add_argument('--config', type=Path, required=True)
    p.add_argument('--evidence', type=Path, required=True)
    args = p.parse_args()
    need(os.environ.get('SRV_DRBD_DISPOSABLE_PILOT') == 'YES' and sys.stdin.isatty(),
         'requires explicit disposable pilot opt-in and an interactive operator')
    cfg = json.loads(args.config.read_text())
    with args.evidence.open('x') as log:
        pilot = Pilot(cfg, log)
        pilot.note('begin', scenario=args.scenario)
        try:
            pilot.scenario(args.scenario)
        except BaseException as e:
            pilot.note('STOP', reason=str(e))
            raise
        pilot.note('PASS', scenario=args.scenario)
        print('PASS:', args.scenario, args.evidence)


if __name__ == '__main__':
    main()
