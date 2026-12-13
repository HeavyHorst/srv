"""Two disposable srv hosts connected only to one another over virtio-net."""

from pathlib import Path
import shutil
import subprocess


def prepare(args, base, root):
    args.kvm_module = 'kvm_amd' if 'AuthenticAMD' in Path('/proc/cpuinfo').read_text() else 'kvm_intel'
    (root / 'module').write_text(args.kvm_module)
    shutil.copy2(Path(__file__).with_suffix('.sh'), root / 'backup.sh')
    shutil.copy2(args.firecracker, root / 'fc')
    shutil.copy2(args.guest_kernel, root / 'vmlinux')
    with (root / 'etc/passwd').open('a') as f:
        f.write('sshd:x:100:100:sshd:/run/sshd:/bin/sh\nvault:x:101:101:vault:/disk:/bin/sh\n')
    for name in ('client', 'server', 'source-key', 'recovery-key', 'maintenance-key'):
        subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', root / name], check=True)
    (root / 'etc/vault_hosts').write_text('127.0.0.1,192.0.2.2 ' + (root / 'server.pub').read_text())
    (root / 'allowed-vault').write_text('restrict,command="/srv backup store /disk/archive" ' +
                                   (root / 'client.pub').read_text())
    (root / 'source-root').write_text('restrict,command="/srv backup admin-source /state /disk/data admin vault" ' +
                                      (root / 'source-key.pub').read_text())
    (root / 'allowed-root').write_text(''.join(
        f'restrict,command="/srv backup admin-{role} /disk/archive /scratch" ' + (root / f'{role}-key.pub').read_text()
        for role in ('recovery', 'maintenance')))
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
    for disk in (source, vault, scratch):
        with disk.open('xb') as f:
            f.truncate(256 << 20 if disk == vault else 4 << 30)
        subprocess.run(['mkfs.btrfs', '-q', disk], check=True)
    link = base / 'pair.sock'
    with guest(args, archive, base / 'vault.log', 'backup-b', disk=vault, remote=scratch, link=link) as b:
        b.until('VAULT-READY')
        with guest(args, archive, base / 'source.log', 'backup-a', disk=source, link=link) as a:
            full = a.until('stored ')
            marker = a.until('GUEST-WROTE ').split()[1]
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
