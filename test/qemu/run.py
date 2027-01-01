#!/usr/bin/env python3
"""Opt-in x86-64 QEMU tests. Backup, lifecycle, cluster, ha-cluster, drbd-vm and orb-cold require nested KVM.

Supply a Linux kernel with devtmpfs, initramfs, namespaces and the requested
drivers (tested with Debian 12's amd64 kernel and its matching modules).
Prepare the module tree with depmod if using an extracted kernel package.
Use a static BusyBox; network mode additionally uses host ip, iptables-nft,
xtables extensions and nft, copied with their libraries, not run on the host.

Example: python3 test/qemu/run.py all --kernel /boot/vmlinuz-$(uname -r) \
    --modules /lib/modules/$(uname -r) --busybox /bin/busybox
"""

import argparse
from contextlib import contextmanager, ExitStack
import errno
import gzip
import os
from pathlib import Path
import queue
import re
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tempfile
import threading
import time
import uuid

sys.dont_write_bytecode = True
from block_replay import BlockReplay

REPO = Path(__file__).resolve().parents[2]
FS_SIZE = 64 << 20
CUTS = ('baseline', 'admitted', 'executing', 'done', 'accepted', 'receipt', 'volatile')
CONSOLE_TIMEOUT = 180
SLOT_PREFIX = '\0srv-qemu-'
SLOT_TIMEOUT = 2 * 60 * 60
INIT = '''#!/bin/busybox sh
set -eu
# The jailer's pivot_root cannot run from the initial ramfs.
if { [ -f /life.sh ] || [ -f /bin/jailer ]; } && [ "$#" = 0 ]; then
    /bin/busybox mkdir /realroot
    /bin/busybox mount -t tmpfs tmpfs /realroot
    for path in /*; do
        [ "$path" = /realroot ] || /bin/busybox cp -a "$path" /realroot/
    done
    exec /bin/busybox switch_root /realroot /init switched
fi
# Keep ELF library lookup independent of the host's ld.so.cache.
export PATH=/sbin:/bin LD_LIBRARY_PATH=/lib
/bin/busybox --install -s /bin
mount -t devtmpfs devtmpfs /dev
exec </dev/ttyS0 >/dev/ttyS0 2>&1
trap 'echo SRV-FAIL; poweroff -f' EXIT
stty -echo
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mode= stop= original=
for arg in $(cat /proc/cmdline); do
    case "$arg" in
        srv.mode=*) mode=${arg#*=} ;;
        srv.cut=*) stop=${arg#*=} ;;
        srv.boot=*) original=${arg#*=} ;;
    esac
done
if [ -x /sbin/drbdsetup ]; then
    # Keep diagnostics independent of the command console and guest network.
    # Give the host time to collect the failing node before poweroff.
    trap 'echo SRV-FAIL; sleep 6; poweroff -f' EXIT
    (
        stty -echo
        while read -r request; do
            head -1 /proc/stat
            cat /proc/loadavg /proc/meminfo /proc/diskstats
            timeout 2 /sbin/drbdsetup events2 --now --statistics --color=never all || echo DRBD-unavailable
            echo SRV-DIAG-END
        done
    ) </dev/ttyS1 >/dev/ttyS1 2>&1 &
fi
if [ "${mode#cluster-}" != "$mode" ]; then
    /bin/sh /cluster.sh "${mode#cluster-}"
elif [ "${mode#life-}" != "$mode" ]; then
    /bin/sh /life.sh "${mode#life-}"
elif [ "${mode#backup-}" != "$mode" ]; then
    /bin/sh /backup.sh "${mode#backup-}"
elif [ "${mode#quorum-}" != "$mode" ]; then
    /bin/sh /drbd-quorum.sh "${mode#quorum-}"
elif [ "${mode#runner-}" != "$mode" ]; then
    /bin/sh /drbd-runner.sh "${mode#runner-}"
elif [ "${mode#drbd-}" != "$mode" ]; then
    /bin/sh /drbd-guest.sh "${mode#drbd-}"
elif [ "$mode" = capacity ]; then
    /bin/sh /capacity.sh
elif [ "$mode" = net ]; then
    for module in @NET_MODULES@; do /sbin/modprobe "$module"; done
    /guest net
elif [ "$mode" = front ]; then
    for module in virtio_pci virtio_blk btrfs; do /sbin/modprobe "$module"; done
    mount -t btrfs /dev/vda /disk
    btrfs subvolume create /disk/a
    btrfs subvolume create /disk/b
    ip link set lo up
    # tsnet pauses control connections on a loopback-only machine.
    /sbin/modprobe dummy numdummies=1
    ip addr add 192.0.2.1/24 dev dummy0
    ip link set dummy0 up
    export HOME=/tmp TS_NO_LOGS_NO_SUPPORT=true
    /front.test -test.v -test.timeout=150s
    echo SRV-PASS front
elif [ "$mode" = offsite ]; then
    for module in virtio_pci virtio_blk btrfs; do /sbin/modprobe "$module"; done
    echo 0 >/proc/sys/vm/dirty_writeback_centisecs
    mount -t btrfs -o commit=600 /dev/vda /disk
    /offsite "$stop" "$original"
elif [ "$mode" = btrfs ]; then
    chmod 0755 /  # Cold-store checks every storage ancestor, including initramfs root.
    for module in virtio_pci virtio_blk btrfs loop; do /sbin/modprobe "$module"; done
    mkdir /source /remote
    mount -t btrfs -o user_subvol_rm_allowed /dev/vda /source
    mount -t btrfs /dev/vdb /remote
    mkdir -p -m 700 /root
    # The migration fixture reads image-base xattrs, unsupported on initramfs.
    mount -o bind /source /root
    /storage.test -test.v -test.run '^TestPayload(SerializationAndCancellation|RejectsUnsafeNamespace)$'
    TMPDIR=/root /vmrunner.test -test.v -test.run '^TestNativeMigrationSnapshotAndIncarnation$'
    umount /root
    /store.test -test.v -test.run '^TestSQLiteFullBtrfs$'
    export COLDSTORE_TEST_SOURCE=/source COLDSTORE_TEST_REMOTE=/remote
    /provision.test -test.v -test.run '^TestVolumeBtrfsIntegration$'
    TMPDIR=/source /provision.test -test.v -test.run '^TestBackupIndexSparseReadback$'
    SRV_TEST_BTRFS_DIR=/source /service.test -test.v -test.run '^TestMetricsBtrfsIntegration$'
    mkdir -m 700 /source/unprivileged
    chown 1000:1000 /source/unprivileged
    SRV_TEST_BTRFS_DIR=/source/unprivileged /sbin/setpriv --reuid=1000 --regid=1000 --clear-groups /storage.test -test.v -test.run '^TestSubvolumeUnprivilegedIntegration$'
    rmdir /source/unprivileged
    SRV_TEST_JAIL_MOUNTS=1 /sbin/unshare -m /vmrunner.test -test.v -test.run '^Test(JailMountLifecycle|DrainFromSeparateMountNamespace)$'
    /coldstore.test -test.v -test.run '^TestBtrfsTwoFilesystems$'
    /coldstore.test -test.v -test.run '^TestBtrfsIndexedMigration$'
    /vmrunner.test -test.v -test.run '^TestNativeMigrationFilesystemIntegration$'
    mount -o bind /remote /disk
    mkdir /run/sshd
    mkdir -m 700 /disk/store
    ip link set lo up
    ip addr add 192.0.2.2/32 dev lo
    /sbin/sshd -e -f /dev/null -h /server -o AuthorizedKeysFile=/allowed -o PasswordAuthentication=no -o AllowUsers=root
    export SRV_TEST_COLD_HOST=192.0.2.2 SRV_TEST_COLD_KEY=/client SRV_TEST_COLD_KNOWN_HOSTS=/known_hosts
    SRV_TEST_DATA_ROOT=/source /vmrunner.test -test.v -test.run '^TestPayloadBtrfsRunnerIntegration$'
    TMPDIR=/source /offsite.test -test.v -test.run '^TestCancel(DumpProcessGroup|RestoreReadback)$'
    echo SRV-PASS btrfs
else
    for module in @DISK_MODULES@; do /sbin/modprobe "$module"; done
    # Prevent periodic writeback/journal commits from rescuing missing syncs.
    echo 0 >/proc/sys/vm/dirty_writeback_centisecs
    mount -t ext4 -o commit=600 /dev/vda /disk
    if [ "$mode" = record ]; then /guest record; else /guest recover "$stop" "$original"; fi
fi
trap - EXIT
poweroff -f
'''
NET_MODULES = ('tun', 'veth', 'nf_tables', 'nft_compat', 'nft_chain_nat',
               'nft_masq', 'xt_MASQUERADE', 'xt_conntrack', 'xt_state', 'xt_tcpudp')
DISK_MODULES = ('virtio_pci', 'virtio_blk', 'ext4')


def tool(name):
    path = shutil.which(name)
    if not path:
        raise RuntimeError(f'required host tool not found: {name}')
    return Path(path)


def command(*args, **kwargs):
    return subprocess.run([str(arg) for arg in args], check=True, **kwargs)


def copy(src, dest):
    dest.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy2(src, dest)


def libraries(src, root):
    p = command('ldd', src, text=True, capture_output=True)
    for line in p.stdout.splitlines():
        if 'not found' in line:
            raise RuntimeError(f'{src}: {line.strip()}')
        m = re.match(r'\s*(?:(\S+) => )?(/\S+)', line)
        if m:
            name, path = m.groups()
            dest = 'lib/' + name if name else path.lstrip('/')
            copy(path, root / dest)


def initramfs(args, base, mode):
    root = base / 'initroot'
    for directory in ('bin', 'sbin', 'dev', 'proc', 'sys', 'run', 'etc', 'disk', 'tmp'):
        (root / directory).mkdir(parents=True)
    (root / 'etc/passwd').write_text('root:x:0:0:root:/:/bin/sh\n')
    (root / 'etc/group').write_text('root:x:0:\n')
    copy(args.busybox, root / 'bin/busybox')
    mode_net = mode in ('net', 'all') or args.mode == 'cluster'
    mode_disk = mode in ('durability', 'all')
    mode_btrfs = mode in ('btrfs', 'all')
    mode_front = mode == 'front'
    binaries = {'modprobe': tool('modprobe')}
    ha_runner = args.mode in ('drbd-runner', 'drbd-vm')
    if args.mode in ('lifecycle', 'cluster', 'capacity') or ha_runner:
        binaries.update({name: tool(name) for name in ('lvm', 'dmsetup')})
        if ha_runner or mode == 'capacity':
            binaries['thin_check'] = tool('thin_check')
        if args.snapshot_load == 'delta':
            binaries.update({name: tool(name) for name in ('thin_delta', 'blkdiscard', 'cmp')})
        for name in ('vgcreate', 'lvs', 'lvcreate', 'lvextend', 'lvremove', 'lvchange'):
            (root / 'sbin' / name).symlink_to('lvm')
    if mode == 'capacity':
        binaries.update({name: tool(name) for name in ('mkfs.ext4', 'fsfreeze')})
        (root / 'sbin/vgs').symlink_to('lvm')
        copy(REPO / 'test/qemu/capacity.sh', root / 'capacity.sh')
    if mode == 'lifecycle':
        from lifecycle import prepare
        prepare(args, base, root)
        binaries.update({name: tool(name) for name in ('ip', 'btrfs', 'cp', 'mkfs.ext4', 'debugfs', 'losetup', 'e2fsck')})
        if args.mode == 'lifecycle':
            binaries['mkfs.xfs'] = tool('mkfs.xfs')
        if args.mode in ('lifecycle', 'cluster'):
            binaries.update({name: tool(name) for name in ('thin_check', 'resize2fs', 'thin_delta')})
        if args.mode == 'orb-cold':
            from orb_cold import prepare_orb
            prepare_orb(base, root, libraries)
        if args.mode == 'cluster':
            from cluster import prepare_cluster
            if args.ha_bench:
                from ha_bench import prepare
                prepare(base, root)
                binaries['cmp'] = tool('cmp')
            prepare_cluster(base, root, args.migration_bench, args.migration_large, ha=args.ha_cluster)
            (root / 'drivers').write_text(' '.join(NET_MODULES))
            binaries.update({name: tool(name) for name in ('setpriv', 'fallocate')})
            if args.ha_cluster:
                binaries.update({name: tool(name) for name in ('drbdadm', 'drbdmeta', 'drbdsetup')})
                if os.environ.get('SRV_HA_PRECOPY') == '1':
                    (root / 'ha-precopy').touch()
                    binaries['blkdiscard'] = tool('blkdiscard')
                    binaries['sqlite3'] = tool('sqlite3')
                if args.ha_restore:
                    (root / 'restore-mode').write_text(args.ha_restore + '\n')
                    command('ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', root / 'restore')
                    if args.ha_restore == 'ssh':
                        copy(REPO / 'test/qemu/ha-store.sh', root / 'ha-store.sh')
                    if args.ha_restore == 's3':
                        copy(tool('versitygw'), root / 'sbin/versitygw')
                    if args.ha_restore == 'directory':
                        (base / 'archive').mkdir(mode=0o700)
    if mode_btrfs or args.mode in ('orb-cold', 'cluster'):
        from orb_cold import prepare_vault
        prepare_vault(root)
        binaries.update({name: tool(name) for name in ('ssh', 'sshd', 'zstd')})
    if mode == 'backup':
        from backup import prepare
        prepare(args, base, root)
        copy(tool('versitygw'), root / 'sbin/versitygw')
        binaries.update({name: tool(name) for name in ('btrfs', 'ssh', 'sshd', 'zstd', 'losetup')})
    if mode == 'drbd':
        binaries.update({name: tool(name) for name in ('drbdadm', 'drbdmeta', 'drbdsetup', 'mkfs.btrfs')})
        if ha_runner:
            copy(REPO / 'test/qemu/drbd-runner.sh', root / 'drbd-runner.sh')
        if args.mode != 'drbd-runner':
            copy(REPO / 'test/qemu/drbd-guest.sh', root / 'drbd-guest.sh')
            copy(REPO / 'test/qemu/drbd-quorum.sh', root / 'drbd-quorum.sh')
            copy(REPO / 'test/qemu/drbd-ha.conf', root / 'drbd-ha.conf')
            binaries['sqlite3'] = tool('sqlite3')
        if args.mode == 'drbd-vm':
            from drbd_vm import prepare
            binaries['ip'] = tool('ip')
            binaries['mkfs.ext4'] = tool('mkfs.ext4')
            if args.precopy:
                binaries['debugfs'] = tool('debugfs')
            if args.live_rejoin is not None:
                copy(REPO / 'test/qemu/drbd-live.sh', root / 'drbd-live.sh')
            if args.live_snapshot:
                from drbd_snapshot import prepare_snapshot
                prepare_snapshot(root)
            prepare(args, base, root, libraries)
    if mode_front:
        binaries['btrfs'] = tool('btrfs')
    if mode_btrfs:
        binaries.update({name: tool(name) for name in (
            'btrfs', 'cp', 'losetup', 'mkfs.ext4', 'setpriv', 'unshare', 'mountpoint', 'curl')})
    if mode_net:
        binaries.update(ip=tool('ip'), nft=args.nft or tool('nft'),
                        **{'xtables-nft-multi': tool('xtables-nft-multi')})
        for name in ('iptables', 'ip6tables', 'iptables-save', 'ip6tables-save'):
            (root / 'sbin' / name).symlink_to('xtables-nft-multi')
        extensions = Path('/usr/lib/x86_64-linux-gnu/xtables')
        if not extensions.is_dir():
            raise RuntimeError(f'missing Debian-style xtables extensions: {extensions}')
        for extension in extensions.glob('*.so'):
            copy(extension, root / extension.relative_to('/'))
    for name, binary in binaries.items():
        copy(binary, root / 'sbin' / name)
        libraries(binary, root)
    # OpenSSH 9.8+ runs each session in separate executables.
    if 'sshd' in binaries:
        for helper in Path('/usr/lib/openssh').glob('sshd-*'):
            copy(helper, root / helper.relative_to('/'))
            libraries(helper, root)
    modules = args.modules.absolute()
    version = modules.name
    target = root / 'lib/modules' / version
    for metadata in ('modules.builtin', 'modules.builtin.modinfo', 'modules.order'):
        copy(modules / metadata, target / metadata)
    drivers = (NET_MODULES if mode_net else ()) + (DISK_MODULES if mode_disk else ())
    if mode_btrfs or mode_front or mode in ('drbd', 'backup', 'lifecycle'):
        drivers += ('virtio_pci', 'virtio_blk', 'btrfs')
    if mode_btrfs or mode == 'backup':
        drivers += ('loop',)
    if mode in ('backup', 'lifecycle') or args.mode == 'drbd-vm':
        drivers += ('virtio_net', args.kvm_module)
    if mode == 'lifecycle':
        drivers += ('tun', 'loop')
        if args.ha_cluster:
            drivers += ('drbd_transport_tcp', 'crc32c_generic')
            if args.ha_restore == 'directory':
                drivers += ('9p', '9pnet_virtio')
    if args.mode in ('lifecycle', 'cluster'):
        drivers += ('dm_thin_pool', 'dm_snapshot')
    if mode == 'capacity':
        drivers += ('virtio_pci', 'virtio_blk', 'dm_snapshot', 'ext4')
    if ha_runner or mode == 'capacity':
        drivers += ('dm_mod', 'dm_thin_pool')
    if args.live_snapshot or args.precopy:
        drivers += ('dm_snapshot',)
    if args.mode == 'drbd-vm':
        drivers += ('tun', 'ext4')
    if mode == 'drbd':
        drivers += ('virtio_net', 'drbd_transport_tcp', 'crc32c_generic')
    if mode_front or mode == 'lifecycle':
        drivers += ('dummy',)
    for name in dict.fromkeys(drivers):
        p = command('modprobe', '-d', modules.parents[2], '-S', version,
                    '--show-depends', name, text=True, stdout=subprocess.PIPE)
        for line in p.stdout.splitlines():
            if line.startswith('insmod '):
                path = Path(line.split()[1]).resolve()
                copy(path, target / path.relative_to(modules.resolve()))
    command('depmod', '-b', root, version)
    init = INIT.replace('@NET_MODULES@', ' '.join(NET_MODULES)).replace('@DISK_MODULES@', ' '.join(DISK_MODULES))
    (root / 'init').write_text(init)
    (root / 'init').chmod(0o755)
    env = {**os.environ, 'CGO_ENABLED': '0', 'GOOS': 'linux', 'GOARCH': 'amd64'}
    capture = args.ha_restore == 'directory' and os.getenv('SRV_HA_LIVE_POLICY') == '1'
    if capture or args.snapshot_load == 'delta':
        copy(REPO / 'test/qemu/ha-reserve.sh', root / 'ha-reserve.sh')
    capture_tags = ['-tags', 'srv_qemu_ha_capture'] if capture else []
    if args.mode == 'drbd':
        command('go', 'build', '-tags', 'srv_qemu_ha', '-o', root / 'ha-inventory', './test/qemu', cwd=REPO, env=env)
    if ha_runner:
        command('go', 'build', '-tags', 'srv_qemu_ha_runner', '-o', root / 'ha-runner', './test/qemu', cwd=REPO, env=env)
    if args.snapshot_load == 'delta' or mode == 'capacity':
        test_tags = ['-tags', 'srv_qemu_ha_capture'] if args.snapshot_load == 'delta' else []
        command('go', 'test', *test_tags, '-c', '-o', root / 'vmrunner.test', './internal/vmrunner', cwd=REPO, env=env)
        libraries(root / 'vmrunner.test', root)
    if mode_btrfs or args.mode in ('orb-cold', 'cluster', 'backup'):
        command('go', 'build', '-o', root / 'cold-store', './cmd/srv-cold-store', cwd=REPO, env=env)
    if mode in ('backup', 'lifecycle'):
        if args.mode == 'cluster':
            packages = ['./cmd/srv-net-helper']
            if args.ha_cluster:
                packages.append('./cmd/srv-fence')
            else:
                packages.append('./cmd/srv-front')
            command('go', 'build', '-o', str(root) + '/', *packages, cwd=REPO, env=env)
        tags = ['-tags', 'srv_qemu_lifecycle'] if args.mode == 'lifecycle' else capture_tags
        command('go', 'build', *tags, '-o', root / 'runner', './cmd/srv-vm-runner', cwd=REPO, env=env)
    if mode == 'lifecycle' and args.mode != 'cluster':
        if args.mode == 'lifecycle':
            command('go', 'test', '-c', '-o', root / 'vmrunner.test', './internal/vmrunner', cwd=REPO, env=env)
        command('go', 'test', '-c', '-tags', 'srv_qemu_lifecycle', '-o', root / 'life.test', './internal/provision', cwd=REPO, env=env)
        if args.mode == 'orb-cold':
            command('go', 'test', '-c', '-tags', 'srv_qemu_lifecycle', '-o', root / 'service.test', './internal/service', cwd=REPO, env=env)
        libraries(root / 'life.test', root)
    if mode in ('net', 'durability', 'all'):
        command('go', 'build', '-tags', 'srv_qemu_guest', '-o', root / 'guest', './test/qemu', cwd=REPO, env=env)
    if mode_front:
        command('go', 'build', '-o', str(root) + '/', './cmd/srv', './cmd/srv-front', cwd=REPO, env=env)
    if mode in ('backup', 'lifecycle'):
        command('go', 'build', *capture_tags, '-o', root / 'srv', './cmd/srv', cwd=REPO, env=env)
    if mode == 'backup':
        command('go', 'build', '-o', root / 'srv-store', './cmd/srv-store', cwd=REPO, env=env)
    if mode_front or mode in ('backup', 'lifecycle'):
        command('go', 'test', '-c', '-tags', 'srv_qemu_front', '-o', root / 'front.test', './test/qemu', cwd=REPO, env=env)
    if mode_btrfs:
        command('go', 'build', '-tags', 'srv_qemu_offsite', '-o', root / 'offsite', './test/qemu', cwd=REPO, env=env)
        command('go', 'test', '-c', '-tags', 'srv_qemu_btrfs', '-o', root / 'store.test', './internal/store', cwd=REPO, env=env)
        libraries(root / 'store.test', root)
        for pkg in ('provision', 'service', 'storage', 'coldstore', 'vmrunner', 'offsite'):
            command('go', 'test', '-c', '-o', root / f'{pkg}.test', f'./internal/{pkg}', cwd=REPO, env=env)
    archive = base / 'initramfs.gz'
    with gzip.open(archive, 'wb', compresslevel=3) as stream:
        for ino, path in enumerate(sorted(root.rglob('*')), 1):
            mode = path.lstat().st_mode
            data = (os.readlink(path).encode() if stat.S_ISLNK(mode) else
                    path.read_bytes() if stat.S_ISREG(mode) else b'')
            newc(stream, ino, path.relative_to(root).as_posix(), mode, data)
        newc(stream, 0, 'TRAILER!!!', 0, b'')
    return archive


def newc(stream, ino, name, mode, data):
    name = name.encode() + b'\0'
    fields = (ino, mode, 0, 0, 1, 0, len(data), 0, 0, 0, 0, len(name), 0)
    stream.write(b'070701' + ''.join(f'{field:08x}' for field in fields).encode())
    stream.write(name + bytes(-(110 + len(name)) % 4))
    stream.write(data + bytes(-len(data) % 4))


def cgroups():
    root = Path('/sys/fs/cgroup')
    for line in Path('/proc/self/cgroup').read_text().splitlines():
        if not line.startswith('0::'):
            continue
        group = root / os.path.normpath(line[3:]).lstrip('/')
        while group.is_relative_to(root):
            yield group
            group = group.parent


def cluster_slots():
    # Four 1536 MiB guests plus the build, page cache and host services.
    cpus = len(os.sched_getaffinity(0))
    memory = int(Path('/proc/meminfo').read_text().split()[1]) * 1024
    for group in cgroups():
        for name in ('cpu.max', 'memory.max'):
            try:
                fields = (group / name).read_text().split()
            except FileNotFoundError:
                continue
            if fields[0] == 'max':
                continue
            if name == 'cpu.max':
                cpus = min(cpus, int(fields[0]) // int(fields[1]))
            else:
                memory = min(memory, int(fields[0]))
    return max(1, min(cpus // 4, memory // (8 << 30)))


@contextmanager
def cluster_slot(mode):
    if mode not in ('capacity', 'drbd', 'drbd-runner', 'drbd-vm', 'cluster', 'ha-cluster', 'lifecycle', 'backup', 'orb-cold'):
        yield
        return
    # Linux abstract sockets vanish on process exit, even after SIGKILL.
    slots = cluster_slots()
    with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as lock:
        started = time.monotonic()
        print(f'{mode}: waiting for one of {slots} QEMU slots', flush=True)
        while time.monotonic() - started < SLOT_TIMEOUT:
            for i in range(slots):
                try:
                    lock.bind(SLOT_PREFIX + str(i))
                except OSError as exc:
                    if exc.errno != errno.EADDRINUSE:
                        raise
                    continue
                print(f'{mode}: slot {i} after {time.monotonic()-started:.2f}s', flush=True)
                yield
                return
            time.sleep(1)
        raise TimeoutError(f'{mode}: no free QEMU slot ({slots} total) after {SLOT_TIMEOUT}s')


def diagnose(base, guests):
    with (base / 'diagnostics.log').open('a') as out:
        print(time.ctime(), file=out)
        # Ask all nodes before waiting for any one of them. A stopped QEMU
        # must not delay the healthy peers' snapshots or multiply the budget.
        deadline = time.monotonic() + 4
        for proc, (name, channel) in guests.items():
            if proc.poll() is None:
                try:
                    channel.setblocking(False)
                    channel.sendall(b'status\n')
                except OSError as exc:
                    print(name, exc, file=out)

        def snapshot(directory, names):
            for name in names:
                try:
                    data = (directory / name).read_text()
                    print(directory / name, data.partition('\n')[0] if name == 'stat' else data, file=out)
                except OSError as exc:
                    print(exc, file=out)

        snapshot(Path('/proc'), ('loadavg', 'stat', 'meminfo', 'diskstats', 'pressure/cpu', 'pressure/memory', 'pressure/io'))
        for group in cgroups():
            snapshot(group, ('cpu.stat', 'memory.current', 'memory.events', 'io.stat'))
        for proc, (name, channel) in guests.items():
            print(name, proc.pid, file=out)
            if proc.poll() is not None:
                print('exited', proc.returncode, file=out)
            else:
                snapshot(Path(f'/proc/{proc.pid}'), ('schedstat', 'io', 'statm'))
            # QEMU may have exited after writing its last diagnostic bytes.
            data = bytearray()
            try:
                while b'SRV-DIAG-END' not in data and len(data) < 65536:
                    channel.settimeout(max(0, deadline - time.monotonic()))
                    chunk = channel.recv(4096)
                    if not chunk:
                        break
                    data.extend(chunk)
            except OSError as exc:
                print(exc, file=out)
            print(data.decode(errors='replace'), file=out)
            if b'SRV-DIAG-END' not in data:
                print('incomplete guest diagnostics', file=out)


class Console:
    def __init__(self, proc, log):
        self.proc = proc
        self.lines = queue.Queue()
        self.worker = threading.Thread(target=self.read, args=(log,), daemon=True)
        self.worker.start()

    def read(self, log):
        with log.open('wb') as f:
            for line in self.proc.stdout:
                f.write(line)
                f.flush()
                self.lines.put(line.decode(errors='replace').strip())
        self.lines.put(None)

    def until(self, marker, timeout=CONSOLE_TIMEOUT):
        deadline = time.monotonic() + timeout
        tail = []
        while time.monotonic() < deadline:
            try:
                line = self.lines.get(timeout=max(0, deadline - time.monotonic()))
            except queue.Empty:
                break
            if line is None:
                break
            tail = (tail + [line])[-20:]
            if line.startswith(marker):
                print(line, flush=True)
                return line
            if line.startswith('SRV-FAIL'):
                break
            if line.startswith(('net:', 'HA-TIME ', 'HA-OFFLINE ', 'HA-PILOT ', 'HA-PRECOPY ', 'HA-SOURCE COPY-')):
                print(line, flush=True)
        raise RuntimeError(f'guest did not reach {marker!r}:\n' + '\n'.join(tail))

    def advance(self, message='continue'):
        self.proc.stdin.write((message + '\n').encode())
        self.proc.stdin.flush()


@contextmanager
def guest(args, archive, log, mode, *, disk=None, remote=None, nbd=None, cut=None, boot=None, link=None,
          extra_disks=(), write_limits=None):
    cmdline = f'console=ttyS0 quiet panic=1 srv.mode={mode}'
    if cut:
        cmdline += f' srv.cut={cut} srv.boot={boot}'
    nested = mode.startswith(('backup-', 'life-', 'cluster-')) or args.mode == 'drbd-vm'
    init_test = mode == 'capacity' or cut == 'stress' or str(cut).startswith('pilot-')
    accel = ['-accel', 'kvm', '-cpu', 'host'] if nested or init_test else ['-accel', 'tcg']
    memory = '768M' if args.mode in ('btrfs', 'all') or init_test and mode != 'runner-witness' else '384M'
    cmd = ['qemu-system-x86_64', *accel, '-m', '1536M' if mode == 'front' or nested else memory, '-smp', '2',
           '-nic', 'none', '-nodefaults', '-display', 'none', '-monitor', 'none',
           '-serial', 'stdio', '-no-reboot', '-kernel', str(args.kernel),
           '-initrd', str(archive), '-append', cmdline]
    if cut == 'live' and mode == 'quorum-witness':
        cmd.remove('-no-reboot')  # Reboot the witness without removing the virtual switch.
    if disk or nbd:
        source = str(disk) if disk else f'nbd:unix:{nbd}'
        cmd += ['-drive', f'if=virtio,format=raw,cache=writeback,file={source}']
    if remote:
        cmd += ['-drive', f'if=virtio,format=raw,file={remote}']
    for path in extra_disks:
        sparse = ',discard=unmap,detect-zeroes=unmap' if mode == 'capacity' or args.migration_large == '102400' else ''
        if cut in ('live', 'live-return'):
            sparse = ',discard=unmap'
        if write_limits and path in write_limits:
            sparse += f',throttling.bps-write={write_limits[path]}'
        cmd += ['-drive', f'if=none,id={path.name},format=raw{sparse},file={path}',
                '-device', f'virtio-blk-pci,drive={path.name},serial=srv-test-{path.name}']
    if mode.startswith('cluster-'):
        from cluster import network
        ports = ('witness' if args.ha_cluster else 'front', 'a', 'b')
        if args.ha_restore:
            ports += ('restore',)
            if args.ha_restore == 'directory' and mode in ('cluster-a', 'cluster-b', 'cluster-restore'):
                cmd += ['-virtfs', f'local,path={link}/archive,mount_tag=archive,security_model=mapped-xattr']
        cmd += network(mode.removeprefix('cluster-'), link, ports=ports)
    elif mode.startswith(('quorum-', 'runner-')):
        from cluster import network
        cmd += network(mode.split('-', 1)[1], link, hub='witness', ports=('a', 'b'))
    elif link:
        server = mode in ('drbd-b', 'backup-b', 'life-b', 'life-vault')
        mac = '02:00:00:00:00:' + ('02' if server else '01')
        cmd += ['-netdev', f'stream,id=replica,server={"on" if server else "off"},addr.type=unix,addr.path={link}',
                '-device', f'virtio-net-pci,netdev=replica,mac={mac}']
    with ExitStack() as stack:
        fds = ()
        if args.ha_cluster or args.mode in ('drbd', 'drbd-runner', 'drbd-vm'):
            channel, port = socket.socketpair()
            stack.enter_context(channel)
            stack.enter_context(port)
            fds = (port.fileno(),)
            cmd += ['-chardev', f'socket,id=diag,fd={port.fileno()}', '-serial', 'chardev:diag']
            if args.live_snapshot:
                cmd += ['-serial', 'file:'+str(log.with_suffix('.acks.log'))]
        p = stack.enter_context(subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                                 stderr=subprocess.STDOUT, pass_fds=fds))
        if fds:
            port.close()
            args.guests[p] = (log.name, channel)
        console = None
        try:
            console = Console(p, log)
            yield console
            if mode == 'offsite' and cut != 'retry':
                p.kill()
                if p.wait() != -signal.SIGKILL:
                    raise RuntimeError('offsite guest exited before crash')
                return
            crash_target = 'quorum-a' if args.mode == 'drbd-vm' else 'quorum-b'
            if cut == 'live-owner' and boot == 1:
                crash_target = 'runner-a'
            if cut == 'live-return' or cut == 'live' or cut == 'pilot-mixed-dense-reboot':
                # The live matrix reaps either data host to simulate a power cut.
                if p.wait(timeout=15) not in (0, -signal.SIGKILL):
                    raise RuntimeError(f'live host exited with {p.returncode}')
            elif not mode.startswith('cluster-') and mode not in ('record', 'drbd-a', crash_target) and p.wait(timeout=15) != 0:
                raise RuntimeError(f'QEMU exited with {p.returncode}')
        except (Exception, SystemExit, KeyboardInterrupt):
            if args.guests and not args.diagnosed:
                args.diagnosed = True
                try:
                    diagnose(log.parent, args.guests)
                    if not args.logs:
                        print((log.parent / 'diagnostics.log').read_text(), file=sys.stderr)
                except OSError as exc:
                    print(f'QEMU diagnostics unavailable: {exc}', file=sys.stderr)
            raise
        finally:
            args.guests.pop(p, None)
            if p.poll() is None:
                p.kill()
            p.wait()
            if console is not None:
                console.worker.join()


def durability(args, archive, base):
    image = base / 'base.raw'
    with image.open('wb') as f:
        f.truncate(FS_SIZE)
    command('mke2fs', '-q', '-F', '-t', 'ext4', '-b', 4096,
            '-E', 'lazy_itable_init=0,lazy_journal_init=0,nodiscard', image)
    with image.open('r+b') as f:
        f.truncate(FS_SIZE + (1 << 20))
    nbd = base / 'nbd.sock'
    replay = BlockReplay(nbd, image.read_bytes())
    with replay, guest(args, archive, base / 'record.log', 'record', nbd=nbd) as console:
        marks = {}
        for cut in CUTS:
            line = console.until(f'SRV-CUT {cut} ')
            marks[cut] = len(replay.events)
            if cut != 'volatile':
                console.advance()
        boot = line.split()[2]

    # The recording VM never reboots and cannot flush on shutdown. Each new
    # boot sees an independent reconstructed image, not its predecessor's disk.
    recovered = base / 'recovered.raw'
    receipt_flush = 0
    for cut in CUTS:
        events = replay.events[:marks[cut]]
        last_flush = replay.materialize(recovered, events)
        print(f'{cut}: {sum(e is not None for e in events)} writes, '
              f'{events.count(None)} flushes, {len(events) - last_flush} discarded writes', flush=True)
        if cut != 'volatile':
            if last_flush <= receipt_flush:
                raise RuntimeError(f'no new block flush for {cut}')
            receipt_flush = last_flush
        else:
            if last_flush != receipt_flush:
                raise RuntimeError('the volatile-control write was unexpectedly flushed')
            with recovered.open('rb') as f:
                f.seek(FS_SIZE)
                if f.read(4096) != bytes(4096):
                    raise RuntimeError('volatile marker survived the crash replay')
            full = base / 'all-writes.raw'
            replay.materialize(full, events, flushed_only=False)
            with full.open('rb') as f:
                f.seek(FS_SIZE)
                if f.read(4096) != (b'srv-volatile-marker' * 256)[:4096]:
                    raise RuntimeError('negative control did not reach the virtual disk')
            print('volatile control: full replay contains marker; flush-only replay loses it', flush=True)
        want = 'receipt' if cut == 'volatile' else cut
        with guest(args, archive, base / f'recover-{cut}.log', 'recover', disk=recovered,
                   cut=want, boot=boot) as console:
            console.until(f'SRV-PASS recover {want} {boot}')


def btrfs(args, archive, base):
    source, remote = base / 'source.raw', base / 'remote.raw'
    for path in (source, remote):
        with path.open('xb') as f:
            # Volume creation and import both reserve a 1 GiB runtime floor.
            f.truncate(2 << 30)
        command('mkfs.btrfs', '-q', path)
    with guest(args, archive, base / 'btrfs.log', 'btrfs', disk=source, remote=remote) as console:
        # Go can report a parent PASS even if its subtests skipped.
        console.until('--- PASS: TestPayloadSerializationAndCancellation (')
        for case in ('missing', 'symlink', 'hardlink', 'fifo', 'directory', 'file-mode', 'file-owner',
                     'file-group', 'lock-directory-mode', 'data-directory-mode', 'data-directory-owner',
                     'lock-directory-symlink', 'ancestor-symlink'):
            console.until(f'--- PASS: TestPayloadRejectsUnsafeNamespace/{case} (')
        for name in ('TestNativeMigrationSnapshotAndIncarnation', 'TestSQLiteFullBtrfs',
                     'TestVolumeBtrfsIntegration', 'TestBackupIndexSparseReadback', 'TestMetricsBtrfsIntegration',
                     'TestSubvolumeUnprivilegedIntegration',
                     'TestJailMountLifecycle', 'TestDrainFromSeparateMountNamespace',
                     'TestBtrfsTwoFilesystems/compression=', 'TestBtrfsTwoFilesystems/compression=zstd',
                     *(f'indexed generation {n}:' for n in range(20, 101, 20)),
                     'TestBtrfsIndexedMigration',
                     'TestNativeMigrationFilesystemIntegration', 'TestNativeMigrationFilesystemIntegration/pre-copy',
                     'TestPayloadBtrfsRunnerIntegration', 'TestCancelDumpProcessGroup', 'TestCancelRestoreReadback'):
            console.until(name if name.startswith('indexed generation ') else f'--- PASS: {name} (')
        console.until('SRV-PASS btrfs')

    # Carry the acknowledged ID over serial, never by writing the guest disk.
    with guest(args, archive, base / 'offsite-create.log', 'offsite', disk=source, cut='create') as console:
        original = console.until('SRV-CUT created ').split()[-1]
    with guest(args, archive, base / 'offsite-upload.log', 'offsite', disk=source, cut='upload', boot=original) as console:
        console.until('SRV-CUT upload ')
    with guest(args, archive, base / 'offsite-retry.log', 'offsite', disk=source, cut='retry', boot=original) as console:
        console.until('SRV-PASS offsite')


def drbd_runner(args, archive, base):
    if args.init_pilot is not None:
        for scenario in ('buffered', 'missingA', 'missingB', 'clean'):
            drbd_runner_case(args, archive, base, 'pilot-thin-dense-' + scenario)
        for fault in ('dirty', 'lost', 'reboot', 'peer', 'witness', 'reconnect', 'last', 'partial', 'corrupt'):
            drbd_runner_case(args, archive, base, 'pilot-mixed-dense-' + fault)
        for i in range(args.init_pilot):
            for pool in ('thin', 'thick', 'mixed'):
                for source in ('dense', 'sparse'):
                    for method in ('regular', 'skip')[::1 if i % 2 == 0 else -1]:
                        drbd_runner_case(args, archive, base, f'pilot-{pool}-{source}-{i}-{method}')
        return
    if args.init_stress:
        drbd_runner_case(args, archive, base, 'stress')
        return
    for case in ('roundtrip', 'partial', 'switch'):
        drbd_runner_case(args, archive, base, case)
    if args.mode == 'drbd-runner':
        drbd_runner_case(args, archive, base, 'witness-loss')
    if args.mode == 'drbd-vm':
        drbd_runner_case(args, archive, base, 'live-owner')


@contextmanager
def timed_action(base, case, node, action):
    started = time.monotonic()
    result = 'failed'
    try:
        yield
        result = 'ok'
    finally:
        try:
            with (base / 'timings.log').open('a') as log:
                print(case, node, action, f'{time.monotonic()-started:.3f}s', result, file=log)
        except OSError as exc:
            if result == 'ok':
                raise
            print(f'QEMU timing unavailable: {exc}', file=sys.stderr)


def drbd_runner_case(args, archive, base, case):
    # A partial restore deliberately leaves a fenced set. Never reuse its disks.
    work = base / case
    work.mkdir()
    nodes = ('a', 'b', 'witness')
    hosts = {}

    def start(boot):
        link = work / str(boot)
        link.mkdir()
        for node in reversed(nodes):  # The witness owns the private Ethernet hub.
            disks = []
            for kind in (('log',) if node == 'witness' else ('pv', 'images')):
                path = work / f'{node}-{kind}'
                if boot == 1:
                    with path.open('xb') as f:
                        # Restore admission keeps 1 GiB free on the image filesystem.
                        f.truncate((2048 if kind == 'images' else 512) << 20)
                disks.append(path)
            mode = 'runner-' + node
            suffix = '' if case == 'roundtrip' else '-' + case
            log = f'{mode}{suffix}.log' if boot == 1 else f'{mode}-recover.log'
            hosts[node] = stack.enter_context(guest(args, archive, base / log, mode,
                                                    extra_disks=disks, link=link, cut=case, boot=boot))
            hosts[node].until('SRV-LINK ' + node)

    with ExitStack() as stack:
        start(1)

        def apply(action, targets=nodes, payload=''):
            results = []
            for node in targets:
                marker = f'SRV-HA {node} {action} '
                with timed_action(base, case, node, action):
                    hosts[node].advance(action + payload)
                    results.append(hosts[node].until(marker).removeprefix(marker))
            return results

        def switch(owner, target):
            op = ' ' + str(uuid.uuid4())
            apply('switch-check', (target, 'witness'), op)
            apply('release', (owner,), op)
            apply('switch-standby', (owner, 'witness'), op)
            apply('acquire', (target,), op)

        def allocate(payload=''):
            placements = apply('reserve', payload=payload)
            apply('allocate', payload=' [' + ','.join(placements) + ']')

        def configure(payload=''):
            allocate(payload)
            apply('configure', ('witness', 'a', 'b'))

        def enable(payload=''):
            configure(payload)
            apply('link', ('a', 'b'))
            apply('ready')
            apply('bootstrap', ('a',))
            apply('synced')
            apply('copy', ('a',))
            apply('standby', ('b', 'witness'))
            apply('owned', ('a',))

        def disable():
            for action in ('restore', 'demote'):
                apply(action, ('a',))
            apply('down')
            for action in ('retire', 'purge'):
                apply(action, ('witness', 'b', 'a'))

        if case.startswith('pilot-'):
            from cluster import require
            print(case, flush=True)
            data = ('a', 'b')
            scenario = case.split('-')[-1]
            if args.precopy:
                apply('pilot-writer', ('a',))
            allocate()
            if scenario == 'dirty':
                apply('pilot-dirty', ('b',))
            method = 'regular'
            if scenario != 'regular':
                faults = {'missingA': ('missing', ''), 'missingB': ('', 'missing'), 'buffered': ('', 'buffered')}
                proofs = [apply('pilot-proof', (node,), ' ' + fault)[0]
                          for node, fault in zip(data, faults.get(scenario, ('', '')))]
                if all(result in ('zero', 'thin-empty') for result in proofs):
                    method = 'skip'
                expected = ['thin-empty' if case.startswith('pilot-thin-') else 'zero',
                            'zero' if case.startswith('pilot-thick-') else 'thin-empty']
                if scenario in faults or scenario == 'dirty':
                    expected[0 if scenario == 'missingA' else 1] = 'unproven'
                if method == 'skip':
                    require(proofs == expected, proofs)
            apply('configure', ('witness', 'a', 'b'))
            apply('link', data)
            apply('ready')
            apply('save')
            apply('pilot-arm', data, ' ' + method)
            generations = None
            count = ' 4' if scenario == 'last' else ' 1'
            if scenario in ('lost', 'reboot'):
                # The harness observes the cut, but receives no bootstrap reply.
                hosts['a'].advance('pilot-init ' + scenario)
                cut = hosts['a'].until('SRV-CUT ').removeprefix('SRV-CUT ')
                if scenario == 'lost':
                    hosts['a'].until('SRV-LINK a')
                    generations = [cut]
                else:
                    for host in hosts.values():
                        host.proc.kill()
                        require(host.proc.wait(timeout=10) == -signal.SIGKILL, 'expected power cut')
                    stack.close()
                    start(2)
            elif scenario in ('peer', 'witness', 'reconnect', 'last'):
                outcome, = apply('pilot-init', ('a',), ' ' + scenario)
                require(outcome == 'pilot connection lost', outcome)
                generations = apply('pilot-gi', ('a',), count)
            else:
                apply('pilot-begin', ('b',))
                outcome, = apply('pilot-init', ('a',), ' ' + method)
                require(outcome == 'ok', outcome)
                apply('pilot-peer-init', ('b',))
                apply('pilot-sync', ('b',))
                if args.precopy:
                    require(method == 'skip' and proofs == ['thin-empty', 'thin-empty'], proofs)
                    apply('pilot-blocked', data)
                    for phase in ('first', 'later', 'final'):
                        abort = scenario == 'precopy' + phase
                        result, = apply('pilot-precopy', ('a',), ' ' + ('kill' if abort else phase))
                        apply('pilot-sync', data)
                        if abort:
                            require(result == 'killed', result)
                            break
                        if phase == 'final':
                            apply('pilot-down', data)
                            copies = apply('pilot-verify', data)
                            require(re.fullmatch('[a-f0-9]{64}', result) and copies == [result, result], copies)
                        else:
                            require(result == 'verified', result)
                    apply('pilot-reopen', data)
                elif scenario != 'regular' and method == 'regular':
                    # No guest copy can mask the deliberately dirty sector.
                    apply('pilot-down', data)
                    require(apply('pilot-read-zero', data) == ['zero', 'zero'], 'initial sync failed')
                    # Never count an unexpected fallback as a skip benchmark.
                    require(proofs == expected, proofs)
                elif scenario == 'partial':
                    apply('pilot-partial', ('a',))
                else:
                    apply('pilot-begin', ('b',))
                    digest, = apply('pilot-copy', ('a',))
                    apply('pilot-peer-copy', ('b',))
                    apply('pilot-sync', data)
                    apply('pilot-peer-total', ('b',))
                    apply('pilot-down', data)
                    copies = apply('pilot-verify', data)
                    require(re.fullmatch('[a-f0-9]{64}', digest) and copies == [digest, digest], (digest, copies))
                    if scenario == 'corrupt':
                        apply('pilot-dirty', ('b',))
                        damaged, = apply('pilot-verify', ('b',))
                        require(re.fullmatch('[a-f0-9]{64}', damaged) and damaged != digest, damaged)
            apply('pilot-blocked', data)
            if generations:
                require(apply('pilot-gi', ('a',), count) == generations, 'generation changed during replay')
            apply('pilot-end', data)
            apply('checkpoint', ('witness',))
            for node in nodes:
                hosts[node].until('SRV-PASS runner ' + node)
            # Retain serial logs, not a trio of disks per benchmark sample.
            stack.close()
            shutil.rmtree(work)
            return
        if case == 'witness-loss':
            configure()
            apply('witness-loss')
        elif case == 'stress':
            for i in range(1, args.init_stress + 1):
                resource = uuid.uuid4()
                print(f'DRBD init {i}/{args.init_stress}: {resource}', flush=True)
                enable(f' {resource} {uuid.uuid4()}')
                disable()
            apply('done')
        else:
            enable()
        if case == 'live-owner':
            apply('save', ('a',))
            hosts['a'].proc.kill()
            if hosts['a'].proc.wait(timeout=10) != -signal.SIGKILL:
                raise RuntimeError('former owner did not crash')
            apply('takeover', ('b',), ' ' + str(uuid.uuid4()))
            with timed_action(base, case, 'b', 'boot-attempt'):
                hosts['b'].advance('boot')
                attempt = hosts['b'].until('SRV-ATTEMPT ').removeprefix('SRV-ATTEMPT ')
            hosts['a'] = stack.enter_context(guest(args, archive, base / 'runner-a-return.log',
                'runner-a', extra_disks=[work / 'a-pv', work / 'a-images'], link=work / '1', cut=case, boot=2))
            hosts['a'].until('SRV-LINK a')
            hosts['witness'].advance('live-witness')
            for node in ('a', 'witness'):
                hosts[node].advance(attempt)

            def step(node, action, expected, proof=''):
                with timed_action(base, case, node, action):
                    hosts[node].advance(action + (' ' + proof if proof else ''))
                    marker = f'SRV-STEP {node} {expected} '
                    return hosts[node].until(marker).removeprefix(marker)

            for node in ('a', 'witness'):
                step(node, 'preflight', 'eligible')
            returning = step('a', 'isolate', 'isolated')
            sample = step('b', 'preflight', 'eligible', returning)
            step('a', 'sample', 'rejected', sample)
            step('witness', 'isolate', 'isolated')
            grant = step('b', 'isolate', 'isolated', returning)
            step('b', 'resume', 'isolated')
            step('a', 'connect', 'connecting', grant)
            ack = step('b', 'sync', 'isolated')
            step('a', 'finish', 'standby')
            step('witness', 'finish', 'standby')
            step('b', 'finish', 'owned')
            with timed_action(base, case, 'b', 'boot-confirm'):
                hosts['b'].until('SRV-HA b boot ')
            hosts['a'].advance(ack)
            hosts['a'].until('SRV-VERIFIED ' + ack)
            hosts['witness'].advance('done')
            apply('checkpoint', ('b',))
        elif case == 'partial':
            apply('partial')
        elif case not in ('stress', 'witness-loss'):
            if case == 'switch':
                # Carry the last acknowledged write outside the cluster, including
                # across a cold boot of all three kernels with B still the owner.
                write = 'boot' if args.mode == 'drbd-vm' else 'write'
                first, = apply(write, ('a',))
                switch('a', 'b')
                second, = apply(write, ('b',), ' ' + first)
                apply('checkpoint', ('b', 'a', 'witness'))
                for node in nodes:
                    hosts[node].until('SRV-REBOOT ' + node)
                stack.close()
                start(2)
                op = ' ' + str(uuid.uuid4())
                apply('recover-up', payload=op)
                apply('recover-check', payload=op)
                apply('recover-owner', ('b',), op)
                apply('recover-standby', ('a', 'witness'), op)
                third, = apply(write, ('b',), ' ' + second)
                switch('b', 'a')
                apply(write, ('a',), ' ' + third)
            elif args.mode == 'drbd-vm':
                apply('boot', ('a',))
            disable()
        for node in nodes:
            hosts[node].until('SRV-PASS runner ' + node)


def drbd_quorum(args, archive, base, case=None):
    prefix = f'history-{case}-' if case else ''
    with ExitStack() as stack:
        hosts = {}
        for node in ('witness', 'b', 'a'):
            disks = []
            if node != 'witness':
                for volume in ('root', 'data'):
                    path = base / f'{prefix}{node}-{volume}'
                    with path.open('xb') as f:
                        f.truncate(96 << 20)
                    disks.append(path)
            mode = 'quorum-' + node
            hosts[node] = stack.enter_context(guest(args, archive, base / f'{prefix}{mode}.log', mode,
                                                    extra_disks=disks, link=base))
            hosts[node].until('SRV-LINK ' + node)
        a, b, witness = hosts['a'], hosts['b'], hosts['witness']
        a.until('SRV-SYNCED both volumes')
        witness.until('SRV-MESH witness')
        if case:
            from drbd_vm import history
            return history(base, a, b, witness, case)
        if args.mode == 'drbd-vm':
            from drbd_vm import takeover
            takeover(a, b, base / 'quorum-a.log', multi=True)
            witness.advance('finish')
            witness.until('SRV-PASS witness')
            return
        a.until('SRV-READY a')
        b.until('SRV-READY b')
        a.advance('split')
        b.advance('split')
        a.until('SRV-SPLIT a')
        b.until('SRV-SPLIT b')
        witness.advance('check-mesh')
        witness.until('SRV-SPLIT witness')
        a.advance('heal')
        b.advance('heal')
        a.until('SRV-HEALED a')
        b.until('SRV-HEALED b')
        witness.advance('check-healed')
        witness.until('SRV-HEALED witness')
        witness.advance('isolate')
        a.until('SRV-PAIR both volumes')
        a.until('SRV-BLOCKED both volumes')
        a.advance('reconnect')
        a.until('SRV-RESUMED both volumes')
        witness.advance('reconnect')
        a.until('SRV-SYNCED both volumes')
        witness.until('SRV-MESH witness')
        b.proc.kill()
        if b.proc.wait(timeout=10) != -signal.SIGKILL:
            raise RuntimeError('secondary did not crash')
        a.until('SRV-DEGRADED both volumes')
        a.until('SRV-ALONE both volumes')
        a.until('SRV-PASS quorum')
        witness.advance('finish')
        witness.until('SRV-PASS witness')


def drbd(args, archive, base, case):
    # The host records only replies received after COMMIT, outside either disk.
    def send(console, value):
        console.proc.stdin.write((value + '\n').encode())
        console.proc.stdin.flush()

    disks = [base / f'{case}-{node}.raw' for node in 'ab']
    for disk in disks:
        with disk.open('xb') as f:
            f.truncate(192 << 20)
    journal = []
    def commit(console):
        token = os.urandom(12).hex()
        send(console, token)
        console.until(f'SRV-ACK {token}')
        journal.append(token)

    def check(console, expected):
        if console.until('SRV-ROWS ') != 'SRV-ROWS ' + ','.join(expected):
            raise RuntimeError(f'{case}: replica differs from expected commits {expected}')

    link = base / f'{case}.sock'
    with ExitStack() as stack:
        b = stack.enter_context(guest(args, archive, base / f'{case}-b.log', 'drbd-b', disk=disks[1], link=link))
        b.until('SRV-LINK b')
        a = stack.enter_context(guest(args, archive, base / f'{case}-a.log', 'drbd-a', disk=disks[0], link=link))
        a.until('SRV-READY a')
        b.until('SRV-READY b')
        commit(a)
        commit(a)
        if case in ('disconnected', 'reconnect'):
            send(b, 'observe')
            b.until('SRV-ARMED b')
            send(a, 'partition')
            a.until('SRV-DISCONNECTED')
            b.until('SRV-ALARM replication lost, standby passive')
            commit(a)
        else:
            send(a, 'verify-sync')
            a.until('SRV-SYNCHRONIZED')
        if case == 'gap':
            send(b, 'lose-monitor')
            b.until('SRV-GAP observer ended after synchronized snapshot')
        if case != 'reconnect':
            a.proc.kill()
            if a.proc.wait(timeout=10) != -signal.SIGKILL:
                raise RuntimeError('primary did not die by SIGKILL')

        if case == 'reconnect':
            send(b, 'heal')
            send(a, 'reconnect')
            check(a, journal)
            a.until('SRV-REJOINED')
            b.until('SRV-RESYNC b secondary and synchronized')
            send(a, 'demote')
            a.until('SRV-DEMOTED a')
            send(b, 'planned')
            check(b, journal)
            commit(b)
            check(b, journal)
            b.until('SRV-PASS takeover')
            send(a, 'finish')
            if a.proc.wait(timeout=15) != 0:
                raise RuntimeError('planned shutdown of A failed')
        elif case in ('connected', 'replacement'):
            send(b, 'promote')
            check(b, journal)
            commit(b)
            check(b, journal)
            b.until('SRV-PASS takeover')
            node = 'return-a'
            boot_log = 'return-a.log'
            if case == 'replacement':
                node = 'replacement-a'
                boot_log = 'replacement-new-a.log'
                size = disks[0].stat().st_size
                disks[0].unlink()  # The lost primary cannot supply any data.
                disks[0] = base / 'replacement-new.raw'
                with disks[0].open('xb') as f:
                    f.truncate(size)
                token = os.urandom(12).hex()
                send(b, 'rebuild')
                send(b, token)
                b.until('SRV-ARMED replacement write')
            with guest(args, archive, base / boot_log, f'drbd-{node}', disk=disks[0], link=link) as returning:
                if case == 'replacement':
                    returning.until('SRV-REBUILD a SyncTarget')
                    b.until(f'SRV-ACK {token}')
                    journal.append(token)
                returning.until('SRV-READY synchronized standby a')
                send(b, 'demote')
                if case == 'replacement':
                    b.until('SRV-REBUILD uninterrupted through ACK')
                b.until('SRV-DEMOTED b')
                send(returning, 'promote')
                check(returning, journal)
                commit(returning)
                check(returning, journal)
                returning.until('SRV-PASS failback')
            send(b, 'finish')
        elif case == 'disconnected':
            # Block replication outside A before it boots from its divergent disk.
            with guest(args, archive, base / 'isolated-a.log', 'drbd-isolated-a', disk=disks[0]) as isolated:
                isolated.until('SRV-ISOLATED a secondary and unmounted')
                send(b, 'hold')
                b.until('SRV-PASS standby stayed secondary and unmounted')
                send(isolated, 'finish')
        else:  # Monitoring stopped before the crash. No evidence to authorize takeover.
            send(b, 'hold')
            b.until('SRV-PASS standby stayed secondary and unmounted')

    # No peer can supply reads to this disposable copy of the original disk.
    image = base / 'forensic.raw'
    if case == 'disconnected':
        copy(disks[0], image)
        with guest(args, archive, base / 'disconnected-forensic-a.log', 'drbd-inspect', disk=image) as console:
            check(console, journal)
    copy(disks[0] if case in ('connected', 'replacement') else disks[1], image)
    with guest(args, archive, base / f'{case}-forensic.log', 'drbd-inspect', disk=image) as console:
        check(console, journal[:-1] if case == 'disconnected' else journal)
    print(f'SRV-PASS {case}: isolated disk matches external journal expectation', flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('mode', choices=('net', 'durability', 'btrfs', 'front', 'capacity', 'drbd', 'drbd-runner', 'drbd-vm', 'backup', 'lifecycle', 'orb-cold', 'cluster', 'ha-cluster', 'all'))
    parser.add_argument('--upgrade-kernel', type=Path, help='lifecycle: second PCI-capable Firecracker vmlinux')
    parser.add_argument('--firecracker', type=Path, help='patched Firecracker binary (lifecycle and backup need a matching jailer alongside it)')
    parser.add_argument('--guest-kernel', type=Path, help='Firecracker vmlinux with ext4 and virtio-mmio (backup) or virtio-pci (lifecycle)')
    parser.add_argument('--kernel', required=True, type=Path)
    parser.add_argument('--modules', required=True, type=Path, help='matching /lib/modules/<release> directory')
    parser.add_argument('--busybox', required=True, type=Path, help='static x86-64 BusyBox')
    parser.add_argument('--nft', type=Path, help='use this nft binary instead of PATH lookup')
    parser.add_argument('--logs', type=Path, help='copy serial logs, HA timings and failure diagnostics here')
    parser.add_argument('--ha-bench', choices=('smoke', 'small', '8192', 'quick', 'all', 'latency'),
                        help='ha-cluster: paired handoffs or one pre-copy enable latency trace; requires --logs')
    parser.add_argument('--init-stress', type=int, nargs='?', const=100, metavar='REPEATS',
                        help='drbd-runner: run only repeated fresh HA initializations in one guest trio (default 100)')
    parser.add_argument('--init-pilot', type=int, metavar='REPEATS', help='drbd-runner: blank replica faults and paired benchmarks (0 for faults only)')
    parser.add_argument('--precopy', action='store_true', help='drbd-vm: local Firecracker to fenced DRBD pilot')
    parser.add_argument('--live-rejoin', type=int, metavar='REPEATS', help='drbd-vm: live fault matrix plus N benchmark rounds (0 for faults only)')
    parser.add_argument('--live-snapshot', type=int, metavar='CYCLES', help='drbd-vm: native LVM snapshot pilot per host and backend')
    parser.add_argument('--snapshot-large', action='store_true', help='use fresh sparse 100 GiB volumes for the snapshot pilot')
    parser.add_argument('--snapshot-load', choices=('smoke', 'delta', '5', '80'),
                        help='Primary offsite benchmark: small CI case or GiB written on 100 GiB disks')
    parser.add_argument('--delta-gib', type=int, choices=(8, 100, 1024),
                        help='with --snapshot-load delta: compare Thin and Thick on a detached archive')
    parser.add_argument('--snapshot-endurance', action='store_true',
                        help='with --snapshot-load 5 or 80: five live restores and a stopped control per case')
    parser.add_argument('--snapshot-faults', choices=('primary', 'secondary'), help='instead of timing, interrupt snapshots on this replica')
    parser.add_argument('--series-root', choices=('btrfs', 'thin'),
                        help='cluster: root storage for the offsite migration and recovery series (default btrfs)')
    parser.add_argument('--migration-bench', type=int, nargs=2, metavar=('REPEATS', 'WRITE_MS'),
                        help='cluster: compare storage backends only, with this guest write interval')
    parser.add_argument('--migration-large', nargs='?', const='all', choices=('all', '8192', '102400'),
                        help='migration benchmark: large volumes through 8192 MiB, 8192 only, or opt-in 102400 MiB sparse Thin')
    parser.add_argument('--block-verify', choices=('full', 'shadow', 'incremental', 'alternate'),
                        help='migration benchmark: verification mode (default full); alternate runs full then incremental per case and repeat')
    args = parser.parse_args()
    if args.delta_gib and args.snapshot_load != 'delta':
        parser.error('--delta-gib requires --snapshot-load delta')
    if args.snapshot_endurance and args.snapshot_load not in ('5', '80'):
        parser.error('--snapshot-endurance requires --snapshot-load 5 or 80')
    if args.snapshot_load:
        if args.snapshot_large or args.snapshot_faults or args.live_snapshot is not None:
            parser.error('--snapshot-load runs separately from the snapshot pilot')
        args.snapshot_large = args.snapshot_load in ('5', '80')
        args.live_snapshot = 100 if args.snapshot_large else 2
        if args.snapshot_load == 'delta':
            args.live_snapshot = 7 if args.delta_gib else 5
    if args.snapshot_faults:
        if args.snapshot_large or args.live_snapshot is not None:
            parser.error('--snapshot-faults runs separately from the timing matrix')
        args.live_snapshot = 1
    if args.live_snapshot is not None and (args.mode != 'drbd-vm' or args.live_snapshot < 1 or args.live_rejoin is not None):
        parser.error('--live-snapshot requires drbd-vm, positive cycles and no --live-rejoin')
    if args.snapshot_large and not args.live_snapshot:
        parser.error('--snapshot-large requires --live-snapshot')
    if args.init_stress is not None and (args.mode != 'drbd-runner' or args.init_stress < 1):
        parser.error('--init-stress requires drbd-runner and positive repeats')
    if args.init_pilot is not None and (args.mode != 'drbd-runner' or args.init_stress or args.init_pilot < 0):
        parser.error('--init-pilot requires drbd-runner, nonnegative repeats and no --init-stress')
    if args.live_rejoin is not None and (args.mode != 'drbd-vm' or args.live_rejoin < 0):
        parser.error('--live-rejoin requires drbd-vm and nonnegative repeats')
    if args.precopy and (args.mode != 'drbd-vm' or args.live_rejoin is not None or args.live_snapshot):
        parser.error('--precopy requires drbd-vm without snapshot or rejoin tests')
    if args.series_root and (args.mode != 'cluster' or args.migration_bench):
        parser.error('--series-root requires cluster without --migration-bench')
    if (args.migration_large or args.block_verify) and not args.migration_bench:
        parser.error('--migration-large and --block-verify require --migration-bench')
    if args.migration_bench and (args.mode != 'cluster' or args.migration_bench[0] < 1 or not 1 <= args.migration_bench[1] <= 1000):
        parser.error('--migration-bench requires cluster, positive repeats and a write interval of 1..1000 ms')
    for flag, path in (('--kernel', args.kernel), ('--busybox', args.busybox), ('--nft', args.nft)):
        if path is not None and not (path.is_file() and os.access(path, os.R_OK)):
            parser.error(f'{flag} is not a readable file: {path}')
    if not args.modules.is_dir():
        parser.error(f'--modules is not a directory: {args.modules}')
    tool('qemu-system-x86_64')
    if args.mode in ('durability', 'all'):
        tool('mke2fs')
    if args.mode in ('btrfs', 'front', 'all'):
        tool('mkfs.btrfs')

    # Keep sparse raw images off the orb's small /tmp tmpfs. Keep paths short
    # for the cluster's Unix network sockets and clean up on exit as usual.
    scratch = '/var/tmp' if args.mode in ('capacity', 'cluster', 'drbd', 'drbd-runner', 'drbd-vm', 'ha-cluster', 'lifecycle') else '/tmp'
    # Share cluster's host image, nested guest and private network setup.
    args.ha_cluster = args.mode == 'ha-cluster'
    if args.ha_bench:
        if not args.ha_cluster or not args.logs or any(os.getenv('SRV_HA_' + key) for key in
                ('TAKEOVER', 'FAULT', 'LIVE', 'RESTORE', 'LIVE_POLICY', 'LIVE_EXIT')):
            parser.error('--ha-bench requires isolated ha-cluster and --logs')
        os.environ['SRV_HA_PRECOPY'] = '1'  # Thin topology on both data hosts
    args.ha_restore = os.environ.get('SRV_HA_RESTORE', '') if args.ha_cluster else ''
    if args.ha_restore not in ('', 'ssh', 'directory', 's3'):
        parser.error('SRV_HA_RESTORE must be ssh, directory or s3')
    args.guests = {}
    args.diagnosed = False
    with cluster_slot(args.mode), tempfile.TemporaryDirectory(prefix='srv-qemu-', dir=scratch) as tmp:
        base = Path(tmp)
        if args.snapshot_load:
            # Two 112 GiB PVs, 208 GiB for store and restore, 16 GiB headroom.
            required = 448 if args.snapshot_large else 5
            if args.delta_gib:
                required = 8 * args.delta_gib + 16
            fs = os.statvfs(base)
            free = fs.f_bavail * fs.f_frsize >> 30
            if free < required:
                parser.error(f'--snapshot-load needs {required} GiB free in {scratch}, found {free} GiB')
        try:
            if args.mode in ('orb-cold', 'cluster', 'ha-cluster', 'lifecycle', 'backup', 'drbd-vm'):
                if not args.firecracker or not args.guest_kernel:
                    parser.error(f'{args.mode} needs --firecracker and --guest-kernel')
                mode = 'lifecycle'
                if args.ha_cluster:
                    from ha_cluster import run
                    args.mode = 'cluster'
                elif args.mode == 'cluster':
                    from cluster import run
                elif args.mode == 'orb-cold':
                    from orb_cold import run
                elif args.mode == 'backup':
                    from backup import run
                    mode = 'backup'
                elif args.mode == 'drbd-vm':
                    from drbd_vm import run
                    mode = 'drbd'
                else:
                    from lifecycle import run
                    if not args.upgrade_kernel:
                        parser.error('lifecycle needs --upgrade-kernel')
                archive = initramfs(args, base, mode)
                if args.ha_bench:
                    from ha_bench import matrix
                    matrix(base, guest, args, archive, run)
                    return
                if args.precopy:
                    for scenario in ('complete', 'first', 'later'):
                        drbd_runner_case(args, archive, base, 'pilot-thin-dense-precopy' + scenario)
                    return
                if args.live_snapshot:
                    from drbd_snapshot import run_snapshots
                    run_snapshots(base, guest, args, archive)
                    return
                if args.live_rejoin is not None:
                    from drbd_live import run_live
                    run_live(base, guest, args, archive)
                    return
                if args.mode == 'drbd-vm':
                    drbd_runner(args, archive, base)
                run(base, guest, args, archive)
                if args.mode == 'drbd-vm':
                    drbd_quorum(args, archive, base)
                    from drbd_vm import compare_history, reboot_history
                    for case in ('synced', 'split', 'idle', 'root', 'data', 'reverse', 'inflight',
                                 'swing', 'paused', 'owner-cut', 'witness-first',
                                 'preboot-synced', 'preboot-root'):
                        result = drbd_quorum(args, archive, base, case)
                        compare_history(base, case, *result)
                        if case.startswith('preboot-'):
                            reboot_history(base, guest, args, archive, case.removeprefix('preboot-'))
                        for disk in base.glob(f'history-{case}-[ab]-*'):
                            disk.unlink()
                return
            if args.mode == 'drbd-runner':
                drbd_runner(args, initramfs(args, base, 'drbd'), base)
                return
            if args.mode == 'drbd':
                archive = initramfs(args, base, 'drbd')
                drbd_quorum(args, archive, base)
                for case in ('replacement', 'connected', 'reconnect', 'disconnected', 'gap'):
                    drbd(args, archive, base, case)
                return
            if args.mode in ('front', 'all'):
                # Keep the daemons out of the smaller guests booted repeatedly by durability.
                archive = initramfs(args, base / 'front', 'front')
                disk = base / 'front.raw'
                with disk.open('xb') as f:
                    f.truncate(256 << 20)
                command('mkfs.btrfs', '-q', disk)
                with guest(args, archive, base / 'front.log', 'front', disk=disk) as console:
                    console.until('--- PASS: TestFrontBackends (')
                    console.until('SRV-PASS front')
            if args.mode != 'front':
                archive = initramfs(args, base, args.mode)
            if args.mode == 'capacity':
                disk = base / 'capacity-pv'
                log = base / 'capacity.log'
                with disk.open('xb') as f:
                    # Keep VG usage below 90% until the deliberate exhaustion.
                    f.truncate(1200 << 30)
                with guest(args, archive, log, 'capacity', extra_disks=(disk,)) as console:
                    for _ in range(6):
                        console.until('--- PASS: TestPoolCapacityLab (', timeout=900)
                    for _ in range(2):
                        console.until('--- PASS: TestPoolLoadLab (', timeout=300)
                    console.until('SRV-PASS pool-load', timeout=300)
                    for _ in range(3):
                        console.until('--- PASS: TestPoolPressureLab (', timeout=300)
                    console.until('SRV-PASS pool-extend', timeout=300)
                    console.until('SRV-PASS capacity')
                print(log.read_text(errors='replace'))
            if args.mode in ('net', 'all'):
                with guest(args, archive, base / 'net.log', 'net') as console:
                    console.until('SRV-PASS net')
            if args.mode in ('durability', 'all'):
                durability(args, archive, base)
            if args.mode in ('btrfs', 'all'):
                btrfs(args, archive, base)
        finally:
            if args.logs:
                failed = sys.exc_info()[0] is not None
                try:
                    args.logs.mkdir(parents=True, exist_ok=True)
                    for path in base.glob('*.log'):
                        copy(path, args.logs / path.name)
                except OSError as exc:
                    if not failed:
                        raise
                    print(f'Could not save QEMU logs: {exc}', file=sys.stderr)


if __name__ == '__main__':
    def terminate(signum, _frame):
        # Unwind context managers (QEMU, its NBD worker and temp files) before
        # returning the conventional shell status. Also preserve serial logs.
        signal.signal(signum, signal.SIG_IGN)
        raise SystemExit(128 + signum)

    signal.signal(signal.SIGTERM, terminate)
    main()
