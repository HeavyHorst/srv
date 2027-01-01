"""Run the production jailer/runner in disposable Btrfs hosts with nested KVM."""

from pathlib import Path
import os
import shutil
import subprocess
import tempfile


def prepare(args, base, root):
    args.kvm_module = 'kvm_amd' if 'AuthenticAMD' in Path('/proc/cpuinfo').read_text() else 'kvm_intel'
    (root / 'module').write_text(args.kvm_module)
    shutil.copy2(Path(__file__).with_name('life.sh'), root / 'life.sh')
    shutil.copy2(args.firecracker, root / 'firecracker')
    shutil.copy2(args.firecracker.with_name('jailer'), root / 'jailer')
    with (root / 'etc/passwd').open('a') as f:
        f.write('srv-vm:x:101:101:vm:/:/bin/sh\n')
    with (root / 'etc/group').open('a') as f:
        f.write('srv:x:101:\n')
    inner = base / 'inner'
    for d in ('bin', 'sbin', 'etc', 'dev', 'proc', 'db', 'log', 'thin', 'raw', 'sys', 'usr/lib/modules'):
        (inner / d).mkdir(parents=True)
    shutil.copy2(args.busybox, inner / 'bin/busybox')
    (inner / 'sbin/init').symlink_to('/bin/busybox')
    (inner / 'etc/inittab').write_text('::sysinit:/bin/busybox sh /boot\n::ctrlaltdel:/bin/busybox sh /boot stop\n')
    shutil.copy2(Path(__file__).with_name('life-guest.sh'), inner / 'boot')
    if args.mode in ('orb-cold', 'cluster'):
        shutil.copy2(args.guest_kernel, root / 'new')
        return
    if os.environ.get('SRV_QEMU_IMAGE_100') == '1':
        (root / 'image-100').touch()
    subprocess.run(['go', 'build', '-o', inner / 'freeze', './cmd/srv-backup-freeze'],
                   cwd=Path(__file__).resolve().parents[2], check=True,
                   env={**os.environ, 'CGO_ENABLED': '0', 'GOOS': 'linux', 'GOARCH': 'amd64'})
    for tag, kernel in [('old', args.guest_kernel), ('new', args.upgrade_kernel)]:
        shutil.copy2(kernel, root / tag)
        # Both kernels have built-in drivers. Track replacement of the module tree independently.
        (inner / 'usr/lib/modules/generation.ko').write_text(tag)
        subprocess.run(['mkfs.ext4', '-q', '-F', '-d', inner, root / (tag + '.img'), '32M'], check=True)


def run(base, guest, args, archive):
    if os.environ.get('SRV_QEMU_IMAGE_COW') == '1':
        data = base / 'data'
        with data.open('xb') as f:
            f.truncate(4096 << 20)
        subprocess.run(['mkfs.btrfs', '-q', data], check=True)
        with guest(args, archive, base / 'cow.log', 'life-cow', disk=data) as a:
            a.until('OFFSITE-COW stage=deleted ', timeout=500)
            a.until('SRV-PASS cow')
        return
    # SRV_QEMU_OFFSITE_100G=1 selects a larger virtual LV, not a larger PV.
    # Release this host's disks before creating the mixed-volume fixtures.
    large = os.environ.get('SRV_QEMU_OFFSITE_100G') == '1'
    phase = 'offsite-large' if large else 'offsite'
    with tempfile.TemporaryDirectory(dir=base) as tmp:
        disks = []
        for name, mib in (('data', 4096), ('raw', 32), ('pv', 768)):
            path = Path(tmp) / name
            with path.open('xb') as f:
                f.truncate(mib << 20)
            disks.append(path)
        subprocess.run(['mkfs.btrfs', '-q', disks[0]], check=True)
        with guest(args, archive, base / 'offsite.log', 'life-' + phase, extra_disks=disks) as a:
            rounds = 119 if os.environ.get('SRV_QEMU_IMAGE_100') == '1' else 7
            a.until(f'OFFSITE-IMAGE verified={rounds} cleaned', timeout=900 if rounds > 7 else 180)
            for stage in ('full', 'unchanged', 'scatter', 'discard'):
                a.until(f'OFFSITE-THIN stage={stage} ', timeout=3600 if large else 180)
            a.until('SRV-PASS ' + phase)

    # Only this disposable host sees the RAW disk and LVM physical volume.
    data, raw, pv = base / 'data', base / 'raw', base / 'pv'
    # Restore keeps both 384 MiB XFS LVs until the journal commits.
    for disk, mib in ((data, 4096), (raw, 32), (pv, 1536)):
        with disk.open('xb') as f:
            f.truncate(mib << 20)
    subprocess.run(['mkfs.btrfs', '-q', data], check=True)
    with guest(args, archive, base / 'volumes.log', 'life-volumes', extra_disks=(data, raw, pv)) as a:
        a.until('--- PASS: TestBlockJailIntegration (')
        a.until('--- PASS: TestBackupPoolPressureIntegration (')
        a.until('--- PASS: TestQEMUMigrationSnapshots (')
        a.until('--- PASS: TestRestoreCrashRecovery (')
        for cut in ('root-only', 'cloning', 'prepared', 'partial', 'root', 'exchange', 'committed'):
            a.until(f'--- PASS: TestRestoreCrashRecovery/{cut} (')
        for pool in ('thin', 'fast'):
            a.until(f'--- PASS: TestQEMULifecycle/rootfs-{pool} (')
        # A failed move alone isn't evidence of admission. The thin source
        # boots again with the same ext4 UUID and proof after this refusal.
        rejection = next((line for line in (base / 'volumes.log').read_bytes().splitlines()
                          if b'full VG:' in line), b'')
        if b'limit=vg' not in rejection or b'lvcreate' in rejection:
            raise RuntimeError(f'expected VG preflight refusal before lvcreate: {rejection!r}')
        print('PRESSURE lifecycle', rejection.decode(), flush=True)
        for stage in ('live-1', 'live-2', 'offline', 'restore'):
            for disk in ('db', 'thin', 'raw') if stage == 'offline' else ('db', 'thin'):
                a.until(f'LV-MIXED stage={stage} disk={disk} ')
        a.until('=== RUN   TestQEMULifecycle/managed-thin')
        for pool in ('thin', 'fast'):
            for state in ('stopped', 'live'):
                a.until(f'--- PASS: TestQEMULifecycle/managed-{pool}/{state} (')
        a.until('--- PASS: TestStopLiveSources (')
        a.until('SRV-PASS volumes')
    # Use data only as backup media; start with a new data root and empty VG.
    fresh, newpv = base / 'fresh', base / 'newpv'
    for disk, mib in ((fresh, 4096), (newpv, 1024)):
        with disk.open('xb') as f:
            f.truncate(mib << 20)
    subprocess.run(['mkfs.btrfs', '-q', fresh], check=True)
    with guest(args, archive, base / 'recovery.log', 'life-recovery', extra_disks=(fresh, data, newpv)) as b:
        for pool in ('thin', 'fast'):
            for state in ('stopped', 'live'):
                b.until(f'--- PASS: TestQEMULifecycle/recovery-{pool}/{state} (')
        b.until('SRV-PASS recovery')
    with guest(args, archive, base / 'import.log', 'life-import', disk=data) as b:
        b.until('SRV-PASS import')
    source, target = base / 'source', base / 'target'
    for disk in (source, target):
        with disk.open('xb') as f:
            f.truncate(4 << 30)
        subprocess.run(['mkfs.btrfs', '-q', disk], check=True)
    with guest(args, archive, base / 'first.log', 'life-first', disk=source) as a:
        a.until('BACKOFF')
        a.until('--- PASS: TestDaemonBackoff (')
        a.until('VM-CACHE-SHORT-TIMEOUT ')
        a.until('VM-CACHE-FALLBACK ')
        if (base / 'first.log').read_bytes().count(b'exceeds the 67108864 byte RAM cache') != 2:
            raise RuntimeError('both VM stops must enter the RAM cache fallback')
        a.until('SRV-PASS first')
    link = base / 'life.sock'
    with guest(args, archive, base / 'target.log', 'life-b', disk=target, link=link) as b:
        b.until('LISTENING')
        with guest(args, archive, base / 'source.log', 'life-a', extra_disks=(source, raw), link=link) as a:
            a.until('SRV-PASS a')
        b.until('SRV-PASS b')
