"""Four independent QEMU guests on a private Ethernet hub, driven over SSH."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import hashlib
from itertools import product
import json
from pathlib import Path
import re
import shutil
import subprocess
import time


def common_data():
    return hashlib.shake_256(b'srv-cluster').digest(8 << 20)


def prepare_cluster(base, root):
    for host in ('front', 'node-a', 'node-b'):
        subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', root / host], check=True)
    hosts = [dict(name=h, address=f'node-{h}.srv.test:22', host_key=(root / f'node-{h}.pub').read_text())
             for h in ('a', 'b')]
    (root / 'migration.json').write_text(json.dumps([hosts[1]]))
    (root / 'front.json').write_text(json.dumps(dict(hostname='front', data_dir='/disk', listen_addr=':22',
                                                    allowed_users=['LOGIN'], hosts=hosts)))
    shutil.copy2(Path(__file__).with_name('cluster.sh'), root / 'cluster.sh')
    shutil.copy2(Path(__file__).with_name('cluster-receive.sh'), root / 'receive')
    inner = base / 'inner'
    shutil.copy2(Path(__file__).with_name('cluster-guest.sh'), inner / 'boot')
    # Incompressible shared extents make resending a base measurable on the wire.
    (inner / 'common').write_bytes(common_data())
    subprocess.run(['mkfs.ext4', '-q', '-F', '-d', inner, root / 'new.img', '64M'], check=True)


def network(host, base):
    ports = ('front', 'a', 'b')
    args = []
    if host == 'store':
        for peer in ports:
            args += ['-netdev', f'stream,id={peer},server=on,addr.type=unix,addr.path={base}/{peer}.sock',
                     '-netdev', f'hubport,id=hub-{peer},hubid=0,netdev={peer}']
        args += ['-netdev', 'hubport,id=lan,hubid=0']
    else:
        args += ['-netdev', f'stream,id=lan,server=off,addr.type=unix,addr.path={base}/{host}.sock']
    mac = ('store', *ports).index(host) + 2
    return args + ['-device', f'virtio-net-pci,netdev=lan,mac=02:00:00:00:00:0{mac}']


def require(condition, detail):
    if not condition:
        raise RuntimeError(detail)


def run(base, guest, args, archive):
    bulk = common_data() * 2
    bulk_size, bulk_hash = len(bulk), hashlib.sha256(bulk).hexdigest()
    del bulk
    with ExitStack() as stack:
        nodes = {}
        boots = {}

        def boot(host):
            disk = base / host
            if not disk.exists():
                with disk.open('xb') as f:
                    f.truncate(3 << 30)
                subprocess.run(['mkfs.btrfs', '-q', disk], check=True, stdout=subprocess.DEVNULL)
            boots[host] = boots.get(host, 0) + 1
            log = base / f'{host}-{boots[host]}.log'
            # The matrix finishes and removes its LVs before the crash tests.
            extra = ()
            if host in ('a', 'b') and boots[host] == 1:
                pv = base / f'pv-{host}'
                with pv.open('xb') as f:
                    f.truncate(1 << 30)
                # Use explicit virtio devices for both disks. QEMU adds an
                # implicit if=virtio drive after explicit devices.
                extra = (disk, pv)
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
            err, text = json.loads(client.until('RESULT ')[7:])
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
            if command.startswith(('root-hash ', 'volume-hash ')):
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

        def compare_rootfs(name):
            source = action('a', 'root-hash ' + name)
            target = action('b', 'root-hash ' + name)
            require(source == target, f'{name}: rootfs differs before boot: a={source} b={target}')
            print('ROOT-MATCH', name, source, flush=True)
            return source

        def inspect(name, expected='ready', host='front'):
            vm = json.loads(ssh('--json inspect ' + name, host))['instance']
            require(vm['state'] == expected, vm)
            return vm

        def proof(name, previous=None, volume=False, host='front', root_bytes=None):
            logs = ssh(f'logs {name} serial', host)
            matches = re.findall(r'proof-(root|db) ([0-9a-f]{64}) ([0-9a-f-]{36})', logs)
            require(matches, logs)
            boot_id = matches[-1][2]
            require(f'bulk {bulk_hash} {boot_id}' in logs, logs)
            if root_bytes is not None:
                require(f'root-sectors {root_bytes // 512} {boot_id}' in logs, logs)
            data = {disk: digest for disk, digest, boot in matches if boot == boot_id}
            require('root' in data and ('db' in data) == volume, data)
            if previous:
                require(previous[0] == data and previous[1] != boot_id, (previous, data, boot_id))
                if volume:
                    require(f'boot-db {previous[1]} {boot_id}' in logs, logs)
            return data, boot_id

        def generations(result):
            return re.findall(r'pre-copy rootfs generation=(\d+) token=([0-9a-f-]{36})', result)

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
                require(result.index('pre-copy rootfs') < result.index(': prepare') < result.index('final delta'), result)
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

        # Each frontend invocation uses a new SSH session. Only the source
        # can own the timer or authenticate a sync against the staged parent.
        ssh(f'new delegated {shape} --host a')
        expected = proof('a/delegated')
        started = time.monotonic()
        prepared = ssh('migrate a/delegated --to b --prepare --sync-interval 2s --bandwidth 4MiB/s', 'delegated')
        elapsed = time.monotonic() - started
        payload = int(re.search(r'rootfs stream (\d+) bytes', prepared)[1])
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

        def online(name, expected):
            vm = inspect(name, host='node-a')
            require(not vm.get('migration_phase'), vm)
            require('does not exist' in ssh('inspect ' + name, 'node-b', fail=True), 'unexpected target')
            progress = action('a', 'probe')
            require(progress and progress[0] == expected[1], progress)
            return int(progress[1])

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

        # All runs have a warm base, one guest per host and the same writer.
        # Measure from last successful source HTTP GET to first target GET,
        # not from SSH progress messages or host-side readiness alone.
        for name, policy in [('baseline', '--cold'), ('once', '--pre-copy'),
                             ('direct', '--prepare --sync-interval 1h')]:
            ssh(f'new {name} {shape}', 'node-a')
            expected = proof(name, host='node-a')
            initial = online(name, expected)
            time.sleep(.6)
            require(online(name, expected) > initial, 'no guest writes')
            before = action('a', 'bytes')
            require(not action('b', 'probe'), 'target already responding')
            start = time.monotonic()
            last = None
            with ThreadPoolExecutor(max_workers=1) as pool:
                def cutover():
                    result = ssh(f'migrate {name} --to b {policy}', 'node-a')
                    if name == 'direct':
                        result += ssh('migrate commit direct', 'node-a')
                    return result

                future = pool.submit(cutover)
                while True:
                    source = action('a', 'probe')
                    if source:
                        require(source[0] == expected[1], source)
                        last = time.monotonic()
                    target = action('b', 'probe')
                    if target and target[0] != expected[1]:
                        require(last is not None and not source, 'missing source probe or overlapping guests')
                        break
                    if future.done():
                        future.result()
                    require(time.monotonic() - start < 90, 'guest unavailable')
                    time.sleep(.1)
                gap = time.monotonic() - last
                result = future.result()
            elapsed = time.monotonic() - start
            sent = action('a', 'bytes') - before
            require('transferring shared base' not in result and 'directly with Btrfs' in result and
                    'target start' in result and 'cutover' in result and sent > 0 and
                    'could not record cutover' not in result, result)
            events = json.loads(ssh('--json inspect ' + name, 'node-a'))['events']
            kinds = [event['type'] for event in events]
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
            require(proof(name, expected, host='node-b')[1] == target[0], target)
            check_load(name, expected, action('a', 'shutdown-load ' + name))
            final = final_bytes(result)
            if name == 'baseline':
                require(final >= bulk_size and not generations(result), result)
                cold_bytes = final
            else:
                rounds = generations(result)
                require([n for n, _ in rounds] == (['1'] if name == 'once' else ['1', '2']), result)
                require(result.index('generation=1 ') < result.index(': prepare') < result.index('final delta') and
                        ('live delta' in result) == (name == 'direct'), result)
                # Allow journal and filesystem metadata churn. Resending
                # the private payload must fail regardless of host speed.
                require(final * 2 < min(bulk_size, cold_bytes), (name, final, cold_bytes))
                clean_generations([token for _, token in rounds])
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
        ssh('volume create a/durable db --size 16M')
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
                int(re.search(r'rootfs stream (\d+) bytes', prepared)[1]) >= bulk_size + (8 << 20), prepared)
        require(proof('a/durable', volume=True) == expected, 'source restarted during full send')
        rounds += generations(ssh('migrate sync a/durable', 'router'))
        client.advance('router cut-complete migrate commit a/durable')
        rounds += generations(client.until('migration: pre-copy rootfs generation=3 '))
        require([n for n, _ in rounds] == ['1', '2', '3'], rounds)
        require(final_bytes(client.until('migration: final-stream=')) < bulk_size // 2, rounds)
        token = client.until('BEFORE-COMPLETE durable ').split()[2]
        # The source stopped and B imported, but no start RPC can yet run.
        marker = action('a', 'shutdown-load durable')
        root_hash = compare_rootfs('durable')
        volume_hashes = {}
        for image in ('db/data.img', 'db/backup.img', 'archive/data.img'):
            source = action('a', 'volume-hash ' + image)
            target = action('b', 'volume-hash ' + image)
            require(source == target, f'{image} differs before boot: a={source} b={target}')
            print('VOLUME-MATCH', image, source, flush=True)
            volume_hashes[image] = source
        action('a', 'restore-base')
        for host in ('b', 'a', 'front', 'store'):
            crash(host)
        client = start_cluster()
        ready()

        status = json.loads(ssh('migration status durable --host a'))
        receipt = json.loads(ssh('migration receipt durable --host b'))
        target = inspect('b/durable', 'stopped')
        require(status['phase'] == 'prepared' and status['target'] == 'b' and status['was_running'] and
                receipt['phase'] == 'imported' and receipt['instance_id'] == target['id'] and
                status['token'] == receipt['token'] == token and
                status['instance_id'] == receipt['source_instance_id'] == source_id, (status, receipt))
        require('fenced' in ssh('start a/durable', fail=True), status)
        require(json.loads(ssh(f'migration prepare durable b {token}', 'node-a')) == status, status)
        completed = dict(status, phase='completed')
        for _ in range(2):
            result = json.loads(ssh(f'migration complete durable {token}', 'node-a'))
            require(result == completed, result)
        require(json.loads(ssh('migration status durable --host a')) == completed, completed)
        require('fenced' in ssh('start a/durable', fail=True), completed)
        cleanup = f'migrate abort a/durable --job-id {token}'
        pending = ssh('migrate status a/durable', 'router')
        require(cleanup in pending, pending)
        # The completed VM may be deleted before its cleanup retry. The
        # journal and runner receipts must suffice without a live name lookup.
        ssh('delete a/durable')
        ssh(cleanup, 'router')
        action('a', 'source-gone ' + token)
        require('no pre-copy job' in ssh('migrate status a/durable', 'router', fail=True), 'cleanup still pending')
        require(action('b', 'root-hash durable') == root_hash, 'rootfs changed across crash')
        for image, digest in volume_hashes.items():
            require(action('b', 'volume-hash ' + image) == digest, f'{image} changed across crash')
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
