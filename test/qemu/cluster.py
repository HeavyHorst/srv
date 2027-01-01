"""Four independent QEMU guests on a private Ethernet hub, driven over SSH."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import hashlib
from itertools import product
import json
import math
import os
from pathlib import Path
import re
import shutil
from statistics import median
import subprocess
import time


def common_data():
    return hashlib.shake_256(b'srv-cluster').digest(8 << 20)


def prepare_cluster(base, root, bench, large, *, ha=False):
    for host in ('a', 'b', 'witness') if ha else ('front', 'node-a', 'node-b'):
        subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', root / host], check=True)
    if ha:
        def node(name, ip, **options):
            return dict(name=name, node_id=f'ID_{name}', address=f'{name}.srv.test:22',
                        replication_ip=f'192.0.2.{ip}', host_key=(root / f'{name}.pub').read_text().strip(), **options)
        pool = 'thin' if os.environ.get('SRV_HA_FAULT') == 'device' or os.environ.get('SRV_HA_PRECOPY') == '1' else 'thick'
        pool_b = 'thin' if os.environ.get('SRV_HA_RESTORE') else pool
        topology = dict(data=[node('a', 4, pool=pool, asset='rack-a'), node('b', 5, pool=pool_b, asset='rack-b')],
                        management_node_id='ID_manager',
                        witness=node('witness', 3), port_min=7700, port_max=7710, minor_min=0, minor_max=15)
        (root / 'ha.template').write_text(json.dumps(topology))
    else:
        if not bench:
            # Static BusyBox builds do not always include the flock applet.
            from run import libraries, tool
            shutil.copy2(tool('flock'), root / 'sbin/flock')
            libraries(root / 'sbin/flock', root)
        hosts = [dict(name=h, address=f'node-{h}.srv.test:22', host_key=(root / f'node-{h}.pub').read_text())
                 for h in ('a', 'b')]
        (root / 'migration.json').write_text(json.dumps([hosts[1]]))
        (root / 'front.json').write_text(json.dumps(dict(hostname='front', data_dir='/disk', listen_addr=':22',
                                                        allowed_users=['LOGIN'], hosts=hosts)))
    shutil.copy2(Path(__file__).with_name('cluster.sh'), root / 'cluster.sh')
    shutil.copy2(Path(__file__).with_name('cluster-receive.sh'), root / 'receive')
    inner = base / 'inner'
    if bench:
        (root / 'benchmark').touch()
        if large:
            (root / 'benchmark-large').touch()
        if large == '102400':
            (root / 'benchmark-sparse').touch()
            (inner / 'benchmark-sparse').touch()
        (inner / 'writer-delay').write_text(f'{bench[1] / 1000:.3f}\n')
    else:
        subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', root / 'shared'], check=True)
        subprocess.run(['go', 'build', '-o', root / 'srv-store', './cmd/srv-store'], check=True,
                       cwd=Path(__file__).resolve().parents[2],
                       env={**os.environ, 'CGO_ENABLED': '0', 'GOOS': 'linux', 'GOARCH': 'amd64'})
    if ha:
        shutil.copy2(Path(__file__).with_name('ha-guest.sh'), inner / 'boot')
        shutil.copy2(Path(__file__).with_name('ha-disks.sh'), root / 'ha-disks.sh')
        shutil.copy2(Path(__file__).with_name('ha-exhaust.sh'), root / 'ha-exhaust.sh')
        if os.environ.get('SRV_HA_RESTORE') in ('ssh', 'directory', 's3'):
            from run import libraries, tool
            # Keep the restore guest login-free. Only the outer hosts get
            # SSH keys and store credentials; none belong in the backup.
            require({p.relative_to(inner).as_posix() for p in inner.rglob('*') if not p.is_dir()} ==
                    {'bin/busybox', 'sbin/init', 'etc/inittab', 'boot'}, 'unexpected HA guest files')
            shutil.copy2(tool('sqlite3'), inner / 'sqlite3')
            libraries(inner / 'sqlite3', inner)
        for binary, source in [('srv-backup-freeze', './cmd/srv-backup-freeze'),
                               ('flush-error', './test/qemu/ha_flush_error.go')]:
            subprocess.run(['go', 'build', '-o', inner / binary, source],
                           cwd=Path(__file__).resolve().parents[2], check=True,
                           env={**os.environ, 'CGO_ENABLED': '0', 'GOOS': 'linux', 'GOARCH': 'amd64'})
        if os.environ.get('SRV_HA_LIVE') == '1':
            (inner / 'ha-live').touch()
        if os.environ.get('SRV_HA_FAULT') == 'partition':
            (inner / 'ha-partition').touch()
    else:
        shutil.copy2(Path(__file__).with_name('cluster-guest.sh'), inner / 'boot')
        # Incompressible shared extents make resending a base measurable on the wire.
        (inner / 'common').write_bytes(common_data())
    subprocess.run(['mkfs.ext4', '-q', '-F', '-d', inner, root / 'new.img', '64M'], check=True)


def network(host, base, hub='store', ports=('front', 'a', 'b')):
    args = []
    if host == hub:
        for peer in ports:
            args += ['-netdev', f'stream,id={peer},server=on,addr.type=unix,addr.path={base}/{peer}.sock',
                     '-netdev', f'hubport,id=hub-{peer},hubid=0,netdev={peer}']
        args += ['-netdev', 'hubport,id=lan,hubid=0']
    else:
        args += ['-netdev', f'stream,id=lan,server=off,addr.type=unix,addr.path={base}/{host}.sock']
    mac = (hub, *ports).index(host) + 2
    return args + ['-device', f'virtio-net-pci,netdev=lan,mac=02:00:00:00:00:0{mac}']


def require(condition, detail):
    if not condition:
        raise RuntimeError(detail)


def benchmark_matrix(large):
    if not large:
        for size in (16, 64):
            yield size, ('btrfs', 'thin', 'thick')
        return
    if large == 'all':
        for size in (256, 1024, 4096):
            yield size, ('btrfs', 'thin')
    yield 102400 if large == '102400' else 8192, ('thin',)


def run(base, guest, args, archive):
    large = args.migration_large
    sparse = large == '102400'
    command_timeout = 1860 if sparse else 180
    bulk = common_data() * 2
    bulk_size, bulk_hash = len(bulk), hashlib.sha256(bulk).hexdigest()
    del bulk
    with ExitStack() as stack:
        nodes = {}
        boots = {}

        def boot(host):
            disk = base / host
            if not disk.exists():
                # Only grow the *logical* capacity of the two migration hosts.
                # The sparse test resizes Btrfs inside this raw container.
                gib = 256 if sparse and host in ('a', 'b') else 24 if large else 3
                with disk.open('xb') as f:
                    f.truncate(gib << 30)
                subprocess.run(['mkfs.btrfs', '-q', disk], check=True, stdout=subprocess.DEVNULL)
            boots[host] = boots.get(host, 0) + 1
            log = base / f'{host}-{boots[host]}.log'
            extra = ()
            if host in ('a', 'b'):
                pv = base / f'pv-{host}'
                if boots[host] == 1:
                    with pv.open('xb') as f:
                        f.truncate((12 if large else 1) << 30)
                # Use explicit virtio devices for both disks. QEMU adds an
                # implicit if=virtio drive after explicit devices.
                extra = (disk, pv)
                if host == 'a':
                    raw = base / 'raw'
                    if boots[host] == 1:
                        with raw.open('xb') as f:
                            f.truncate(32 << 20)
                    extra += (raw,)
                disk = None
            node = stack.enter_context(guest(args, archive, log, 'cluster-' + host, disk=disk, link=base,
                                             extra_disks=extra))
            nodes[host] = node
            return node

        def crash(host):
            proc = nodes[host].proc
            proc.kill()
            require(proc.wait(timeout=10) == -9, f'{host} did not die by SIGKILL')

        def start_cluster():
            nonlocal peer_id
            client = boot('store')
            control, router = client.until('CONTROL ').split(' ', 1)[1].rsplit(' ', 1)
            front = boot('front')
            for host in ('a', 'b'):
                boot(host)
            front.until('WAIT-CONTROL')
            front.advance(control)
            stable = front.until('srv-front stable node ID:').split()[4]
            nodes['a'].until('WAIT-CONTROL')
            nodes['a'].advance(f'{control} {stable},{router}')
            nodes['a'].until('NODE-UP')
            while True:
                line = nodes['a'].until('time=')
                if 'migration source identity' in line:
                    peer_id = line.split('node_id=')[1].split()[0]
                    break
            require(peer_id not in (stable, router), peer_id)
            nodes['b'].until('WAIT-CONTROL')
            nodes['b'].advance(f'{control} {stable},{router} {peer_id}')
            nodes['b'].until('NODE-UP')
            return client

        peer_id = None
        client = start_cluster()

        def ssh(command, host='front', fail=False):
            print(host, command, flush=True)
            client.advance(f'{host} {command}')
            return response(command, fail)

        def response(command, fail):
            err, text = json.loads(client.until('RESULT ', timeout=command_timeout)[7:])
            require((err != '<nil>') == fail, f'{command}: {err}: {text}')
            require('source transfer snapshot needs cleanup' not in text, text)
            if command == 'network':
                require(err == 'Process exited with status 1' and 'transferring disk snapshot' in text,
                        (err, text))
            return text

        def ready(host='front'):
            for attempt in range(15):
                try:
                    ssh('node list' if host == 'front' else '--json list --all', host)
                    return
                except RuntimeError:
                    if attempt == 14:
                        raise
                    time.sleep(1)

        ready()

        def action(host, command):
            node = nodes[host]
            node.advance(command)
            value = None
            if command == 'bytes':
                value = int(node.until('BYTES ').split()[1])
            if command == 'local-deltas':
                value = int(node.until('LOCAL-DELTAS ').split()[1])
            if command == 'times':
                value = node.until('TIMES ').split()[1:-1]
            if command == 'io-probe':
                line = node.until('IO-PROBE ')
                if 'no-io-controller' not in line:
                    written = re.search(r'wbytes=(\d+)', line)
                    require('wbps=4194304' in line and written and int(written[1]) > 0, line)
            if command == 'probe':
                value = node.until('PROBE').split()[1:]
            if command == 'journal-clean':
                node.until('--- PASS: TestClusterClean (')
            if command == 'lv-proof':
                _, lv, uuid, digest = node.until('LV-PROOF ').split()
                require(lv.startswith('srv-') and re.fullmatch('[0-9a-f]{64}', digest), (lv, uuid, digest))
                value = lv, uuid, digest
            if command == 'backup-parent':
                _, value = node.until('BACKUP-PARENT ').split()
            if command.startswith('lv-parent '):
                _, value = node.until('LV-PARENT ').split()
            if command.startswith('staging '):
                value = int(node.until('AVAILABLE ').split()[1]) << 10
            if command == 'usage':
                value = tuple(map(int, node.until('USAGE ').split()[1:]))
            if command.startswith('pack-hash '):
                allocated = int(node.until('PACK-BLOCKS ').split()[1]) * 512
                require(0 < allocated < 24 << 30, (host, command, allocated))
                value = node.until('PACK-HASH ', timeout=command_timeout).split()[1]
                require(re.fullmatch('[0-9a-f]{64}', value), value)
            if command.startswith(('root-hash ', 'volume-hash ', 'lv-hash ')):
                value = node.until(command.split()[0].upper() + ' ').split()[1]
                require(re.fullmatch('[0-9a-f]{64}', value), value)
            if command.startswith('shutdown-load '):
                value = node.until('shutdown-load ').split()[1:]
            if command == 'lose-ack':
                value = node.until('ACK-LOST ').split()[1]
            if command.startswith('replay '):
                node.until('REPLAY-DENIED ' + peer_id)
            node.until('DONE ' + command)
            return value

        def compare_rootfs(name, src='btrfs', dst='btrfs', size=None):
            source = action('a', 'root-hash ' + name if src == 'btrfs' else f'lv-hash {size}')
            target = action('b', 'root-hash ' + name if dst == 'btrfs' else f'lv-hash {size}')
            require(source == target, f'{name}: rootfs differs before boot: a={source} b={target}')
            print('ROOT-MATCH', name, source, flush=True)
            return source

        def compare_volume(name, image, lv_bytes=None):
            command = f'volume-hash {name}/{image}'
            source = action('a', f'lv-hash {lv_bytes}' if lv_bytes else command)
            target = action('b', command)
            require(source == target, f'{name}/{image} differs before boot: a={source} b={target}')
            print('VOLUME-MATCH', name, image, source, flush=True)
            return source

        def inspect(name, expected='ready', host='front'):
            vm = json.loads(ssh('--json inspect ' + name, host))['instance']
            require(vm['state'] == expected, vm)
            return vm

        def proof(name, previous=None, volume=False, host='front', root_bytes=None, wal=False):
            logs = ssh(f'logs {name} serial', host)
            matches = re.findall(r'proof-(root|db|wal) ([0-9a-f]{64}) ([0-9a-f-]{36})', logs)
            require(matches, logs)
            boot_id = matches[-1][2]
            require(f'bulk {bulk_hash} {boot_id}' in logs, logs)
            if root_bytes is not None:
                require(f'root-sectors {root_bytes // 512} {boot_id}' in logs, logs)
            data = {disk: digest for disk, digest, boot in matches if boot == boot_id}
            require('root' in data and ('db' in data) == volume and ('wal' in data) == wal, data)
            if previous:
                require(previous[0] == data and previous[1] != boot_id, (previous, data, boot_id))
                for disk in data.keys() - {'root'}:
                    require(f'boot-{disk} {previous[1]} {boot_id}' in logs, logs)
            return data, boot_id

        def generations(result):
            return re.findall(r'pre-copy (?:rootfs|disk set) generation=(\d+) token=([0-9a-f-]{36})', result)

        def final_bytes(result):
            streams = re.findall(r'migration: final-stream=(\d+) bytes', result)
            require(len(streams) == 1 and int(streams[0]) > 0, result)
            return int(streams[0])

        def check_load(name, expected, marker, host='node-b'):
            # Read the independent source serial marker, not its imported copy.
            require(len(marker) == 2 and marker[0] == expected[1] and re.fullmatch('[0-9a-f]{64}', marker[1]), marker)
            logs = ssh(f'logs {name} serial', host)
            require(f'last-shutdown {marker[0]}' in logs and f'boot-load {marker[0]} {marker[1]}' in logs, logs)
            print('LOAD-MATCH', name, *marker, flush=True)

        def clean_generations(tokens):
            for host in ('a', 'b'):
                action(host, 'clean')
                action(host, 'journal-clean')
            for token in tokens:
                action('b', 'gone ' + token)

        def migrate(src, dst, name, policy=''):
            before = action(src, 'bytes')
            front_before = action('front', 'bytes')
            result = ssh(f'migrate {src}/{name} --to {dst} {policy}'.strip())
            if policy == '--prepare':
                require('generation=1' in result, result)
                inspect(f'{src}/{name}')
                result += ssh(f'migrate sync {src}/{name}')
                status = ssh(f'migrate status {src}/{name}')
                require('generation=2' in status, status)
                inspect(f'{src}/{name}')
                commit = ssh(f'migrate commit {src}/{name}')
                require(commit.index('generation=3 ') < commit.index('live delta') < commit.index(': prepare'), commit)
                result += commit
                rounds = generations(result)
                tokens = {token for _, token in rounds}
                require([n for n, _ in rounds] == ['1', '2', '3'] and len(tokens) == 3, rounds)
                require('confirmed=' + rounds[1][1] in status, status)
                clean_generations(tokens)
            sent = action(src, 'bytes') - before
            relayed = action('front', 'bytes') - front_before
            require(relayed < 1 << 20, (result, sent, relayed))
            if policy.startswith('--cold --storage '):
                # Portable copies stream directly too, but don't send a Btrfs snapshot.
                require(sent >= bulk_size // 2 and not generations(result), (result, sent))
            else:
                require('directly with Btrfs' in result, result)
            if policy == '--prepare':
                require(result.index('generation=1 ') < result.index(': prepare') < result.index('final delta'), result)
                require('pre-copy cleanup host=' not in result, result)
            print(f'MIGRATION {name}: {result}', flush=True)
            action(src, 'clean')
            action(dst, 'clean')
            status = json.loads(ssh(f'migration status {name} --host {src}'))
            receipt = json.loads(ssh(f'migration receipt {name} --host {dst}'))
            require(status['phase'] == 'completed' and receipt['phase'] == 'imported' and
                    status['token'] == receipt['token'] and status['instance_id'] == receipt['source_instance_id'],
                    (status, receipt))
            action(src, 'source-gone ' + status['token'])
            require('migration' in ssh(f'start {src}/{name}', fail=True), 'source not fenced')
            return sent, 'transferring shared base' in result

        shape = '--guest-network host --ram 128M --cpus 1'
        def with_data(name, storage, db, wal=None, size=16):
            ssh(f'new {name} {shape} --storage {storage} --rootfs-size 80M', 'node-a')
            ssh(f'stop {name}', 'node-a')
            if db == 'raw':
                ssh(f'volume attach {name} db --device raw', 'node-a')
            else:
                pool = '' if db == 'btrfs' else ' --storage ' + db
                ssh(f'volume create {name} db --size {size}M{pool}', 'node-a')
                if not large:
                    ssh(f'volume backup {name} db', 'node-a')
            if wal:
                ssh(f'volume create {name} wal --size 20M --storage {wal}', 'node-a')
                ssh(f'volume create {name} archive --size {(16 << 20) + 512}B', 'node-a')
                ssh(f'volume detach {name} archive', 'node-a')
                action('a', 'archive-tail ' + name)
            ssh(f'start {name}', 'node-a')
            return proof(name, volume=True, host='node-a', root_bytes=80 << 20, wal=bool(wal))

        def delete_data(name):
            ssh(f'delete {name}', 'node-a')
            ssh(f'stop {name}', 'node-b')
            for v in json.loads(ssh(f'--json volume list {name}', 'node-b')):
                if v['attached']:
                    ssh(f'volume detach {name} {v["id"]}', 'node-b')
                ssh(f'volume delete {name} {v["id"]} --confirm', 'node-b')
            ssh(f'delete {name}', 'node-b')
            for host in ('a', 'b'):
                action(host, 'lv-clean')

        def online(name, expected, after=None, phase=None):
            vm = inspect(name, host='node-a')
            require(vm.get('migration_phase') == phase, vm)
            require('does not exist' in ssh('inspect ' + name, 'node-b', fail=True), 'unexpected target')
            deadline = time.monotonic() + 3
            while True:
                progress = action('a', 'probe')
                require(progress and progress[0] == expected[1], progress)
                if after is None or int(progress[1]) > after:
                    return int(progress[1])
                require(time.monotonic() < deadline, f'{name} guest writes stalled at {progress}')
                time.sleep(.1)

        def measure(name, expected, policy, commit=False, sparse_commit=False):
            prior_rounds = set()
            if sparse or sparse_commit:
                # Inspect returns only the ten newest events. Earlier attempts
                # can fall off the end of that window during the timed run.
                events = json.loads(ssh('--json inspect ' + name, 'node-a'))['events']
                prior_rounds = {e['created_at'] for e in events if e['type'] == 'migration-round'}
            phase = 'aborted' if sparse_commit else None
            initial = online(name, expected, phase=phase)
            time.sleep(.6)
            initial = online(name, expected, after=initial, phase=phase)
            before = action('a', 'bytes')
            require(not action('b', 'probe'), 'target already responding')
            usage = {h: action(h, 'usage') for h in ('a', 'b')} if sparse else {}
            minimum = {h: counters[0] for h, counters in usage.items()}
            start = time.monotonic()
            next_sample = start + 1
            last = None
            cycles = 0
            with ThreadPoolExecutor(max_workers=1) as pool:
                def cutover():
                    result = ssh(f'migrate {name} --to b {policy}', 'node-a')
                    if commit:
                        result += ssh(f'migrate commit {name}' + (' --sparse' if sparse_commit else ''), 'node-a')
                    return result, time.monotonic() - start

                future = pool.submit(cutover)
                while True:
                    source = action('a', 'probe')
                    if source:
                        require(source[0] == expected[1], source)
                        last = time.monotonic()
                        cycles = int(source[1]) - initial
                    target = action('b', 'probe')
                    if target and target[0] != expected[1]:
                        require(last is not None and not source, 'missing source probe or overlapping guests')
                        break
                    if future.done():
                        future.result()
                    if usage and time.monotonic() >= next_sample:
                        for host in usage:
                            minimum[host] = min(minimum[host], action(host, 'usage')[0])
                        next_sample = time.monotonic() + 1
                    limit = 2 * command_timeout if sparse else 300 if args.migration_bench else 90
                    require(time.monotonic() - start < limit, 'guest unavailable')
                    time.sleep(.1)
                gap = time.monotonic() - last
                result, elapsed = future.result()
            for host, (free, read, written) in usage.items():
                end, r, w = action(host, 'usage')
                peak = (free - min(minimum[host], end)) * 1024
                print(f'SPARSE-IO {name} host={host} sampled-peak-growth={peak} '
                      f'read={(r-read)*512} written={(w-written)*512}', flush=True)
            if args.migration_bench:
                require(cycles > 0, f'{name} guest writer stalled during migration')
                print(f'LOAD {name}: cycles={cycles} cycles/s={cycles/(last-start):.2f}', flush=True)
            sent = action('a', 'bytes') - before
            require('transferring shared base' not in result and 'directly with Btrfs' in result and
                    'target start' in result and 'cutover' in result and sent > 0 and
                    'could not record cutover' not in result, result)
            events = json.loads(ssh('--json inspect ' + name, 'node-a'))['events']
            kinds = [event['type'] for event in events if event['created_at'] not in prior_rounds]
            require(kinds.count('migration-cutover') == 1 and
                    kinds.count('migration-round') == len(generations(result)), events)
            print(f'WARM {name}: guest-gap={gap:.3f}s total={elapsed:.3f}s source-tx={sent}\n{result}', flush=True)
            status = json.loads(ssh('migration status ' + name, 'node-a'))
            receipt = json.loads(ssh('migration receipt ' + name, 'node-b'))
            require(status['phase'] == 'completed' and receipt['phase'] == 'imported' and
                    status['token'] == receipt['token'] and status['instance_id'] == receipt['source_instance_id'],
                    (status, receipt))
            action('a', 'source-gone ' + status['token'])
            require('fenced' in ssh('start ' + name, 'node-a', fail=True), status)
            require(inspect(name, host='node-b')['id'] == receipt['instance_id'], receipt)
            require(proof(name, expected, volume='db' in expected[0], host='node-b')[1] == target[0], target)
            check_load(name, expected, action('a', 'shutdown-load ' + name))
            return result, gap, elapsed, status

        def staging(tight):
            for host in ('a', 'b'):
                available = action(host, 'staging ' + ('24G' if tight else 'max'))
                require(1 << 30 < available < 100 << 30 if tight else available > 201 << 30,
                        (host, tight, available))

        def compare_pack(token):
            with ThreadPoolExecutor(max_workers=2) as pool:
                source, target = pool.map(lambda h: action(h, 'pack-hash ' + token), ('a', 'b'))
            require(source == target, (token, source, target))
            print('PACK-MATCH', token, source, flush=True)

        def sparse_standard(name, expected):
            before = online(name, expected)
            prepared = ssh(f'migrate {name} --to b --prepare --storage btrfs', 'node-a')
            first = generations(prepared)[0][1]
            compare_pack(first)
            retained = action('a', 'lv-parent ' + first)
            action('b', 'hold-live')
            client.advance(f'node-a migrate sync {name}')
            nodes['b'].until('RECEIVING', timeout=command_timeout)
            action('b', 'truncate')
            interrupted = response('sync', True)
            pending = generations(interrupted)[0][1]
            action('b', 'pending ' + pending)
            require(action('a', 'lv-parent ' + first) == retained, 'lost Thin parent')
            action('b', 'parent ' + first)
            blocked = ssh(f'migrate commit {name} --sparse', 'node-a', fail=True)
            require('pending' in blocked, blocked)
            before = online(name, expected, after=before)
            resumed = ssh(f'migrate sync {name}', 'node-a')
            require(f'generation=2 confirmed={pending} ' in resumed, resumed)
            compare_pack(pending)
            before = online(name, expected, after=before)
            refused = ssh(f'migrate commit {name}', 'node-a', fail=True)
            require(re.search(r'capacity|insufficient .*space', refused, re.I), refused)
            status = ssh(f'migrate status {name}', 'node-a')
            confirmed = re.search(r'generation=3 confirmed=(\S+) .*pending= retired= ', status)
            require(confirmed, status)
            compare_pack(confirmed[1])
            action('a', 'lv-parent ' + confirmed[1])
            online(name, expected, after=before)
            require('does not exist' in ssh('start ' + name, 'node-b', fail=True), refused)
            print('SPARSE-A-REFUSED', name, refused, flush=True)
            ssh(f'migrate abort {name}', 'node-a')
            clean_generations([first, pending, confirmed[1]])

        def sparse_return(name, expected):
            # Exercise the front path here, and direct commit for the timed success.
            prepared = ssh(f'migrate a/{name} --to b --prepare --storage btrfs')
            if sparse:
                compare_pack(generations(prepared)[0][1])
            action('b', 'hold-live')
            client.advance(f'front migrate commit a/{name} --sparse')
            nodes['b'].until('RECEIVING', timeout=command_timeout)
            require(action('a', 'probe')[0] == expected[1], 'guest stopped during live round')
            action('b', 'fail-next-receive')
            last = time.monotonic()
            with ThreadPoolExecutor(max_workers=1) as pool:
                reply = pool.submit(response, 'sparse rollback', True)
                while True:
                    source = action('a', 'probe')
                    require(not action('b', 'probe'), 'target started before release')
                    if source and source[0] != expected[1]:
                        break
                    if source:
                        last = time.monotonic()
                    if reply.done():
                        require(time.monotonic() - last < 90 and not source, reply.result())
                    time.sleep(.1)
                gap = time.monotonic() - last
                failure = reply.result()
            action('b', 'check-receive-fault')
            require('source retained locally' in failure and 'cleanup pending' not in failure, failure)
            restarted = proof(name, expected, volume=True, host='node-a')
            require(restarted[1] == source[0], restarted)
            check_load(name, expected, action('a', 'shutdown-load ' + name), 'node-a')
            online(name, restarted, after=int(source[1]), phase='aborted')
            require('does not exist' in ssh('start ' + name, 'node-b', fail=True), failure)
            clean_generations([token for _, token in generations(prepared + failure)])
            print(f'SPARSE-RETURN {name}: guest-gap={gap:.3f}s {failure}', flush=True)
            return restarted

        if args.migration_bench:
            repeats, delay = args.migration_bench
            modes = ('full', 'incremental') if args.block_verify == 'alternate' else (args.block_verify or 'full',)
            for size, backends in benchmark_matrix(large):
                samples = {key: [] for key in product(backends, modes)}
                for i in range(repeats):
                    for backend, mode in product(backends, modes):
                        for host in ('a', 'b'):
                            action(host, 'verify ' + mode)
                        name = f'bench-{backend}-{size}-{mode}-{i}'
                        if sparse:
                            staging(True)
                            standard = f'standard-{mode}-{i}'
                            original = with_data(standard, 'btrfs', 'thin', size=size)
                            sparse_standard(standard, original)
                            staging(False)
                            ordinary, _, _, _ = measure(standard, original, '--prepare --storage btrfs', True)
                            clean_generations([token for _, token in generations(ordinary)])
                            delete_data(standard)
                            staging(True)
                        expected = with_data(name, 'btrfs' if large else backend, backend, size=size)
                        if sparse:
                            expected = sparse_return(name, expected)
                        action('a', 'reset-times')
                        action('b', 'reset-deltas')
                        result, gap, elapsed, _ = measure(name, expected, '--prepare --storage btrfs --bandwidth 8MiB/s',
                                                          commit=True, sparse_commit=sparse)
                        times = action('a', 'times')
                        rounds = generations(result)
                        require([n for n, _ in rounds] == ['1', '2'] and final_bytes(result) > 0, result)
                        deltas = action('b', 'local-deltas')
                        require(deltas == (0 if mode == 'full' else 2), (name, deltas, result))
                        if large:
                            require('disk=volume-db/backup ' not in result, result)
                        if backend == 'thin':
                            require(result.count('method=thin-delta') == (2 if large else 4) and
                                    any(t.startswith('thin_delta:') for t in times), result)
                        if backend == 'thick':
                            require(result.count('method=thick-compare') == 2 and result.count('method=thick-origin') == 2, result)
                        samples[backend, mode].append((gap, elapsed))
                        print('BENCH', name, delay, *times, flush=True)
                        clean_generations([token for _, token in rounds])
                        delete_data(name)
                    backends = backends[1:] + backends[:1]
                for (backend, mode), runs in samples.items():
                    for metric, values in zip(('gap', 'total'), zip(*runs)):
                        p95 = sorted(values)[math.ceil(.95 * repeats) - 1]
                        print(f'BENCH {backend} db={size}MiB verify={mode} delay={delay}ms n={repeats} {metric} median={median(values):.3f}s p95={p95:.3f}s', flush=True)
            print('SRV-PASS migration-bench', flush=True)
            return

        name = 'sparse-retry'
        expected = sparse_return(name, with_data(name, 'btrfs', 'thin'))
        migrated, _, _, _ = measure(name, expected, '--prepare --storage btrfs', True, True)
        clean_generations([token for _, token in generations(migrated)])
        delete_data(name)

        action('store', 'block-direct')
        ssh(f'new demo {shape} --host a')
        expected = proof('a/demo')
        ssh(f'new placement {shape}')
        inspect('b/placement')
        ssh('delete b/placement')
        error = ssh('migrate a/demo --to b', fail=True)
        require('direct migration check a -> b failed (source not prepared)' in error, error)
        action('store', 'allow-direct')
        source = inspect('a/demo')
        require(not source.get('migration_phase') and proof('a/demo') == expected, source)
        require('does not exist' in ssh('inspect b/demo', fail=True), 'unexpected target')
        first, shared = migrate('a', 'b', 'demo')
        require(shared, 'first migration must send base')
        inspect('demo')
        demo = proof('b/demo', expected)
        ssh('delete a/demo')
        ssh(f'new second {shape}')
        inspect('a/second')
        expected = proof('second')
        second, shared = migrate('a', 'b', 'second', '--prepare')
        print(f'SOURCE-TX first={first} second={second}', flush=True)
        require(not shared and first - second > 4 << 20, 'shared base not reused')
        proof('b/second', expected)
        check_load('second', expected, action('a', 'shutdown-load second'))
        ssh('delete a/second')
        ssh('delete b/second')
        ssh('stop b/demo')
        ssh('volume create b/demo db --size 16M')
        ssh('start b/demo')
        expected = proof('b/demo', volume=True)
        require(expected[0]['root'] == demo[0]['root'] and expected[1] != demo[1], 'demo root changed')
        ssh('pool create shared --size 384M --host a')
        migrate('b', 'a', 'demo', '--pool shared')
        pooled = inspect('a/demo')
        require(pooled['memory_mode'] == 'pool' and pooled['memory_pool'] == 'shared', pooled)
        expected = proof('a/demo', expected, volume=True)
        ssh('delete b/demo')
        require('pooled' in ssh('migrate a/demo --to b', fail=True), 'implicit pool conversion')
        inspect('a/demo')
        migrate('a', 'b', 'demo', '--fixed-memory')
        require(inspect('b/demo')['memory_mode'] == 'fixed', 'fixed conversion failed')
        proof('b/demo', expected, volume=True)
        ssh('delete a/demo')
        require('still owns data volumes' in ssh('delete b/demo', fail=True), 'unprotected volume')
        ssh('stop b/demo')
        ssh('volume detach b/demo db')
        ssh('volume delete b/demo db --confirm')
        ssh('delete b/demo')
        ssh('pool delete shared --host a')

        # Use stopped disks for independent full-image comparisons. Each
        # shutdown also writes that boot's ID to both root and db.
        series_root = args.series_root or 'btrfs'

        def series_hashes(host):
            root = 'root-hash series' if series_root == 'btrfs' else f'lv-hash {80 << 20}'
            return action(host, root), action(host, f'lv-hash {16 << 20}')

        def stopped_series(host, expected):
            node = 'node-' + host
            ssh('stop series', node)
            vm = inspect('series', 'stopped', node)
            require(vm['rootfs_storage'] == series_root, vm)
            if host == 'b':
                # Portable migration imports data volumes as images.
                ssh('volume move series db --storage thin', node)
            marker = action(host, 'shutdown-load series')
            return dict(instance=vm['id'], host=host, hashes=series_hashes(host), proof=expected, marker=marker)

        def backup_id(result):
            backup = re.search(r'backup-id: (\S+)', result)
            require(backup, result)
            return backup[1]

        def scheduled(node, previous_job=None):
            # Allow a busy lifecycle lock to defer the first minute tick.
            deadline = time.monotonic() + 180
            while time.monotonic() < deadline:
                rows = json.loads(ssh('--json backup schedule', node))['instances']
                row = next(r for r in rows if r['name'] == 'series')
                if (row.get('job_id') and row['job_id'] != previous_job and
                        'last_restore_test' in row and 'problem' not in row):
                    break
                time.sleep(2)
            else:
                raise RuntimeError(row)
            result = ssh('backup watch ' + row['job_id'], node)
            return backup_id(result), row

        def inventory(*saved):
            rows = json.loads(ssh('--json backup list series --store shared', 'node-a'))['backups']
            by_id = {row['id']: row for row in rows}
            require(len(rows) == len(saved) == len({g['id'] for g in saved}), rows)
            for generation in saved:
                row = by_id[generation['id']]
                require(row['instance_id'] == generation['instance'] and
                        row['series_id'] == first_backup['instance'], row)
            print('BACKUP-SERIES', rows, flush=True)
            return [by_id[g['id']] for g in saved]

        def restore(generation):
            backup = generation['id']
            action('a', 'restore-empty')
            ready('node-a')
            ssh(f'backup restore {backup} recovered --storage btrfs --store shared --wait', 'node-a')
            inspect('recovered', 'stopped', 'node-a')
            hashes = action('a', 'root-hash recovered'), action('a', 'volume-hash recovered/db/data.img')
            require(hashes == generation['hashes'], (hashes, generation))
            dump = ssh(backup, 'extract-dump')
            require(dump == f"series {generation['host']}\n", dump)
            ssh('start recovered', 'node-a')
            proof('recovered', generation['proof'], volume=True, host='node-a')
            check_load('recovered', generation['proof'], generation['marker'], 'node-a')
            ssh('stop recovered', 'node-a')
            ssh('volume detach recovered db', 'node-a')
            ssh('volume delete recovered db --confirm', 'node-a')
            ssh('delete recovered', 'node-a')

        store_id = None
        for host in ('a', 'b'):
            action(host, 'shared-store')
            result = ssh('backup init --store shared', 'node-' + host)
            ids = re.findall(r'\b[0-9a-f-]{36}\b', result)
            require(len(ids) == 1 and store_id in (None, ids[0]), result)
            store_id = ids[0]
            action(host, 'shared-store ' + store_id)
        first_backup = stopped_series('a', with_data('series', series_root, 'thin'))
        # Advance only the disposable guests' wall clocks, never the scheduler's
        # monotonic tick. Start well inside an hour, independent of CI start time.
        slot = (int(time.time()) // 3600 + 1) * 3600
        for host in ('a', 'b'):
            action(host, f'backup-clock {slot + 60}')
            action(host, 'enable-policy')
        first_backup['id'], source = scheduled('node-a')
        migrate('a', 'b', 'series', '--cold --storage ' + series_root)
        # An ordinary start changes updated_at, invalidating the unused grant
        # before we require B's scheduler to make progress (not by expiry).
        ssh('start series', 'node-b')
        target = stopped_series('b', proof('series', first_backup['proof'], volume=True, host='node-b'))
        require(first_backup['instance'] != target['instance'], target)
        replay, same = scheduled('node-b')
        require(replay == first_backup['id'] and same['last_restore_test'] == source['last_restore_test'], same)
        inventory(first_backup)
        action('a', 'disable-policy')
        for host in ('a', 'b'):
            action(host, f'backup-clock {slot + 3600 + 60}')
        target['id'], successor = scheduled('node-b', same['job_id'])
        action('b', 'disable-policy')
        require(successor['last_restore_test'] == source['last_restore_test'], successor)
        a, b = inventory(first_backup, target)
        require(a['slot'] == slot and b['slot'] == slot + 3600 and a['policy_hash'] == b['policy_hash'], (a, b))
        disk_bytes = (80 + 16) << 20
        dump_bytes = len('series b\n')
        for row in (a, b):
            require(row['source_bytes'] == row['size_bytes'] == disk_bytes + dump_bytes, row)
        require(set(b['fallback'].split('; ')) == {f'{disk}: local delta unavailable'
                                                  for disk in ('rootfs', 'volume-db')}, b)

        # First measure a true no-op. Then change the root alone. Switching
        # images to full must not disable a Thin reference on either disk.
        def manual_series():
            # A scheduler tick can hold the instance lock. Only this exact
            # rejection precedes any work, so never replay other errors.
            deadline = time.monotonic() + 10
            while True:
                try:
                    return backup_id(ssh('backup create series --store shared --wait', 'node-b'))
                except RuntimeError as exc:
                    if 'status 1: instance is busy; retry backup operation later\n' not in str(exc) or time.monotonic() >= deadline:
                        raise
                    time.sleep(.25)

        action('b', 'disk-only-store ' + store_id)
        delta = dict(target, id=manual_series())
        action('b', 'shared-store ' + store_id)
        action('b', 'series-write ' + series_root)
        hashes = series_hashes('b')
        require(hashes[0] != target['hashes'][0] and hashes[1] == target['hashes'][1], hashes)
        latest = dict(target, id=manual_series(), hashes=hashes)
        action('b', 'full-store ' + store_id)
        full = dict(latest, id=manual_series())
        _, _, unchanged, changed, classic = inventory(first_backup, target, delta, latest, full)
        require(unchanged['size_bytes'] == disk_bytes and unchanged['source_bytes'] == 0 and
                unchanged['uploaded_bytes'] == 0 and not unchanged.get('fallback'), unchanged)
        image_bytes = 80 << 20 if series_root == 'btrfs' else 0
        for row, read in ((changed, 4 << 20), (classic, image_bytes)):
            require(row['size_bytes'] == disk_bytes + dump_bytes and row['source_bytes'] == read + dump_bytes and
                    not row.get('fallback'), row)
        # Neither writer's local parents may be available at recovery time.
        # Reuse emptied A as C, blocking guest forwarding but not store SSH.
        ssh('delete series', 'node-a')
        ssh('volume detach series db', 'node-b')
        ssh('volume delete series db --confirm', 'node-b')
        ssh('delete series', 'node-b')
        for host in ('a', 'b'):
            action(host, 'lv-clean')
            action(host, 'series-clean')
        action('a', 'isolate-restore')
        restore(first_backup)
        restore(target)
        restore(latest)
        restore(full)
        ssh(f"backup purge --store shared --instance-id {first_backup['instance']} --confirm --wait", 'node-a')
        inventory(target, delta, latest, full)
        restore(latest)
        action('a', 'end-isolation')

        # The destination can afford this root until another local VM writes
        # to the same pool. Keep the foreign LV through the positive control.
        for host, name in (('a', 'pressure'), ('b', 'neighbor')):
            ssh(f'new {name} {shape} --host {host} --storage thin --rootfs-size 80M')
        expected = proof('a/pressure')
        neighbor = proof('b/neighbor')
        before = online('pressure', expected)
        progress = action('b', 'probe')
        require(progress and progress[0] == neighbor[1], progress)
        action('b', 'thin-fill')
        command = 'migrate a/pressure --to b --prepare --storage thin'

        def refused_target(resource, previous):
            error = ssh(command, fail=True)
            limits = re.findall(r'\b(data|metadata|vg) needs \d+ free bytes', error)
            require('migration placement failed (source not prepared)' in error and limits == [resource]
                    and not generations(error), error)
            action('b', 'writes-clean')
            name = resource + '-control'
            ssh(f'new {name} {shape} --host b --storage control --rootfs-size 80M')
            require(inspect('b/' + name)['rootfs_storage'] == 'control', 'wrong control pool')
            proof('b/' + name, root_bytes=80 << 20)
            ssh('delete b/' + name)
            print('PRESSURE target=b', resource, error, flush=True)
            return online('pressure', expected, after=previous)

        action('b', 'control-pool')
        before = refused_target('data', before)
        current = action('b', 'probe')
        require(current and current[0] == neighbor[1] and int(current[1]) > int(progress[1]), current)
        print('PRESSURE neighbor', progress, current, flush=True)
        ssh('delete b/neighbor')

        # The same filler now leaves room for the root. Limit only the
        # metadata headroom, then retry without changing the LV inventory.
        action('b', 'metadata-floor')
        before = refused_target('metadata', before)
        action('b', 'verify shadow')
        prepared = ssh(command)
        confirmed = generations(prepared)[0][1]
        retained = action('a', 'lv-parent ' + confirmed)
        action('b', 'control-remove')
        action('b', 'filler-free')

        # Now B has room, but A cannot promise another full origin rewrite.
        # A failed live delta must leave the confirmed parent retryable.
        action('a', 'thin-fill')
        error = ssh('migrate sync a/pressure', fail=True)
        require('pre-copy failed (source not prepared)' in error and 'limit=data ' in error, error)
        pending = generations(error)[0][1]
        require(action('a', 'lv-parent ' + confirmed) == retained, 'lost source parent')
        before = online('pressure', expected, after=before)
        print('PRESSURE source=a', error, flush=True)
        ssh('migrate abort a/pressure')
        clean_generations([confirmed, pending])
        action('a', 'pressure-store')
        # Store errors are deliberately redacted. Run the identical command
        # after relief to prove it reaches the non-acknowledging hook then.
        backup = 'backup create pressure --store load --freeze --wait'
        error = ssh(backup, 'node-a', fail=True)
        require('offsite backup create failed' in error, error)
        action('a', 'pressure-unfrozen')
        before = online('pressure', expected, after=before)
        print('PRESSURE before-freeze', error, flush=True)
        for host in ('a', 'b'):
            action(host, 'writes-clean')
        action('a', 'filler-free')
        error = ssh(backup, 'node-a', fail=True)
        require('guest filesystem thaw not confirmed' in error, error)
        action('a', 'pressure-hook-called')
        rows = json.loads(ssh('--json backup list pressure --store load', 'node-a'))['backups']
        require(not rows, rows)
        online('pressure', expected, after=before)
        result = ssh('migrate a/pressure --to b --pre-copy --storage thin')
        clean_generations([token for _, token in generations(result)])
        proof('b/pressure', expected, root_bytes=80 << 20)
        check_load('pressure', expected, action('a', 'shutdown-load pressure'))
        for host in ('a', 'b'):
            ssh(f'delete {host}/pressure')
            action(host, 'lv-clean')
            action(host, 'writes-clean')

        # Each frontend invocation uses a new SSH session. Only the source
        # can own the timer or authenticate a sync against the staged parent.
        ssh(f'new delegated {shape} --host a')
        expected = proof('a/delegated')
        started = time.monotonic()
        prepared = ssh('migrate a/delegated --to b --prepare --sync-interval 2s --bandwidth 4MiB/s', 'delegated')
        elapsed = time.monotonic() - started
        payload = int(re.search(r'(?:rootfs|disk set) stream (\d+) bytes', prepared)[1])
        require(payload > 4 << 20 and elapsed >= (payload - (128 << 10)) / (4 << 20), (payload, elapsed))
        print(f'TRANSFER capped bytes={payload} elapsed={elapsed:.3f}s', flush=True)
        require('generation=1 ' in prepared and 'sync-interval=2s next=' in prepared, prepared)
        deadline = time.monotonic() + 45
        while True:
            status = ssh('migrate status delegated', 'node-a')
            require('bandwidth=4194304B/s' in status, status)
            if 'generation=2 ' in status and 'pending= retired= ' in status:
                break
            require(time.monotonic() < deadline, status)
            time.sleep(.25)
        result = ssh('migrate commit a/delegated', 'delegated')
        require('target start' in result and 'cleanup pending' not in result, result)
        receipt = json.loads(ssh('migration receipt delegated', 'node-b'))
        require(receipt['phase'] == 'imported' and 'token=' + receipt['token'] in prepared, receipt)
        proof('b/delegated', expected)
        ssh('delete a/delegated')
        ssh('delete b/delegated')

        # Each pair has a distinct extent-aligned capacity. Verify what the
        # running guest sees as well as the binding recorded on each backend.
        for index, (src, dst) in enumerate(product(('btrfs', 'thin', 'thick'), repeat=2)):
            name = f'root-{src}-{dst}'
            mib = 80 + index * 8
            size = mib << 20
            ssh(f'new {name} {shape} --host a --storage {src} --rootfs-size {mib}M')
            source = inspect('a/' + name)
            require(source['rootfs_storage'] == src and source['rootfs_size_bytes'] == size, source)
            expected = proof('a/' + name, root_bytes=size)
            sent, _ = migrate('a', 'b', name, f'--cold --storage {dst}')
            target = inspect('b/' + name)
            require(target['rootfs_storage'] == dst and target['rootfs_size_bytes'] == size, target)
            proof('b/' + name, expected, root_bytes=size)
            check_load(name, expected, action('a', 'shutdown-load ' + name))
            for host in ('a', 'b'):
                ssh(f'delete {host}/{name}')
                action(host, 'lv-clean')
            print(f'COLD-ROOT {src}->{dst} size={size} source-tx={sent}', flush=True)

        # The PV and root-owned registry survive a runner kill, not a node
        # reboot. Keep both failed allocations for the real retry to reclaim.
        for pool in ('thin', 'thick'):
            name = 'offload-' + pool
            size = 128 << 20
            ssh(f'new {name} {shape} --host a --storage {pool} --rootfs-size 128M')
            expected = proof('a/' + name, root_bytes=size)
            ssh(f'stop a/{name}')
            marker = action('a', 'shutdown-load ' + name)
            lv, original, digest = action('a', 'lv-proof')
            ssh(f'disk offload a/{name}')
            status = json.loads(ssh(f'--json disk status a/{name}'))
            require(status['phase'] == 'cold' and status['remote'], status)
            action('a', 'lv-clean')
            print('LV-OFFLOAD', pool, original, digest, flush=True)

            seen = {original}
            for fault, message in [('cut-hydrate', 'call vm runner'),
                                   ('corrupt-hydrate', 'volume target verification failed')]:
                client.advance(f'node-a disk hydrate {name}')
                action('a', fault)
                error = response(fault, True)
                require(message in error, error)
                status = json.loads(ssh(f'--json disk status a/{name}'))
                require(status['phase'] == 'restoring' and status['remote'], status)
                path, uuid, damaged = action('a', 'lv-proof')
                require(path == lv and uuid not in seen and damaged != digest, (path, uuid, damaged))
                seen.add(uuid)
                print('LV-HYDRATE-FAILED', pool, fault, uuid, message, flush=True)

            ssh(f'disk hydrate a/{name}')
            status = json.loads(ssh(f'--json disk status a/{name}'))
            require(status['phase'] == 'hot' and status['remote'], status)
            vm = inspect('a/' + name, 'stopped')
            require(vm['rootfs_storage'] == pool and vm['rootfs_size_bytes'] == size, vm)
            path, uuid, restored = action('a', 'lv-proof')
            require(path == lv and uuid not in seen and restored == digest, (path, uuid, restored))
            ssh(f'disk purge a/{name}')
            ssh(f'start a/{name}')
            _, boot_id = proof('a/' + name, expected, root_bytes=size)
            check_load(name, expected, marker, 'node-a')
            ssh(f'delete a/{name}')
            action('a', 'lv-clean')
            print('LV-HYDRATE-BOOT', pool, uuid, restored, boot_id, flush=True)

        # No frontend (including for inspect, recovery and guest verification).
        crash('front')

        action('a', 'io-probe')
        for name in ('saving', 'syncing', 'moving'):
            ssh(f'new {name} {shape}', 'node-a')
            if name == 'saving':
                ssh('stop saving', 'node-a')
        action('b', 'yield-live')
        client.advance('node-a transfer-load')
        nodes['b'].until('RECEIVING')
        client.advance('continue')
        action('a', 'backup-active')
        start = time.monotonic()
        client.advance('continue')
        result = response('transfer-load', False)
        require(time.monotonic() - start < 60 and 'backup-id:' in result and 'migrated: b/moving' in result, result)
        status = ssh('migrate status syncing', 'node-a')
        pending = re.search(r'generation=0 confirmed= .*pending=([0-9a-f-]{36}) ', status)
        require(pending, status)
        resumed = ssh('migrate sync syncing', 'node-a')
        require('generation=1 ' in resumed and pending[1] in resumed, resumed)
        backup_id = re.search(r'backup-id: (\S+)', result)[1]
        ssh(f'backup verify {backup_id} --store load --wait', 'node-a')
        inspect('moving', host='node-b')
        ssh('migrate abort syncing', 'node-a')
        for name in ('saving', 'syncing', 'moving'):
            ssh('delete ' + name, 'node-a')
        ssh('delete moving', 'node-b')

        ssh(f'new retry {shape}', 'node-a')
        expected = proof('retry', host='node-a')
        # Kill the one-shot coordinator mid-stream, not just its SSH client.
        # The source runner and guest survive. Resume the original token.
        action('b', 'hold-live')
        client.advance('node-a interrupt migrate retry --to b --pre-copy')
        nodes['b'].until('RECEIVING')
        action('a', 'kill-source')
        client.advance('disconnect')
        response('one-shot', True)
        action('b', 'release')
        action('a', 'restart-source')
        ready('node-a')
        online('retry', expected)
        status = ssh('migrate status retry', 'node-a')
        pending = re.search(r'generation=0 confirmed= .*pending=([0-9a-f-]{36}) ', status)
        require(pending, status)
        confirmed = pending[1]
        action('a', 'parent ' + confirmed)
        for command in ('delete retry', 'migrate retry --to b --cold', 'migrate retry --to b --prepare'):
            error = ssh(command, 'node-a', fail=True)
            require('pre-copy' in error, error)
        error = ssh('migrate abort a/retry', 'router', fail=True)
        require('original coordinator' in error, error)
        require(ssh('migrate status retry', 'node-a') == status, status)
        online('retry', expected)
        prepared = ssh('migrate sync retry', 'node-a')
        require(generations(prepared) == [('1', confirmed)] and
                f'generation=1 confirmed={confirmed} ' in prepared, prepared)
        tokens = [confirmed]
        for generation, fault in enumerate(('truncate', 'lose-ack'), 1):
            action('b', 'hold-live')
            prefix = 'interrupt ' if fault == 'lose-ack' else ''
            client.advance(f'node-a {prefix}migrate sync retry')
            nodes['b'].until('RECEIVING')
            pending = action('b', fault)
            if fault == 'lose-ack':
                client.advance('disconnect')
                response('sync', True)
                ready('node-b')
            else:
                error = response('sync', True)
                require('live delta' in error and 'source not prepared' in error, error)
                pending = generations(error)[0][1]
            require(pending not in tokens, pending)
            tokens.append(pending)
            for _ in range(2):
                status = ssh('migrate status retry', 'node-a')
                require(f'generation={generation} confirmed={confirmed} ' in status and
                        f'pending={pending} retired= ' in status, status)
            for host in ('a', 'b'):
                action(host, 'parent ' + confirmed)
            action('a', 'parent ' + pending)
            action('b', ('pending ' if fault == 'truncate' else 'parent ') + pending)
            online('retry', expected)
            require('does not exist' in ssh('start retry', 'node-b', fail=True), 'live snapshot bootable')
            require('pending' in ssh('migrate commit retry', 'node-a', fail=True), status)
            resumed = ssh('migrate sync retry', 'node-a')
            require(f'generation={generation+1} confirmed={pending} ' in resumed and
                    'pending= retired= ' in resumed, resumed)
            action('b', 'gone ' + confirmed)
            confirmed = pending
            online('retry', expected)
        ssh('migrate abort retry', 'node-a')
        clean_generations(tokens)

        before = online('retry', expected)
        prepared = ssh('migrate retry --to b --prepare --sync-interval 2s --max-downtime 1ms', 'node-a')
        require(re.search(r'sync-interval=2s next=\d+.* failures=0', prepared), prepared)
        deadline = time.monotonic() + 40
        while True:
            status = ssh('migrate status retry', 'node-a')
            if 'generation=2 ' in status and 'pending= retired= ' in status:
                break
            require(time.monotonic() < deadline, status)
            time.sleep(.25)
        timed = re.search(r'confirmed=(\S+)', status)[1]
        require(online('retry', expected) > before, 'writes stopped during timer sync')
        before = int(action('a', 'probe')[1])
        refused = ssh('migrate commit retry', 'node-a', fail=True)
        require('downtime budget not met' in refused and ': prepare' not in refused and
                refused.count('estimated downtime') == 5, refused)
        require(online('retry', expected) > before, 'writes stopped during budget check')
        ssh('migrate abort retry', 'node-a')
        clean_generations([timed] + [token for _, token in generations(prepared + refused)])

        # The source runner intercepts deletion of precisely the retired
        # generation. Neither the runner nor the nested guest is restarted.
        prepared = ssh('migrate retry --to b --prepare', 'node-a')
        retired = generations(prepared)[0][1]
        before = online('retry', expected)
        action('a', 'cut-prune ' + retired)
        client.advance('node-a interrupt migrate sync retry')
        nodes['a'].until('CUT-PRUNE ' + retired)
        client.advance('disconnect')
        response('sync', True)
        progress = action('a', 'probe')
        require(progress and progress[0] == expected[1] and int(progress[1]) > before, progress)
        action('a', 'restart-source')
        ready('node-a')
        status = ssh('migrate status retry', 'node-a')
        confirmed = re.search(r'generation=2 confirmed=([0-9a-f-]{36}) ', status)[1]
        require(confirmed != retired and f'pending= retired={retired} ' in status, status)
        tokens = [retired, confirmed]
        for host in ('a', 'b'):
            action(host, 'parent ' + retired)
        for generation in (3, 4):
            for host in ('a', 'b'):
                action(host, 'parent ' + tokens[-1])
            online('retry', expected)
            require('does not exist' in ssh('start retry', 'node-b', fail=True), 'target started early')
            resumed = ssh('migrate sync retry', 'node-a')
            token = generations(resumed)[0][1]
            require(token not in tokens and f'generation={generation} confirmed={token} ' in resumed and
                    'pending= retired= ' in resumed, resumed)
            tokens.append(token)
            for old in tokens[:-1]:
                action('b', 'gone ' + old)
        online('retry', expected)
        # Commit must wait for the running sync, then use its new parent.
        action('b', 'hold-live')
        client.advance('node-a overlap migrate sync retry')
        nodes['b'].until('RECEIVING')
        client.advance('migrate commit retry')
        client.until('OVERLAP migrate commit retry')
        progress = action('a', 'probe')
        require(progress and progress[0] == expected[1] and not action('b', 'probe'), progress)
        action('b', 'release')
        committed = response('sync and commit', False)
        rounds = generations(committed)
        require([n for n, _ in rounds] == ['5', '6'], committed)
        tokens.extend(token for _, token in rounds)
        require(len(set(tokens)) == 6, tokens)
        action('a', 'source-gone ' + json.loads(ssh('migration status retry', 'node-a'))['token'])
        require('fenced' in ssh('start retry', 'node-a', fail=True), 'source restarted after commit')
        inspect('retry', host='node-b')
        proof('retry', expected, host='node-b')
        check_load('retry', expected, action('a', 'shutdown-load retry'))
        clean_generations(tokens)
        ssh('delete retry', 'node-a')
        ssh('delete retry', 'node-b')

        # Use the destination axis for the source data backend too: nine
        # migrations cover both root->root and root+data matrices.
        for src, dst in product(('btrfs', 'thin', 'thick'), repeat=2):
            name = f'set-{src}-{dst}'
            db = dst
            wal = {('btrfs', 'thin'): 'thick', ('thick', 'btrfs'): 'thin'}.get((src, dst))
            expected = with_data(name, src, db, wal)
            slot = action('a', f'volume-hash {name}/db/backup.img')
            before = online(name, expected)
            if src != 'btrfs' and dst == 'btrfs':
                error = ssh(f'migrate {name} --to b --pre-copy', 'node-a', fail=True)
                require('--storage' in error and ': prepare' not in error, error)
                online(name, expected)
            if src == 'thin' and dst == 'thin':
                error = ssh(f'migrate {name} --to b --pre-copy --storage thin --max-downtime 1ms',
                            'node-a', fail=True)
                require('downtime budget not met' in error and 'root-copy=' in error and
                        'root-readback=' in error and ': prepare' not in error, error)
                online(name, expected, after=before)
                ssh(f'migrate abort {name}', 'node-a')
                clean_generations([t for _, t in generations(error)])
                print('BUDGET-REFUSED', name, error, flush=True)
            command = f'migrate a/{name} --to b --pre-copy --storage {dst}'
            action('b', 'reset-deltas')
            result = ''
            if wal == 'thick':
                # Keep a real backup reference alongside the migration parents.
                ssh(f'backup create {name}', 'node-a')
                parent = action('a', 'backup-parent')
                result = ssh(f'migrate a/{name} --to b --prepare --storage {dst}', 'router')
                confirmed = generations(result)[0][1]
                retained = action('a', 'lv-parent ' + confirmed)
                verified = ssh(f'migrate verify a/{name}', 'router')
                require(verified.count('running=false') == 2 and 'blocked:' not in verified, verified)
                require(retained != parent, 'migration reused backup snapshot')
                # The thin pool already owns its extents. Only the last
                # disk (WAL) needs fresh VG space for its COW snapshot.
                action('a', 'vg-fill')
                error = ssh(f'migrate sync a/{name}', 'router', fail=True)
                require('volume-wal' in error and 'limit=vg' in error and ': prepare' not in error, error)
                action('a', 'writes-clean')
                action('a', 'filler-free')
                pending = generations(error)[0][1]
                status = ssh(f'migrate status a/{name}', 'router')
                require(f'generation=1 confirmed={confirmed} ' in status and f'pending={pending} ' in status, status)
                require(action('a', 'lv-parent ' + confirmed) == retained, 'lost confirmed thin snapshot')
                require(online(name, expected) > before, 'guest stalled during failed WAL snapshot')
                resumed = ssh(f'migrate sync a/{name}', 'router')
                require(f'generation=2 confirmed={pending} ' in resumed and 'thin-delta' in resumed, resumed)
                result += resumed
                command = f'migrate commit a/{name} --sparse'
                print('RECOVERED disk-set WAL', name, pending, flush=True)

            # Stop before the target's first boot, not after ext4 journal
            # replay. Read every byte directly from the two hosts.
            client.advance('router hold-complete ' + command)
            token = client.until('BEFORE-COMPLETE ' + name + ' ').split()[2]
            compare_rootfs(name, src, dst, 80 << 20)
            live = compare_volume(name, 'db/data.img', None if db == 'btrfs' else 16 << 20)
            require(compare_volume(name, 'db/backup.img') == slot != live, 'backup slot changed')
            if wal:
                compare_volume(name, 'wal/data.img', 20 << 20)
                compare_volume(name, 'archive/data.img')
            client.advance('resume ' + token)
            result += response(command, False)
            rounds = generations(result)
            expected_rounds = 3 if wal == 'thick' else 2 if 'thin' in (src, db, wal) else 1
            require([int(n) for n, _ in rounds] == list(range(1, expected_rounds + 1)), result)
            # Shadow mode compares each live successor and the final cutover.
            deltas = action('b', 'local-deltas')
            require(deltas == len(rounds), (name, deltas, result))
            require('disk set stream' in result and 'final delta' in result and 'target start' in result, result)
            action('a', 'source-gone ' + token)
            clean_generations([t for _, t in rounds])
            if wal == 'thick':
                require(action('a', 'backup-parent') == parent, 'backup reference changed')
                require('thin-delta' in result and 'thick-compare' in result and 'thick-origin' in result, result)
            vm = inspect(name, host='node-b')
            require(vm['rootfs_storage'] == dst and vm['rootfs_size_bytes'] == 80 << 20, vm)
            volumes = json.loads(ssh(f'--json volume list {name}', 'node-b'))
            require({v['id'] for v in volumes} == ({'db', 'wal', 'archive'} if wal else {'db'}), volumes)
            for v in volumes:
                require(not v.get('storage') and not v.get('device') and v['attached'] == (v['id'] != 'archive')
                        and v['backup'] == (v['id'] == 'db'), v)
            proof(name, expected, volume=True, host='node-b', root_bytes=80 << 20, wal=bool(wal))
            check_load(name, expected, action('a', 'shutdown-load ' + name))
            delete_data(name)
            print(f'PRECOPY-ROOT {src}->{dst} db={db} wal={wal}\n{result}', flush=True)

        expected = with_data('raw-data', 'btrfs', 'raw')
        error = ssh('migrate raw-data --to b --pre-copy --storage btrfs', 'node-a', fail=True)
        require('RAW' in error and '--cold' in error and ': prepare' not in error, error)
        online('raw-data', expected)
        ssh('migrate raw-data --to b --cold --storage btrfs', 'node-a')
        proof('raw-data', expected, volume=True, host='node-b')
        delete_data('raw-data')

        # All runs have a warm base, one guest per host and the same writer.
        # Measure from last successful source HTTP GET to first target GET,
        # not from SSH progress messages or host-side readiness alone.
        cold_bytes = {}
        for name, policy in [('baseline', '--cold'), ('once', '--pre-copy'),
                             ('thin-cold', '--cold --bandwidth 8MiB/s'),
                             ('thin-live', '--pre-copy --max-downtime 5m --bandwidth 8MiB/s'),
                             ('direct', '--prepare --sync-interval 1h')]:
            mixed = name.startswith('thin-')
            if mixed:
                expected = with_data(name, 'btrfs', 'thin')
            else:
                ssh(f'new {name} {shape}', 'node-a')
                expected = proof(name, host='node-a')
            result, gap, elapsed, status = measure(name, expected, policy, name == 'direct')
            final = final_bytes(result)
            if mixed:
                initial_bytes, duration = final, elapsed
                if name == 'thin-live':
                    streams = re.findall(r'migration: disk set stream (\d+) bytes transfer_ns=(\d+)', result)
                    require(len(streams) == len(generations(result)) and streams, result)
                    initial_bytes, ns = map(int, streams[0])
                    duration = ns / 1e9
                    estimates = re.findall(r'estimated downtime (?:(\d+)m)?(\d+(?:\.\d+)?)s, budget', result)
                    require(estimates and 'disk=volume-db/backup ' in result, result)
                    minutes, seconds = estimates[-1]
                    estimate = int(minutes or 0) * 60 + float(seconds)
                    print(f'THIN-LIVE stream={initial_bytes}B transfer={duration:.3f}s estimate={estimate:.3f}s '
                          f'guest-gap={gap:.3f}s margin={estimate-gap:.3f}s', flush=True)
                    require(0 < gap <= estimate <= 300, (gap, estimate, result))
                require(initial_bytes >= bulk_size and duration >= (initial_bytes - (128 << 10)) / (8 << 20),
                        (initial_bytes, duration))
            if policy.startswith('--cold'):
                require(final >= bulk_size and not generations(result), result)
                cold_bytes[mixed] = final
            else:
                rounds = generations(result)
                # A budgeted job may need up to five live deltas before
                # the measured write rate allows cutover.
                expected_rounds = len(rounds) if name == 'thin-live' else (1 if name == 'once' else 2)
                if name == 'thin-live':
                    require(2 <= expected_rounds <= 6, result)
                require([int(n) for n, _ in rounds] == list(range(1, expected_rounds + 1)), result)
                require(result.index('generation=1 ') < result.index(': prepare') < result.index('final delta') and
                        ('live delta' in result) == (name != 'once'), result)
                # Allow journal and filesystem metadata churn. Resending
                # the private payload must fail regardless of host speed.
                baseline = cold_bytes[mixed]
                require(final * 2 < min(bulk_size, baseline), (name, final, baseline))
                clean_generations([token for _, token in rounds])
            if mixed:
                delete_data(name)
                continue
            ssh('delete ' + name, 'node-a')
            ssh('stop ' + name, 'node-b')
            if name == 'direct':
                action('a', 'replay ' + status['token'])
                inspect(name, 'stopped', 'node-b')
            ssh('delete ' + name, 'node-b')
        for host in ('a', 'b', 'store'):
            crash(host)
        client = start_cluster()
        ready()

        ssh(f'new cold {shape} --host a')
        expected = proof('cold')
        ssh('stop cold')
        action('a', 'local-disk')
        ssh('disk offload a/cold')
        cold = json.loads(ssh('--json disk status a/cold'))
        require(cold['phase'] == 'cold' and cold['remote'], cold)
        action('a', 'evicted')
        migrate('a', 'b', 'cold')
        inspect('cold', 'stopped')
        ssh('start cold')
        proof('cold', expected)
        ssh('delete a/cold')
        ssh('delete b/cold')

        # A stopped local disk remains available on both hosts until explicit boot.
        ssh(f'new parked {shape} --host a')
        expected = proof('a/parked')
        ssh('stop a/parked')
        migrate('a', 'b', 'parked')
        inspect('b/parked', 'stopped')
        compare_rootfs('parked')
        ssh('start b/parked')
        proof('b/parked', expected)
        ssh('delete a/parked')
        ssh('delete b/parked')

        # Pause a separate commit so hashing doesn't affect the timed warm runs.
        ssh(f'new cached {shape} --host a')
        expected = proof('a/cached')
        prepared = ssh('migrate a/cached --to b --prepare', 'router')
        rounds = generations(prepared)
        require([n for n, _ in rounds] == ['1'] and 'transferring shared base' not in prepared, prepared)
        action('a', 'shared-base ' + rounds[0][1])
        client.advance('router hold-complete migrate commit a/cached')
        token = client.until('BEFORE-COMPLETE cached ').split()[2]
        compare_rootfs('cached')
        client.advance('resume ' + token)
        commit = response('migrate commit a/cached', False)
        rounds += generations(commit)
        require([n for n, _ in rounds] == ['1', '2'] and 'final delta' in commit and 'target start' in commit, commit)
        action('a', 'source-gone ' + token)
        clean_generations([token for _, token in rounds])
        proof('b/cached', expected)
        check_load('cached', expected, action('a', 'shutdown-load cached'))
        ssh('delete a/cached')
        ssh('delete b/cached')

        ssh(f'new twin {shape} --host a')
        ssh(f'new twin {shape} --host b')
        require('2 hosts' in ssh('stop twin', fail=True), 'ambiguous name accepted')
        require(inspect('a/twin')['id'] != inspect('b/twin')['id'], 'same instance')
        ssh('delete b/twin')
        ssh('delete a/twin')
        require('no eligible host' in ssh('new large --guest-network host --ram 8G', fail=True), 'RAM admission')
        action('b', 'low')
        require('disk capacity' in ssh(f'new crowded {shape} --host b', fail=True), 'disk admission')
        action('b', 'free')

        print('FAULT before-complete', flush=True)
        ssh(f'new durable {shape} --host a')
        ssh('stop a/durable')
        ssh('volume create a/durable db --size 16M --storage thin')
        # Capture the slot before the guest writes its proof and shutdown marker.
        ssh('volume backup a/durable db')
        ssh('volume create a/durable archive --size 16M')
        ssh('volume detach a/durable archive')
        ssh('start a/durable')
        expected = proof('a/durable', volume=True)
        source_id = inspect('a/durable')['id']
        # Leave the running disk untouched but remove the base from lookup.
        # A cached base on B alone must not turn this into an incremental send.
        action('a', 'hide-base')
        prepared = ssh('migrate a/durable --to b --prepare', 'router')
        rounds = generations(prepared)
        action('a', 'no-base ' + rounds[0][1])
        require('transferring shared base' not in prepared and
                int(re.search(r'disk set stream (\d+) bytes', prepared)[1]) >= bulk_size + (8 << 20), prepared)
        require(proof('a/durable', volume=True) == expected, 'source restarted during full send')
        rounds += generations(ssh('migrate sync a/durable', 'router'))
        client.advance('router cut-complete migrate commit a/durable')
        rounds += generations(client.until('migration: pre-copy disk set generation=3 '))
        require([n for n, _ in rounds] == ['1', '2', '3'], rounds)
        require(final_bytes(client.until('migration: final-stream=')) < bulk_size // 2, rounds)
        token = client.until('BEFORE-COMPLETE durable ').split()[2]
        # The source stopped and B imported, but no start RPC can yet run.
        marker = action('a', 'shutdown-load durable')
        root_hash = compare_rootfs('durable')
        volume_hashes = {}
        for image in ('db/data.img', 'db/backup.img', 'archive/data.img'):
            volume_hashes[image] = compare_volume('durable', image, 16 << 20 if image == 'db/data.img' else None)
        retained = action('a', 'lv-parent ' + rounds[-1][1])
        action('a', 'restore-base')
        for host in ('b', 'a', 'front', 'store'):
            crash(host)
        client = start_cluster()
        ready()

        require(action('a', 'lv-parent ' + rounds[-1][1]) == retained, 'thin parent changed across crash')
        status = json.loads(ssh('migration status durable --host a'))
        receipt = json.loads(ssh('migration receipt durable --host b'))
        target = inspect('b/durable', 'stopped')
        require(status['phase'] == 'prepared' and status['target'] == 'b' and status['was_running'] and
                receipt['phase'] == 'imported' and receipt['instance_id'] == target['id'] and
                status['token'] == receipt['token'] == token and
                status['instance_id'] == receipt['source_instance_id'] == source_id, (status, receipt))
        require('fenced' in ssh('start a/durable', fail=True), status)
        require(receipt['backup_series_id'] == source_id, receipt)
        prepared = json.loads(ssh(f'migration prepare durable b {token}', 'node-a'))
        require(prepared == dict(status, backup_series_id=source_id), prepared)
        require('no completed source handoff' in ssh('migrate confirm-series a/durable', 'router', fail=True), status)
        completed = dict(status, phase='completed')
        for _ in range(2):
            result = json.loads(ssh(f'migration complete durable {token}', 'node-a'))
            require(result == completed, result)
            ssh('migrate confirm-series a/durable', 'router')
        require(json.loads(ssh('migration status durable --host a')) == dict(completed, backup_series_id=source_id), completed)
        require('fenced' in ssh('start a/durable', fail=True), completed)
        cleanup = f'migrate abort a/durable --job-id {token}'
        pending = ssh('migrate status a/durable', 'router')
        require(cleanup in pending, pending)
        # The completed VM may be deleted before its cleanup retry. The
        # journal and runner receipts must suffice without a live name lookup.
        ssh('delete a/durable')
        ssh(cleanup, 'router')
        action('a', 'lv-clean')
        action('a', 'source-gone ' + token)
        require('no pre-copy job' in ssh('migrate status a/durable', 'router', fail=True), 'cleanup still pending')
        require(action('b', 'root-hash durable') == root_hash, 'rootfs changed across crash')
        for image, digest in volume_hashes.items():
            require(action('b', 'volume-hash durable/' + image) == digest, f'{image} changed across crash')
        ssh(f'start b/durable --migration-token {token}', 'router')
        clean_generations([token for _, token in rounds])
        proof('b/durable', expected, volume=True)
        check_load('durable', expected, marker)
        ssh('stop b/durable')
        ssh('volume detach b/durable db')
        ssh('volume delete b/durable db --confirm')
        ssh('volume delete b/durable archive --confirm')
        ssh('delete b/durable')
        print('RECOVERED before-complete', flush=True)

        ssh(f'new risk {shape} --host a')
        expected = proof('risk')
        for fault in ('full', 'import', 'network', 'front', 'a', 'b'):
            print('FAULT', fault, flush=True)
            action('b', 'hold')
            prefix = '' if fault in ('full', 'import', 'network') else 'interrupt '
            client.advance(f'front {prefix}migrate a/risk --to b')
            nodes['b'].until('RECEIVING')
            if fault == 'full':
                action('b', 'full')
                error = response(fault, True)
                require('no space left on device' in error.lower(), error)
                action('b', 'free')
            elif fault == 'import':
                # Occupy the destination name after placement but before import.
                action('b', 'block-import')
                response(fault, True)
            else:
                if fault == 'network':
                    action('b', 'disconnect')
                else:
                    crash(fault)
                    client.advance('disconnect')
                response(fault, True)
                if fault == 'network':
                    action('b', 'reconnect')
                    action('b', 'release')
                else:
                    # Check the surviving host independently before a full reboot.
                    if fault != 'a':
                        require('prepared' in ssh('--json list --all', 'node-a'), 'source fence missing')
                    if fault != 'b':
                        require('risk' not in ssh('--json list --all', 'node-b'), 'partial import')
                    for host in ('front', 'a', 'b', 'store'):
                        if host != fault:
                            crash(host)
                    client = start_cluster()
                ready()
            status = json.loads(ssh('migration status risk --host a'))
            require(status['phase'] == 'prepared', status)
            if fault == 'import':
                action('b', 'check-incoming ' + status['token'])
            require('fenced' in ssh('start a/risk', fail=True), status)
            require('does not exist' in ssh('inspect b/risk', fail=True), 'unexpected target')
            action('b', 'discard ' + status['token'])
            ssh(f"migration abort risk {status['token']} --confirm-destination-destroyed", 'node-a')
            ssh('start risk')
            expected = proof('risk', expected)
            print('RECOVERED', fault, flush=True)

        ssh('stop risk')
        require(ssh('lose migrate a/risk --to b', fail=True) == 'import confirmed', 'commit not reached')
        status = json.loads(ssh('migration status risk --host a'))
        receipt = json.loads(ssh('migration receipt risk --host b'))
        require(status['phase'] in ('prepared', 'completed') and receipt['phase'] == 'imported' and
                status['token'] == receipt['token'] and status['instance_id'] == receipt['source_instance_id'],
                (status, receipt))
        require('fenced' in ssh('start a/risk', fail=True), status)
        if status['phase'] == 'prepared':
            ssh(f"migration complete risk {status['token']}", 'node-a')
        ssh('migrate confirm-series a/risk')
        ssh('start b/risk')
        proof('b/risk', expected)
        ssh('delete a/risk')

        # A has more free memory. Lose its SSH reply while creating, with B
        # still eligible. The frontend must never issue a second create.
        client.advance(f'front new uncertain {shape}')
        action('a', 'lose-create')
        error = response('new uncertain', True)
        require('host: a' in error and 'not retried' in error, error)
        partial = ssh('node list', fail=True)
        require(re.search(r'(?m)^a\s+ERROR:', partial) and re.search(r'(?m)^b\s+ok', partial), partial)
        require('cannot resolve' in ssh('inspect risk', fail=True), 'unsafe short name')
        inspect('b/risk')
        require('does not exist' in ssh('inspect b/uncertain', fail=True), 'duplicate instance')
        print('SRV-PASS cluster', flush=True)
