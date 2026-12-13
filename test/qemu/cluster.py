"""Four independent QEMU guests on a private Ethernet hub, driven over SSH."""

from contextlib import ExitStack
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import time


def prepare_cluster(base, root):
    for host in ('front', 'node-a', 'node-b'):
        subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', root / host], check=True)
    hosts = [dict(name=h, address=f'node-{h}.srv.test:22', host_key=(root / f'node-{h}.pub').read_text())
             for h in ('a', 'b')]
    (root / 'front.json').write_text(json.dumps(dict(hostname='front', data_dir='/disk', listen_addr=':22',
                                                    allowed_users=['LOGIN'], hosts=hosts)))
    shutil.copy2(Path(__file__).with_name('cluster.sh'), root / 'cluster.sh')
    shutil.copy2(Path(__file__).with_name('cluster-receive.sh'), root / 'receive')
    inner = base / 'inner'
    shutil.copy2(Path(__file__).with_name('cluster-guest.sh'), inner / 'boot')
    # Incompressible shared extents make resending a base measurable on the wire.
    (inner / 'common').write_bytes(os.urandom(8 << 20))
    subprocess.run(['mkfs.ext4', '-q', '-F', '-d', inner, root / 'new.img', '48M'], check=True)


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
            node = stack.enter_context(guest(args, archive, log, 'cluster-' + host, disk=disk, link=base))
            nodes[host] = node
            return node

        def crash(host):
            proc = nodes[host].proc
            proc.kill()
            require(proc.wait(timeout=10) == -9, f'{host} did not die by SIGKILL')

        def start_cluster():
            client = boot('store')
            control = client.until('CONTROL ').split(' ', 1)[1]
            front = boot('front')
            for host in ('a', 'b'):
                boot(host)
            front.until('WAIT-CONTROL')
            front.advance(control)
            stable = front.until('srv-front stable node ID:').split()[4]
            for host in ('a', 'b'):
                nodes[host].until('WAIT-CONTROL')
                nodes[host].advance(f'{control} {stable}')
                nodes[host].until('NODE-UP')
            return client

        client = start_cluster()

        def ssh(command, host='front', fail=False):
            print(host, command, flush=True)
            client.advance(f'{host} {command}')
            return response(command, fail)

        def response(command, fail):
            err, text = json.loads(client.until('RESULT ')[7:])
            require((err != '<nil>') == fail, f'{command}: {err}: {text}')
            if command == 'network':
                require(err == 'Process exited with status 1' and 'transferring disk snapshot' in text,
                        (err, text))
            return text

        def ready():
            for attempt in range(15):
                try:
                    ssh('node list')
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
            node.until('DONE ' + command)
            return value

        def inspect(name, expected='ready'):
            vm = json.loads(ssh('--json inspect ' + name))['instance']
            require(vm['state'] == expected, vm)
            return vm

        def proof(name, previous=None, volume=False):
            logs = ssh(f'logs {name} serial')
            matches = re.findall(r'proof-(root|db) ([0-9a-f]{64}) ([0-9a-f-]{36})', logs)
            require(matches, logs)
            boot_id = matches[-1][2]
            data = {disk: digest for disk, digest, boot in matches if boot == boot_id}
            require('root' in data and ('db' in data) == volume, data)
            if previous:
                require(previous[0] == data and previous[1] != boot_id, (previous, data, boot_id))
            return data, boot_id

        def migrate(src, dst, name, policy=''):
            before = action(src, 'bytes')
            result = ssh(f'migrate {src}/{name} --to {dst} {policy}'.strip())
            sent = action(src, 'bytes') - before
            status = json.loads(ssh(f'migration status {name} --host {src}'))
            receipt = json.loads(ssh(f'migration receipt {name} --host {dst}'))
            require(status['phase'] == 'completed' and receipt['phase'] == 'imported' and
                    status['token'] == receipt['token'] and status['instance_id'] == receipt['source_instance_id'],
                    (status, receipt))
            require('migration' in ssh(f'start {src}/{name}', fail=True), 'source not fenced')
            return sent, 'transferring shared base' in result

        shape = '--guest-network host --ram 128M --cpus 1'
        ssh(f'new demo {shape} --host a')
        expected = proof('a/demo')
        ssh(f'new placement {shape}')
        inspect('b/placement')
        ssh('delete b/placement')
        first, shared = migrate('a', 'b', 'demo')
        require(shared, 'first migration must send base')
        inspect('demo')
        demo = proof('b/demo', expected)
        ssh('delete a/demo')
        ssh(f'new second {shape}')
        inspect('a/second')
        expected = proof('second')
        second, shared = migrate('a', 'b', 'second')
        print(f'SOURCE-TX first={first} second={second}', flush=True)
        require(not shared and first - second > 4 << 20, 'shared base not reused')
        proof('b/second', expected)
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
        ssh(f'new risk {shape} --host a')
        expected = proof('risk')
        for fault in ('full', 'network', 'front', 'a', 'b'):
            print('FAULT', fault, flush=True)
            action('b', 'hold')
            prefix = '' if fault in ('full', 'network') else 'interrupt '
            client.advance(f'front {prefix}migrate a/risk --to b')
            nodes['b'].until('RECEIVING')
            if fault == 'full':
                action('b', 'full')
                error = response(fault, True)
                require('no space left on device' in error.lower(), error)
                action('b', 'free')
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
