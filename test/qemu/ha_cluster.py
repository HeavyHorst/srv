"""Direct srv handoffs on two nested KVM hosts and a diskless DRBD witness."""

from contextlib import ExitStack
from datetime import datetime
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import time
from uuid import NAMESPACE_OID, uuid4, uuid5

from cluster import require


def run(base, guest, args, archive, *, bench=None):
    # Separate takeover cases: only return the lost owner under isolation.
    takeover = os.environ.get('SRV_HA_TAKEOVER', '')
    require(takeover in ('', 'a-b', 'b-a'), 'SRV_HA_TAKEOVER must be a-b or b-a')
    live_rejoin = os.environ.get('SRV_HA_LIVE') == '1'
    require(not live_rejoin or takeover, 'SRV_HA_LIVE=1 requires SRV_HA_TAKEOVER')
    live_exit = os.environ.get('SRV_HA_LIVE_EXIT', '')
    require(live_exit in ('', 'isolated', 'syncing'), 'SRV_HA_LIVE_EXIT must be isolated or syncing')
    require(not live_exit or live_rejoin, 'SRV_HA_LIVE_EXIT requires SRV_HA_LIVE=1')
    fault = os.environ.get('SRV_HA_FAULT', '')
    transport = args.ha_restore
    precopy = os.environ.get('SRV_HA_PRECOPY') == '1'
    require(not precopy or not (takeover or transport), 'precopy has its own switch scenario')
    lost_disable = takeover == 'a-b' and not live_rejoin and not fault
    live_policy = os.environ.get('SRV_HA_LIVE_POLICY') == '1'
    require(not live_policy or transport, 'SRV_HA_LIVE_POLICY=1 requires SRV_HA_RESTORE')
    require(not transport or not (takeover or live_rejoin or fault), 'restore has its own takeover scenario')
    require(fault in ('', 'partition', 'device', 'stale', 'owner-loss'), 'invalid SRV_HA_FAULT')
    require(not fault or takeover and not live_exit and live_rejoin == (fault == 'owner-loss'),
            'fault requires takeover; only owner-loss requires live rejoin')
    if transport == 'directory':
        subprocess.run(['go', 'build', '-o', base.resolve() / 'archive/reference-probe', './test/qemu/ha_reference.go'],
                       cwd=Path(__file__).resolve().parents[2], check=True,
                       env=dict(os.environ, CGO_ENABLED='0', GOOS='linux', GOARCH='amd64'))
    with ExitStack() as stack:
        nodes = {}
        logs = {}
        hosts = ('a', 'b', 'witness')

        def boot(host, epoch):
            disk = base / host
            disks = [disk]
            if host in ('a', 'b', 'restore'):
                disks.append(base / f'pv-{host}')
            if epoch == 1:
                # The pre-copy fixture uses a larger Thin pool and still
                # needs VG space for the detached Thick disk and its COW.
                pv_mib = 1664 if precopy else 1024
                data_mib = 4096
                if bench:
                    pv_mib = 1024 + 5 * (80 + bench['db_mib'])
                    data_mib += 2 * bench['db_mib']
                for path in disks:
                    with path.open('xb') as f:
                        f.truncate((512 if host == 'witness' else data_mib if path == disk else pv_mib) << 20)
                subprocess.run(['mkfs.btrfs', '-q', disk], check=True)
            log = base / f'ha-{host}-{epoch}.log'
            logs[host] = log
            # Throttle only the destination, never the running guest's source.
            limits = {}
            if bench and host == 'a' and 'candidate_write_bps' in bench:
                limits[disk] = bench['candidate_write_bps']
            if bench and host == 'b' and 'peer_write_bps' in bench:
                limits[disks[1]] = bench['peer_write_bps']
            nodes[host] = stack.enter_context(guest(args, archive, log, 'cluster-' + host,
                                                    extra_disks=disks, link=base, write_limits=limits))
            return nodes[host]

        client = boot('store', 1)
        control = client.until('CONTROL ').removeprefix('CONTROL ')

        def action(host, cmd):
            nodes[host].advance(cmd)
            nodes[host].until('DONE ' + cmd)

        # checkPowerOff checks exactly one hook effect per invocation. Count
        # invocations too: each race gets a new, disposable management journal.
        power_off = []

        def send(host, cmd, tag='admin'):
            if cmd.startswith(('check-power-off ', 'fence power-off ')):
                power_off.append(cmd)
                require(len(power_off) == 1, power_off)
            print(host, cmd, flush=True)
            client.advance(f'{tag} {host} {cmd}')

        def ssh(host, cmd, fail=False):
            send(host, cmd)
            return admin_result(fail)

        def admin_result(fail, tag='admin', timeout=200):
            if bench:
                timeout = 35 * 60 + 20
            _, received, payload = client.until('RESULT ', timeout=timeout).split(' ', 2)
            require(received == tag, (received, payload))
            error, text = json.loads(payload)
            # A dial failure, lost channel or timeout is not a start fence.
            require(error == ('Process exited with status 1' if fail else '<nil>'), (error, text))
            return text

        def query(host, cmd):
            return json.loads(ssh(host, '--json ' + cmd))

        def after_restart(host, cmd):
            for attempt in range(20):
                try:
                    return query(host, cmd)
                except RuntimeError:
                    if attempt == 19:
                        raise
                    time.sleep(1)

        def start_nodes(epoch):
            for host in hosts:
                node = boot(host, epoch)
                node.until('WAIT-CONTROL')
                node.advance(control)
            ids = [nodes[h].until('ENROLLED ').split()[1] for h in hosts]
            require(len(set(ids)) == 3, ids)
            for host in hosts:
                nodes[host].advance(' '.join(ids))
            if transport == 'directory' and epoch == 2:
                nodes['b'].until('HA-THIN-INACTIVE ')
            for host in ('a', 'b'):
                nodes[host].until('NODE-UP')
            for attempt in range(20):
                try:
                    for host in ('a', 'b'):
                        report = query(host, 'ha status')
                        require(not report['blockers'] and all(not n['resources'] for n in report['nodes']), report)
                    return ids
                except RuntimeError:
                    if attempt == 19:
                        raise
                    time.sleep(1)

        ids = start_nodes(1)
        ssh('witness', 'list', fail=True)
        store_id = None
        for host in ('a', 'b'):
            action(host, 'shared-store')
            initialized = ssh(host, 'backup init --store shared')
            matches = re.findall(r'\b[0-9a-f-]{36}\b', initialized)
            require(len(matches) == 1 and store_id in (None, matches[0]), initialized)
            store_id = matches[0]
            action(host, 'disk-only-store ' + store_id)

        identities, resources, macs, ledgers = {}, {}, {}, {}

        def inspect(host, name, state):
            vm = query(host, 'inspect ' + name)['instance']
            require(vm['state'] == state and (vm['firecracker_pid'] > 1) == (state == 'ready'), vm)
            identity = tuple(vm[k] for k in ('id', 'network_cidr', 'guest_ip', 'guest_network', 'created_by_user'))
            require(identities.setdefault(name, identity) == identity, vm)
            return vm

        def ledger_digest(name):
            return hashlib.sha256(''.join(x + '\n' for x in ledgers[name]).encode()).hexdigest()

        def thin_reference(host):
            inspect(host, 'alpha', 'stopped')
            action(host, 'ha-thin-pair ' + resources['alpha'])
            action(host, 'ha-thin-foreign ' + resources['alpha'])
            error = ssh(host, 'start alpha', fail=True)
            require('unexpected HA LV identity or snapshot relationship' in error, error)
            inspect(host, 'alpha', 'stopped')
            action(host, 'ha-thin-clean ' + resources['alpha'])
            print('PASS ha-thin-reference', host, resources['alpha'], flush=True)

        def proof(host, name):
            inspect(host, name, 'ready')
            logs = ssh(host, f'logs {name} serial')
            acks = re.findall(r'HA-ACK ([0-9a-f-]{36}) ([0-9a-f:]{17}) ([0-9a-f]{64}) ([0-9a-f]{64})', logs)
            require(acks, logs)
            boot_id, mac, root, db = acks[-1]
            ledger = ledgers.setdefault(name, [])
            require(boot_id not in ledger and macs.setdefault(name, mac) == mac, acks)
            ledger.append(boot_id)
            digest = ledger_digest(name)
            require(root == db == digest, (host, name, ledger, acks))
            if transport:
                require(re.findall(r'HA-SQL ([0-9a-f]{64})', logs)[-1:] == [digest], logs)
            print('HA-LEDGER', host, name, ledger, digest, flush=True)
            return logs

        def change(host, name, cmd, generation, race=False):
            request = str(uuid4())
            command = f'--json ha {cmd} --request-id {request}'
            if race:
                send(host, 'lose ' + command, 'switch')
                action(host, f'ha-marker {name} HA-STOP {ledgers[name][-1]}')
                send(host, 'start ' + name, 'start')
                # The competing command waits for the instance lock. Either
                # channel may deliver its result first after the release.
                replies = {}
                for _ in range(2):
                    _, tag, data = client.until('RESULT ', timeout=200).split(' ', 2)
                    replies[tag] = json.loads(data)
                require(replies.get('switch') == ['<nil>', 'reply lost'] and
                        replies['start'][0] == 'Process exited with status 1' and 'HA' in replies['start'][1], replies)
            else:
                receipt = json.loads(ssh(host, command))
            op = query(host, 'ha operation ' + request)
            if race:
                receipt = json.loads(ssh(host, command))
            require(receipt == op and op['operation_id'] == request and op['action'] == cmd.split()[0] and
                    op['name'] == name and op['instance_id'] == identities[name][0] and
                    op['phase'] == 'completed' and op['generation'] == generation and
                    resources.setdefault(name, op['resource_id']) == op['resource_id'], op)

        def owned(owner, name, generation):
            status = query(owner, 'ha status ' + name)
            require(status['phase'] == 'owned' and status['generation'] == generation and
                    status['owner'] == owner and status['resource_id'] == resources[name], status)
            return status

        def binding(status):
            # Compare persistent state across retries, not sampling times or live DRBD counters.
            return {k: v for k, v in status.items() if k != 'health'}

        def placement(owners):
            report = query('a', 'ha status')
            require(not report['blockers'] and not report.get('warnings'), report)
            for host in ('a', 'b'):
                action(host, 'ha-metrics')
            for node in report['nodes']:
                expected = {'srv-' + resources[vm]: 'Primary' if owner == node['host'] else 'Secondary'
                            for vm, owner in owners.items()}
                require({r['name']: r['role'] for r in node['resources']} == expected, node)
                for resource in node['resources']:
                    volumes = resource['volumes']
                    disk = 'Diskless' if node['host'] == 'witness' else 'UpToDate'
                    count = 4 if precopy and resource['name'] == 'srv-' + resources.get('alpha', '') else 2
                    require({v['number'] for v in volumes} == set(range(count)) and
                            all(v['quorum'] == 'yes' and v['disk'] == disk for v in volumes), node)

        def backup_id(output):
            match = re.search(r'backup-id: (\S+)', output)
            require(match, output)
            return match[1]

        def backup(host):
            return backup_id(ssh(host, 'backup create alpha --store shared --wait'))

        def read_ledgers(host, name, probes=None, *, candidate=False):
            cmd = ('ha-read-candidate ' if candidate else 'ha-restore-stream ' if probes else 'ha-restore ') + name
            nodes[host].advance(cmd)
            actual = []
            for i in range(2):
                actual.append(nodes[host].until('HA-RESTORED ').split()[1])
                if probes:
                    digest = nodes[host].until('HA-STREAM-RESTORED ').split()[1]
                    require(digest == probes[i], (name, i, digest, probes))
            nodes[host].until('DONE ' + cmd)
            return actual

        def restored_ledgers(host, name, saved, probes=None):
            actual = read_ledgers(host, name, probes)
            require(actual == [saved, saved], (host, name, actual, saved))

        def compare_replicas(name):
            digests = []
            command = 'ha-compare ' + resources[name]
            for host in ('a', 'b'):
                nodes[host].advance(command)
                for volume in range(2):
                    digest = nodes[host].until(f'HA-COMPARE {volume} ').split()[-1]
                    require(re.fullmatch('[0-9a-f]{64}', digest), digest)
                    digests.append(digest)
                nodes[host].until('DONE ' + command)
            require(digests[:2] == digests[2:], (name, digests))

        def check_detached_hashes(host, cmd, expected):
            nodes[host].advance(cmd)
            actual = read_disk_hashes(nodes[host], cmd, expected)
            require(actual == expected, (host, cmd, actual, expected))

        def check_detached(host, name, expected):
            volumes = query(host, 'volume list ' + name)
            require(len(volumes) == 3 and {v['id']: (v['size_bytes'], v['attached']) for v in volumes} ==
                    {'db': (16 << 20, True), 'archive': (32 << 20, False), 'scratch': (24 << 20, False)}, volumes)
            check_detached_hashes(host, 'ha-detached ' + name, expected)

        def check_return(host, name, stale=None, *, probes=None, detached=None):
            status = query(host, 'ha status ' + name)
            require(status['phase'] == 'unbound', status)
            if detached:
                check_detached(host, name, detached)
            ssh(host, 'start ' + name)
            proof(host, name)
            if probes:
                require(stream_marker(host, 'after') == probes, 'local restart lost acknowledged writes')
            ssh(host, 'stop ' + name)
            inspect(host, name, 'stopped')
            expected = ledger_digest(name)
            saved = backup_id(ssh(host, f'backup create {name} --store shared --wait'))
            require(not stale or saved != stale[0], saved)

            # Never boot the import. Read both journals on scratch copies,
            # not on the returned disks or the retained DRBD volumes.
            for backup in ([stale[0], saved] if stale else [saved]):
                ssh(host, f'backup restore {backup} livecopy --storage btrfs --store shared --wait')
                vm = query(host, 'inspect livecopy')['instance']
                # Only the older cut was made under HA. A fresh backup after
                # disable preserves the ordinary VM's host network mode.
                network = 'host' if backup == saved else 'external-only'
                require(vm['state'] == 'stopped' and vm['firecracker_pid'] == 0 and not vm.get('ha') and
                        vm['guest_network'] == network and vm['id'] != identities[name][0] and
                        vm['guest_ip'] != identities[name][2], vm)
                actual = read_ledgers(host, 'livecopy', probes)
                matches = actual == [expected, expected]
                if backup != saved:
                    # A valid but stale restore must not authorize purge.
                    require(not matches and actual == [stale[1], stale[1]], (backup, actual, expected))
                    compare_replicas(name)
                else:
                    require(matches, (backup, actual, expected))
                if detached:
                    check_detached(host, 'livecopy', detached)
                ssh(host, 'volume detach livecopy db')
                ssh(host, 'volume delete livecopy db --confirm')
                if detached:
                    for extra in detached:
                        ssh(host, f'volume delete livecopy {extra} --confirm')
                ssh(host, 'delete livecopy')
            inspect(host, name, 'stopped')

        def check_restore(host):
            saved = ledger_digest('alpha')
            second = backup(host)
            rows = query(host, 'backup list alpha --store shared')['backups']
            expected = {first, second} if takeover else {first, second, live_id}
            require(first != second and len(rows) == len(expected) and {row['id'] for row in rows} == expected and
                    all(row['series_id'] == identities['alpha'][0] and row['source_bytes'] == 96 << 20
                        for row in rows), rows)
            ssh(host, f'backup restore {second} recovered --storage btrfs --store shared --wait')
            restored = inspect(host, 'recovered', 'stopped')
            require(restored['guest_network'] == 'external-only' and restored['id'] != identities['alpha'][0] and
                    restored['guest_ip'] != identities['alpha'][2], restored)
            restored_ledgers(host, 'recovered', saved)
            return second

        def fenced(host, name):
            error = ssh(host, 'start ' + name, fail=True)
            require('HA' in error, error)
            inspect(host, name, 'stopped')

        def rejoin(source, target, generation, second):
            generations = {'alpha': generation + 1, 'beta': generation}

            def paths(op, vm):
                for peer in (target, 'witness'):
                    action(peer, f'ha-filter {op} srv-{resources[vm]} {source}')

            def check_power(power):
                for vm in generations:
                    paths('-C', vm)
                asset = 'rack-' + source
                obs = json.loads(ssh(target, f'fence -blocked check-{power} {asset}'))
                require(obs['asset'] == asset and obs['power'] == power and obs['replication_paths_blocked'] and
                        (power == 'on' or obs['restart_inhibited']), obs)

            writer = ledgers['alpha'][-1]
            pid = inspect(target, 'alpha', 'ready')['firecracker_pid']

            def progress(previous):
                action(target, f'ha-marker alpha HA-TX {writer} {previous + 1} committed')
                logs = ssh(target, 'logs alpha serial')
                counts = re.findall(rf'HA-TX {writer} (\d+) committed', logs)
                require(counts and int(counts[-1]) > previous, logs)
                require(inspect(target, 'alpha', 'ready')['firecracker_pid'] == pid, pid)
                print('HA-TX', target, writer, pid, counts[-1], flush=True)
                return int(counts[-1])

            inventory = query(target, 'ha rejoin --inventory')
            require(len(inventory) == len(generations) and
                    {op['name']: op['generation'] for op in inventory} == generations, inventory)
            for op in inventory:
                vm = op['name']
                require(op['source'] == target and op['target'] == source and op['resource_id'] == resources[vm] and
                        op['phase'] == 'completed' and op['step'] == 'owned', op)
                if vm != 'alpha':
                    inspect(target, vm, 'stopped')
                paths('-I', vm)
            check_power('off')
            before = progress(0)
            require(nodes[source].proc.poll() == -9 and power_off == ['check-power-off rack-' + source], power_off)
            node = boot(source, 2)
            node.until('WAIT-CONTROL')
            during = progress(before)
            node.advance(control)
            enrolled = node.until('ENROLLED ').split()[1]
            require(enrolled == ids[hosts.index(source)], enrolled)
            node.advance(' '.join(ids) + ' maintenance')
            node.until('NODE-UP')
            after_restart(source, 'ha status alpha')
            action(source, 'ha-isolated')
            check_power('on')
            error = ssh(source, 'start alpha', fail=True)
            require('HA maintenance' in error, error)
            require(inspect(target, 'alpha', 'ready')['firecracker_pid'] == pid, pid)
            if live_rejoin:
                action(target, 'ha-no-repromotion')
            # Stopped mode must still refuse a running owner before reservation.
            stopped = str(uuid4())
            error = ssh(target, f'ha rejoin alpha --generation {generation + 1} --request-id {stopped}', fail=True)
            require('stop the HA owner before rejoin' in error, error)
            for host in (target, source):
                require('no rows' in ssh(host, 'ha operation ' + stopped, fail=True), stopped)
            action(source, 'ha-isolated')
            paths('-C', 'alpha')
            confirmed = progress(during)

            def drain(confirmed):
                ssh(target, 'stop alpha')
                inspect(target, 'alpha', 'stopped')
                logs = ssh(target, 'logs alpha serial')
                drained = re.findall(rf'HA-DRAIN {writer} (\d+) committed', logs)
                require(len(drained) == 1 and int(drained[0]) >= confirmed, logs)
                # Each cumulative ACK covers exactly the boot-bound prefix 1..n.
                digest = hashlib.sha256()
                for seq in range(1, int(drained[0]) + 1):
                    digest.update(f'{writer} {seq}\n'.encode())
                print('HA-DRAIN', target, writer, drained[0], digest.hexdigest(), flush=True)
                return digest.hexdigest()

            def live_status(host, request, step, replication=None):
                status = query(host, 'ha status alpha')
                require(status['owner'] == target and status['operation_id'] == request and
                        status['live_rejoin'] is True and status['step'] == step and
                        status['generation'] == generations['alpha'], status)
                if replication:
                    require(status['rejoin_status'] == 'syncing' and len(status['volumes']) == 2 and
                            status['volumes'][0]['replication'] == replication and
                            status['health']['volumes'] == status['volumes'] and
                            'wrong_direction' not in status['health']['issues'] and
                            'without_progress_seconds' in status['volumes'][0], status)

            def replay_reserved(live_cmd, checkpoint):
                # Roll back only the owner DB. The returning runner is already
                # connecting or standby; neither state authorizes a new connect.
                action(source, 'ha-watch-connect')
                action(target, 'ha-rollback-reserved')
                reserved = after_restart(target, operation)
                require(reserved == dict(checkpoint, phase='recovery_required', step='reserved'), reserved)
                action('witness', 'ha-stale-boot ' + resources['alpha'])
                error = ssh(target, live_cmd, fail=True)
                require('unconfirmed rejoin boot' in error, error)
                require(query(target, operation) == reserved, reserved)
                action('witness', 'ha-good-boot ' + resources['alpha'])
                replay = query(target, live_cmd)
                require(replay['phase'] in phases and replay == dict(checkpoint, phase=replay['phase']), replay)
                require(query(target, operation) == replay and query(target, live_cmd) == replay, replay)
                action(source, 'ha-no-connect')
                action(target, f'ha-live-identity {pid}')

            if not live_rejoin:
                expected = drain(confirmed)
            else:
                action(source, 'ha-watch-connect')
            mode = ' --live' if live_rejoin else ''
            stale = ssh(target, f'ha rejoin alpha --generation {generation} --request-id {uuid4()}{mode}', fail=True)
            require('stale' in stale or 'generation' in stale, stale)
            owned(target, 'alpha', generation + 1)

            previous = query(source, 'ha status alpha')
            require(previous['generation'] == generation and previous['resource_id'] == resources['alpha'], previous)
            if lost_disable:
                job = interrupted_disable['operation_id']
                require(previous['phase'] == 'recovery_required' and previous['operation_id'] == job, previous)
                resumed_job = query(source, 'ha operation ' + job)
                require(resumed_job == dict(interrupted_disable, phase='recovery_required'), resumed_job)
            else:
                require(previous['phase'] == 'owned', previous)
            for vm, current in generations.items():
                action(source, 'ha-snapshot-' + vm)
                request = str(uuid4())
                prefix = f'ha rejoin {vm} --generation {current} --request-id '
                running = live_rejoin and vm == 'alpha'
                cmd = prefix + request + (' --live' if running else '')
                operation = 'ha operation ' + request
                if vm == 'beta':
                    action(source, 'ha-diverge ' + resources[vm])
                    require('equality not proven' in ssh(target, cmd, fail=True), cmd)
                    require(query(target, operation)['step'] == 'reserved', cmd)
                    paths('-C', vm)
                    action(source, 'ha-repair ' + resources[vm])
                    # Lose the first admin response after the isolated commit.
                    require(ssh(target, 'lose --json ' + cmd) == 'reply lost', cmd)
                    isolated = query(target, operation)
                else:
                    if running:
                        action(target, 'ha-live-snapshot ' + resources[vm])
                    isolated = query(target, cmd)
                    require(isolated == query(target, operation), isolated)
                phases = ('running', 'recovery_required') if running else ('running',)
                require(isolated['phase'] in phases and isolated['step'] == 'isolated' and
                        isolated.get('live_rejoin', False) is running and
                        isolated['operation_id'] == request and isolated['action'] == 'rejoin' and
                        isolated['name'] == vm and isolated['instance_id'] == identities[vm][0] and
                        isolated['generation'] == current and isolated['resource_id'] == resources[vm], isolated)
                require(query(source, operation) == isolated, isolated)
                if not running:
                    fenced(target, vm)
                error = ssh(source, 'start ' + vm, fail=True)
                require('HA maintenance' in error, error)
                paths('-C', vm)
                checkpoint = isolated
                if running:
                    require(set(isolated) == {'operation_id', 'instance_id', 'name', 'source', 'target',
                                              'resource_id', 'generation', 'phase', 'step', 'action', 'live_rejoin'},
                            isolated)
                    # Lose even the reservation row, keeping the runner fence.
                    action(target, 'ha-rollback-pre-live')
                    require(after_restart(target, 'ha status alpha')['phase'] == 'owned', request)
                    require('no rows' in ssh(target, operation, fail=True), request)
                    require(query(target, cmd) == isolated, isolated)
                    action(target, f'ha-live-identity {pid}')
                    live_status(target, request, 'isolated')
                    refused_live(target, 'does not grant local ownership')
                    require(query(target, operation) == isolated, isolated)
                    fresh = str(uuid4())
                    ssh(target, prefix + request, fail=True)
                    ssh(target, prefix + fresh + ' --live', fail=True)
                    for host in (target, source):
                        require('no rows' in ssh(host, 'ha operation ' + fresh, fail=True), fresh)
                    if live_exit == 'isolated':
                        expected = drain(progress(confirmed))
                        fenced(target, vm)
                        error = ssh(target, cmd + ' --connect', fail=True)
                        require('running HA owner' in error or '--live --stopped' in error, error)
                        require(query(target, operation) == isolated, isolated)
                        cmd += ' --stopped'
                        ssh(target, cmd + ' --connect', fail=True)
                        action(target, 'ha-claim-data srv-' + resources[vm])
                        ssh(target, cmd, fail=True)
                        require(query(target, operation) == isolated, isolated)
                        action(target, 'ha-release-data')
                        action('witness', 'ha-stale-boot ' + resources[vm])
                        ssh(target, cmd, fail=True)
                        require(query(target, operation) == isolated, isolated)
                        action('witness', 'ha-good-boot ' + resources[vm])
                        require(query(target, cmd) == isolated and query(target, cmd) == isolated, isolated)
                        # Recover the original start from the owner receipt even
                        # though the guest is gone and both journals are stale.
                        action(source, 'ha-rollback-alpha')
                        require(binding(after_restart(source, 'ha status alpha')) == binding(previous), previous)
                        action(target, 'ha-rollback-pre-live')
                        require(after_restart(target, 'ha status alpha')['phase'] == 'owned', request)
                        require('no rows' in ssh(target, operation, fail=True), request)
                        inspect(target, vm, 'stopped')
                        ssh(target, prefix + fresh + ' --live --stopped', fail=True)
                        require(query(target, cmd) == isolated, isolated)
                        for host in (target, source):
                            require(query(host, operation) == isolated, isolated)
                        paths('-C', vm)
                    # Replay with ports open. Only explicit --connect may leave StandAlone.
                    paths('-D', vm)
                    require(query(target, cmd) == isolated, isolated)
                    resource = 'srv-' + resources[vm]
                    # Leave time for the service restart, drain and link interruption.
                    rate = '512K' if live_exit == 'isolated' else '128K'
                    action(source, f'ha-live-ready {resource} {hosts.index(target)} {rate}')
                    live_cmd = cmd
                    cmd += ' --connect'
                if running and live_exit != 'isolated':
                    pressure = not live_exit and not fault
                    if pressure:
                        # The returning host must refuse a new data link, even
                        # though the owner and witness can authorize the boot.
                        action(source, 'ha-pressure vg')
                        error = ssh(target, cmd, fail=True)
                        require(f'rejoin-link on node {hosts.index(source)}' in error, error)
                        action(source, f'ha-data-isolated {resource} {hosts.index(target)}')
                        confirmed = progress(progress(confirmed))
                        action(source, 'ha-relieve')
                    checkpoint = query(target, cmd)
                    require(checkpoint['phase'] in phases and
                            checkpoint == dict(isolated, phase=checkpoint['phase'], step='connecting'), checkpoint)
                    action(source, f'ha-syncing {resource} SyncTarget')
                    action(target, f'ha-syncing {resource} SyncSource')
                    if pressure:
                        # A new allocation fence must not stop existing DRBD I/O.
                        action(source, 'ha-pressure vg')
                        confirmed = progress(progress(confirmed))
                        require(query(target, cmd) == checkpoint, checkpoint)
                    live_status(target, request, 'connecting', 'SyncSource')
                    live_status(source, request, 'isolated', 'SyncTarget')
                    if pressure:
                        action(source, 'ha-relieve')
                        print('PASS HA resync pressure', target, source, flush=True)
                    refused_live(target, 'does not grant local ownership')
                    require(query(target, operation) == checkpoint, checkpoint)
                    confirmed = progress(confirmed)
                    if fault == 'owner-loss':
                        action(source, f'ha-syncing {resource} SyncTarget')
                        nodes[target].proc.kill()
                        require(nodes[target].proc.wait(timeout=10) == -9, 'new owner still running')
                        for attempt in range(2):
                            if attempt:
                                action(source, 'kill-source')
                                action(source, 'restart-source')
                            action(source, f'ha-incomplete {resource} {hosts.index(target)}')
                            pending = after_restart(source, operation)
                            require(pending['step'] == 'isolated' and pending['phase'] in phases, pending)
                            for command in ('start alpha', f'ha takeover alpha --prepare --generation {current} --request-id {fresh}'):
                                require('HA maintenance' in ssh(source, command, fail=True), command)
                        action(source, 'ha-refuse-resume ' + resources['alpha'])
                        action(source, f'ha-incomplete {resource} {hosts.index(target)}')
                        return
                    replay_reserved(live_cmd, checkpoint)
                    confirmed = progress(confirmed)
                    action(target, f'ha-syncing {resource} SyncSource')
                    action(source, f'ha-syncing {resource} SyncTarget')
                    paths('-C', 'beta')
                elif not running and vm == 'alpha':
                    # Lose the returning runner's standby reply before either
                    # controller can commit it. Keep DRBD and runner state live.
                    action(source, 'ha-cut-standby ' + resources[vm])
                    paths('-D', vm)
                    send(target, cmd, 'abandon')
                    action(source, 'ha-check-standby ' + request)
                action(target, 'kill-source')
                action(target, 'restart-source')
                interrupted = after_restart(target, operation)
                require(interrupted == dict(checkpoint, phase='recovery_required'), interrupted)
                if not running or live_exit == 'isolated':
                    fenced(target, vm)
                if running:
                    if live_exit != 'isolated':
                        confirmed = progress(confirmed)
                    ssh(target, prefix + request, fail=True)
                    ssh(target, prefix + fresh + ' --live --connect', fail=True)
                    require(query(target, operation) == interrupted, interrupted)
                    if live_exit == 'isolated':
                        # Hold the first RPC after the kernel accepted the data
                        # connect. The witness boot must be checked again.
                        action(source, 'ha-pause-data')
                        send(target, cmd)
                        action(source, 'ha-wait-data')
                        action('witness', 'ha-stale-boot ' + resources[vm])
                        action(source, 'ha-release-connect')
                        error = admin_result(fail=True)
                        require('unconfirmed rejoin boot' in error, error)
                        action(source, f'ha-only-connect {resource} {hosts.index(target)}')
                        require(query(target, operation)['step'] == 'connecting', request)
                        action('witness', 'ha-good-boot ' + resources[vm])
                        action(source, 'ha-trace-connect')
                    elif live_exit == 'syncing':
                        action(source, f'ha-syncing {resource} SyncTarget')
                        expected = drain(confirmed)
                        action(source, f'ha-syncing {resource} SyncTarget')
                        error = ssh(target, live_cmd + ' --stopped', fail=True)
                        require('already connecting' in error, error)
                        require(query(target, operation) == interrupted, interrupted)
                        fenced(target, vm)
                        # Restore the running-era reservation after drain. Only
                        # the returning runner remembers the connect grant.
                        action(source, 'ha-watch-connect')
                        action(target, 'ha-rollback-reserved')
                        reserved = after_restart(target, operation)
                        require(reserved == dict(interrupted, step='reserved'), reserved)
                        inspect(target, vm, 'stopped')
                        restored = query(target, live_cmd + ' --stopped')
                        require(restored['phase'] in phases and restored == dict(checkpoint, phase=restored['phase']) and
                                query(target, operation) == restored, restored)
                        action(source, 'ha-no-connect')
                        fenced(target, vm)
                        # Drop only the returning data link. The same --connect
                        # must restore it without a guest restart or manual connect.
                        action(source, f'ha-live-disconnect {resource} {hosts.index(target)}')
                        fenced(target, vm)
                        error = ssh(source, 'start ' + vm, fail=True)
                        require('HA maintenance' in error, error)
                        action(source, 'ha-trace-connect')
                        resumed = query(target, cmd)
                        action(source, f'ha-only-connect {resource} {hosts.index(target)}')
                        require(resumed['phase'] in phases and resumed == dict(checkpoint, phase=resumed['phase']),
                                resumed)
                        action(source, f'ha-syncing {resource} SyncTarget')
                        action(target, f'ha-syncing {resource} SyncSource')
                        fenced(target, vm)
                        # A missing owner endpoint cannot be repaired from the
                        # returning node. Only an explicit owner connect helps.
                        action(target, f'ha-live-disconnect {resource} {hosts.index(source)}')
                        action(source, 'ha-watch-connect')
                        error = ssh(target, cmd, fail=True)
                        require('manual' in error, error)
                        action(source, 'ha-no-connect')
                        action(target, f'ha-manual-connect {resource} {hosts.index(source)}')
                        action(source, f'ha-syncing {resource} SyncTarget')
                        action(target, 'ha-snapshot-connecting')
                    # Bitmap recovery can cover much more than the guest's 8 MiB.
                    action(source, f'ha-live-unthrottle {resource} {hosts.index(target)}')
                elif vm == 'alpha':
                    action(source, 'ha-rollback-alpha')
                    restored = after_restart(source, 'ha status alpha')
                    require(binding(restored) == binding(previous), restored)
                    require('no rows' in ssh(source, operation, fail=True), request)
                    require(query(target, operation) == interrupted, interrupted)
                else:
                    paths('-C', vm)
                    paths('-D', vm)
                    # Lose the second connect. Neither a stale witness nor a
                    # stale owner receipt may allow another connect attempt.
                    action(source, 'ha-cut-connect')
                    ssh(target, cmd, fail=True)
                    action(source, 'ha-rollback-beta')
                    require(after_restart(source, 'ha status beta')['phase'] == 'standby', vm)
                    require('no rows' in ssh(source, operation, fail=True), request)
                    for host in ('witness', target):
                        action(host, 'ha-stale-boot ' + resources[vm])
                        require('unconfirmed rejoin boot' in ssh(target, cmd, fail=True), host)
                        action(host, 'ha-good-boot ' + resources[vm])
                    action(source, 'ha-check-connect')
                    fenced(target, vm)
                    action(target, 'ha-snapshot-beta')

                def finish_live():
                    receipt = query(target, cmd)
                    deadline = time.monotonic() + 90
                    while receipt['phase'] in phases:
                        require(receipt == dict(isolated, phase=receipt['phase'], step='connecting') and
                                time.monotonic() < deadline, receipt)
                        time.sleep(.5)
                        receipt = query(target, cmd)
                    return receipt

                receipt = finish_live() if running else query(target, cmd)
                require(receipt == dict(isolated, phase='completed', step='owned') and
                        receipt == query(target, operation), receipt)
                if running:
                    require(query(source, operation) == dict(receipt, step='standby'), receipt)
                    if live_exit == 'isolated':
                        action(source, f'ha-only-connect {resource} 2')
                    elif live_exit == 'syncing':
                        # Lose the coordinator's standby result, retaining both
                        # runner receipts. Repair only the path lost since then.
                        action(target, 'ha-rollback-connecting')
                        require(after_restart(target, operation) == interrupted, interrupted)
                        fenced(target, vm)
                        missing = hosts.index(target) if takeover == 'a-b' else 2
                        action(source, f'ha-live-disconnect {resource} {missing}')
                        action(source, 'ha-trace-connect')
                        require(finish_live() == receipt, receipt)
                        action(source, f'ha-only-connect {resource} {missing}')
                        inspect(target, vm, 'stopped')
                    else:
                        replay_reserved(live_cmd, checkpoint)
                    require(query(target, cmd) == receipt and query(target, operation) == receipt, receipt)
                    if not live_exit:
                        action(target, f'ha-live-identity {pid}')
                        expected = drain(progress(confirmed))
                    else:
                        inspect(target, vm, 'stopped')
                    # Once stopped, the guest's state can no longer mask a mode mismatch.
                    ssh(target, prefix + request, fail=True)
                if vm == 'beta':
                    # Replay a lost owner receipt with only the runner ahead.
                    action(target, 'ha-rollback-beta')
                    require(after_restart(target, operation) == interrupted, request)
                    fenced(target, vm)
                    require(query(target, cmd) == receipt, receipt)
                peer = query(source, operation)
                require(peer == dict(receipt, step='standby'), peer)
                owner = owned(target, vm, current)
                standby = query(source, 'ha status ' + vm)
                require(standby['phase'] == 'standby' and standby['generation'] == current and
                        standby['owner'] == target and standby['resource_id'] == resources[vm], standby)
                if lost_disable and vm == 'alpha':
                    closed = query(source, 'ha operation ' + job)
                    require(closed == dict(interrupted_disable, phase='aborted', step='aborted'), closed)

                # A fresh ID on this same maintenance boot must not reserve
                # either journal, even if the runner would reject it later.
                fresh = str(uuid4())
                ssh(target, prefix + fresh, fail=True)
                for host, status, op in ((target, owner, receipt), (source, standby, peer)):
                    require(status['operation_id'] == request and binding(query(host, 'ha status ' + vm)) == binding(status), status)
                    require(query(host, operation) == op, op)
                    require('no rows' in ssh(host, 'ha operation ' + fresh, fail=True), fresh)
                require(query(target, cmd) == receipt, receipt)

            action(source, 'ha-resume')
            after_restart(source, 'list')
            fenced(source, 'alpha')
            # Roll back to a completed owner, not the interrupted disable
            # already replayed above. Only the former reports role conflicts.
            action(source, 'ha-rollback-owner' if lost_disable else 'ha-rollback-alpha')
            stale_owner = after_restart(source, 'ha status alpha')
            require(stale_owner['phase'] == 'owned' and stale_owner['generation'] == generation, stale_owner)
            require({'role_conflict', 'receipt_conflict'} <= set(stale_owner['health']['issues']), stale_owner)
            # The whole DB rolled back. Beta kept its generation but lost its rejoin receipt.
            stale_peer = query(source, 'ha status beta')
            require(stale_peer['generation'] == generation and stale_peer['phase'] == 'standby'
                    and stale_peer['health']['issues'] == ['receipt_conflict'], stale_peer)
            action(source, 'ha-metrics role_conflict:1 receipt_conflict:2')
            fenced(source, 'alpha')
            action(source, 'ha-current-db')
            require(after_restart(source, 'ha status alpha')['phase'] == 'standby', source)
            placement({'alpha': target, 'beta': target})
            stale = ssh(target, f'ha switch alpha --to {source} --generation {generation} --request-id {uuid4()}',
                        fail=True)
            require('generation' in stale or 'HA binding' in stale, stale)
            if live_rejoin and not live_exit:
                for node in (target, source):
                    action(node, 'ha-pressure vg')
                    error = ssh(target, f'ha switch alpha --to {source} --generation {generation + 1} '
                                        f'--request-id {uuid4()}', fail=True)
                    reason = 'vg needs' if node == target else f'switch-preflight node {hosts.index(source)}'
                    require(reason in error, error)
                    owned(target, 'alpha', generation + 1)
                    action(node, 'ha-relieve')
            change(target, 'alpha', f'switch alpha --to {source} --generation {generation + 1}', generation + 2)
            owned(source, 'alpha', generation + 2)
            fenced(target, 'alpha')
            placement({'alpha': source, 'beta': target})
            for vm, owner in (('alpha', source), ('beta', target)):
                inspect(owner, vm, 'stopped')
                compare_replicas(vm)
            action(source, 'disk-only-store ' + store_id)
            third = backup(source)
            rows = query(source, 'backup list alpha --store shared')['backups']
            require(len(rows) == 3 and {row['id'] for row in rows} == {first, second, third} and
                    all(row['series_id'] == identities['alpha'][0] for row in rows), rows)
            for host, vm in ((source, 'alpha'), (target, 'beta')):
                ssh(host, 'start ' + vm)
                logs = proof(host, vm)
                if vm == 'alpha':
                    marker = f'HA-READBACK {ledgers[vm][-1]} {expected} {expected}'
                    require(marker in logs, logs)
                    print(marker, flush=True)
                    # After rejoin and handback, the old owner must be able to
                    # capture and restore a new cut in the original series.
                    live_backup(host, generation + 2)

        def lose_owner(source, target, name, generation):
            cmd = 'ha takeover ' + name
            asset = 'rack-' + source
            prepare = f'{cmd} --prepare --generation {generation} --request-id '
            candidates = {str(uuid4()), str(uuid4())}
            for candidate in candidates:
                send(target, '--json ' + prepare + candidate, candidate)
            winners = []
            for _ in range(2):
                _, tag, payload = client.until('RESULT ', timeout=200).split(' ', 2)
                error, text = json.loads(payload)
                require(tag in candidates, tag)
                if error == '<nil>':
                    winners.append(tag)
                    prepared = json.loads(text)
                else:
                    require(error == 'Process exited with status 1' and
                            ('instance_busy' in text or 'conflicting HA operation' in text), payload)
            require(len(winners) == 1, winners)
            request = winners[0]
            other, = candidates - {request}
            require('no rows' in ssh(target, 'ha operation ' + other, fail=True), other)
            require(prepared['operation_id'] == request and query(target, prepare + request) == prepared, prepared)
            require(prepared['asset'] == asset and prepared['phase'] == 'awaiting_proof' and
                    prepared['step'] == 'prepared' and prepared['generation'] == generation and
                    not prepared['inventory_complete'] and name in prepared['known_guests'], prepared)
            ssh(source, f'ha switch {name} --to {target} --generation {generation} --request-id {uuid4()}', fail=True)
            if lost_disable:
                status = query(source, 'ha status ' + name)
                job = interrupted_disable['operation_id']
                require(status['operation_id'] == job and status['phase'] == 'running' and
                        query(source, 'ha operation ' + job) == interrupted_disable, status)
            else:
                owned(source, name, generation)
            if takeover:
                inspect(source, name, 'ready')
            if fault == 'partition':
                # Both nodes still see the witness. Only the primary can see
                # the writes acknowledged after the direct link went down.
                action('witness', 'ha-history-gap srv-' + resources[name])
                action(source, f'ha-live-disconnect srv-{resources[name]} {hosts.index(target)}')
                writer = ledgers[name][-1]
                counts = re.findall(rf'HA-TX {writer} (\d+) committed', ssh(source, f'logs {name} serial'))
                require(counts, writer)
                action(source, f'ha-marker {name} HA-TX {writer} {int(counts[-1]) + 2} committed')
            ssh(target, 'check-power-off ' + asset)
            nodes[source].proc.kill()
            require(nodes[source].proc.wait(timeout=10) == -9, 'owner still running')

            # An admin rejection while DRBD still sees the owner proves nothing.
            # Wait for a successful management challenge on this same request.
            binding = f'{asset} {name} {request}'
            if fault == 'partition':
                # Wait until the witness also detects the crash. A rejection
                # while the previous owner still appears connected is vacuous.
                action('witness', f'ha-owner-absent srv-{resources[name]} {hosts.index(source)}')
                for attempt in range(2):
                    if attempt:
                        action('witness', 'ha-sync')
                        nodes['witness'].proc.kill()
                        require(nodes['witness'].proc.wait(timeout=10) == -9, 'witness still running')
                        witness = boot('witness', 2)
                        witness.until('WAIT-CONTROL')
                        witness.advance(control)
                        require(witness.until('ENROLLED ').split()[1] == ids[2], ids)
                        witness.advance(' '.join(ids))
                        action('witness', 'ha-sync')
                        for retry in range(20):
                            report = query(target, 'ha status')['nodes'][2]
                            if not report.get('error'):
                                break
                            time.sleep(1)
                        require(not report.get('error') and not report['resources'], report)
                    status = query(target, 'ha status ' + name)
                    require(status['takeover_status'] in ('stale_disk', 'history_missing') and
                            status['generation'] == generation and status['step'] == 'prepared', status)
                    send(target, f'check-takeover {binding} {generation}')
                    _, tag, payload = client.until('RESULT ').split(' ', 2)
                    require(tag == 'admin' and json.loads(payload)[0] == 'challenge: Process exited with status 1', payload)
                    ssh(target, 'start ' + name, fail=True)
                print('PASS ha-cluster', takeover + '-partition', flush=True)
                return
            for attempt in range(60):
                send(target, f'ready-off {binding} {generation}')
                _, tag, payload = client.until('RESULT ').split(' ', 2)
                error, text = json.loads(payload)
                require(tag == 'admin', tag)
                if error == '<nil>':
                    break
                require(error == 'challenge: Process exited with status 1' and attempt < 59, error)
                time.sleep(1)
            ssh(target, f'{cmd} --challenge {request}', fail=True)
            checked = {'step': 'proof_checked'}
            result = json.loads(ssh(target, 'fence confirm ' + binding))
            require(result == checked, result)
            receipt = query(target, 'ha operation ' + request)
            require(receipt['step'] == 'proof_checked' and receipt['phase'] == 'awaiting_proof' and
                    receipt['generation'] == generation, receipt)
            result = json.loads(ssh(target, f'replay-off {binding} {generation}'))
            require(result == checked and query(target, 'ha operation ' + request) == receipt, result)
            status = query(target, 'ha status ' + name)
            require(status['phase'] == 'awaiting_proof' and status['takeover_status'] == 'fresh_proof_required' and
                    status['generation'] == generation and status['operation_id'] == request, status)
            if generation == 1:
                # A fresh standby has no materialized instance yet.
                require(status['state'] == 'not_materialized', status)
                ssh(target, 'start ' + name, fail=True)
                error = ssh(target, 'inspect ' + name, fail=True)
                require('does not exist' in error, error)
            else:
                fenced(target, name)
            if transport:
                require(json.loads(ssh(target, 'fence takeover ' + binding)) == {'step': 'owned'}, binding)
                owned(target, name, generation + 1)
                return
            if not takeover:
                cancelled = query(target, f'{cmd} --cancel {request}')
                require(cancelled['phase'] == 'failed' and cancelled['generation'] == generation, cancelled)
                standby = query(target, 'ha status ' + name)
                require(standby['phase'] == 'standby' and standby['owner'] == source and
                        standby['generation'] == generation, standby)
                return

            ssh(target, f'{cmd} --takeover-challenge {request}', fail=True)
            # A restart must invalidate even an unused, unexpired proof.
            started = time.monotonic()
            ssh(target, f'save-proof {binding} {generation}')
            action(target, 'kill-source')
            action(target, 'restart-source')
            require(after_restart(target, 'ha operation ' + request) == receipt, receipt)
            ssh(target, f'submit-proof {binding} {generation}', fail=True)
            require(time.monotonic() - started < 30, 'proof expired before restart check')
            # Confirmation consumes the challenge before re-reading the local
            # DRBD inventory. Crash there, before the promotion intent exists.
            ssh(target, f'save-proof {binding} {generation}')
            action(target, 'ha-cut-inventory srv-' + resources[name])
            send(target, f'submit-proof {binding} {generation}', 'abandon')
            action(target, 'ha-check-inventory-cut')
            action(target, 'restart-source')
            require(after_restart(target, 'ha operation ' + request) == receipt, receipt)
            for _ in range(2):
                ssh(target, f'{cmd} --reconcile {request}', fail=True)
                require(query(target, 'ha operation ' + request) == receipt, receipt)
            for invalid in ('wrong-asset', 'restart-allowed', 'old-observation'):
                ssh(target, f'{invalid} {binding} {generation}', fail=True)
                require(query(target, 'ha operation ' + request) == receipt, invalid)
            # Change only the data disk or witness runner between challenge
            # and confirmation, while the signed proof is still fresh.
            send(target, f'hold-takeover {binding} {generation}')
            client.until('PROOF-READY ' + request)
            if fault == 'device':
                action(target, 'ha-detach-data srv-' + resources[name])
            elif fault == 'stale':
                action(target, 'ha-outdate-data srv-' + resources[name])
                action(target, 'ha-check-stale srv-' + resources[name])
            else:
                action('witness', 'ha-runner-offline')
            client.advance('resume-proof')
            admin_result(fail=True)
            require(query(target, 'ha operation ' + request) == receipt, receipt)
            ssh(target, 'start ' + name, fail=True)
            if fault in ('device', 'stale'):
                status = query(target, 'ha status ' + name)
                expected = 'stale_disk' if fault == 'stale' else 'history_missing'
                require(status['takeover_status'] == expected, status)
                if fault == 'stale':
                    action(target, 'ha-check-stale srv-' + resources[name])
                print('PASS ha-cluster', takeover + '-' + fault, flush=True)
                return
            action('witness', 'ha-runner-online')
            promote = 'fence takeover ' + binding
            reconcile = f'{cmd} --reconcile {request}'
            # Both directions exercise both boundaries in the stopped/live matrix.
            cut = 'ha-cut-after' if live_rejoin else 'ha-cut-before'
            action(target, f'{cut} {resources[name]}')
            send(target, promote, 'abandon')
            action(target, 'ha-cut-stopped')
            action(target, 'ha-check-cut ' + request)
            action(target, 'kill-source')
            action(target, 'restart-source')
            interrupted = after_restart(target, 'ha operation ' + request)
            require(interrupted['phase'] == 'recovery_required' and interrupted['step'] == 'promoting' and
                    interrupted['operation_id'] == request and interrupted['generation'] == generation + 1 and
                    interrupted['resource_id'] == resources[name], interrupted)
            fenced(target, name)
            if cut == 'ha-cut-before':
                for _ in range(2):
                    ssh(target, reconcile, fail=True)
                    require(query(target, 'ha operation ' + request) == interrupted, interrupted)
                    fenced(target, name)
                result = json.loads(ssh(target, promote))
                require(result == {'step': 'owned'}, result)
            completed = query(target, reconcile)
            inspect(target, name, 'stopped')
            require(query(target, reconcile) == completed, completed)
            if cut == 'ha-cut-after':
                action(target, 'ha-no-repromotion')
            receipt = query(target, 'ha operation ' + request)
            require(receipt == completed and receipt['operation_id'] == request and receipt['action'] == 'takeover' and
                    receipt['instance_id'] == identities[name][0] and receipt['resource_id'] == resources[name] and
                    receipt['phase'] == 'completed' and receipt['step'] == 'owned' and
                    receipt['generation'] == generation + 1, receipt)
            status = owned(target, name, generation + 1)
            require(status['takeover_status'] == 'rejoin_pending' and status['operation_id'] == request, status)
            inspect(target, name, 'stopped')
            ssh(target, f'{cmd} --cancel {request}', fail=True)
            second = check_restore(target)
            # Ownership is durable, but does not itself request a guest boot.
            action(target, 'kill-source')
            action(target, 'restart-source')
            require(after_restart(target, reconcile) == completed and query(target, reconcile) == completed, completed)
            inspect(target, name, 'stopped')
            send(target, 'start ' + name, 'abandon')
            command = 'ha-cut-guest ' + name
            nodes[target].advance(command)
            _, boot_id, pid = nodes[target].until('HA-GUEST-CUT ').split()
            nodes[target].until('DONE ' + command)
            pid = int(pid)
            action(target, 'restart-source')
            require(after_restart(target, 'ha operation ' + request) == completed, completed)
            for _ in range(2):
                require(query(target, reconcile) == completed, completed)
                vm = query(target, 'inspect ' + name)['instance']
                require(vm['firecracker_pid'] == pid and vm['state'] == 'awaiting-guest', vm)
            # HA sweeps only reconcile runtime. Resume the pending nonce check
            # explicitly and prove it did not launch a second Firecracker.
            ssh(target, 'start ' + name)
            proof(target, name)
            require(ledgers[name][-1] == boot_id, ledgers[name])
            require(inspect(target, name, 'ready')['firecracker_pid'] == pid, pid)
            action(target, 'kill-source')
            action(target, 'restart-source')
            require(after_restart(target, reconcile) == completed and query(target, reconcile) == completed, completed)
            require(inspect(target, name, 'ready')['firecracker_pid'] == pid, pid)
            # The serial tail can already consist entirely of transactions.
            boots = re.findall(r'HA-(?:ACK|TX) ([0-9a-f-]{36}) ', ssh(target, f'logs {name} serial'))
            require(boots and boots[-1] == boot_id, boots)
            rejoin(source, target, generation, second)
            scenario = fault or live_exit or ('live' if live_rejoin else 'stopped')
            print('PASS ha-cluster', takeover + '-' + scenario, flush=True)

        scheduler_log = {}

        def wait_log(host, marker):
            deadline = time.monotonic() + 180
            while marker.encode() not in logs[host].read_bytes()[scheduler_log.get(host, 0):]:
                if time.monotonic() >= deadline:
                    raise RuntimeError(f'{host} did not report {marker}')
                time.sleep(1)

        def scheduled(host, slot, *, drill_due=False, newer_manual=False):
            # The manifest can become visible before the restore drill finishes.
            # A newer manual cut preserves slot coverage but cannot authorize retention.
            problem = 'latest backup has a missing or conflicting policy' if newer_manual else None
            wait_log(host, f'msg="scheduled backup deferred" instance=alpha reason="{problem}"' if problem else
                     f'msg="HA backup maintenance completed" instance=alpha slot={slot}')
            rows = query(host, 'backup schedule')['instances']
            row = next(r for r in rows if r['name'] == 'alpha')
            require(row.get('job_id') and 'last_restore_test' in row and row.get('problem') == problem, row)
            if drill_due:
                checked = datetime.fromisoformat(row['last_restore_test'].replace('Z', '+00:00'))
                require(slot <= checked.timestamp() < slot + 3600, row)
            result = backup_id(ssh(host, 'backup watch ' + row['job_id']))
            backups = query(host, 'backup list alpha --store shared')['backups']
            matches = [r for r in backups if r.get('slot') == slot]
            require(len(matches) == 1 and matches[0]['id'] == result and
                    matches[0]['series_id'] == identities['alpha'][0], matches)
            return result

        def read_disk_hashes(node, cmd, keys):
            result = {}
            for _ in keys:
                _, key, size, digest = node.until('HA-DISK ').split()
                require(re.fullmatch('[0-9a-f]{64}', digest), digest)
                result[key] = (int(size), digest)
            node.until('DONE ' + cmd)
            require(set(result) == set(keys), result)
            return result

        def disks(host, command):
            cmd = 'ha-disks ' + command
            nodes[host].advance(cmd)
            return read_disk_hashes(nodes[host], cmd, ('root', 'db', 'archive'))

        def live_capture(host, peer, generation, cmd):
            node = nodes[host]
            pid = inspect(host, 'alpha', 'ready')['firecracker_pid']
            node.advance(cmd)
            for fault in ('reader', 'lost-thaw'):
                node.until('HA-CAPTURE-BLOCKED ' + fault)
                error = ssh(host, f'ha switch alpha --to {peer} --generation {generation} --request-id {uuid4()}', fail=True)
                require('backup-check' in error, error)
                owned(host, 'alpha', generation)
                require(inspect(host, 'alpha', 'ready')['firecracker_pid'] == pid, fault)
                node.advance()
            node.until('HA-CAPTURE-STOP ' + ledgers['alpha'][-1])
            ssh(host, 'stop alpha')
            inspect(host, 'alpha', 'stopped')
            ssh(host, 'start alpha')
            proof(host, 'alpha')
            pid = inspect(host, 'alpha', 'ready')['firecracker_pid']
            node.advance()
            node.until('DONE ' + cmd)
            action(host, 'ha-capture-crashes ' + store_id)
            owned(host, 'alpha', generation)
            require(inspect(host, 'alpha', 'ready')['firecracker_pid'] == pid, 'capture changed guest')

        probe = 'backup create alpha --store shared --freeze --wait'

        def manifests(host):
            rows = query(host, 'backup list alpha --store shared')['backups']
            slots = [row['slot'] for row in rows if row.get('slot')]
            result = {row['id']: row for row in rows}
            require(len(result) == len(rows) and len(set(slots)) == len(slots), rows)
            return result

        def refused_live(host, reason):
            before = manifests(host)
            pid = inspect(host, 'alpha', 'ready')['firecracker_pid']
            action(host, 'ha-witness-store ' + store_id)
            error = ssh(host, probe, fail=True)
            require(reason in error, error)
            action(host, 'ha-probe-clean')
            action(host, 'disk-only-store ' + store_id)
            require(manifests(host) == before and inspect(host, 'alpha', 'ready')['firecracker_pid'] == pid, error)

        def stream_marker(host, stage, previous=None):
            cmd = 'ha-stream-' + stage
            nodes[host].advance(cmd)
            _, boot_id, root, db = nodes[host].until('HA-STREAM ').split()
            nodes[host].until('DONE ' + cmd)
            require(boot_id == ledgers['alpha'][-1] and all(re.fullmatch('[0-9a-f]{64}', d) for d in (root, db)),
                    (boot_id, root, db))
            print('HA-STREAM', stage, boot_id, root, db, flush=True)
            if previous is not None:
                require(root != previous[0] and db != previous[1], (stage, previous, root, db))
            return root, db

        disable = 'ha disable alpha --pool local --generation 1'

        def precopy_request(host, cmd):
            # A scheduled backup can acquire the VM lock just after start.
            # Retry only this pre-admission refusal, with the same request ID.
            deadline = time.monotonic() + 45
            while True:
                try:
                    return query(host, cmd)
                except RuntimeError as exc:
                    if exc.args != (('Process exited with status 1', 'instance_busy\n'),) or time.monotonic() >= deadline:
                        raise
                    time.sleep(1)

        def reserve_precopy(cmd, *, options='', host='a', generation=1):
            job = str(uuid4())
            prepare = f'{cmd} --pre-copy{options} --request-id {job}'
            receipt = precopy_request(host, prepare)
            require(receipt['operation_id'] == job and receipt['phase'] == 'running' and
                    receipt['action'] == 'precopy-' + cmd.split()[1] and receipt['generation'] == generation and
                    receipt['instance_id'] == identities['alpha'][0] and
                    receipt['step'] == 'preparing' and receipt['round'] == 0, receipt)
            if receipt['action'] == 'precopy-disable':
                require(receipt['resource_id'] == resources['alpha'], receipt)
            require(query(host, prepare) == receipt, receipt)
            return receipt

        def check_prepared(receipt, pid):
            require(inspect('a', 'alpha', 'ready')['firecracker_pid'] == pid, receipt)
            action('a', f'ha-live-identity {pid}')
            for host in ('a', 'b'):
                status = query(host, 'ha status alpha')
                require(status['operation_id'] == receipt['operation_id'] and status['owner'] == 'unknown' and
                        status['resource_id'] == receipt['resource_id'] and status['phase'] == 'running', status)

        def sync_enable(receipt, pid):
            job = receipt['operation_id']
            root = '@rootfs:' + receipt['instance_id']
            sizes = {root: 80 << 20, 'db': 16 << 20, 'archive': 32 << 20, 'scratch': 24 << 20}
            probes = stream_marker('a', 'before')
            for current, update in enumerate((None, 'random', 'zero', None)):
                if update:
                    action('a', 'ha-disks-' + update)
                if update == 'random':
                    # Real fsynced overwrites on the mounted Btrfs-backed root
                    # and Thin db. No guest writer runs between rounds.
                    stream_marker('a', 'before', probes)
                request = str(uuid4())
                cmd = f'ha sync {job} --round {current} --request-id {request}'
                send('a', '--json ' + cmd)
                result = json.loads(admin_result(False, timeout=620))
                require(all(result[k] == receipt[k] for k in ('operation_id', 'instance_id', 'resource_id',
                                                             'action', 'phase', 'generation')) and
                        result['step'] == 'prepared' and result['round'] == current + 1 and
                        re.fullmatch('[0-9a-f]{64}', result['digest']), result)
                stats = {d['id']: d for d in result['disks']}
                require(len(result['disks']) == len(sizes) and stats.keys() == sizes.keys(), result)
                for key, d in stats.items():
                    read, written = d['read_bytes'], d['written_bytes']
                    require(0 <= written == d['verified_bytes'] <= read <= sizes[key] and
                            read % (4 << 20) == written % (4 << 20) == 0, d)
                    if not current:
                        require(written == sizes[key], d)
                    elif key in ('archive', 'scratch'):
                        require(written == (4 << 20 if update else 0), d)
                        require(read == (sizes[key] if key == 'archive' else written), d)
                    elif update == 'random':
                        require(written > 0 and (key != root or read < sizes[key]), d)
                    elif not update:
                        require(read == 0, d)
                if current:
                    require((result['digest'] != receipt['digest']) == bool(update), result)
                print('HA-PRECOPY', current + 1, stats, flush=True)
                sectors = [str(stats[key]['verified_bytes'] // 512) for key in (root, 'archive', 'db', 'scratch')]
                action('a', ' '.join(['ha-disks-verify', result['resource_id'], *sectors]))
                if not current:
                    action('a', 'ha-inventory-lost-hold ' + result['resource_id'])
                require(query('a', cmd) == result, result)
                # Neither a fresh ID at the old round nor a reused ID at the
                # next round may start another copy.
                ssh('a', f'ha sync {job} --round {current} --request-id {uuid4()}', fail=True)
                ssh('a', f'ha sync {job} --round {current + 1} --request-id {request}', fail=True)
                require(query('a', 'ha operation ' + job) == result, result)
                check_prepared(result, pid)
                receipt = result
            return receipt

        def abort_automatic(job, current, pid):
            cmd = f'ha abort {job} --round {current} --request-id {uuid4()}'
            aborted = query('a', cmd)
            require(aborted['phase'] == 'aborted' and aborted['round'] == current and
                    aborted['operation_id'] == job and query('a', cmd) == aborted, aborted)
            require(inspect('a', 'alpha', 'ready')['firecracker_pid'] == pid, aborted)
            action('a', f'ha-live-identity {pid}')
            require(query('a', 'ha status alpha')['phase'] == 'unbound', aborted)
            report = query('a', 'ha status')
            require(len(report['nodes']) == 3 and all(not n['resources'] for n in report['nodes']), report)
            for host in ('a', 'b'):
                action(host, 'ha-round-clean')

        def interrupted_enable():
            vm = inspect('a', 'alpha', 'ready')
            action('a', 'ha-snapshot-pre-live')
            for host in ('a', 'b'):
                action(host, 'ha-live-before ' + vm['guest_ip'].split('/')[0])
            for cut in ('allocate', 'peer-allocate', 'resync', 'copy', 'lost'):
                if cut == 'lost':
                    action('b', 'ha-snapshot-pre-sync')
                job = str(uuid4())
                receipt = query('a', f'ha enable alpha --to b --pre-copy --sync-interval 1m --request-id {job}')
                host = 'b' if cut == 'peer-allocate' else 'a'
                action(host, 'ha-round-' + cut.removeprefix('peer-') + ' ' + receipt['resource_id'])
                if cut == 'lost':
                    action('a', 'restart-source')
                    status = after_restart('a', 'ha operation ' + job)
                    require(status['phase'] == 'recovery_required' and status['step'] == 'dirty' and
                            status['round'] == 0, status)
                    ssh('a', f'ha sync {job} --round 0 --request-id {uuid4()}', fail=True)
                    # Only the peer loses its SQLite reservation. Its runner
                    # still owns the exact target, allowing teardown only.
                    action('b', 'ha-rollback-pre-sync')
                    after_restart('b', 'ha status')
                    require('no rows' in ssh('b', 'ha operation ' + job, fail=True), job)
                abort_automatic(job, 0, vm['firecracker_pid'])
                print('PASS automatic enable interruption', cut, flush=True)

        def pressure_round(host, generation, *, enable, during=False):
            vm = inspect(host, 'alpha', 'ready')
            cmd = 'ha enable alpha --to b' if enable else f'ha disable alpha --pool local --generation {generation}'
            receipt = reserve_precopy(cmd, host=host, generation=generation)
            job = receipt['operation_id']
            current = 0
            if enable and not during:
                # First place all four disks, then lose space between rounds.
                send(host, f'--json ha sync {job} --round 0 --request-id {uuid4()}')
                prepared = json.loads(admin_result(False, timeout=620))
                current = prepared['round']
                require(current == 1 and prepared['step'] == 'prepared', prepared)
            before = stream_marker(host, 'before')
            attempt = str(uuid4())
            sync = f'ha sync {job} --round {current} --request-id {attempt}'
            if during:
                # Enable rechecks both hosts after the runner verifies the copy.
                # Return monitors the local snapshots until the final probe.
                pressed = host
                send(host, sync)
                resource = receipt['resource_id']
                action(host, f'ha-pause-enable {resource}' if enable else f'ha-pause-disable {resource} {job}')
                try:
                    before = stream_marker(host, 'before', before)
                finally:
                    action(host, 'ha-resume-copy')
                error = admin_result(True, timeout=620)
                reason = 'HA round check node 0' if enable else 'HA snapshot set or cleanup not confirmed'
                action(host, ('ha-verified-copy ' if enable else 'ha-dirty-return ') + attempt)
            else:
                pressed = 'b' if host == 'a' else 'a'
                action(pressed, 'ha-pressure thin')
                error = ssh(host, sync, fail=True)
                reason = 'HA round check node 1' if enable else 'HA peer replication capacity unconfirmed'
            require(reason in error, error)
            failed = query(host, 'ha operation ' + job)
            child = query(host, 'ha operation ' + attempt)
            for op in (failed, child):
                require(op['phase'] == 'recovery_required' and op['round'] == current and
                        op['step'] == ('copying' if enable and not during else 'dirty') and
                        (current or not op.get('digest')), op)
            ssh(host, sync, fail=True)
            require(query(host, 'ha operation ' + job) == failed and query(host, 'ha operation ' + attempt) == child, child)
            changed = stream_marker(host, 'before', before)
            abort = f'ha abort {job} --round {current} --request-id {uuid4()}'
            aborted = query(host, abort)
            require(aborted['phase'] == 'aborted' and query(host, abort) == aborted, aborted)
            require(query(host, 'ha operation ' + attempt) == dict(child, phase='aborted', step='aborted'), child)
            action(pressed, 'ha-relieve')
            require(inspect(host, 'alpha', 'ready')['firecracker_pid'] == vm['firecracker_pid'], vm)
            require(stream_marker(host, 'after') == changed, job)
            if enable:
                for data_host in ('a', 'b'):
                    action(data_host, 'ha-round-clean')
            else:
                action(host, 'ha-return-clean ' + job)
                owned(host, 'alpha', generation)
            print('PASS HA pressure', cmd, host, pressed, 'during' if during else 'before', flush=True)

        def scheduled_enable():
            pid = inspect('a', 'alpha', 'ready')['firecracker_pid']
            job = str(uuid4())
            cmd = f'ha enable alpha --to b --pre-copy --sync-interval 8s --max-downtime 1ms --request-id {job}'
            receipt = query('a', cmd)
            ssh('a', cmd.replace('8s', '9s'), fail=True)
            deadline = time.monotonic() + 620
            saved = None
            while time.monotonic() < deadline:
                status = query('a', 'ha operation ' + job)
                require(status['phase'] == 'running', status)
                if status['step'] == 'prepared' and status['round'] == 1 and not saved:
                    action('a', 'ha-snapshot-prepared')
                    saved = status
                if status['step'] == 'prepared' and status['round'] >= 2:
                    break
                time.sleep(1)
            else:
                raise RuntimeError(status)
            require(saved and status['downtime'].startswith('over budget:'), status)
            action('a', 'ha-round-interval ' + job)
            for host in ('a', 'b'):
                action(host, 'ha-round-held ' + hashlib.sha256(f"{receipt['resource_id']}/{job}".encode()).hexdigest())
            action('a', 'ha-break-index ' + receipt['resource_id'])
            while time.monotonic() < deadline:
                failed = query('a', 'ha operation ' + job)
                if failed['phase'] == 'recovery_required':
                    break
                time.sleep(1)
            else:
                raise RuntimeError(failed)
            current = status['round']
            require(failed['step'] == 'dirty' and failed['round'] == current, failed)
            ssh('a', f'ha sync {job} --round {current} --request-id {uuid4()}', fail=True)
            # Roll back only source SQLite. Both the later confirmed generation
            # and the dirty attempt remain on the independent runner.
            action('a', 'ha-rollback-prepared')
            restored = after_restart('a', 'ha operation ' + job)
            require(restored == {**saved, 'phase': 'recovery_required'}, restored)
            ssh('a', f'ha sync {job} --round 1 --request-id {uuid4()}', fail=True)
            abort_automatic(job, 1, pid)
            print('PASS scheduled enable, downtime budget and dirty rollback recovery', flush=True)

        def precopy_control(*, enable, end=None):
            pid = inspect('a', 'alpha', 'ready')['firecracker_pid']
            if enable:
                cmd = 'ha enable alpha --to b'
                plan_cmd = 'ha plan alpha --to b --pre-copy'
                action('a', 'ha-claim-detached')
                blocked = query('a', plan_cmd)
                require(blocked['blockers'] == ['precopy_preflight_failed'], blocked)
                refused = str(uuid4())
                ssh('a', f'{cmd} --pre-copy --request-id {refused}', fail=True)
                require('no rows' in ssh('a', 'ha operation ' + refused, fail=True), refused)
                action('a', 'ha-release-data')
                plan = query('a', plan_cmd)
                require(plan['pre_copy'] is True and not plan['blockers'] and
                        sorted(v['size_bytes'] for v in plan['volumes']) == [16 << 20, 24 << 20, 32 << 20, 80 << 20], plan)
            else:
                cmd = disable
            receipt = reserve_precopy(cmd, options=' --max-downtime 1ms' if enable else '')
            job = receipt['operation_id']
            ssh('a', f'{cmd} --pre-copy --request-id {uuid4()}', fail=True)
            require(query('a', 'ha operation ' + job) == receipt, receipt)
            # Neither direction may commit before the first confirmed sync.
            attempt = str(uuid4())
            blocked = f'ha commit {job} --round 0 --request-id {attempt}'
            error = ssh('a', blocked, fail=True)
            refusal = query('a', 'ha operation ' + attempt)
            require(refusal['phase'] == 'blocked' and refusal['action'] == 'precopy-commit' and
                    refusal['round'] == 0, refusal)
            require(ssh('a', blocked, fail=True) == error and
                    query('a', 'ha operation ' + attempt) == refusal, blocked)
            ssh('a', f'ha abort {job} --round 0 --request-id {attempt}', fail=True)
            ssh('a', f'ha sync {job} --round 1 --request-id {uuid4()}', fail=True)
            require(query('a', 'ha operation ' + job) == receipt, receipt)
            if enable:
                reserved = receipt
                action('a', 'ha-snapshot-pre-sync')
                receipt = sync_enable(receipt, pid)
                # Even an already over-budget job must measure a fresh round.
                # Replaying the refusal must not run yet another one.
                current = receipt['round']
                blocked = f'ha commit {job} --round {current} --request-id {uuid4()}'
                error = ssh('a', blocked, fail=True)
                receipt = query('a', 'ha operation ' + job)
                require(receipt['step'] == 'prepared' and receipt['round'] == current + 1 and
                        receipt['downtime'].startswith('over budget:'), (error, receipt))
                require(ssh('a', blocked, fail=True) == error, blocked)
            current = receipt['round']
            ssh('a', f'ha abort {job} --round {current + 1} --request-id {uuid4()}', fail=True)
            require(query('a', 'ha operation ' + job) == receipt, receipt)
            if enable:
                check_prepared(receipt, pid)
                # Lose even the first placement in SQLite. The runner still
                # owns the latest verified set; only teardown may use it.
                action('a', 'ha-rollback-pre-sync')
                receipt = after_restart('a', 'ha operation ' + job)
                require(receipt == {**reserved, 'phase': 'recovery_required'}, receipt)
                ssh('a', f'ha sync {job} --round 0 --request-id {uuid4()}', fail=True)
                ssh('a', f'ha abort {job} --round {current} --request-id {uuid4()}', fail=True)
                current = receipt['round']
                action('a', f'ha-live-identity {pid}')
            else:
                ssh('a', f'ha switch alpha --to b --generation 1 --request-id {uuid4()}', fail=True)
            require(inspect('a', 'alpha', 'ready')['firecracker_pid'] == pid, job)
            if end:
                # Stop takes priority, but must not release the preparation.
                if end == 'kill':
                    action('a', f'ha-kill-alpha {pid}')
                else:
                    ssh('a', 'stop alpha')
                inspect('a', 'alpha', 'stopped')
                fenced('a', 'alpha')
                ssh('a', 'volume create alpha extra --size 16M', fail=True)
                ssh('a', f'{cmd} --request-id {uuid4()}', fail=True)
                require(query('a', 'ha operation ' + job) == receipt, receipt)

            abort = f'ha abort {job} --round {current} --request-id {uuid4()}'
            aborted = query('a', abort)
            require(aborted['operation_id'] == job and aborted['phase'] == 'aborted', aborted)
            require(precopy_request('a', abort) == aborted, aborted)
            if enable:
                require(query('a', 'ha status alpha')['phase'] == 'unbound', aborted)
                report = query('a', 'ha status')
                require(len(report['nodes']) == 3 and all(not n['resources'] for n in report['nodes']), report)
                for host in ('a', 'b'):
                    action(host, 'ha-round-clean')
                print('PASS prepared rollback before placement and stop fencing', flush=True)
            else:
                owned('a', 'alpha', 1)
            if end:
                inspect('a', 'alpha', 'stopped')
                if not enable:
                    ssh('a', 'start alpha')
                    proof('a', 'alpha')
            else:
                require(inspect('a', 'alpha', 'ready')['firecracker_pid'] == pid, job)
            return refusal

        def handover(host, generation, *, enable, detached=None):
            ssh(host, 'start alpha')
            proof(host, 'alpha')
            vm = inspect(host, 'alpha', 'ready')
            action(host, 'ha-live-before ' + vm['guest_ip'].split('/')[0])
            cmd = 'ha enable alpha --to b' if enable else f'ha disable alpha --pool local --generation {generation}'
            if not enable:
                # A blocked commit on a is a real, source-only receipt. After
                # switching to b its UUID is free locally but not on the peer.
                collision = peer_refusal['operation_id']
                lookup = 'ha operation ' + collision
                require('no rows' in ssh(host, lookup, fail=True), collision)
                ssh(host, f'{cmd} --pre-copy --request-id {collision}', fail=True)
                require('no rows' in ssh(host, lookup, fail=True) and query('a', lookup) == peer_refusal, collision)
                require(inspect(host, 'alpha', 'ready')['firecracker_pid'] == vm['firecracker_pid'], collision)
            receipt = reserve_precopy(cmd, host=host, generation=generation)
            job = receipt['operation_id']
            probes = stream_marker(host, 'before')
            sync = f'ha sync {job} --round 0 --request-id {uuid4()}'
            started = time.monotonic()
            send(host, '--json ' + sync)
            prepared = json.loads(admin_result(False, timeout=620))
            elapsed = time.monotonic() - started
            require(prepared['operation_id'] == job and prepared['step'] == 'prepared' and
                    prepared['round'] == 1 and query(host, sync) == prepared, prepared)
            ssh(host, f'ha commit {job} --round 0 --request-id {uuid4()}', fail=True)
            require(query(host, 'ha operation ' + job) == prepared, prepared)
            # Make the first cut stale on both disks. Leave a full copy interval
            # for convergence even when the reverse path scans every block.
            probes = stream_marker(host, 'before', probes)
            time.sleep(elapsed)
            require(inspect(host, 'alpha', 'ready')['firecracker_pid'] == vm['firecracker_pid'], vm)
            # Deliberately collide with the runner's abort ID. Only the action
            # distinguishes the peer's durable disable decision from an abort.
            commit_id = uuid4() if enable else uuid5(NAMESPACE_OID, 'ha-abort:' + job)
            commit = f'ha commit {job} --round 1 --request-id {commit_id}'
            action(host, f"ha-commit-{cmd.split()[1]} {receipt['resource_id']}")
            if enable:
                # The runner sealed the final copy before SQLite lost its receipt.
                action(host, 'ha-lose-progress -1')
                send(host, '--json ' + commit)
                error = admin_result(True, timeout=620)
                require('lost HA progress -1' in error, error)
                nodes[host].advance('ha-final-readback')
                sealed = json.loads(nodes[host].until('HA-FINAL ').split(' ', 1)[1])
                # Keep the full post-cut hashes outside the guest before replay:
                # stopped disable later overwrites these same source LVs.
                detached = read_disk_hashes(nodes[host], 'ha-final-readback', ('archive', 'scratch'))
                require(detached['archive'][0] == 32 << 20 and detached['scratch'][0] == 24 << 20, detached)
                stats = {d['id']: d for d in sealed['Final']['Data']['disks']}
                require(sealed['Parent'] == str(commit_id) and stats['db']['read_bytes'] == 16 << 20, sealed)
                for disk, mib in (('archive', 32), ('scratch', 4)):
                    d = stats[disk]
                    require(d['read_bytes'] == mib << 20 and d['written_bytes'] == d['verified_bytes'] == 4 << 20, d)
                print('HA-FINAL', stats, flush=True)
                action(host, 'ha-keep-progress')
                pending = query(host, 'ha operation ' + job)
                require(pending['phase'] == 'recovery_required' and pending['step'] == 'finalizing' and
                        pending['round'] == 2, pending)
                for _ in range(2):
                    action(host, 'kill-source')
                    action(host, 'restart-source')
                    require(after_restart(host, 'ha operation ' + job) == pending, pending)
                    abort_id = str(uuid4())
                    ssh(host, f'ha abort {job} --round 2 --request-id {abort_id}', fail=True)
                    require('no rows' in ssh(host, 'ha operation ' + abort_id, fail=True), abort_id)
                    ssh(host, f'ha commit {job} --round 1 --request-id {uuid4()}', fail=True)
                    require(query(host, 'ha operation ' + job) == pending, pending)
                    fenced(host, 'alpha')
            else:
                # Reuse one stopped handover. Each retry must replay the last
                # durable success, then reach the next source checkpoint.
                steps = ('decision', 'reserve', 'restore', 'demote', 'down-a', 'down-b', 'down-witness',
                         'retire-witness', 'retire-a', 'retire-b', 'finish')
                for n, step in enumerate(steps):
                    action(host, f'ha-lose-progress {n}')
                    send(host, '--json ' + commit)
                    error = admin_result(True, timeout=620)
                    require(f'lost HA progress {n}' in error, (step, error))
                    pending = query(host, 'ha operation ' + job)
                    require(pending['phase'] == 'recovery_required' and
                            pending['step'] == ('verified' if n == 0 else 'committing') and
                            pending['round'] == 2, pending)
                    inspect(host, 'alpha', 'stopped')
                    if n == 0:
                        # The peer is bound, but source SQLite still says verified.
                        # Refuse abort before recording even its request ID.
                        abort_id = str(uuid4())
                        abort = f'ha abort {job} --round 2 --request-id {abort_id}'
                        for _ in range(2):
                            action(host, 'kill-source')
                            action(host, 'restart-source')
                            require(after_restart(host, 'ha operation ' + job) == pending, pending)
                            ssh(host, f'ha commit {job} --round 1 --request-id {uuid4()}', fail=True)
                            error = ssh(host, abort, fail=True)
                            require('HA' in error, error)
                            require(query(host, 'ha operation ' + job) == pending, pending)
                            require('no rows' in ssh(host, 'ha operation ' + abort_id, fail=True), abort_id)
                            for node in ('a', 'b'):
                                fenced(node, 'alpha')
                    print('HA-PRECOPY lost progress', step, flush=True)
                action(host, 'ha-keep-progress')
                action(host, 'ha-change-retired')
                error = ssh(host, commit, fail=True)
                require('retire' in error, error)
                inspect(host, 'alpha', 'stopped')
                action(host, 'ha-repair-retired')
            send(host, '--json ' + commit)
            result = json.loads(admin_result(False, timeout=620))
            probes = stream_marker(host, 'commit', probes)
            op = query(host, 'ha operation ' + job)
            require(result == op and all(op[k] == receipt[k] for k in
                    ('operation_id', 'instance_id', 'resource_id', 'generation')) and
                    op['action'] == ('enable' if enable else 'disable') and op['phase'] == 'completed' and
                    op['step'] == ('owned' if enable else 'retired'), op)
            proof(host, 'alpha')
            pid = inspect(host, 'alpha', 'ready')['firecracker_pid']
            require(pid != vm['firecracker_pid'] and stream_marker(host, 'after') == probes, op)
            probes = stream_marker(host, 'before', probes)
            require(query(host, commit) == result and query(host, 'ha operation ' + job) == op, op)
            require(inspect(host, 'alpha', 'ready')['firecracker_pid'] == pid and
                    stream_marker(host, 'after') == probes, op)
            if enable:
                resources['alpha'] = op['resource_id']
                owned(host, 'alpha', generation)
                placement({'alpha': host})
            else:
                require(query(host, 'ha status alpha')['phase'] == 'unbound', op)
                action(host, 'disable-policy')
                action(host, 'disk-only-store ' + store_id)
            ssh(host, 'stop alpha')
            if enable:
                # The ordinary stopped return must recover post-commit writes.
                change(host, 'alpha', disable.removeprefix('ha '), generation)
            check_return(host, 'alpha', probes=probes, detached=detached)
            change(host, 'alpha', f'purge {resources["alpha"]} --generation {generation}', generation)
            resources.pop('alpha')
            placement({} if enable else {'beta': 'b'})
            print('PASS ha handover', host, op['action'], job, flush=True)
            return detached

        def reverse_pilot(host, generation, detached, previous=None):
            node = nodes[host]
            vm = inspect(host, 'alpha', 'ready')
            action(host, 'ha-live-before ' + vm['guest_ip'].split('/')[0])
            if previous:
                require(stream_marker(host, 'after') == previous, 'switch lost acknowledged writes')
            pressure_round(host, generation, enable=False)
            pressure_round(host, generation, enable=False, during=True)
            # A dirty candidate is abort-only. A new job must copy and verify
            # every disk again on this same owner after relief.
            retry = reserve_precopy(f'ha disable alpha --pool local --generation {generation}',
                                    host=host, generation=generation)['operation_id']
            sync = f'ha sync {retry} --round 0 --request-id {uuid4()}'
            prepared = query(host, sync)
            require(prepared['step'] == 'prepared' and prepared['round'] == 1 and
                    query(host, sync) == prepared, prepared)
            check_detached_hashes(host, 'ha-return-hashes ' + retry, detached)
            require(query(host, f'ha abort {retry} --round 1 --request-id {uuid4()}')['phase'] == 'aborted', retry)
            action(host, 'ha-return-clean ' + retry)
            probes = stream_marker(host, 'before', previous)
            # No registration or handoff: only the external controller knows
            # these private files. A fresh copier cannot inherit a ready set.
            for rounds in (('kill',), ('live', 'kill'), ('live', 'live', 'final')):
                job = str(uuid4())
                node.advance('ha-reserve ' + job)
                ids = node.until('HA-RESERVED ').split()[1]
                require(re.fullmatch(r'(\d+:\d+,){5}', ids), ids)
                node.until('DONE ha-reserve ' + job)
                initial_bytes = None
                for number, mode in enumerate(rounds, 1):
                    if mode == 'final':
                        stopping = time.monotonic()
                        ssh(host, 'stop alpha')
                        inspect(host, 'alpha', 'stopped')
                    cmd = f'ha-precopy-{mode} {job} {ids} {store_id}'
                    node.advance(cmd)
                    result = node.until('HA-PRECOPY ')
                    node.until('DONE ' + cmd)
                    print(host, job, number, mode, result, flush=True)
                    owned(host, 'alpha', generation)
                    if mode != 'final':
                        action(host, 'ha-stop-clean ' + resources['alpha'])
                        require(inspect(host, 'alpha', 'ready')['firecracker_pid'] == vm['firecracker_pid'], vm)
                    if mode == 'kill':
                        require(result == 'HA-PRECOPY first write', result)
                        require(stream_marker(host, 'after') == probes, 'copier death lost acknowledged writes')
                    else:
                        _, written, size, _ = result.split()
                        require(0 < int(written) <= int(size) == 152 << 20, result)
                        if number == 1:
                            initial_bytes = int(written)
                        else:
                            require(int(written) < initial_bytes, (initial_bytes, result))
                        actual = read_ledgers(host, job, probes, candidate=True)
                        require(actual == [ledger_digest('alpha')] * 2, actual)
                        check_detached_hashes(host, 'ha-candidate-hashes ' + job, detached)
                    if mode == 'final':
                        print(f'HA-PRECOPY {host} stop-to-verified={time.monotonic()-stopping:.3f}s', flush=True)
                    else:
                        probes = stream_marker(host, 'before', probes)
                directory, root, archive_id, db, scratch, _ = ids.split(',')
                action(host, f'ha-precopy-refuse {job} {directory},{db},{archive_id},{root},{scratch},')
                for _ in range(2):
                    action(host, f'ha-precopy-clean {job} {ids}')
            return probes

        def monitor_fault(host, fault):
            before = manifests(host)
            probes = stream_marker(host, 'before')
            ssh('store', 'arm hold-monitor')
            send(host, probe, 'monitor')
            ssh('store', 'wait-upload')
            link = None
            try:
                acknowledged = stream_marker(host, 'during ' + resources['alpha'], probes)
                if fault in hosts:
                    link = f'srv-{resources["alpha"]} {hosts.index(fault)}'
                    action(host, 'ha-live-disconnect ' + link)
                elif fault == 'quorum':
                    action(host, f'ha-stream-quorum {resources["alpha"]} {ledgers["alpha"][-1]}')
                else:
                    action(host, f'ha-stream-{fault} ' + resources['alpha'])
                if fault not in ('exhaust', 'quorum'):
                    action(host, f'ha-live-clean {resources["alpha"]} {ledgers["alpha"][-1]}')
            finally:
                client.advance('resume-upload')
            admin_result(True, 'monitor')
            require(ssh('store', 'disarm') == 'hold-monitor', fault)
            if link:
                action(host, 'ha-manual-connect ' + link)
                action(host, 'ha-stream-reconnected ' + link)
            if fault == 'quorum':
                for peer in (0, 2):
                    action(host, f'ha-stream-reconnected srv-{resources["alpha"]} {peer}')
            if fault == 'exhaust':
                restart(host)
            require(stream_marker(host, 'after') == acknowledged and manifests(host) == before, fault)

        def reference_request(node, endpoint, request, status, reason=''):
            (base / 'archive/request.json').write_text(json.dumps(request))
            cmd = f'ha-ref-request {resources["alpha"]} {endpoint}'
            node.advance(cmd)
            response = node.until('HA-REPLY ').removeprefix('HA-REPLY ')
            node.until('DONE ' + cmd)
            code, _, body = response.partition(' ')
            require(code == str(status) and reason in body, response)

        reference_bindings = {}
        full_reads = {}

        def check_directory_reference(node, ref, manifest):
            cmd = 'ha-ref-manifest ' + manifest
            node.advance(cmd)
            published = json.loads(node.until('HA-MANIFEST ').removeprefix('HA-MANIFEST '))
            node.until('DONE ' + cmd)
            receipt = ref['Backup']
            binding = receipt['Binding']
            root = '@rootfs:' + binding['instance_id']
            disks = binding['disks']
            require({d['id']: d['attached'] for d in disks} == {root: True, 'archive': False, 'db': True}, disks)
            keys = ['rootfs' if d['id'] == root else 'volume-' + d['id'] for d in disks]
            require(published['id'] == manifest and set(published['disks']) == set(keys), published['disks'])
            hashes = [published['disks'][key]['index_sha256'] for key in keys]
            require(ref['IndexHashes'] == hashes, (keys, hashes, ref['IndexHashes']))
            reference_bindings[manifest] = binding
            full_reads[manifest] = [published['disks'][key]['full_read_at'] for key in keys]

            # Only HALiveBackup belongs on the wire, not the runner's intent fields.
            fields = ('Binding', 'Owner', 'JobID', 'SeriesID', 'StoreID', 'PolicyHash', 'ManifestID', 'Slot', 'Window')
            backup = {key: receipt[key] for key in fields if key in receipt}
            conflict = hashes.copy()
            i = keys.index('volume-archive')
            conflict[i] = ('1' if hashes[i][0] == '0' else '0') + hashes[i][1:]
            reference_request(node, 'backup-confirm', dict(Backup=backup, IndexHashes=hashes), 204)
            reference_request(node, 'backup-confirm', dict(Backup=backup, IndexHashes=conflict),
                              409, 'HA confirmation does not match candidate')
            stale = dict(backup, Owner=dict(backup['Owner'], ticks=backup['Owner']['ticks'] + 1))
            stale.pop('Window', None)
            reference_request(node, 'backup-live', stale, 409, 'live HA start receipt mismatch')

        def check_live_cut(host, manifest, generation, pid):
            resource = resources['alpha']
            args = f'{resource} {ledgers["alpha"][-1]}'
            # The restore topology places all HA replicas on Thick on A and
            # Thin on B, independently of the VM's original storage pools.
            if not (transport and host == 'b' or precopy or fault == 'device'):
                action(host, 'ha-live-clean ' + args)
                return
            node = nodes[host]
            cmd = 'ha-ref-clean ' + args
            node.advance(cmd)
            ref = json.loads(node.until('HA-REFERENCE ').removeprefix('HA-REFERENCE '))
            lvs = {}
            while (line := node.until('HA-LV ')) != 'HA-LV end':
                name, *fields = line.removeprefix('HA-LV ').split(':')
                require(name not in lvs, line)
                lvs[name] = fields
            node.until('DONE ' + cmd)
            receipt = ref['Backup']
            binding = receipt['Binding']
            require(binding['set']['resource_id'] == resource and binding['generation'] == generation and
                    receipt['Owner']['pid'] == pid and receipt['ManifestID'] and
                    receipt['SeriesID'] == identities['alpha'][0] and receipt['StoreID'] == store_id, ref)
            count = 3 if transport else 2
            require(len(lvs) == 2 * count and len(receipt['Origins']) == len(ref['Disks']) == count, ref)
            require(receipt['ManifestID'] == manifest and len(ref['IndexHashes']) == count and
                    all(re.fullmatch('[0-9a-f]{64}', digest) for digest in ref['IndexHashes']), ref)
            if transport == 'directory':
                check_directory_reference(node, ref, manifest)
            job = receipt['JobID']
            for i, origin in enumerate(receipt['Origins']):
                parent = f'srv-ha-{resource}-{i}'
                snap = f'srv-backup-{job}-{i}'
                tag = 'srv.backup.' + job
                require(origin['Snapshot'] == snap and origin['Tag'] == tag and
                        lvs[parent][0] == origin['UUID'] and lvs[parent][6] == snap, (origin, lvs))
                uuid, name, parent_uuid, attr, pool, tags, children, thin_id = lvs[snap]
                require(uuid == origin['SnapshotUUID'] and name == parent and parent_uuid == origin['UUID'] and
                        attr == 'Vri---tz-k' and pool == 'pool' and not children and
                        int(thin_id) == ref['Disks'][i]['ThinID'] > 0 and
                        sorted(tags.split(',')) == sorted([tag, f'srv.backup-{job}-{i}']), (origin, lvs))

        def manual_delta(parent, markers, pid):
            before = manifests('b')
            require(next(iter(before), None) == parent, before)  # newest is the only offered parent
            probes = stream_marker('b', 'before', markers)
            action('b', 'ha-hash-cut')
            action('b', 'ha-arm-delta ' + resources['alpha'])
            saved = backup_id(ssh('b', probe))
            changed = stream_marker('b', 'delta', probes)
            require(stream_marker('b', 'after') == changed, 'guest lost writes during manual delta')
            check_live_cut('b', saved, 2, pid)
            require(inspect('b', 'alpha', 'ready')['firecracker_pid'] == pid, pid)
            rows = manifests('b')
            require(saved not in before and rows.keys() == before.keys() | {saved}, rows)
            row = rows[saved]
            require(not row.get('slot') and not row.get('policy_hash') and
                    row['series_id'] == identities['alpha'][0] and 0 < row['source_bytes'] <= 96 << 20, row)
            if live_policy:
                check_live_trace('b', saved, True)
            cut = disks('b', 'cut')
            require(cut['archive'] == original['archive'], cut)
            return saved, cut, probes

        def live_backup(host, generation):
            vm = inspect(host, 'alpha', 'ready')
            action(host, 'ha-live-before ' + vm['guest_ip'].split('/')[0])
            action(host, 'ha-live-store ' + store_id)

            def clean(manifest=None):
                if manifest:
                    check_live_cut(host, manifest, generation, vm['firecracker_pid'])
                else:
                    action(host, f'ha-live-clean {resources["alpha"]} {ledgers["alpha"][-1]}')
                owned(host, 'alpha', generation)
                require(inspect(host, 'alpha', 'ready')['firecracker_pid'] == vm['firecracker_pid'], vm)

            before = manifests(host)
            if transport == 'ssh':
                # Cut a chunk or index write after thaw, before the manifest.
                from ha_store_faults import interrupt
                interrupt(ssh, host, 'upload', probe)
                clean()
                require(manifests(host) == before, 'failed live upload published a manifest')
                # The stream monitor must release the set while the store is
                # still blocked, not merely fail its final publication probe.
                for fault in ('witness', 'a', 'quorum', 'pressure', 'exhaust'):
                    monitor_fault(host, fault)
                    clean()
                # Lose the reply on a manual job with no slot to replay. The
                # client must confirm its exact manifest on a fresh session.
                probes = stream_marker(host, 'before')
                action(host, 'ha-hash-cut')
                ssh('store', 'arm hold-publish')
                try:
                    send(host, probe, 'live')
                    ssh('store', 'wait-upload')
                    try:
                        changed = stream_marker(host, 'during ' + resources['alpha'], probes)
                    finally:
                        client.advance('resume-upload')
                    saved = backup_id(admin_result(False, 'live'))
                finally:
                    require(ssh('store', 'disarm') == 'hold-publish', 'missed live manifest acknowledgement')
            else:
                probes = stream_marker(host, 'before')
                if transport:
                    action(host, 'ha-hash-cut')
                saved = backup_id(ssh(host, probe))
                changed = stream_marker(host, 'before', probes)
            clean(saved)
            rows = manifests(host)
            require(saved not in before and rows.keys() == before.keys() | {saved}, rows)
            row = rows[saved]
            require(not row.get('slot') and row['series_id'] == vm['id'] and
                    row['source_bytes'] == (120 if transport else 96) << 20, row)
            cut = None
            if transport:
                # The independent importer must match the actual cut, not a
                # second restore of a potentially corrupt source stream.
                cut = disks(host, 'cut')
                require(cut['archive'] == original['archive'], (cut, original))
            else:
                ssh(host, f'backup restore-test {saved} --store shared --wait')
                ssh(host, f'backup restore {saved} livecopy --storage btrfs --store shared --wait')
                restored = inspect(host, 'livecopy', 'stopped')
                require(not restored.get('ha') and restored['rootfs_size_bytes'] == 80 << 20, restored)
                volumes = query(host, 'volume list livecopy')
                require({v['id']: (v['size_bytes'], v['attached']) for v in volumes} == {'db': (16 << 20, True)}, volumes)
                restored_ledgers(host, 'livecopy', ledger_digest('alpha'), probes)
                ssh(host, 'volume detach livecopy db')
                ssh(host, 'volume delete livecopy db --confirm')
                ssh(host, 'delete livecopy')
                clean(saved)
            require(stream_marker(host, 'after') == changed, 'original lost post-thaw writes')
            if transport:
                delta = manual_delta(saved, changed, vm['firecracker_pid'])
                require(all(delta[1][key] != cut[key] for key in ('root', 'db')), delta)
                rows = manifests(host)
            if transport == 'ssh':
                # Both commands must finish while the relay is still withholding
                # the first chunk, not because its 30s watchdog closed the pipe.
                stop_probes = stream_marker(host, 'before')
                ssh('store', 'arm hold-stop')
                send(host, probe, 'upload')
                ssh('store', 'wait-upload')
                try:
                    stream_marker(host, 'during ' + resources['alpha'], stop_probes)
                    send(host, 'stop alpha', 'stop')
                    deadline = time.monotonic() + 15
                    replies = {}
                    for _ in range(2):
                        _, tag, data = client.until('RESULT ', timeout=deadline - time.monotonic()).split(' ', 2)
                        replies[tag] = json.loads(data)
                    require(replies['stop'][0] == '<nil>' and
                            replies['upload'][0] == 'Process exited with status 1', replies)
                finally:
                    client.advance('resume-upload')
                    require(ssh('store', 'disarm') == 'hold-stop', 'missed blocked upload')
                inspect(host, 'alpha', 'stopped')
                action(host, 'ha-stop-clean ' + resources['alpha'])
                owned(host, 'alpha', generation)
                require(manifests(host) == rows, 'stop published a partial backup')
            action(host, 'disk-only-store ' + store_id)
            if transport:
                return saved, cut, probes, delta
            return saved, cut, probes

        def bind_live_policy(host):
            action(host, 'ha-live-before ' + identities['alpha'][2].split('/')[0])
            action(host, 'ha-live-store ' + store_id)
            action(host, 'ha-live-policy')

        previous_scan = {}

        def live_slot(host, slot, hooks=1, *, advance=False, replace=False):
            if not replace:  # Compare both generations against the original, reference-free inventory.
                action(host, 'ha-live-before ' + identities['alpha'][2].split('/')[0])
            if transport == 'directory':
                action(host, 'ha-reserve-start')
            if not replace:
                ssh(host, 'start alpha')
                proof(host, 'alpha')
                if live_policy and host == 'b' and hooks == 1:
                    stream_marker(host, 'before')  # seed unique chunks on both writable Thin disks
            pid = inspect(host, 'alpha', 'ready')['firecracker_pid']
            if advance:
                restart(host, slot, *hosts)
            result = scheduled(host, slot)
            if transport == 'directory':
                action(host, 'ha-reserve-end')
            check_live_trace(host, result, replace)
            action(host, f'ha-policy-hooks {hooks}')
            check_live_cut(host, result, query(host, 'ha status alpha')['generation'], pid)
            require(inspect(host, 'alpha', 'ready')['firecracker_pid'] == pid, pid)
            return result

        def check_live_trace(host, result, replace, *, full=False):
            if transport == 'directory':
                lines = logs[host].read_text(errors='replace').splitlines()
                trace = [line for line in lines if line.startswith('HA-') and f' {result} ' in line]
                for event in ('HA-THAW', 'HA-WINDOW', 'HA-CLEANUP', 'HA-RELEASED', 'HA-PUBLISHED'):
                    require(sum(line.startswith(event+' ') for line in trace) == 1, (event, trace))
                thaw = next(line for line in trace if line.startswith('HA-THAW '))
                frozen = re.fullmatch(rf'HA-THAW {result} frozen_us=(\d+)', thaw)
                require(frozen and 0 < int(frozen[1]) < 12_000_000, thaw)  # runner haCutWindow
                # The returning owner reuses its own confirmed full scan after
                # restart. Neither a replay nor the switch trains the other host.
                window = next(line for line in trace if line.startswith('HA-WINDOW '))
                match = re.fullmatch(rf'HA-WINDOW {result} minutes=30 measured_bps=(\d+)', window)
                require(match, trace)
                rate = int(match[1])
                if host in previous_scan:
                    size, micros = previous_scan[host]
                    # The publication trace truncates sub-microsecond precision.
                    require(size * 1000000 // (micros + 1) <= rate <= size * 1000000 // micros,
                            (window, size, micros))
                else:
                    require(rate == 0, window)
                reads = [line for line in trace if line.startswith('HA-READ ')]
                chunks = [line for line in trace if line.startswith('HA-CHUNKS ')]
                require(len(reads) == len(chunks) == 3, trace)
                mode = 'delta' if replace else 'base' if host == 'b' and not full else 'full'
                transferred = {}
                for line in reads:
                    disk = re.search(r' (\d+) logical=(\d+) read=(\d+) sent=\3 charged=(\d+) ', line)
                    require(disk and line.endswith(' mode=' + mode), line)
                    i, size, count, charged = map(int, disk.groups())
                    require(i not in transferred and size == (80, 24, 16)[i] << 20 and count <= size, line)
                    if host == 'b':
                        # At 8 MiB/s the 25 ms quota cannot fit two 128 KiB reads.
                        require(charged == count, line)
                    transferred[i] = count
                uploaded = {}
                for line in chunks:
                    chunk = re.fullmatch(rf'HA-CHUNKS {result} (rootfs|volume-archive|volume-db) uploaded=(\d+)', line)
                    require(chunk and chunk[1] not in uploaded, line)
                    uploaded[chunk[1]] = int(chunk[2])
                if replace:
                    require(transferred[1] == 0 and min(transferred[0], transferred[2]) > 0, trace)
                    require(uploaded['volume-archive'] == 0 and min(uploaded['rootfs'], uploaded['volume-db']) > 0, trace)
                else:
                    require(sum(transferred.values()) == 120 << 20, trace)
                published = next(line for line in trace if line.startswith('HA-PUBLISHED '))
                totals = re.fullmatch(rf'HA-PUBLISHED {result} since_cut_us=(\d+) stream=(\d+) uploaded=(\d+)', published)
                require(totals, published)
                micros, sent, stored = map(int, totals.groups())
                row = manifests(host)[result]
                require(sum(transferred.values()) == sent == row['source_bytes'] and
                        sum(uploaded.values()) == stored == row['uploaded_bytes'], (trace, row))
                if not replace:
                    require(micros >= 1000000, published)
                    if host == 'b':
                        # At 8 MiB/s even a 1 MiB burst needs >14 s to read 120 MiB.
                        # Check the last read, not publication or restore latency.
                        last = int(re.search(r'since_cut_us=(\d+)', reads[-1])[1])
                        require(last >= 14_000_000 and last <= micros, trace)
                    previous_scan[host] = sent, micros
                print(*trace, sep='\n', flush=True)

        def reboot(epoch):
            # Keep the control plane and backup store alive. Replace all three
            # kernels and runners while preserving only each node's own disks.
            for host in hosts:
                action(host, 'ha-sync')
            if epoch == 2 and not transport:
                lose_owner('a', 'b', 'beta', 2)
                action('b', 'ha-sync')
            for host in hosts:
                if nodes[host].proc.poll() is None:
                    nodes[host].proc.kill()
            for host in hosts:
                require(nodes[host].proc.wait(timeout=10) == -9, host)
            require(start_nodes(epoch) == ids, 'tsnet identity changed across reboot')
            for host in ('a', 'b'):
                action(host, 'disk-only-store ' + store_id)

        if transport:
            if transport == 'ssh' and not live_policy:
                from ha_local import local_round
                local_round(ssh, query, action, nodes, change, owned, proof, inspect, check_return)

            def write(host):
                ssh(host, 'start alpha')
                proof(host, 'alpha')
                saved = None
                if host == 'b':
                    if transport == 'directory':
                        live_capture(host, 'a', 2, 'ha-live-directory ' + store_id)
                    saved = live_backup(host, 2)
                    if transport == 'ssh':
                        return saved  # Already stopped during the upload.
                ssh(host, 'stop alpha')
                return saved

            def clock(slot, *machines):
                cmd = f'backup-clock {slot + 60}'
                ssh('store', cmd)
                for host in machines:
                    action(host, cmd)

            def restart(host, next_slot=None, *machines):
                # Finish the old tick before moving wall time. In particular a
                # killed S3 writer would leave its persistent lock behind.
                action(host, 'stop-scheduler')
                if next_slot is not None:
                    clock(next_slot, *machines)
                scheduler_log[host] = logs[host].stat().st_size
                action(host, 'start-scheduler')
                after_restart(host, 'list')

            def isolated_import(last, *, recover_s3=False):
                # B is already off after takeover, but back online after rejoin.
                for host in hosts:
                    if nodes[host].proc.poll() is None:
                        nodes[host].proc.kill()
                    require(nodes[host].proc.wait(timeout=10) == -9, host)
                if recover_s3:
                    # Only after all clients have stopped and the interrupted request drained.
                    ssh('store', 'recover-s3-lock')
                fresh = boot('restore', 1)
                fresh.until('WAIT-CONTROL')
                fresh.advance(control)
                fresh.until('NODE-UP')
                action('restore', 'isolate-restore')
                action('restore', f'backup-clock {last + 60}')
                action('restore', 'disk-only-store ' + store_id)
                after_restart('restore', 'list')

            def objects(host):
                node = nodes[host]
                node.advance('ha-objects')
                keys = set()
                while (line := node.until('HA-OBJECT ')) != 'HA-OBJECT end':
                    keys.add(line.removeprefix('HA-OBJECT '))
                node.until('DONE ha-objects')
                require(any(key.startswith('chunks/') for key in keys), 'missing physical chunks')
                return keys

            def vacuum(retained):
                # Initialized stores protect all manifests, even slotless manual
                # ones. Policy maintenance has already swept expired parents.
                cmd = 'backup vacuum --store shared --keep-days 7 --wait'
                report = query('restore', cmd)['report']
                require(not report['dry_run'] and not report['expired'], report)
                require(set(manifests('restore')) == retained, retained)
                dry = query('restore', cmd + ' --dry-run')['report']
                require(dry == dict(dry_run=True, expired=[], chunks=0, indexes=0), dry)

            def restore_live(live_id, live_disks, live_acks, live_probes=None, *, name='livecopy'):
                ssh('restore', f'backup restore-test {live_id} --store shared --wait')
                ledgers[name] = live_acks
                started = time.monotonic()
                ssh('restore', f'backup restore {live_id} {name} --storage btrfs --store shared --wait')
                vm = inspect('restore', name, 'stopped')
                require(not vm.get('ha') and vm['rootfs_size_bytes'] == 80 << 20 and vm['guest_network'] == 'external-only' and
                        vm['id'] != identities['alpha'][0] and vm['guest_ip'] != identities['alpha'][2], vm)
                volumes = query('restore', f'volume list {name}')
                require({v['id']: (v['size_bytes'], v['attached']) for v in volumes} ==
                        {'db': (16 << 20, True), 'archive': (24 << 20, False)}, volumes)
                actual = disks('restore', name)
                require(actual == live_disks, (actual, live_disks))
                restored_ledgers('restore', name, ledger_digest(name), live_probes)
                ssh('restore', f'start {name}')
                proof('restore', name)
                require(macs['alpha'] != macs[name], macs)
                kind = {'deltacopy': 'delta', 'fullcopy': 'rollback', 'manualcopy': 'manual-delta'}.get(name, 'live')
                print(f'PASS ha-{kind}-restore {transport} restore-to-sql={time.monotonic()-started:.3f}s', flush=True)

            # Rotate root placement. Swap the attached and detached data pools.
            source, dest = {'ssh': ('btrfs', 'thin'), 'directory': ('thin', 'thick'),
                            's3': ('thick', 'btrfs')}[transport]
            ssh('a', f'new alpha --guest-network host --ram 128M --cpus 1 --rootfs-size 80M --storage {source}')
            ssh('a', 'stop alpha')
            ssh('a', 'volume create alpha db --size 16M --storage thin --backup offline')
            ssh('a', 'volume create alpha archive --size 24M --storage thick --backup offline')
            ssh('a', 'volume detach alpha archive')
            action('a', 'mark-archive')
            write('a')
            original = disks('a', 'alpha')
            if transport == 'directory' and not live_policy:
                action('a', 'archive-off')
                local = backup_id(ssh('a', 'backup create alpha --store load --wait'))
                ssh('a', f'backup restore-test {local} --store load --wait')
                ssh('a', f'backup restore {local} recovered --storage btrfs --store load --wait')
                inspect('a', 'recovered', 'stopped')
                require(original == disks('a', 'recovered'), 'local directory restore differs')
                action('a', 'archive-on')

            slot = (int(time.time()) // 3600 + 1) * 3600
            clock(slot, *hosts)
            if live_policy:
                # A separate binding: the stopped-owner retention matrix below
                # must not silently change its policy hash to enable freeze.
                for host in ('a', 'b'):
                    bind_live_policy(host)
                change('a', 'alpha', 'enable alpha --to b', 1)
                first = live_slot('a', slot)
                ssh('a', 'stop alpha')
                change('a', 'alpha', 'switch alpha --to b --generation 1', 2)
                resource = resources['alpha']
                action('a', 'ha-ref-absent ' + resource)
                restart('b')
                require(scheduled('b', slot) == first, first)
                action('b', 'ha-policy-hooks 0')
                if transport == 'directory':
                    thin_reference('b')
                initial = objects('b')
                thin_base = live_slot('b', slot + 3600, advance=True)
                parent_objects = {thin_base: objects('b') - initial}
                pid = inspect('b', 'alpha', 'ready')['firecracker_pid']
                action('b', 'ha-ref-crash ' + resource)
                require(inspect('b', 'alpha', 'ready')['firecracker_pid'] == pid, pid)
                # Only scheduled parents can expire. Exercise both a manual
                # successor and a scheduled one with their own such parent.
                manual, manual_cut, manual_probes = manual_delta(thin_base, stream_marker('b', 'after'), pid)
                action('b', 'ha-policy-hooks 2')
                initial = objects('b')
                slot += 3600
                policy_parent = live_slot('b', slot + 3600, hooks=3, advance=True, replace=True)
                parent_objects[policy_parent] = objects('b') - initial
                delta_probes = stream_marker('b', 'before', stream_marker('b', 'after'))
                delta_acks = ledgers['alpha'].copy()
                action('b', 'ha-hash-cut')
                action('b', 'ha-arm-delta ' + resource)
                replacement = live_slot('b', slot + 7200, hooks=4, advance=True, replace=True)
                require(inspect('b', 'alpha', 'ready')['firecracker_pid'] == pid, pid)
                changed = stream_marker('b', 'delta', delta_probes)
                require(stream_marker('b', 'after') == changed, 'guest lost writes during delta')
                delta_cut = disks('b', 'cut')
                extra = set()
                if transport in ('directory', 'ssh'):
                    def reference():
                        cmd = 'ha-ref-show ' + resource
                        nodes['b'].advance(cmd)
                        ref = json.loads(nodes['b'].until('HA-REFERENCE ').removeprefix('HA-REFERENCE '))
                        nodes['b'].until('DONE ' + cmd)
                        require(ref['Backup']['Owner']['pid'] == pid, ref)
                        return ref

                    if transport == 'directory':
                        # A restart of the guest would invalidate the parent by itself.
                        ref = reference()
                        require(ref['Backup']['ManifestID'] == replacement and ref['IndexHashes'], ref)
                        action('b', 'ha-full-read')
                        restart('b')
                        require(scheduled('b', slot + 7200) == replacement and reference() == ref, ref)
                        action('b', 'ha-policy-hooks 4')
                        action('b', 'ha-hash-full')
                        slot += 3600
                        restart('b', slot + 7200, *hosts)
                        full = scheduled('b', slot + 7200)
                        check_live_trace('b', full, False, full=True)
                        action('b', 'ha-ref-absent ' + resource)
                        full_cut = disks('b', 'cut')
                        action('b', 'ha-live-store ' + store_id)
                        extra.add(full)
                    else:
                        # Lose both reads of a committed delta. Startup may clear
                        # the journal, but cannot certify the local candidate.
                        ssh('store', 'arm readback')
                        slot += 3600
                        restart('b', slot + 7200, *hosts)
                        wait_log('b', 'backup manifest publication unconfirmed')
                        require(ssh('store', 'readback-hit') == 'readback', 'missing readback fault')
                        ref = reference()
                        pending = ref['Backup']['ManifestID']
                        require('IndexHashes' not in ref and pending != replacement, ref)
                        action('b', 'ha-publication ' + pending)
                        require(ssh('store', 'disarm') == 'readback', 'expected lost manifest response')
                        restart('b')
                        action('b', 'ha-publication-resolved')
                        require(scheduled('b', slot + 7200) == pending and reference() == ref, ref)
                        require(manifests('b')[pending]['source_bytes'] < 120 << 20, pending)
                        extra.add(pending)
                    action('b', 'ha-policy-hooks 5')
                    require(inspect('b', 'alpha', 'ready')['firecracker_pid'] == pid, pid)
                    slot += 3600
                    restart('b', slot + 7200, *hosts)
                    fresh = scheduled('b', slot + 7200)
                    check_live_trace('b', fresh, False)
                    require(manifests('b')[fresh]['source_bytes'] == 120 << 20, fresh)
                    action('b', 'ha-policy-hooks 6')
                    check_live_cut('b', fresh, 2, pid)
                    extra.add(fresh)
                ssh('b', 'stop alpha')
                action('b', 'ha-ref-restart ' + resource)
                if transport == 'directory':
                    require(full_reads[replacement] == full_reads[policy_parent] ==
                            full_reads[manual] == full_reads[thin_base], full_reads)
                    acquire = reference_bindings[fresh]
                    reference_request(nodes['b'], 'apply', acquire, 200)
                    invalid = dict(acquire, action='rejoin-isolate', operation_id=str(uuid4()),
                                   rejoin=dict(previous=str(uuid4()), resources=[resource]))
                    reference_request(nodes['b'], 'apply', invalid, 409, 'wrong rejoin predecessor or boot')
                for damage in ('foreign', 'tag'):
                    action('b', f'ha-ref-{damage} {resource}')
                    if transport == 'directory':
                        reference_request(nodes['b'], 'apply', acquire, 409)
                    fenced('b', 'alpha')
                    action('b', 'ha-ref-undo ' + resource)
                change('b', 'alpha', 'switch alpha --to a --generation 2', 3)
                action('b', 'ha-ref-absent ' + resource)
                action('a', 'ha-ref-absent ' + resource)
                owned('a', 'alpha', 3)
                # The new owner's maintenance tick holds the same VM lock as
                # switch. Drain it and verify replay before switching back.
                restart('a')
                require(scheduled('a', slot + 7200) == (fresh if extra else replacement), extra)
                action('a', 'ha-policy-hooks 1')

                # Return to Thin with a fresh reference before the unplanned
                # loss. Takeover must not depend on reaching B for cleanup.
                change('a', 'alpha', 'switch alpha --to b --generation 3', 4)
                slot += 7200
                second = live_slot('b', slot + 3600, hooks=5 + len(extra), advance=True)
                ssh('b', 'stop alpha')
                lose_owner('b', 'a', 'alpha', 4)
                restart('a')
                require(scheduled('a', slot + 3600) == second, second)
                action('a', 'ha-policy-hooks 1')

                # A covered slot survives takeover. A new live capture must
                # wait for the missing replica, even with the guest running.
                ssh('a', 'start alpha')
                proof('a', 'alpha')
                restart('a', slot + 7200, 'a', 'witness')
                wait_log('a', 'msg="scheduled backup deferred" instance=alpha reason="runner cannot confirm synchronized live HA owner')
                action('a', 'ha-policy-hooks 1')
                covered = {first, thin_base, manual, policy_parent, replacement, second} | extra
                require(len(covered) == 6 + len(extra) and set(manifests('a')) == covered, covered)
                ssh('a', 'stop alpha')

                # Boot B in maintenance with both DRBD paths blocked. Only
                # reconnect after both journals attest the isolated state.
                link = f'srv-{resources["alpha"]} b'
                for peer in ('a', 'witness'):
                    action(peer, 'ha-filter -I ' + link)
                node = boot('b', 2)
                node.until('WAIT-CONTROL')
                node.advance(control)
                require(node.until('ENROLLED ').split()[1] == ids[1], ids)
                node.advance(' '.join(ids) + ' maintenance')
                node.until('NODE-UP')
                action('b', f'backup-clock {slot + 7260}')
                bind_live_policy('b')
                after_restart('b', 'ha status alpha')
                action('b', 'ha-isolated')
                request = str(uuid4())
                cmd = 'ha rejoin alpha --generation 5 --request-id ' + request
                isolated = query('a', cmd)
                require(isolated['step'] == 'isolated' and query('b', 'ha operation ' + request) == isolated, isolated)
                for peer in ('a', 'witness'):
                    action(peer, 'ha-filter -D ' + link)
                require(query('a', cmd) == dict(isolated, phase='completed', step='owned'), isolated)
                action('b', 'ha-ref-absent ' + resource)
                action('b', 'ha-resume')
                after_restart('b', 'list')
                fenced('b', 'alpha')
                # Replay the deferred boundary from the covered hour so no tick
                # can capture before the guest has acknowledged its new boot.
                clock(slot + 5400, *hosts)
                action('a', 'ha-hash-cut')
                third = live_slot('a', slot + 7200, hooks=2, advance=True)
                cut = disks('a', 'cut')
                require(cut['archive'] == original['archive'], (cut, original))
                rows = manifests('a')
                require(set(rows) == covered | {third} and len(rows) == 7 + len(extra), rows)
                require(len({r['policy_hash'] for key, r in rows.items() if key != manual}) == 1, rows)
                require(0 < rows[replacement]['source_bytes'] <= 96 << 20, rows[replacement])
                for saved in (first, thin_base, second, third):
                    require(rows[saved]['source_bytes'] == 120 << 20, rows[saved])
                # Only policy maintenance can expire managed manifests. Test
                # all expiring cuts before placing the 30-day cutoff halfway
                # between the last scheduled parent and its delta.
                for saved in (first, thin_base, policy_parent):
                    ssh('a', f'backup restore-test {saved} --store shared --wait')
                ssh('a', f'backup restore {replacement} recovered --storage btrfs --store shared --wait')
                actual = disks('a', 'recovered')
                require(actual == delta_cut, (actual, delta_cut))
                last = rows[policy_parent]['slot'] + 30 * 86400
                pid = inspect('a', 'alpha', 'ready')['firecracker_pid']
                restart('a', last + 1800, *hosts)
                latest = scheduled('a', last, drill_due=True)
                previous_scan.clear()  # The 30-day jump expires both hosts' rate samples.
                check_live_trace('a', latest, False)
                action('a', 'ha-policy-hooks 3')
                check_live_cut('a', latest, 5, pid)
                retained = {manual, replacement, second, third, latest} | extra
                require(set(manifests('a')) == retained, retained)
                action('a', 'stop-scheduler')
                isolated_import(last + 1800)
                vacuum(retained)
                remaining = objects('restore')
                for parent, created in parent_objects.items():
                    indexes = {key for key in created if key.startswith(f'indexes/{parent}/')}
                    removed = {key for key in created - remaining if key.startswith('chunks/')}
                    require(len(indexes) == 3 and not indexes & remaining and removed, (indexes, removed))
                    print('PASS ha-parent-gc', transport, parent, 'exclusive-chunks', len(removed), flush=True)
                for saved in (second, latest, *extra):
                    ssh('restore', f'backup restore-test {saved} --store shared --wait')
                if transport == 'directory':
                    restore_live(full, full_cut, delta_acks.copy(), changed, name='fullcopy')
                    ssh('restore', 'stop fullcopy')
                restore_live(manual, manual_cut, delta_acks.copy(), manual_probes, name='manualcopy')
                ssh('restore', 'stop manualcopy')
                restore_live(replacement, delta_cut, delta_acks, delta_probes, name='deltacopy')
                ssh('restore', 'stop deltacopy')
                restore_live(third, cut, ledgers['alpha'].copy())
                print('PASS ha-live-policy', transport, first, thin_base, replacement, second, third, flush=True)
                return
            for host in ('a', 'b'):
                action(host, 'ha-policy')
            change('a', 'alpha', 'enable alpha --to b', 1)
            restart('a')
            first = scheduled('a', slot)
            if transport == 'directory':
                action('b', 'archive-off')
                # Same path but a different filesystem, first empty, then initialized.
                for initialized in (False, True):
                    if initialized:
                        action('b', 'shared-store')
                        other = ssh('b', 'backup init --store shared')
                        require(store_id not in other, other)
                        action('b', 'disk-only-store ' + store_id)
                    error = ssh('a', f'ha switch alpha --to b --generation 1 --request-id {uuid4()}', fail=True)
                    require('switch-preflight node 1: Process exited with status 1' in error, error)
                    if not initialized:
                        action('b', 'archive-absent')
                    owned('a', 'alpha', 1)
                action('b', 'archive-on')
            # Exercise the original thick owner as well as the thin successor.
            ssh('a', 'start alpha')
            proof('a', 'alpha')
            action('a', 'ha-live-before ' + identities['alpha'][2].split('/')[0])
            action('a', 'ha-live-store ' + store_id)
            if transport == 'ssh':
                monitor_fault('a', 'exhaust')
                action('a', f'ha-live-clean {resources["alpha"]} {ledgers["alpha"][-1]}')
                ssh('store', 'arm readback')
                error = ssh('a', probe, fail=True)
                require('backup manifest publication unconfirmed' in error, error)
                require(ssh('store', 'readback-hit') == 'readback', error)
                early = backup_id(error)
                action('a', 'ha-publication ' + early)
                error = ssh('a', probe, fail=True)
                require('unresolved HA manifest publication' in error, error)
                action('a', 'ha-publication-blocked')
                action('a', 'stop-scheduler')
                # The next scheduled job also reconciles this series. Exclude
                # it so only startup recovery can remove the pending receipt.
                action('a', 'disable-policy')
                require(ssh('store', 'disarm') == 'readback', 'missed live manifest readback')
                action('a', 'start-scheduler')
                after_restart('a', 'list')
                action('a', 'ha-publication-resolved')
                action('a', 'ha-policy')
            else:
                early = backup_id(ssh('a', probe))
            action('a', f'ha-live-clean {resources["alpha"]} {ledgers["alpha"][-1]}')
            action('a', 'disk-only-store ' + store_id)
            require(set(manifests('a')) == {first, early} and early != first, early)
            ssh('a', f'backup restore-test {early} --store shared --wait')
            ssh('a', 'stop alpha')
            change('a', 'alpha', 'switch alpha --to b --generation 1', 2)
            restart('b')
            require(scheduled('b', slot, newer_manual=True) == first, first)
            require(not any(r['name'] == 'alpha' for r in query('a', 'backup schedule --dry-run')['instances']), first)
            error = ssh('a', 'backup create alpha --store shared --wait', fail=True)
            require('does not grant local ownership' in error, error)
            live_id, live_disks, live_probes, (manual, manual_cut, manual_probes) = write('b')
            live_acks = ledgers['alpha'].copy()
            if transport == 'directory':
                # Preserve the real thin PV across a kernel loss. vgchange
                # skips the orphan, so /dev alone cannot prove its removal.
                ssh('b', 'start alpha')
                proof('b', 'alpha')
                action('b', 'ha-capture-old-boot ' + store_id)
                reboot(2)
                action('b', 'ha-check-old-boot ' + resources['alpha'])
                clock(slot, *hosts)
                for host in ('a', 'b'):
                    action(host, 'ha-policy')
                    fenced(host, 'alpha')
                change('b', 'alpha', 'recover alpha --generation 2', 2)
                owned('b', 'alpha', 2)
                rows = query('b', 'backup list alpha --store shared')['backups']
                require({r['id'] for r in rows} == {first, early, live_id, manual}, rows)
                ssh('b', 'start alpha')
                proof('b', 'alpha')
                ssh('b', 'stop alpha')
            if transport == 'ssh':
                ssh('store', 'arm publish')
            restart('b', slot + 3600, *hosts)
            if transport == 'ssh':
                # srv-store has committed, but the uploader never sees its reply.
                wait_log('b', 'msg="scheduled backup deferred" instance=alpha')
                require(ssh('store', 'disarm') == 'publish', 'missed manifest acknowledgement')
                rows = query('b', 'backup list alpha --store shared')['backups']
                committed, = [r['id'] for r in rows if r.get('slot') == slot + 3600]
                restart('b')
            second = scheduled('b', slot + 3600)
            require(second != first and (transport != 'ssh' or second == committed), second)
            lose_owner('b', 'a', 'alpha', 2)
            restart('a')
            require(scheduled('a', slot + 3600) == second, second)
            ssh('a', 'start alpha')
            proof('a', 'alpha')
            refused_live('a', 'runner cannot confirm synchronized live HA owner')
            ssh('a', 'stop alpha')
            # Cross both retention and drill deadlines, after fencing is complete.
            last = slot + 31 * 86400
            restart('a', last, 'witness', 'a')
            saved = scheduled('a', last, drill_due=True)
            rows = query('a', 'backup list alpha --store shared')['backups']
            require([r['id'] for r in rows if r.get('slot')] == [saved], rows)
            expected = disks('a', 'alpha ' + resources['alpha'])
            require(expected['archive'] == original['archive'], (original, expected))
            acknowledged = ledgers['alpha'].copy()
            if transport != 'directory':
                from ha_store_faults import check_faults
                write('a')
                action('a', 'disable-policy')
                newest = check_faults(transport, 'a', ssh, query, saved)
            if transport == 's3':
                ssh('store', 'arm crash')
                ssh('a', 'backup create alpha --store shared')
                wait_log('store', 'S3-MANIFEST-BLOCKED')
                action('a', 'kill-source')
                wait_log('store', 'S3-WRITER-DISCONNECTED')

            isolated_import(last, recover_s3=transport == 's3')
            retained = {early, live_id, manual, saved}
            if transport != 'directory':
                retained.add(newest)
            vacuum(retained)
            if transport == 's3':
                ssh('restore', f'backup restore-test {newest} --store shared --wait')
            ssh('restore', f'backup restore-test {saved} --store shared --wait')
            restore_cmd = (f'backup restore {saved} recovered --storage {dest} --volume-storage db=thick '
                           '--volume-storage archive=thin --store shared --wait')
            if transport == 'ssh':
                from ha_store_faults import interrupt
                interrupt(ssh, 'restore', 'restore', restore_cmd)
                require('does not exist' in ssh('restore', 'inspect recovered', fail=True), 'partial import')
                action('restore', 'import-absent')
                action('restore', 'lv-clean')
            started = time.monotonic()
            ssh('restore', restore_cmd)
            identities.pop('recovered', None)
            vm = inspect('restore', 'recovered', 'stopped')
            require(not vm.get('ha') and vm['guest_network'] == 'external-only' and
                    vm['guest_ip'] != identities['alpha'][2] and vm['id'] != identities['alpha'][0] and
                    vm['rootfs_storage'] == dest and vm['rootfs_size_bytes'] == 80 << 20, vm)
            volumes = query('restore', 'volume list recovered')
            require({v['id']: (v['size_bytes'], v['attached'], v['storage']) for v in volumes} ==
                    {'db': (16 << 20, True, 'thick'), 'archive': (24 << 20, False, 'thin')}, volumes)
            actual = disks('restore', 'recovered')
            require(actual == expected, (actual, expected))
            ledgers['recovered'] = acknowledged
            ssh('restore', 'start recovered')
            proof('restore', 'recovered')
            require(macs['alpha'] != macs['recovered'], macs)
            print(f'PASS ha-restore {transport} {source}->{dest} restore-to-sql={time.monotonic()-started:.3f}s', flush=True)
            ssh('restore', 'stop recovered')
            # The live cut predates the last failover. Boot it independently
            # and check SQL against its own ACKs, not the later scheduled set.
            restore_live(manual, manual_cut, live_acks.copy(), manual_probes, name='manualcopy')
            ssh('restore', 'stop manualcopy')
            restore_live(live_id, live_disks, live_acks, live_probes)
            return

        if bench:
            from ha_bench import measure
            ssh('a', 'new alpha --guest-network host --ram 128M --cpus 1 --rootfs-size 80M --storage thin')
            ssh('a', 'stop alpha')
            ssh('a', f"volume create alpha db --size {bench['db_mib']}M --storage thin --backup offline")
            inspect('a', 'alpha', 'stopped')
            if bench['direction'] == 'disable':
                for host in ('a', 'b'):
                    # Only a pre-copy reservation fences scheduled live cuts.
                    # Keep the store checks but avoid freezing the offline baseline.
                    if bench['method'] == 'precopy':
                        bind_live_policy(host)
                    else:
                        action(host, 'ha-policy')
                change('a', 'alpha', 'enable alpha --to b', 1)
                owned('a', 'alpha', 1)
                placement({'alpha': 'a'})
            ssh('a', 'start alpha')
            proof('a', 'alpha')
            vm = inspect('a', 'alpha', 'ready')
            measure(bench, nodes, vm, ledgers['alpha'], ssh, query, reserve_precopy, proof)
            if not bench['abort']:
                if bench['direction'] == 'enable':
                    resources['alpha'] = bench['resource_id']
                    owned('a', 'alpha', 1)
                    placement({'alpha': 'a'})
                else:
                    require(query('a', 'ha status alpha')['phase'] == 'unbound', bench)
                    placement({})
            return

        # Enable A first so B's allocator must respect A's reserved /30.
        pairs = [('alpha', 'a', 'b'), ('beta', 'b', 'a')]
        for name, host, peer in pairs:
            ssh(host, f'new {name} --guest-network host --ram 128M --cpus 1 --rootfs-size 80M')
            ssh(host, 'stop ' + name)
            storage = ' --storage thin --backup offline' if precopy and name == 'alpha' else ''
            ssh(host, f'volume create {name} db --size 16M{storage}')
            if precopy and name == 'alpha':
                ssh(host, 'volume create alpha archive --size 32M --storage thick --backup offline')
                ssh(host, 'volume detach alpha archive')
                ssh(host, 'volume create alpha scratch --size 24M --storage thin --backup offline')
                ssh(host, 'volume detach alpha scratch')
            ssh(host, 'start ' + name)
            proof(host, name)
            if precopy and name == 'alpha':
                interrupted_enable()
                pressure_round('a', 1, enable=True, during=True)
                pressure_round('a', 1, enable=True)
                scheduled_enable()
                precopy_control(enable=True, end='stop')
                detached = handover('a', 1, enable=True)
                # Bind the same trusted hook on both hosts before the next
                # enable. Changing the policy after the switch is forbidden.
                for data_host in ('a', 'b'):
                    bind_live_policy(data_host)
            else:
                ssh(host, 'stop ' + name)
            if fault == 'device' and name == 'alpha':
                action(peer, 'ha-fill-pool')
                blocked = query(host, f'ha plan {name} --to {peer}')
                require(blocked['blockers'] == [peer + ':insufficient_space'], blocked)
                action(peer, 'ha-free-pool')
            plan = query(host, f'ha plan {name} --to {peer}')
            require(not plan['blockers'] and len(plan['volumes']) == (4 if precopy and name == 'alpha' else 2), plan)
            if name == 'alpha':
                action(host, 'ha-snapshot')
            change(host, name, f'enable {name} --to {peer}', 1)
            owned(host, name, 1)
        require(resources['alpha'] != resources['beta'] and macs['alpha'] != macs['beta'], resources)
        placement({'alpha': 'a', 'beta': 'b'})
        if precopy:
            thin_reference('a')
            ssh('a', 'start alpha')
            proof('a', 'alpha')
            precopy_control(enable=False, end='kill')
            precopy_control(enable=False, end='stop')
            peer_refusal = precopy_control(enable=False)
            probes = reverse_pilot('a', 1, detached)
            change('a', 'alpha', 'switch alpha --to b --generation 1', 2)
            owned('b', 'alpha', 2)
            fenced('a', 'alpha')
            placement({'alpha': 'b', 'beta': 'b'})
            ssh('b', 'start alpha')
            proof('b', 'alpha')
            reverse_pilot('b', 2, detached, probes)
            handover('b', 2, enable=False, detached=detached)
            print('PASS ha-cluster reverse precopy', flush=True)
            return
        first = backup('a')
        first_digest = ledger_digest('alpha')
        if lost_disable:
            action('a', 'ha-snapshot-owner')
        ssh('a', 'start alpha')
        proof('a', 'alpha')
        if lost_disable:
            interrupted_disable = reserve_precopy(disable)
        if takeover == 'a-b':
            return lose_owner('a', 'b', 'alpha', 1)
        if not takeover:
            live_capture('a', 'b', 1, 'ha-live-backup ' + store_id)
            action('a', 'ha-probe-store ' + store_id)
            error = ssh('a', probe, fail=True)
            require('requires an explicit --ha-v1 argument' in error, error)
            action('a', 'ha-probe-clean')
            live_id, _, _ = live_backup('a', 1)
            action('a', 'ha-witness-store ' + store_id)
        # A conflicting path on B must reject a live handoff before A
        # stops or binds a new generation. Then retry with a fresh ID.
        pid = inspect('a', 'alpha', 'ready')['firecracker_pid']
        action('b', 'ha-block-target')
        ssh('a', f'ha switch alpha --to b --generation 1 --request-id {uuid4()}', fail=True)
        action('b', 'ha-unblock-target')
        owned('a', 'alpha', 1)
        require(inspect('a', 'alpha', 'ready')['firecracker_pid'] == pid, pid)
        if not takeover:
            # Keep the data link and management network up. Quorum alone must
            # not permit a live reservation or fresh start without the witness.
            link = f'srv-{resources["alpha"]} 2'
            action('a', 'ha-live-disconnect ' + link)
            action('a', 'ha-data-quorum srv-' + resources['alpha'])
            error = ssh('a', probe, fail=True)
            require('runner cannot confirm synchronized live HA owner' in error, error)
            action('a', 'ha-probe-clean')
            action('a', 'disk-only-store ' + store_id)
            require(inspect('a', 'alpha', 'ready')['firecracker_pid'] == pid, pid)
        ssh('a', 'stop alpha')
        if not takeover:
            error = ssh('a', 'start alpha', fail=True)
            require('unexpected DRBD peer 2 state' in error, error)
            action('a', 'ha-data-quorum srv-' + resources['alpha'])
            inspect('a', 'alpha', 'stopped')
            health = owned('a', 'alpha', 1)['health']
            require(health['issues'] == ['witness_missing'], health)
            action('a', 'ha-metrics witness_missing:1')
            action('a', 'ha-manual-connect ' + link)
            action('a', 'ha-witness-ready ' + link)
            placement({'alpha': 'a', 'beta': 'b'})
        ssh('a', 'start alpha')
        owned('a', 'alpha', 1)
        proof('a', 'alpha')
        for name, host, peer in pairs:
            live = name == 'alpha'
            change(host, name, f'switch {name} --to {peer} --generation 1', 2, race=live)
            owned(peer, name, 2)
            fenced(host, name)
            if not live:
                inspect(peer, name, 'stopped')
                ssh(peer, 'start ' + name)
            proof(peer, name)
        placement({'alpha': 'b', 'beta': 'a'})
        if takeover == 'b-a':
            ssh('a', 'stop beta')
            return lose_owner('b', 'a', 'alpha', 2)
        for name, host, peer in pairs:
            ssh(peer, 'stop ' + name)
            fenced(host, name)
            stale = ssh(peer, f'ha switch {name} --to {host} --generation 1 --request-id {uuid4()}', fail=True)
            require('generation' in stale or 'HA binding' in stale, stale)
            owned(peer, name, 2)

        # On this boot even a guest that can write again is not a durable thaw
        # receipt. The next kernel has no old Firecracker and can remove its LV.
        ssh('b', 'start alpha')
        proof('b', 'alpha')
        action('b', 'ha-capture-old-boot ' + store_id)
        reboot(2)
        action('b', 'ha-check-old-boot ' + resources['alpha'])
        for name, host, peer in pairs:
            fenced(host, name)
            fenced(peer, name)
            change(peer, name, f'recover {name} --generation 2', 2)
            owned(peer, name, 2)
            ssh(peer, 'start ' + name)
            proof(peer, name)
            ssh(peer, 'stop ' + name)
        placement({'alpha': 'b', 'beta': 'a'})
        check_restore('b')

        def lost_acquire(source, target, generation, cold=False):
            # Prevent the releasing daemon from consuming the acquisition
            # reply, not just the admin from reading the final receipt.
            request = str(uuid4())
            switch = f'ha switch alpha --to {target} --generation {generation} --request-id {request}'
            send(source, switch, 'abandon')
            action(target, 'ha-marker alpha HA-PREV ' + ledgers['alpha'][-1])
            action(source, 'ha-freeze')
            for _ in range(60):
                vm = query(target, 'inspect alpha')['instance']
                if vm['state'] == 'ready':
                    break
                time.sleep(.25)
            proof(target, 'alpha')
            action(source, 'kill-source')
            action(source, 'restart-source')
            interrupted = after_restart(source, 'ha operation ' + request)
            require(interrupted['phase'] == 'recovery_required' and interrupted['step'] == 'released', interrupted)
            fenced(source, 'alpha')
            generation += 1
            owned(target, 'alpha', generation)
            if cold:
                # Test switch-back while DRBD is still healthy, then lose
                # all kernel state before attempting recovery.
                ssh(target, 'stop alpha')
                for cmd in (f'switch alpha --to {source}', 'recover alpha'):
                    if cmd == 'recover alpha':
                        reboot(3)
                        fenced(target, 'alpha')
                    ssh(target, f'ha {cmd} --generation {generation} --request-id {uuid4()}', fail=True)
                    owned(target, 'alpha', generation)
                    require(query(source, 'ha operation ' + request) == interrupted, interrupted)
            confirmed = query(source, switch)
            require(confirmed['phase'] == 'completed' and confirmed['step'] == 'standby' and
                    confirmed['generation'] == generation and confirmed['operation_id'] == request, confirmed)
            owned(target, 'alpha', generation)
            if not cold:
                require(inspect(target, 'alpha', 'ready')['firecracker_pid'] == vm['firecracker_pid'], vm)

        ssh('b', 'start alpha')
        proof('b', 'alpha')
        lost_acquire('b', 'a', 2)
        ssh('a', 'stop alpha')
        change('a', 'beta', 'switch beta --to b --generation 2', 3)
        owned('b', 'beta', 3)
        fenced('a', 'beta')
        inspect('b', 'beta', 'stopped')
        placement({'alpha': 'a', 'beta': 'b'})

        def retire(host, name, generation, stale=None):
            change(host, name, f'disable {name} --pool local --generation {generation}', generation)
            check_return(host, name, stale)
            change(host, name, f'purge {resources[name]} --generation {generation}', generation)

        retire('b', 'beta', 3)
        ssh('a', 'start alpha')
        proof('a', 'alpha')
        lost_acquire('a', 'b', 3, cold=True)
        change('b', 'alpha', 'recover alpha --generation 4', 4)
        change('b', 'alpha', 'switch alpha --to a --generation 4', 5)
        owned('a', 'alpha', 5)
        change('a', 'alpha', 'switch alpha --to b --generation 5', 6)
        placement({'alpha': 'b'})
        # B's return images were empty at materialization. Only the copied
        # replicas can supply the complete ledger on the first local start.
        retire('b', 'alpha', 6, stale=(first, first_digest))
        placement({})

        # Roll back only srv's SQLite state. The old local images and the
        # runner's durable fence on A must survive disable and purge on B.
        action('a', 'ha-old-db')
        stale = after_restart('a', 'ha status alpha')
        require(stale['phase'] == 'unbound', stale)
        inspect('a', 'alpha', 'stopped')
        fenced('a', 'alpha')
        error = ssh('a', 'backup create alpha --store shared --wait', fail=True)
        require('runner cannot confirm absence of HA backup fence' in error, error)
        action('a', 'ha-current-db')
        after_restart('a', 'list')

        # Bind the same live policy on both hosts before re-enable.
        slot = (int(time.time()) // 3600 + 1) * 3600
        for host in hosts:
            action(host, f'backup-clock {slot + 60}')
        for host in ('a', 'b'):
            bind_live_policy(host)
        old = resources.pop('alpha')
        plan = query('b', 'ha plan alpha --to a')
        require(not plan['blockers'] and plan['nodes'][0]['retained_instance_id'] == identities['alpha'][0], plan)
        change('b', 'alpha', 'enable alpha --to a', 1)
        require(resources['alpha'] != old, resources)
        owned('b', 'alpha', 1)

        published = live_slot('b', slot)
        previous = ledger_digest('alpha')
        ssh('b', 'stop alpha')
        # Changing only the target's policy must fail before ownership moves.
        action('a', 'ha-policy')
        error = ssh('b', f'ha switch alpha --to a --generation 1 --request-id {uuid4()}', fail=True)
        require('switch-preflight node 0' in error, error)
        owned('b', 'alpha', 1)
        inspect('b', 'alpha', 'stopped')
        action('a', 'ha-live-policy')
        change('b', 'alpha', 'switch alpha --to a --generation 1', 2)
        owned('a', 'alpha', 2)
        inspect('a', 'alpha', 'stopped')
        standby = query('b', 'backup schedule')['instances']
        require(all(row['name'] != 'alpha' for row in standby), standby)
        require(scheduled('a', slot) == published, published)
        action('a', 'ha-policy-hooks 0')

        # A stopped owner can confirm an existing slot, not create the next.
        scheduler_log['a'] = logs['a'].stat().st_size
        for host in hosts:
            action(host, f'backup-clock {slot + 3660}')
        wait_log('a', 'msg="scheduled backup deferred" instance=alpha reason="live HA policy requires a running owner')
        inspect('a', 'alpha', 'stopped')
        action('a', 'ha-policy-hooks 0')
        rows = query('a', 'backup list alpha --store shared')['backups']
        require(not any(row.get('slot') == slot + 3600 for row in rows), rows)
        following = live_slot('a', slot + 3600)
        require(following != published, following)
        action('b', 'ha-policy-hooks 1')
        for saved, digest in ((published, previous), (following, ledger_digest('alpha'))):
            ssh('a', f'backup restore {saved} livecopy --storage btrfs --store shared --wait')
            restored_ledgers('a', 'livecopy', digest)
            ssh('a', 'volume detach livecopy db')
            ssh('a', 'volume delete livecopy db --confirm')
            ssh('a', 'delete livecopy')
        ssh('a', 'stop alpha')
        retire('a', 'alpha', 2)
        placement({})
        print('PASS ha-cluster regular', flush=True)
