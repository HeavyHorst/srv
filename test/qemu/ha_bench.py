"""Paired HA handoffs. Recompute with: python3 ha_bench.py LOGS/ha-bench.jsonl"""

from collections import defaultdict
from functools import cache
import hashlib
import json
import math
from pathlib import Path
import shutil
from statistics import median
import sys
import tempfile
import time
from uuid import uuid4

from cluster import common_data, require

# Probes sleep 100 ms between requests. Allow one 1 s wget timeout and jitter.
PROBE_LIMIT_S = 1.5


@cache
def pattern():
    return common_data()[:(4 << 20)-16]


@cache
def payload(n):
    # Reconstruct each slot from the last external ACK, not from guest files.
    digest = hashlib.sha256()
    for slot in range(min(n, 64)):
        generation = n - (n-slot-1) % 64
        digest.update(f'{generation:016d}'.encode())
        digest.update(pattern())
    return min(n, 64) << 22, digest.hexdigest()


def prepare(base, root):
    inner = base / 'inner'
    shutil.copyfile(Path(__file__).with_name('ha-bench-guest.sh'), inner / 'bench')
    shutil.copyfile(Path(__file__).with_name('ha-bench.sh'), root / 'ha-bench.sh')
    (inner / 'patterns').write_bytes(pattern())
    init = inner / 'etc/inittab'
    init.write_text(init.read_text().replace('sh /boot', 'sh /bench'))


def cases(suite):
    if suite == 'latency':
        yield dict(suite=suite, repeat=1, db_mib=8192, load=256, direction='enable', method='precopy')
        return
    sizes = {'smoke': (16,), 'small': (384,), '8192': (8192,), 'quick': (384, 8192), 'all': (384, 8192)}[suite]
    for repeat in range(1 if suite in ('smoke', 'quick') else 5):
        for size in sizes:
            for load in ((4,) if suite == 'smoke' else (0, 4, 256, 'overload')):
                for i, direction in enumerate(('enable', 'disable')):
                    methods = ('offline', 'precopy')
                    for method in (methods[::-1] if (repeat+i) % 2 else methods):
                        spec = dict(suite=suite, repeat=repeat+1, db_mib=size, load=load,
                                    direction=direction, method=method)
                        if direction == 'disable' and load == 'overload':
                            spec['candidate_write_bps'] = 10 << 20
                        if direction == 'enable' and load == 'overload' and size == 8192:
                            spec['peer_write_bps'] = 24 << 20
                        yield spec


def availability(samples, boots, launch, load, drain):
    require(all(math.isfinite(t) and ((boot is None and n is None) or
                (boot in boots and type(n) is int and n >= 0)) for t, boot, n in samples), 'bad sample')
    require(all(a[0] < b[0] for a, b in zip(samples, samples[1:])), 'unordered samples')
    # Even during the reboot we need evidence that the sampler kept running.
    require(all(b[0]-a[0] <= PROBE_LIMIT_S for a, b in zip(samples, samples[1:])), 'missing HTTP probes')
    good = [(t, boot, n) for t, boot, n in samples if boot]
    require(len(good) >= 2 and all(a[0] < b[0] and a[2] <= b[2] for a, b in zip(good, good[1:])), good)
    old = [row for row in good if row[1] == boots[0]]
    new = good[len(old):]
    require(old and old == good[:len(old)] and old[0][2] == 0, good)
    require(drain >= 64 if load == 'overload' else drain*4 == load == old[-1][2]*4, old[-1])
    require(good[-1][2] == drain, (good[-1], drain))
    # Recompute from raw samples, including preparation, not cached JSONL fields.
    same_boot = max((b[0]-a[0] for a, b in zip(good, good[1:]) if a[1] == b[1]), default=0)
    require(same_boot <= PROBE_LIMIT_S and samples[-1][0]-good[-1][0] <= PROBE_LIMIT_S,
            'HTTP gap outside boot transition exceeds 1.5 s')
    result = dict(confirmed=old[-1][2], recovered=good[-1][2], failures=len(samples)-len(good),
                  max_http_gap_s=max(b[0]-a[0] for a, b in zip(good, good[1:])))
    if launch is None:
        require(not new and len(boots) == 1, good)
        return result
    require(len(boots) == 2 and new and all(b == boots[1] and n == new[0][2] for _, b, n in new), new)
    require(old[-1][0] < launch < new[0][0] and any(old[-1][0] < t < new[0][0] and not boot
                                                    for t, boot, _ in samples), (launch, result))
    result.update(http_s=new[0][0]-old[-1][0], boot_s=new[0][0]-launch)
    return result


def overload(row):
    # Measure confirmed gross traffic, not outstanding changes: repeated
    # writes to a slot coalesce and do not prove failure to converge.
    start, end = row['writer_window']
    drain = row['drain_at']
    require(row['begin_at'] <= start < end <= drain and math.isfinite(drain) and
            (row['snapshot'] is None or drain < row['snapshot']), 'invalid writer window')
    points = [(t, n) for t, boot, n in row['samples'] if boot == row['boots'][0] and start <= t <= drain]
    measured = [(t, n) for t, n in points if t <= end]
    limit = PROBE_LIMIT_S
    require(len(measured) >= 2 and measured[0][1] >= 64 and
            measured[0][0]-start <= limit and end-measured[-1][0] <= limit, 'missing writer coverage')
    advances = [t for (_, a), (t, b) in zip(points, points[1:]) if b > a]
    stamps = [start, *advances, drain]
    # A reverse live cut deliberately freezes the filesystems. Only deduct
    # acknowledged holds from the stall check, never from throughput or HTTP.
    holds = row.get('freezes', [])
    if row['direction'] == 'disable' and row['method'] == 'precopy':
        (f1, t1), (f2, t2) = holds
        require(start <= f1 < t1 <= end < f2 < t2 <= drain and max(t1-f1, t2-f2) <= 15,
                'invalid snapshot holds')
    else:
        require(not holds, 'unexpected snapshot holds')
    probes = [start, *(t for t, _ in points), drain]
    require(max(b-a for a, b in zip(probes, probes[1:])) <= limit, 'missing writer probes')
    gap = max(b-a for a, b in zip(stamps, stamps[1:]))
    active_gap = max(b-a-sum(max(0, min(b, t)-max(a, f)) for f, t in holds)
                     for a, b in zip(stamps, stamps[1:]))
    require(active_gap <= limit, 'writer stalled or missing probes')
    gross = (measured[-1][1]-measured[0][1])*4
    values = dict(writer_mib_s=gross/(end-start), gross_mib=gross, unique_changed_mib=min(gross, 256),
                  writer_active_max_gap_s=active_gap,
                  writer_max_gap_s=gap, writer_to_drain_s=drain-start,
                  writer_to_drain_mib_s=(row['drain']-measured[0][1])*4/(drain-start))
    if row['method'] == 'precopy':
        db, = [d for d in row['load_disks'] if d['id'] == 'db']
        require(db['verified_bytes'] >= db['written_bytes'] >= 256 << 20, db)
        require(math.isfinite(row['copy_s']) and row['copy_s'] > 0, 'invalid copy time')
        values['delta_mib_s'] = sum(d['written_bytes'] for d in row['load_disks'])/(1 << 20)/row['copy_s']
        tail = [(t, n) for t, n in points if t > end]
        require(tail and tail[0][0]-end <= limit and row['drain'] > tail[0][1], 'no progress after sync')
        values['post_sync_writer_mib_s'] = (row['drain']-tail[0][1])*4/(drain-end)
    return values


def measure(row, nodes, vm, ledger, ssh, query, reserve, proof):
    node = nodes['a']

    def action(cmd):
        node.advance(cmd)
        node.until('DONE ' + cmd, timeout=2120)

    def clock():
        node.advance('bench-clock')
        now = float(node.until('BENCH-CLOCK ').split()[1])
        node.until('DONE bench-clock')
        return now

    def stats():
        values = {}
        for h in ('a', 'b'):
            node = nodes[h]
            node.advance('bench-stats')
            _, now, *counts = node.until('BENCH-STATS ').split()
            node.until('DONE bench-stats')
            keys = ('tx_bytes', 'rx_bytes', 'read_bytes', 'write_bytes', 'pool_used_bytes')
            values[h] = dict(zip(keys, map(int, counts), strict=True), uptime=float(now))
        return values

    db, load, direction = row['db_mib'], row['load'], row['direction']
    precopy = row['method'] == 'precopy'
    cmd = 'ha enable alpha --to b' if direction == 'enable' else 'ha disable alpha --pool local --generation 1'
    row.update(logical_bytes=(80+db) << 20, abort=None, comparisons=[], boots=ledger)
    action(f"bench-watch {vm['guest_ip'].split('/')[0]} {direction} {db}")
    row['before'] = stats()
    row['begin_at'] = clock()
    begin_total = time.monotonic()
    if precopy:
        job = reserve(cmd)['operation_id']
        start = time.monotonic()
        row['reserve_s'] = start-begin_total
        sync = query('a', f'ha sync {job} --round 0 --request-id {uuid4()}')
        row['sync_s'] = time.monotonic()-start
        require(sync['operation_id'] == job and sync['round'] == 1 and sync['step'] == 'prepared', sync)
        row['sync_disks'] = sync['disks']
    start = time.monotonic()
    if load:
        action(f'bench-write {load}')
    row['load_s'] = time.monotonic()-start
    current = 1
    if load == 'overload':
        begin = clock()
        if precopy:
            start = time.monotonic()
            delta = query('a', f'ha sync {job} --round 1 --request-id {uuid4()}')
            row.update(copy_s=time.monotonic()-start, load_disks=delta['disks'])
            require(delta['operation_id'] == job and delta['round'] == 2 and delta['step'] == 'prepared', delta)
            current = 2
        else:
            time.sleep(5)
        row['writer_window'] = (begin, clock())
    # Same convergence allowance after the last round for every workload:
    # one measured full pass plus 50% jitter margin. The writer stays active.
    pause = time.monotonic()
    if precopy:
        time.sleep(1.5 * row['sync_s'])
    row['handoff_at'] = clock()
    started = time.monotonic()
    row['pause_s'] = started-pause
    if precopy:
        attempt = uuid4()
        try:
            op = query('a', f'ha commit {job} --round {current} --request-id {attempt}')
        except RuntimeError:
            pending = query('a', 'ha operation ' + job)
            refusal = query('a', f'ha operation {attempt}')
            if not (load == 'overload' and refusal['phase'] == 'blocked' and pending['step'] == 'prepared'
                    and pending['round'] == current+1 and pending['downtime'] == 'not converging'):
                raise
            row.update(abort=pending['downtime'], fresh_disks=pending['disks'])
            require(query('a', 'inspect alpha')['instance']['firecracker_pid'] == vm['firecracker_pid'], pending)
    else:
        ssh('a', 'stop alpha')
        row['stop_s'] = time.monotonic()-started
        job = str(uuid4())
        start = time.monotonic()
        op = query('a', f'{cmd} --request-id {job}')
        row['copy_s'] = time.monotonic()-start
        start = time.monotonic()
        ssh('a', 'start alpha')
        row['start_s'] = time.monotonic()-start
    end = time.monotonic()
    row.update(handoff_s=end-started, command_total_s=end-begin_total)
    row['after'] = stats()
    report = 'bench-report ' + ('abort' if row['abort'] else 'complete')
    node.advance(report)
    _, snapshot, launch = node.until('BENCH-LAUNCH ').split()
    row['snapshot'] = None if snapshot == '-' else float(snapshot)
    row['launch'] = None if launch == '-' else float(launch)
    if load:
        _, boot, n, stamp = node.until('BENCH-DRAIN ').split()
        row.update(drain_boot=boot, drain=int(n))
        if load == 'overload':
            row['drain_at'] = float(stamp)
    else:
        row.update(drain_boot=ledger[0], drain=0)
    samples = row['samples'] = []
    while True:
        line = node.until('BENCH-')
        if line == 'BENCH-END':
            break
        if line.startswith('BENCH-FROZEN '):
            thaw = node.until('BENCH-')
            require(thaw.startswith('BENCH-THAWED '), thaw)
            row.setdefault('freezes', []).append((float(line.split()[1]), float(thaw.split()[1])))
            continue
        tag, t, boot, *count = line.split()
        require(tag == 'BENCH-HTTP', line)
        samples.append((float(t), None, None) if boot == '-' else (float(t), boot, int(count[0])))
    node.until('DONE ' + report)
    if row['abort']:
        ssh('a', f'ha abort {job} --round {current+1} --request-id {uuid4()}')
        require(query('a', 'inspect alpha')['instance']['firecracker_pid'] == vm['firecracker_pid'], job)
    else:
        require(op == query('a', 'ha operation ' + job) and op['phase'] == 'completed' and
                op['action'] == direction and op['instance_id'] == vm['id'] and op['generation'] == 1, op)
        row['resource_id'] = op['resource_id']
        proof('a', 'alpha')
        node.advance('bench-compare')
        for _ in range(2):
            _, source, target, size, result = node.until('BENCH-COMPARE ', timeout=2120).split()
            row['comparisons'].append(dict(source=source, target=target, size=int(size), result=result))
        node.until('DONE bench-compare')
    node.advance('bench-payload')
    _, boot, count, size, digest = node.until('BENCH-PAYLOAD ', timeout=200).split()
    node.until('DONE bench-payload')
    row.update(payload_boot=boot, payload_count=int(count), payload_bytes=int(size), payload_sha256=digest)
    row.update(validate(row))


def validate(row):
    db, load, boots = row['db_mib'], row['load'], row['boots']
    live = row['method'] == 'precopy'
    require(row['logical_bytes'] == (80+db) << 20, 'logical size')
    require(boots and row['drain_boot'] == boots[0] and row['payload_boot'] == boots[-1] and
            type(row['drain']) is int and row['payload_count'] == row['drain'], 'drain mismatch')
    require((row['payload_bytes'], row['payload_sha256']) == payload(row['drain']), 'payload mismatch')
    values = availability(row['samples'], boots, row['launch'], load, row['drain'])
    require(row['before']['a']['uptime'] <= row['begin_at'] < row['after']['a']['uptime'], 'invalid start')
    require(next(t for t, boot, _ in row['samples'] if boot) <= row['begin_at'], 'missing HTTP baseline')
    cut, end = row['handoff_at'], row['after']['a']['uptime']
    require(row['begin_at'] <= cut <= end and any(boot == boots[0] and 0 <= cut-t <= PROBE_LIMIT_S
            for t, boot, _ in row['samples']), 'missing HTTP coverage before handoff')
    if row['abort'] is not None:
        require(any(boot == boots[0] and abs(end-t) <= PROBE_LIMIT_S for t, boot, _ in row['samples']),
                'missing HTTP coverage at refusal')
        require(live and load == 'overload' and row['abort'] == 'not converging' and
                row['launch'] is None and row['snapshot'] is None and row['comparisons'] == [], 'invalid refusal')
    else:
        require(row['resource_id'] and cut < row['snapshot'] < row['launch'], 'missing launch')
        values['total_s'] = next(t for t, boot, _ in row['samples'] if boot == boots[-1])-row['begin_at']
        values['snapshot_s'] = row['launch']-row['snapshot']
        comparisons = row['comparisons']
        require(len({d['source'] for d in comparisons}) == 2 and len(comparisons) == 2, 'missing disks')
        for mib, disk in zip((80, db), comparisons):
            require(disk['source'].startswith('srv-') and disk['target'] == f'cut{mib}' and
                    disk['size'] == mib << 20 and disk['result'] == 'equal', disk)
    phases = ['command_total_s', 'handoff_s', 'load_s', 'pause_s']
    if live:
        phases.extend(('reserve_s', 'sync_s'))
        require(row['pause_s'] >= 1.5*row['sync_s'] > 0, 'short convergence interval')
        disks = row['sync_disks']
        require(len(disks) == 2 and len({d['id'] for d in disks}) == 2 and
                all(d['written_bytes'] == (db if d['id'] == 'db' else 80) << 20 for d in disks) and
                all(d['verified_bytes'] == d['written_bytes'] for d in disks), 'incomplete first round')
    else:
        phases.extend(('stop_s', 'copy_s', 'start_s'))
    if load == 'overload':
        values.update(overload(row))
    for k in phases:
        require(math.isfinite(row[k]) and 0 <= row[k] <= row['command_total_s'], k)
        values[k] = row[k]
    for h in ('a', 'b'):
        before, after = row['before'][h], row['after'][h]
        require(0 < before['uptime'] < after['uptime'] and math.isfinite(after['uptime']), 'uptime')
        for phase in ('before', 'after'):
            used = row[phase][h]['pool_used_bytes']
            require(type(used) is int and 0 <= used < (1024+5*(80+db)) << 20 and (used or h == 'b'), 'pool')
            values[f'{h}_{phase}_pool_bytes'] = used
        for k in ('tx_bytes', 'rx_bytes', 'read_bytes', 'write_bytes'):
            require(type(before[k]) is int and type(after[k]) is int and 0 <= before[k] <= after[k], k)
            values[k] = values.get(k, 0) + after[k]-before[k]
    return values


def summarize(rows):
    require(rows and rows[0].get('suite') in ('smoke', 'small', '8192', 'quick', 'all', 'latency'), 'missing suite')
    expected = list(cases(rows[0]['suite']))
    require(len(rows) == len(expected), 'incomplete matrix')
    groups = defaultdict(list)
    for spec, row in zip(expected, rows):
        require(all(row.get(k) == v for k, v in spec.items()) and 'error' not in row, spec)
        try:
            values = validate(row)
        except (KeyError, TypeError, ValueError, AttributeError) as exc:
            raise RuntimeError(f'invalid evidence for {spec}: {exc}') from exc
        groups[row['db_mib'], row['load'], row['direction'], row['method']].append(values)
    # Matrix order was checked above: each group is in repetition order,
    # even when the offline measurement precedes its reference round.
    for key, values in groups.items():
        if key[1] != 'overload':
            continue
        for v, live in zip(values, groups[(*key[:3], 'precopy')], strict=True):
            ref = v['reference_mib_s'] = (80+key[0])/live['sync_s']
            v['overloaded'] = min(v['writer_mib_s'], v['writer_to_drain_mib_s'],
                                  v.get('post_sync_writer_mib_s', math.inf)) > ref
    for key, values in groups.items():
        completed = [v for v in values if 'http_s' in v]
        # Do not let a refusal or a missing comparison improve a median.
        result = dict(zip(('db_mib', 'load', 'direction', 'method'), key))
        result.update(attempts=len(values), completed=len(completed))
        if key[1] == 'overload':
            result['underdriven'] = sum(not v['overloaded'] for v in values)
            result['reference_mib_s_by_repeat'] = [v['reference_mib_s'] for v in values]
        if len(values) == 1:
            yield dict(result, **values[0])
            continue
        pair = [groups[(*key[:3], method)] for method in ('offline', 'precopy')]
        if all(len(group) == 5 and all('http_s' in v and v.get('overloaded', True) for v in group) for group in pair):
            for k in values[0]:
                if k != 'overloaded':
                    result['median_'+k] = round(median(v[k] for v in values), 3)
        yield result


def report(rows):
    results = list(summarize(rows))
    for result in results:
        print(json.dumps(result, sort_keys=True))
    require(not any(r.get('underdriven') for r in results), 'overload not reached; see writer and copy rates')


def matrix(base, guest, args, archive, run):
    args.logs.mkdir(parents=True, exist_ok=True)
    rows = []
    with (args.logs / 'ha-bench.jsonl').open('x') as out:
        for i, row in enumerate(cases(args.ha_bench)):
            print('HA-BENCH', row, flush=True)
            with tempfile.TemporaryDirectory(dir=base) as tmp:
                case = Path(tmp)
                try:
                    run(case, guest, args, archive, bench=row)
                except BaseException as exc:
                    row['error'] = str(exc)
                    raise
                finally:
                    print(json.dumps(row, sort_keys=True), file=out, flush=True)
                    for log in case.glob('*.log'):
                        shutil.copyfile(log, args.logs / f'{i:03}-{log.name}')
            rows.append(row)
    report(rows)
    print('PASS ha-bench', args.ha_bench, len(rows), flush=True)


if __name__ == '__main__':
    report([json.loads(line) for line in Path(sys.argv[1]).read_text().splitlines()])
