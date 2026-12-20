"""Cold storage round trip with the real guest agent and SSH forced command."""

from pathlib import Path
import shutil
import subprocess
import sys
import sysconfig


def prepare_vault(root):
    with (root / 'etc/passwd').open('a') as f:
        f.write('sshd:x:100:100:sshd:/run/sshd:/bin/sh\n')
    for name in ('client', 'server'):
        subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', root / name], check=True)
    (root / 'known_hosts').write_text('192.0.2.2 ' + (root / 'server.pub').read_text())
    (root / 'allowed').write_text('restrict,command="SRV_TRANSFER_STANDALONE=1 /cold-store --root /disk/store" ' +
                                  (root / 'client.pub').read_text())


def prepare_orb(base, root, libraries):
    inner = base / 'inner'
    (inner / 'run').mkdir()
    (inner / 'usr/bin').mkdir()
    python = Path(sys.executable).resolve()
    shutil.copy2(python, inner / 'usr/bin/python3')
    libraries(python, inner)
    stdlib = Path(sysconfig.get_path('stdlib'))
    dest = inner / 'usr/lib' / stdlib.name
    shutil.copytree(stdlib, dest, ignore=shutil.ignore_patterns('__pycache__', 'site-packages', 'dist-packages', 'test', 'tests'))
    for extension in (dest / 'lib-dynload').glob('*.so'):
        libraries(extension, inner)
    shutil.copy2(Path(__file__).resolve().parents[2] / 'contrib/amp/orbs/guest-agent.py', inner / 'agent.py')
    shutil.copy2(Path(__file__).with_name('orb-guest.sh'), inner / 'boot')
    subprocess.run(['mkfs.ext4', '-q', '-F', '-d', inner, root / 'new.img', '128M'], check=True)


def run(base, guest, args, archive):
    shared = base / 'shared'
    with shared.open('xb') as f:
        f.truncate(4 << 30)
    subprocess.run(['mkfs.btrfs', '-q', shared], check=True)
    with guest(args, archive, base / 'shared.log', 'life-shared', disk=shared) as a:
        a.until('ORB-SHARED ')
        a.until('SRV-PASS shared')
    source, vault = base / 'source', base / 'vault'
    # The second offload needs space for both the retained base and the new disk.
    for disk, size in ((source, 4 << 30), (vault, 512 << 20)):
        with disk.open('xb') as f:
            f.truncate(size)
        subprocess.run(['mkfs.btrfs', '-q', disk], check=True)
    # Reboot both hosts from their own disks, with fresh runner and sshd.
    for phase in ('orb', 'wake'):
        link = base / (phase + '.sock')
        with guest(args, archive, base / f'vault-{phase}.log', 'life-vault', disk=vault, link=link) as b:
            b.until('COLD-READY')
            with guest(args, archive, base / f'{phase}.log', 'life-' + phase, disk=source, link=link) as a:
                if phase == 'orb':
                    proof = a.until('ORB-WROTE ').split()[1:]
                    a.until('RAM-CACHED')
                    b.until('CUT upload')
                    a.until('HOT disconnect')
                    b.advance()
                    b.until('VAULT-FULL')
                    a.advance()
                    a.until('HOT full')
                    if b'no space left on device' not in (base / 'orb.log').read_bytes().lower():
                        raise RuntimeError('second upload did not report ENOSPC')
                    b.advance()
                    b.until('VAULT-FREE')
                    a.advance()
                    a.until('COLD-EVICTED')
                else:
                    b.until('CUT download')
                    a.until('HYDRATE-INTERRUPTED')
                    result = a.until('ORB-READ ').split()[1:]
                    if len(proof) != 2 or len(result) != 2 or result[0] != proof[0] or result[1] == proof[1]:
                        raise RuntimeError('expected the original payload on a new boot')
                    a.until('ORB-CACHE-FALLBACK ')
                    if b'exceeds the 67108864 byte RAM cache' not in (base / 'wake.log').read_bytes():
                        raise RuntimeError('Orb did not enter the RAM cache fallback')
                    pending = a.until('ORB-STOP-TIMEOUT ').split()[1]
                    digest, boot = a.until('ORB-EXITED ').split()[1:]
                    a.until('ORB-NO-PROOF ' + pending)
                    a.until('ORB-PROOF-TIMEOUT ')
                    a.until('ORB-START-BLOCKED ' + pending)
                    a.until('ORB-LOCKS-VERIFIED ' + pending)
                    a.until('ORB-RECOVERED-COLD ' + pending)
                    restored, new_boot = a.until('ORB-RESTORED ').split()[1:]
                    if digest != restored or boot == new_boot:
                        raise RuntimeError('recovery did not restore the final payload on a new boot')
                a.until('SRV-PASS ' + phase)
            b.advance()
            b.until('--- PASS: TestColdVault (')
