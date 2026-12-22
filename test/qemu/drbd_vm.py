"""Recover a Firecracker writer on its DRBD peer after killing its QEMU host."""

import json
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
    shutil.copy2(Path(__file__).with_name('drbd-vm-init.sh'), inner / 'init')
    (inner / 'init').chmod(0o755)
    subprocess.run(['mkfs.ext4', '-q', '-F', '-d', inner, root / 'runner.img', '16M'], check=True)
    subprocess.run(['mkfs.ext4', '-q', '-F', '-d', inner, root / 'root.img', '64M'], check=True)
    subprocess.run(['mkfs.ext4', '-q', '-F', root / 'data.img', '32M'], check=True)
    for node in ('a', 'b'):
        for layout, paths in [('image', ['/disk/root.img']), ('direct', ['/dev/drbd0', '/dev/drbd1'])]:
            config = {
                'boot-source': {'kernel_image_path': '/vmlinux', 'boot_args':
                                f'console=ttyS0 reboot=k panic=1 quiet root=/dev/vda rw init=/init drbd.node={node} drbd.layout={layout}'},
                'machine-config': {'vcpu_count': 1, 'mem_size_mib': 128},
                'drives': [dict(drive_id=name, path_on_host=path, is_root_device=i == 0,
                                is_read_only=False, cache_type='Writeback')
                           for i, (name, path) in enumerate(zip(('rootfs', 'data'), paths))],
            }
            (root / f'{layout}-{node}.json').write_text(json.dumps(config))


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


def takeover(a, b, log, multi):
    b.advance('observe')
    b.until('SRV-ARMED b')
    check_fence(log.parent, a.proc.pid, 'on')
    a.advance('boot')
    if multi:
        marker = a.until('VM-ROOT ')
    for _ in range(16):
        a.until('VM-ACK ')
    a.proc.kill()
    if a.proc.wait(timeout=10) != -signal.SIGKILL:
        raise RuntimeError('primary was not fenced by SIGKILL')
    print('FENCED host a: confirmed SIGKILL', flush=True)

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
