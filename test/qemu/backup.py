"""Two disposable srv hosts connected only to one another over virtio-net."""

from pathlib import Path
import json
import shutil
import subprocess


def prepare(args, base, root):
    args.kvm_module = 'kvm_amd' if 'AuthenticAMD' in Path('/proc/cpuinfo').read_text() else 'kvm_intel'
    (root / 'module').write_text(args.kvm_module)
    shutil.copy2(Path(__file__).with_suffix('.sh'), root / 'backup.sh')
    shutil.copy2(Path(__file__).resolve().parents[2] / 'contrib/backup/srv-offsite.sh', root / 'srv-offsite.sh')
    shutil.copy2(args.firecracker, root / 'fc')
    shutil.copy2(args.firecracker.with_name('jailer'), root / 'jailer')
    shutil.copy2(args.guest_kernel, root / 'vmlinux')
    with (root / 'etc/passwd').open('a') as f:
        f.write('sshd:x:100:100:sshd:/run/sshd:/bin/sh\nvault:x:101:101:vault:/disk:/bin/sh\n')
    for name in ('server', 'cold-key', 'vm-key'):
        subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', root / name], check=True)
    (root / 'etc/vault_hosts').write_text('192.0.2.2 ' + (root / 'server.pub').read_text())
    (root / 'allowed-vault').write_text('restrict,command="/srv-store vm /disk/vm full" ' +
                                       (root / 'vm-key.pub').read_text())
    (root / 'allowed-root').write_text('restrict,command="/cold-store --root /disk/cold" ' +
                                      (root / 'cold-key.pub').read_text())
    inner = base / 'inner'
    for d in ('bin', 'dev', 'proc', 'data'):
        (inner / d).mkdir(parents=True)
    shutil.copy2(args.busybox, inner / 'bin/busybox')
    shutil.copy2(Path(__file__).with_name('backup-init.sh'), inner / 'init')
    (inner / 'init').chmod(0o755)
    for image, opts in [('root.img', ['-d', inner]), ('volume.img', [])]:
        subprocess.run(['mkfs.ext4', '-q', '-F', *opts, root / image, '32M'], check=True)


def run(base, guest, args, archive):
    source, vault = base / 'source', base / 'vault'
    for disk in (source, vault):
        with disk.open('xb') as f:
            f.truncate(1 << 30 if disk == vault else 4 << 30)
        subprocess.run(['mkfs.btrfs', '-q', disk], check=True)
    link = base / 'pair.sock'
    origin = base / 'origin'
    with origin.open('xb') as f:
        f.truncate(32 << 20)
    with guest(args, archive, base / 'vault.log', 'backup-b', link=link, disk=vault) as b:
        b.until('VAULT-READY')
        with guest(args, archive, base / 'source.log', 'backup-a', link=link, extra_disks=(source, origin)) as a:
            def check_full(store):
                result = json.loads(a.until('IMAGE-FULL ').split(' ', 1)[1])
                expected = (96 << 20) + (len('test dump\n') if store == 'remote' else 0)
                if (result['store'] != store or len(result['backups']) != 2 or
                        any(row['size_bytes'] != expected or row['source_bytes'] != expected or row.get('fallback')
                            for row in result['backups'])):
                    raise RuntimeError(f'unexpected uninitialized store captures: {result}')

            marker = a.until('GUEST-WROTE ').split()[1]
            check_full('remote')
            if a.until('GUEST-READ ').split()[1:] != [marker, marker]:
                raise RuntimeError('S3 restore lost root or volume marker')
            a.until('S3-RESTORED')
            for phase in ('BASE', 'DELTA'):
                if phase == 'DELTA':
                    check_full('native')
                b.advance(a.until(f'RAW-{phase}'))
                b.until(f'CHECKED RAW-{phase}')
                a.advance()
            if a.until('GUEST-READ ').split()[1:] != [marker, marker]:
                raise RuntimeError('native SSH restore lost root or volume marker')
            a.until('SSH-PURGED')
            a.until('POLICY-RESTORED')
            for store, fixed in (('remote', (32 << 20) + len('test dump\n')), ('native', 0)):
                result = json.loads(a.until('IMAGE-DELTA ').split(' ', 1)[1])
                followup, baseline = result['backups']
                if (result['store'] != store or not baseline.get('slot') or
                        baseline['source_bytes'] != baseline['size_bytes'] or
                        followup['size_bytes'] != baseline['size_bytes'] or
                        followup['source_bytes'] != fixed or followup['uploaded_bytes'] or followup.get('fallback')):
                    raise RuntimeError(f'unexpected scheduled baseline or unchanged backup: {result}')
            a.until('--- PASS: TestBackupSource (')
        b.advance()
        b.until('SRV-PASS backup')
