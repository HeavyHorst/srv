"""Recover a Firecracker writer on its DRBD peer after killing its QEMU host."""

from pathlib import Path
import re
import shutil
import signal
import subprocess


def prepare(args, base, root, libraries):
    shutil.copy2(args.firecracker, root / 'fc')
    shutil.copy2(args.guest_kernel, root / 'vmlinux')
    args.kvm_module = 'kvm_amd' if 'AuthenticAMD' in Path('/proc/cpuinfo').read_text() else 'kvm_intel'
    (root / 'kvm-module').write_text(args.kvm_module)
    inner = base / 'inner'
    for name in ('bin', 'dev', 'proc', 'tmp'):
        (inner / name).mkdir(parents=True)
    shutil.copy2(args.busybox, inner / 'bin/busybox')
    shutil.copy2(shutil.which('sqlite3'), inner / 'sqlite3')
    libraries(inner / 'sqlite3', inner)
    shutil.copy2(Path(__file__).with_name('drbd-vm-init.sh'), inner / 'init')
    (inner / 'init').chmod(0o755)
    subprocess.run(['mkfs.ext4', '-q', '-F', '-d', inner, root / 'root.img', '64M'], check=True)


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
            b.advance('observe')
            b.until('SRV-ARMED b')
            a.advance('boot')
            for _ in range(16):
                a.until('VM-ACK ')
            a.proc.kill()
            if a.proc.wait(timeout=10) != -signal.SIGKILL:
                raise RuntimeError('primary was not fenced by SIGKILL')
            print('FENCED host a: confirmed SIGKILL', flush=True)

        # Include complete ACKs already buffered on the serial pipe at the cut.
        journal = re.findall(r'^VM-ACK (.*)\n', (base / 'a.log').read_text(), re.M)
        if len(journal) < 16 or len(set(journal)) != len(journal):
            raise RuntimeError('incomplete or duplicate guest ACKs')
        b.until('SRV-ALARM replication lost, standby passive')
        b.advance('fenced-vm')
        b.until('SRV-PROMOTED b after fence')
        rows = b.until('VM-ROWS ').removeprefix('VM-ROWS ').split(',')
        if rows[:len(journal)] != journal:
            raise RuntimeError('recovered rows do not start with all acknowledged commits')
        token = b.until('VM-ACK ').removeprefix('VM-ACK ')
        if token in rows or b.until('VM-READBACK ') != 'VM-READBACK ' + token:
            raise RuntimeError('takeover write did not persist')
        b.until('SRV-PASS VM takeover')
    print(f'PASS: {len(journal)} acknowledged, {len(rows)} recovered, new write on b')
