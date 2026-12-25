"""Interrupt the store transport, keeping the admin SSH channel intact."""

from cluster import require


def interrupt(ssh, host, fault, cmd):
    ssh('store', 'arm ' + fault)
    try:
        ssh(host, cmd, fail=True)
    finally:
        hit = ssh('store', 'disarm')
        require(hit == fault, (fault, hit))


def check_faults(transport, host, ssh, query, good_id):
    def inventory():
        rows = query(host, 'backup list alpha --store shared')['backups']
        ids = {row['id'] for row in rows}
        require(len(ids) == len(rows) and good_id in ids, rows)
        return ids

    def drill(backup):
        return f'backup restore-test {backup} --store shared --wait'

    require(transport in ('ssh', 's3'), transport)
    before = inventory()
    create = 'backup create alpha --store shared --wait'
    if transport == 'ssh':
        interrupt(ssh, host, 'upload', create)
        unchanged = inventory()
        require(unchanged == before, (before, unchanged))
    ssh(host, create)

    after = inventory()
    require(before < after and len(after - before) == 1, (before, after))
    newest, = after - before
    if transport == 'ssh':
        interrupt(ssh, host, 'restore', drill(newest))
    else:
        interrupt(ssh, host, 'denied', drill(newest))
        interrupt(ssh, host, 'read', drill(newest))
        # A generation-private index can go missing without damaging chunks
        # shared with the older backup. Recover that backup before repair.
        ssh('store', 'hide-index ' + newest)
        try:
            interrupt(ssh, host, 'missing', drill(newest))
            ssh(host, drill(good_id))
        finally:
            ssh('store', 'return-index ' + newest)

    if transport == 'ssh':
        ssh(host, drill(good_id))
    ssh(host, drill(newest))
    require(inventory() == after, after)
    return newest
