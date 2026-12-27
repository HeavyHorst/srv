"""Local backups restore only onto the original VM record, never a clone."""

import re

from cluster import require


def local_round(ssh, query, action, nodes, change, owned, proof, inspect, check_return):
    # Keep the disposable VM on A: neither the backups nor the instance
    # record can follow a switch. B never needs a materialized guest.
    name = 'localcheck'

    def write_ledger():
        ssh('a', 'start ' + name)
        proof('a', name)
        ssh('a', 'stop ' + name)
        inspect('a', name, 'stopped')

    def hashes():
        node = nodes['a']
        result = []
        for cmd in ('root-hash ' + name, f'volume-hash {name}/db/data.img'):
            node.advance(cmd)
            digest = node.until(cmd.split()[0].upper() + ' ').split()[1]
            require(re.fullmatch('[0-9a-f]{64}', digest), digest)
            node.until('DONE ' + cmd)
            result.append(digest)
        return result

    def unbound():
        status = query('a', 'ha status ' + name)
        require(status['phase'] == 'unbound', status)
        inspect('a', name, 'stopped')

    def save():
        unbound()
        expected = hashes()
        backup = query('a', 'backup create ' + name)['backup']
        require([v['id'] for v in backup['volumes'] if v['attached']] == ['db'], backup)
        backup_id = backup['id']
        ssh('a', f'backup verify-local {name} {backup_id}')
        return backup_id, expected

    ssh('a', f'new {name} --guest-network host --ram 128M --cpus 1 --rootfs-size 80M')
    ssh('a', 'stop ' + name)
    ssh('a', f'volume create {name} db --size 16M')
    write_ledger()
    before, original = save()
    change('a', name, f'enable {name} --to b', 1)
    owner = owned('a', name, 1)
    write_ledger()
    # A stopped owner rules out the ordinary running-VM restore guard.
    error = ssh('a', f'restore {name} {before}', fail=True)
    require('fenced by HA operation ' + owner['operation_id'] in error, error)
    owned('a', name, 1)
    change('a', name, f'disable {name} --pool local --generation 1', 1)
    backups = query('a', 'backup list ' + name)['backups']
    require([row['id'] for row in backups] == [before], backups)
    # Prove the returned disks and an isolated offsite copy before exercising
    # local restore, which can only replace the original instance's images.
    check_return('a', name)
    after, latest = save()
    require(before != after and all(a != b for a, b in zip(original, latest)), (original, latest))

    # Compare both complete images before a boot can modify either one.
    for backup_id, expected in ((before, original), (after, latest)):
        unbound()
        ssh('a', f'restore {name} {backup_id}')
        unbound()
        actual = hashes()
        require(actual == expected, (backup_id, actual, expected))
    # Make a stale copy under a fresh backup ID distinguishable on both disks.
    write_ledger()
    at_purge = hashes()
    require(all(a != b for a, b in zip(latest, at_purge)), (latest, at_purge))
    prior = {row['id'] for row in query('a', 'backup list ' + name)['backups']}
    change('a', name, f'purge {owner["resource_id"]} --generation 1', 1)
    current = {row['id'] for row in query('a', 'backup list ' + name)['backups']}
    require(prior < current and len(current) == len(prior) + 1, (prior, current))
    purge_id, = current - prior
    ssh('a', f'backup verify-local {name} {purge_id}')
    ssh('a', f'restore {name} {purge_id}')
    actual = hashes()
    require(actual == at_purge, (purge_id, actual, at_purge))
    write_ledger()

    # Include the automatic purge backup in cleanup.
    for row in query('a', 'backup list ' + name)['backups']:
        ssh('a', f'backup delete {name} {row["id"]}')
    ssh('a', f'volume detach {name} db')
    ssh('a', f'volume delete {name} db --confirm')
    ssh('a', 'delete ' + name)
    for host in ('a', 'b'):
        action(host, 'lv-clean')
    print('PASS ha-cluster local backup', before, after, flush=True)
