"""Two disposable srv hosts connected only to one another over virtio-net."""

from pathlib import Path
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
    stores = {'vm': ('vm', 'full'), 'host': ('host', 'append'), 'reader': ('host', 'read')}
    for name in ('client', 'server', 'source-key', 'cold-key', 'recovery-key', 'maintenance-key', *(s + '-key' for s in stores)):
        subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', root / name], check=True)
    (root / 'etc/vault_hosts').write_text('127.0.0.1,192.0.2.2 ' + (root / 'server.pub').read_text())
    (root / 'allowed-vault').write_text('restrict,command="/srv backup store /disk/archive" ' +
                                      (root / 'client.pub').read_text() + ''.join(
        f'restrict,command="/srv-store {name} /disk/{name} {role}" ' + (root / f'{s}-key.pub').read_text()
        for s, (name, role) in stores.items()))
    (root / 'source-root').write_text('restrict,command="/srv backup admin-source --hook /dump /state /disk/data admin vault" ' +
                                      (root / 'source-key.pub').read_text())
    # Retaining the newest generation must also preserve its full parent.
    (root / 'allowed-root').write_text('restrict,command="/cold-store --root /disk/cold" ' +
                                      (root / 'cold-key.pub').read_text() + ''.join(
        f'restrict,command="/srv backup admin-{role} {opts}/disk/archive /scratch" ' + (root / f'{role}-key.pub').read_text()
        for role, opts in [('recovery', ''), ('maintenance', '--keep-daily 1 --keep-weekly 0 --keep-monthly 0 ')]))
    inner = base / 'inner'
    for d in ('bin', 'dev', 'proc', 'data'):
        (inner / d).mkdir(parents=True)
    shutil.copy2(args.busybox, inner / 'bin/busybox')
    shutil.copy2(Path(__file__).with_name('backup-init.sh'), inner / 'init')
    (inner / 'init').chmod(0o755)
    for image, opts in [('root.img', ['-d', inner]), ('volume.img', [])]:
        subprocess.run(['mkfs.ext4', '-q', '-F', *opts, root / image, '32M'], check=True)


def run(base, guest, args, archive):
    source, vault, scratch = (base / name for name in ('source', 'vault', 'scratch'))
    drill, migrated = base / 'drill', base / 'migrated'
    for disk in (source, vault, scratch, drill, migrated):
        with disk.open('xb') as f:
            f.truncate(1 << 30 if disk == vault else 4 << 30)
        subprocess.run(['mkfs.btrfs', '-q', disk], check=True)
    link = base / 'pair.sock'
    disks = [base / 'origin', base / 'restore']
    for disk in disks:
        with disk.open('xb') as f:
            f.truncate(32 << 20)
    with guest(args, archive, base / 'vault.log', 'backup-b', link=link, extra_disks=(vault, scratch, migrated)) as b:
        b.until('VAULT-READY')
        with guest(args, archive, base / 'source.log', 'backup-a', link=link, extra_disks=(source, *disks, drill)) as a:
            full = a.until('stored ')
            marker = a.until('GUEST-WROTE ').split()[1]
            if a.until('GUEST-READ ').split()[1:] != [marker, marker]:
                raise RuntimeError('S3 restore lost root or volume marker')
            a.until('S3-RESTORED')
            for phase in ('BASE', 'DELTA'):
                b.advance(a.until(f'RAW-{phase}'))
                b.until(f'CHECKED RAW-{phase}')
                a.advance()
            if a.until('GUEST-READ ').split()[1:] != [marker, marker]:
                raise RuntimeError('native SSH restore lost root or volume marker')
            a.until('SSH-PURGED')
            digest = a.until('PAYLOAD ').split()[1]
            a.until('FAILED-AS-EXPECTED disconnect')
            b.proc.stdin.write((full + '\n').encode())
            b.proc.stdin.flush()
            b.until('VAULT-INTACT disconnect')
            a.advance()
            a.until('FAILED-AS-EXPECTED full')
            b.advance()
            b.until('VAULT-INTACT full')
            a.advance()
            receipt = a.until('stored ')
            a.until('HOST-SSH-VERIFIED')
            a.until('restored: demo')
            a.until('state: stopped')
            if a.until('GUEST-READ ').split()[1:] != [marker, marker]:
                raise RuntimeError('single VM restore lost root or volume marker')
            a.until('--- PASS: TestBackupSource (')
        # The source has powered off. Supply only the independently recorded receipt.
        b.proc.stdin.write((receipt + '\n').encode())
        b.proc.stdin.flush()
        if b.until('PAYLOAD ').split()[1] != digest:
            raise RuntimeError('restored payload checksum mismatch')
        if b.until('GUEST-READ ').split()[1:] != [marker, marker]:
            raise RuntimeError('restored guest did not read both original markers')
        b.until('SRV-PASS backup')
