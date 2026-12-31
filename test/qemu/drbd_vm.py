"""Recover a Firecracker writer on its DRBD peer after killing its QEMU host."""

import json
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess


def prepare(args, base, root, libraries):
    # The independent driver runs the fence check, never either data host.
    subprocess.run(['go', 'build', '-o', base / 'srv-fence', './cmd/srv-fence'],
                   cwd=Path(__file__).resolve().parents[2], check=True)
    shutil.copy2(args.firecracker, root / 'bin/firecracker')
    (root / 'fc').symlink_to('bin/firecracker')
    shutil.copy2(args.firecracker.with_name('jailer'), root / 'bin/jailer')
    shutil.copy2(args.guest_kernel, root / 'vmlinux')
    args.kvm_module = 'kvm_amd' if 'AuthenticAMD' in Path('/proc/cpuinfo').read_text() else 'kvm_intel'
    (root / 'kvm-module').write_text(args.kvm_module)
    inner = base / 'inner'
    for name in ('bin', 'dev', 'proc', 'tmp', 'data'):
        (inner / name).mkdir(parents=True)
    shutil.copy2(args.busybox, inner / 'bin/busybox')
    shutil.copy2(shutil.which('sqlite3'), inner / 'sqlite3')
    libraries(inner / 'sqlite3', inner)
    if not args.live_snapshot:
        shutil.copy2(Path(__file__).with_name('drbd-vm-init.sh'), inner / 'init')
        (inner / 'init').chmod(0o755)
    if args.live_rejoin is not None:
        from drbd_live import prepare_live
        prepare_live(base, inner)
    if args.live_snapshot:
        subprocess.run(['go', 'build', '-o', inner / 'init', Path(__file__).with_name('drbd_snap_guest.go')],
                       env={**os.environ, 'CGO_ENABLED': '0'}, check=True)
        if args.snapshot_large:
            (root / 'large').touch()
        if args.snapshot_load == 'delta':
            (root / 'load-mib').write_text('8')
            if args.delta_gib:
                (root / 'delta-gib').write_text(str(args.delta_gib))
        elif args.snapshot_load:
            subprocess.run(['go', 'build', '-o', root / 'snap-store', Path(__file__).with_name('drbd_snap_store.go')],
                           env={**os.environ, 'CGO_ENABLED': '0'}, check=True)
            (root / 'load-mib').write_text(str(8 if args.snapshot_load == 'smoke' else int(args.snapshot_load)*1024))
    subprocess.run(['mkfs.ext4', '-q', '-F', '-d', inner, root / 'runner.img', '16M'], check=True)
    large_load = args.snapshot_load and (args.snapshot_large or args.delta_gib in (100, 1024))
    subprocess.run(['mkfs.ext4', '-q', '-F', '-d', inner, root / 'root.img', '256M' if large_load else '64M'], check=True)
    subprocess.run(['mkfs.ext4', '-q', '-F', root / 'data.img', '32M'], check=True)
    for node in ('a', 'b'):
        layouts = {'image': ['/disk/root.img'], 'direct': ['/dev/drbd0', '/dev/drbd1']}
        if args.precopy and node == 'a':
            layouts['runner'] = ['/disk/instances/demo/disk/rootfs.img',
                                 '/disk/instances/demo/volumes/data/data.img', '/tmp/live-thin']
        if node == 'a':
            # Mounting a replicated root can change ext4 metadata before the probe.
            layouts.update({'probe-root': ['/runner.img', '/dev/drbd0'],
                            'probe-data': ['/runner.img', '/dev/drbd1']})
        for layout, paths in layouts.items():
            config = {
                'boot-source': {'kernel_image_path': '/vmlinux', 'boot_args':
                                f'console=ttyS0 reboot=k panic=1 quiet root=/dev/vda rw init=/init drbd.node={node} drbd.layout={layout}'},
                'machine-config': {'vcpu_count': 1, 'mem_size_mib': 128},
                'drives': [dict(drive_id=name, path_on_host=path, is_root_device=i == 0,
                                is_read_only=False, cache_type='Writeback')
                           for i, (name, path) in enumerate(zip(('rootfs', 'data', 'thin'), paths))],
            }
            if layout == 'runner':
                config['boot-source']['boot_args'] += ' drbd.precopy=1'
            if args.live_snapshot and layout == 'direct':
                if large_load:
                    config['boot-source']['boot_args'] += ' snap.large=1'
                if args.snapshot_faults:
                    config['boot-source']['boot_args'] += ' snap.extra=1'
                for drive in config['drives']:
                    drive['io_engine'] = 'Async'
                (root / f'direct-{node}.json').write_text(json.dumps(config))
                for i, drive in enumerate(config['drives']):
                    drive['path_on_host'] = ('/bench' if args.snapshot_load else '/tmp') + f'/copy{i}'
                (root / f'restore-{node}.json').write_text(json.dumps(config))
                continue
            (root / f'{layout}-{node}.json').write_text(json.dumps(config))
            if args.live_rejoin is not None and layout == 'direct':
                config['boot-source']['boot_args'] = config['boot-source']['boot_args'].replace('init=/init', 'init=/live-init')
                (root / 'live.json').write_text(json.dumps(config))


def run(base, guest, args, archive):
    def host(node):
        disk = base / f'{node}.raw'
        with disk.open('xb') as f:
            f.truncate(256 << 20)
        return guest(args, archive, base / f'{node}.log', 'drbd-' + node, disk=disk, link=base / 'pair.sock')

    with host('b') as b:
        b.until('SRV-LINK b')
        with host('a') as a:
            a.until('SRV-READY a')
            b.until('SRV-READY b')
            takeover(a, b, base / 'a.log', multi=False)


def check_fence(base, pid, power):
    # No supervisor can restart these disposable QEMU processes. A reused PID
    # must fail the off check rather than certify the wrong process as dead.
    probe = base / 'probe'
    if not probe.exists():
        probe.write_text('''#!/bin/sh
set -eu
test -r /proc/self/status
power=off
if test -d "/proc/$1"; then power=on; fi
printf '{"asset":"%s","power":"%s","restart_inhibited":true,"observed_unix":%s}' "$1" "$power" "$(date +%s)"
''')
        probe.chmod(0o700)
    cfg = json.dumps(dict(asset=str(pid), fence_probe=str(probe)))
    subprocess.run([base / 'srv-fence', 'check-' + power, str(pid)], input=cfg,
                   text=True, check=True, timeout=50, stdout=subprocess.PIPE)


def crash(a):
    a.proc.kill()
    if a.proc.wait(timeout=10) != -signal.SIGKILL:
        raise RuntimeError('primary was not fenced by SIGKILL')
    print('FENCED host a: confirmed SIGKILL', flush=True)


# A synchronized write can survive on a node which lost quorum meanwhile.
CURRENT = {'synced', 'owner-cut', 'witness-first', 'idle'}
PROMOTABLE = {'synced', 'owner-cut'}


def history(base, a, b, witness, case):
    reboot = case.startswith('preboot-')
    case = case.removeprefix('preboot-')
    a.until('SRV-IMAGES ready')
    check_fence(base, a.proc.pid, 'on')
    b.advance('history')
    witness.advance('history-gap' if case in ('idle', 'root', 'data') else 'history')
    sizes = [int(n) * 512 for n in b.until('SRV-SECTORS ').split()[1:]]
    b.until('SRV-HOLD b')
    witness.until('SRV-HOLD witness')
    if case in ('idle', 'root', 'data', 'swing'):
        b.advance('isolate')
        b.until('SRV-OFFLINE b')
    if case in ('idle', 'root', 'data'):
        a.advance('partition')
        a.until('SRV-ISOLATED a')
    elif case in ('split', 'reverse', 'swing', 'paused'):
        if case == 'reverse':
            b.advance('reverse')
            b.until('SRV-REVERSE b')
        if case == 'paused':
            b.proc.send_signal(signal.SIGSTOP)
        a.advance('split' if case == 'split' else 'degraded')
        a.until('SRV-SPLIT a')
    elif case in ('owner-cut', 'witness-first'):
        if case == 'witness-first':
            witness.advance('isolate')
            witness.until('SRV-OFFLINE witness')
        a.advance('owner-cut' if case == 'owner-cut' else 'pair')
        a.until('SRV-PAIR a')
    token = None
    if case != 'idle':
        if case == 'inflight':
            a.advance('inflight')
            a.until('SRV-PENDING data', timeout=30)
        else:
            a.advance('probe-root' if case == 'root' else 'probe-data')
        token = a.until('VM-PROBE ').split()[1].encode()
    crash(a)
    check_fence(base, a.proc.pid, 'off')
    if case == 'paused':
        b.proc.send_signal(signal.SIGCONT)
    if case == 'witness-first':
        b.advance('wait-loss')
        b.until('SRV-LOST quorum')
    for host in (b, witness):
        host.advance('report')
    return sizes, token, finish_history(b, witness, promote=not reboot)


def finish_history(b, witness, *, promote=True):
    b.until('SRV-PASS history b')
    witness.until('SRV-PASS history witness')
    result = None
    if promote:
        b.advance('promote')
        result = b.until('SRV-PROMOTION ')
    for host in (b, witness):
        host.advance('finish')
    return result


def snapshot(log, node):
    state = log.split(f'SRV-FINAL {node}\n')[1].split('exists -')[0].splitlines()
    if len([line for line in state if line.startswith('exists device ')]) != 2:
        raise RuntimeError(f'incomplete final state on {node}')
    return sorted(state)


def reboot_history(base, guest, args, archive, case):
    disks = [base / f'history-preboot-{case}-b-{volume}' for volume in ('root', 'data')]

    def boot(node, disks=()):
        return guest(args, archive, base / f'reboot-{case}-{node}.log', 'quorum-' + node,
                     extra_disks=disks, link=base, cut='history-reboot')

    with boot('witness') as witness:
        witness.until('SRV-LINK witness')
        with boot('b', disks) as b:
            if finish_history(b, witness) != 'SRV-PROMOTION refused':
                raise RuntimeError(f'unexpected promotion after reboot: {case}')
    for node in ('b', 'witness'):
        before = (base / f'history-preboot-{case}-quorum-{node}.log').read_text()
        after = (base / f'reboot-{case}-{node}.log').read_text()
        boot_id = re.search(rf'^SRV-BOOT {node} (\S+)$', after, re.M)
        if not boot_id or boot_id[0] in before or f'SRV-BOOT {node} ' not in before:
            raise RuntimeError(f'cannot establish boot boundary on {node}')
        if case == 'root':
            control = (base / f'reboot-synced-{node}.log').read_text()
            if snapshot(after, node) != snapshot(control, node):
                raise RuntimeError(f'{node} distinguishes synced and stale replicas after reboot')


def compare_history(base, label, sizes, token, result):
    # Offline test oracle only. Internal DRBD metadata differs by node.
    case = label.removeprefix('preboot-')
    offset = 80 << 20
    written = 'root' if case == 'root' else 'data'
    for volume, size in zip(('root', 'data'), sizes, strict=True):
        if not offset + 4096 <= size < 96 << 20:
            raise RuntimeError(f'invalid {volume} payload size {size}')
        paths = [base / f'history-{label}-{node}-{volume}' for node in ('a', 'b')]
        with paths[0].open('rb') as a, paths[1].open('rb') as b:
            for start in range(0, size, 1 << 20):
                length = min(1 << 20, size - start)
                left, right = a.read(length), b.read(length)
                if len(left) != length or len(right) != length:
                    raise RuntimeError('short replica read')
                if start == offset and written == volume and token is not None:
                    if not left.startswith(token):
                        raise RuntimeError('acknowledged token missing on A')
                    if case not in CURRENT:
                        left = bytes(len(token)) + left[len(token):]
                if left != right:
                    raise RuntimeError(f'unexpected {case} replica difference: {volume} at {start}')
    for node in ('b', 'witness'):
        log = (base / f'history-{label}-quorum-{node}.log').read_text()
        state = snapshot(log, node)
        if label != case and ('SRV-PROMOTION ' in log or not any(
                line.startswith('exists resource ') and ' role:Secondary ' in line for line in state)):
            raise RuntimeError(f'{node} did not remain standby before reboot: {label}')
        if case in ('root', 'data'):
            idle = (base / f'history-idle-quorum-{node}.log').read_text()
            if state != snapshot(idle, node):
                raise RuntimeError(f'{node} sees different final states with and without a solo write: {state}')
        if node == 'b':
            disks = [line for line in state if line.startswith('exists device ')]
            print(label, *disks, sep='\n')
            eligible = all(' disk:UpToDate ' in d and ' quorum:yes' in d for d in disks)
            expected = 'SRV-PROMOTION accepted' if case in PROMOTABLE else 'SRV-PROMOTION refused'
            if label != case:
                expected = None
            if eligible != (case in PROMOTABLE) or result != expected:
                raise RuntimeError(f'unexpected takeover decision: {label}: {result}: {state}')
    print(f'PASS history {label}: full payload comparison, missing on B: '
          f'{written if case not in CURRENT else "none"}', flush=True)


def takeover(a, b, log, multi):
    b.advance('observe')
    b.until('SRV-ARMED b')
    check_fence(log.parent, a.proc.pid, 'on')
    a.advance('boot')
    if multi:
        marker = a.until('VM-ROOT ')
    for _ in range(16):
        a.until('VM-ACK ')
    crash(a)

    # Include complete ACKs already buffered on the serial pipe at the cut.
    a.worker.join()
    journal = re.findall(r'^VM-ACK (.*)\n', log.read_text(), re.M)
    if len(journal) < 16 or len(set(journal)) != len(journal):
        raise RuntimeError('incomplete or duplicate guest ACKs')
    b.until('SRV-ALARM replication lost, standby passive')
    check_fence(log.parent, a.proc.pid, 'off')
    b.advance('fenced-vm')
    b.until('SRV-PROMOTED b after fence')
    if multi and b.until('VM-ROOT ') != marker:
        raise RuntimeError('recovered root differs from the original guest')
    rows = b.until('VM-ROWS ').removeprefix('VM-ROWS ').split(',')
    if rows[:len(journal)] != journal:
        raise RuntimeError('recovered rows do not start with all acknowledged commits')
    token = b.until('VM-ACK ').removeprefix('VM-ACK ')
    if token in rows or b.until('VM-READBACK ') != 'VM-READBACK ' + token:
        raise RuntimeError('takeover write did not persist')
    b.until('SRV-PASS VM takeover')
    print(f'PASS: {len(journal)} acknowledged, {len(rows)} recovered, new write on b')
