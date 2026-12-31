"""Native snapshots below DRBD, never run LVM on the test driver."""
from contextlib import ExitStack
from pathlib import Path
import hashlib
import json
import math
import queue
import re
import shutil
import subprocess
import threading
import time

from cluster import require
from drbd_live import call, power_cut, wait


def prepare_snapshot(root):
    shutil.copyfile(Path(__file__).with_name('drbd-snapshot.sh'), root / 'drbd-live.sh')
    conf = root / 'drbd-ha.conf'
    lines = []
    for line in conf.read_text().splitlines():
        line = line.replace('/dev/vda', '/dev/vg/d0').replace('/dev/vdb', '/dev/vg/d1')
        lines.append(line)
        if 'volume 1 ' in line:
            lines.append(line.replace('volume 1', 'volume 2').replace('drbd1', 'drbd2').replace('vg/d1', 'vg/d2'))
    conf.write_text('\n'.join(lines)+'\n')


def healthy(s):
    return (s.count('replication:Established') == 6 and s.count('peer-disk:UpToDate') == 3
            and s.count(' disk:UpToDate') == 3 and s.count(' quorum:yes') == 3 and ' suspended:no' in s)


def drain(path):
    deadline = time.monotonic()+5
    while not path.read_bytes().endswith(b'SNAP-END'):
        require(time.monotonic() < deadline, ('serial drain', path))
        time.sleep(.001)


def observe(path, ready, done, rows):
    with path.open('rb') as stream:
        ready.set()
        buf = b''
        while True:
            final = done.is_set()
            buf += stream.read()
            while b'\n' in buf:
                line, buf = buf.split(b'\n', 1)
                if line.startswith(b'SNAP-ACK '):
                    rows.append((time.monotonic_ns(), parse_ack(line)))
            if final:
                require(not buf.startswith(b'SNAP-ACK'), buf)
                return
            done.wait(.001)


def dist(values):
    vals = sorted(values)
    return [round(vals[math.ceil(len(vals)*q)-1], 2) for q in (.5, .95, .99, 1)]


def counters(a, live=False):
    lines = call(a, 'stats').splitlines()
    cpu = list(map(int, next(x for x in lines if x.startswith('cpu ')).split()[1:9]))
    disks = [list(map(int, x.split())) for x in lines if re.fullmatch(r'[0-9 ]+', x)]
    require(len(disks) == 3, lines)
    snapshots = [x for x in lines if re.match(r'vg-s[012]: ', x)]
    require(len(snapshots) == (3 if live else 0) and not any('Invalid' in x for x in snapshots), lines)
    return sum(cpu), cpu[3]+cpu[4], *(sum(d[i] for d in disks) for i in (0, 3, 4, 7))


def usage(a, before, live=False):
    total, idle, reads, read_ms, writes, write_ms = [y-x for x, y in zip(before, counters(a, live))]
    return dict(cpu_pct=round(100*(total-idle)/total, 2) if total else None,
                reads=reads, drbd_read_ms=round(read_ms/reads, 3) if reads else None,
                writes=writes, drbd_write_ms=round(write_ms/writes, 3) if writes else None)


def store_call(a, cmd, timeout):
    # Timestamp progress as it arrives, not when the shell finishes cleanup.
    a.advance(cmd)
    while True:
        try:
            line = a.lines.get(timeout=timeout)
        except queue.Empty:
            raise RuntimeError(('store stalled', cmd)) from None
        require(line not in (None, 'SRV-FAIL'), cmd)
        if line == 'DONE '+cmd:
            return
        yield time.monotonic_ns(), line


def save_store(a, sizes, live):
    before = counters(a, live)
    cmd = ('save live ' if live else 'save stopped ')+sizes
    start = time.monotonic_ns()
    result = list(store_call(a, cmd, 35))
    end = time.monotonic_ns()
    require(result and result[-1][1] == 'STORE-SAVED', result[-5:])
    stats = usage(a, before, live)
    stats['MiB/s'] = round(sum(map(int, sizes.split()))/2048*1e9/(end-start), 2)
    stats['read'] = start, end
    # Large streams report every 128 MiB. Exclude command startup and publication
    # from the overlap proof; small smoke disks may emit no progress at all.
    progress = [t for t, line in result if line.startswith('STORE save ')]
    if live and len(progress) >= 2:
        stats['stream'] = progress[0], progress[-1]
    return stats


def recover_store(a, rows, seq, token):
    digest = hashlib.sha256()
    for _, row in rows[:seq]:
        digest.update(row[2].encode())
    start = time.monotonic_ns()
    markers = [(t, line) for t, line in store_call(a, 'recover-store', 900)
               if line.startswith(('STORE-', 'SNAP-READY '))]
    end = time.monotonic_ns()
    require([line for _, line in markers] == [f'STORE-ACKS {digest.hexdigest()}', 'STORE-VERIFIED',
                                             'STORE-RESTORED', f'SNAP-READY {seq} {token}'], markers)
    _, verified, purged, ready = [t for t, _ in markers]
    print('RESTORE', markers[-1][1], 'seconds', round((verified-start+ready-purged)/1e9, 3),
          'verify_inclusive_s', round((verified-start)/1e9, 3), 'boot_s', round((ready-purged)/1e9, 3),
          'purge_s', round((purged-verified)/1e9, 3), 'unlink_s', round((end-ready)/1e9, 3), flush=True)


def bench(a, b, source, sizes, cycles, label, interval, load, endurance, kind):
    from concurrent.futures import ThreadPoolExecutor
    require(call(a, 'boot').splitlines()[-1] == 'SNAP-READY 0 empty', label)
    if load:
        mib = 8 if load in ('smoke', 'delta') else int(load)*1024
        require(call(a, 'load').endswith(f'SNAP-LOADED {mib}'), label)
        before = counters(a)
    rows, samples = [], []
    ready, done = threading.Event(), threading.Event()
    with ThreadPoolExecutor(max_workers=1) as pool:
        observer = pool.submit(observe, a.acks, ready, done, rows)
        try:
            require(ready.wait(5), 'observer not ready')
            call(a, f'run {interval}')
            time.sleep(5 if load else 2)
            if load:
                print(label, 'baseline', usage(a, before), flush=True)
                before = counters(a)
            baseline = len(rows)
            require(baseline >= 2, 'missing external ACKs')
            copies = 1 if load and load not in ('smoke', 'delta') and not endurance else min(5, cycles)
            measure(a, b, source, sizes, cycles, label, rows, samples, load, copies if sizes else 0, kind)
            if load:
                print(label, 'series', usage(a, before), flush=True)
            call(a, 'stop')
            drain(a.acks)
        finally:
            done.set()
            observer.result()
    with a.acks.with_suffix('.timings.log').open('w') as f:
        json.dump(dict(label=label, baseline=baseline, samples=samples, rows=rows), f)
    require([int(row[1]) for _, row in rows] == list(range(1, len(rows)+1)), 'ACK gap or duplicate')
    if load:
        for name, batch in [('baseline', rows[:baseline]), ('series', rows[baseline:])]:
            print(label, name, 'fsync_ms', dist(int(row[5])/1e6 for _, row in batch),
                  'ack_ms', dist((y[0]-x[0])/1e6 for x, y in zip(batch, batch[1:])), flush=True)
    # A stopped guest has no write interval. One control per backend and fill suffices.
    stopped = False
    if load and load != 'delta' and (interval == 0 or endurance or load == 'smoke'):
        print(label, 'stopped', save_store(a, sizes, False), flush=True)
        recover_store(a, rows, len(rows), rows[-1][1][2])
        stopped = True
    gaps = [y[0]-x[0] for x, y in zip(rows, rows[1:])]
    guest = [(int(y[1][4])-int(x[1][4]))/1000 for x, y in zip(rows, rows[1:])]
    cuts = [gaps[s['seq']-1]/1e6 for s in samples]
    for phase in ('freeze', 'read', 'drop'):
        spans = [s[phase] for s in samples if phase in s]
        if spans:
            peaks = [max(g for (t, _), g in zip(rows, gaps) if t <= end and t+g >= start)
                     for start, end in spans]
            print(label, phase, 'ms', dist((y-x)/1e6 for x, y in spans), 'ack_ms', dist(g/1e6 for g in peaks))
    def rate(batch):
        return round((len(batch)-1)*1e9/(batch[-1][0]-batch[0][0]), 2)
    restored = sum('restored' in s for s in samples)
    print('RESULT', label, len(rows), 'cut_ack', dist(cuts), 'restores', restored,
          'guest_ms', dist(guest), 'external_ms', dist(g/1e6 for g in gaps),
          'tx/s baseline,series', rate(rows[:baseline]), rate(rows[baseline-1:]),
          'max_ns', max(gaps), 'gaps_at_least_1s', sum(g >= 10**9 for g in gaps), flush=True)
    return restored, stopped


def measure(a, b, source, sizes, cycles, label, rows, samples, load, copies, kind):
    def latest():
        row = rows[-1][1]
        return int(row[1]), row[2]

    def follow(boundary):
        deadline = time.monotonic()+10
        while rows[-1][0] <= boundary:
            require(time.monotonic() < deadline, ('no ACK after', boundary))
            time.sleep(.001)

    thin_delta = load == 'delta' and kind == 'thin'
    cases = ('base', 'empty', 'write', 'discard') + (('tail',) if cycles == 5 else ('bulk', 'scatter', 'overwrite'))
    for i in range(cycles):
        if load == 'delta':
            case = cases[i]
            print('START', label, case, flush=True)
            if i >= 2:
                list(store_call(a, 'delta-'+case, 180))
            if thin_delta:
                call(a, 'delta-start')
        require(healthy(call(a, 'status')) and healthy(call(b, 'status')), 'unsynchronized')
        start = time.monotonic_ns()
        seq, token = freeze(a, str(i), latest)
        call(source, 'take')
        cut = time.monotonic_ns()
        if call(a, f'thaw {i}') != f'SNAP-THAW {i}':
            call(source, 'clean')
            raise RuntimeError(('watchdog abort', label, i))
        end = time.monotonic_ns()
        sample = dict(seq=seq, freeze=(start, end))
        follow(end)
        if load == 'delta':
            # Allow a slow scan at 8 MiB/s, with a floor for small CI disks.
            result = list(store_call(a, 'delta-save '+case, max(60, int(sizes.split()[-1])//16384)))
            sample['case'] = case
            markers = [(t, line) for t, line in result if line.startswith('PILOT ')]
            modes = ['full', 'delta'] if thin_delta else ['full']
            require([line.split()[1:3] for _, line in markers] == [[case, m] for m in modes], result[-10:])
            starts = [t for t, line in result if line == 'FIRST-READ']
            commits = [t for t, line in result if line == 'COMMITTED']
            require(len(starts) == len(commits) == len(modes), result[-10:])
            for begin, commit, (_, line) in zip(starts, commits, markers):
                mode = line.split()[2]
                # Ignore index reads by the subsequent independent restore.
                capture = next(t for t, text in result if text == 'CAPTURE '+mode)
                events = [text.split() for t, text in result if capture < t < commit]
                # All captures check publication. Follow-up deltas also preflight
                # and reload each parent index before applying changed ranges.
                incremental = i and mode == 'delta'
                indexes = [x for x in events if x and x[0] == 'INDEX-GET']
                expected = ['rootfs', 'volume-db', 'volume-archive'] * (3 if incremental else 1)
                require(sorted(x[1] for x in indexes) == sorted(expected), (case, mode, indexes))
                gets = [int(x[2]) for x in indexes]
                compares = [int(x[2]) for x in events if x and x[0] == 'COMPARE-US']
                require(len(compares) == (3 if incremental else 0), compares)
                io = next(text for t, text in result if t > commit and text.startswith('META-IO '))
                sample[mode+'_io'] = dict(index_gets=len(gets), index_bytes=sum(gets),
                                          compare_us=sum(compares), meta_rw_bytes=list(map(int, io.split()[1:])))
                duration = int(re.search(r'read_us=(\d+)', line)[1])*1000
                last = min(begin+duration, commit-int(re.search(r'after_data_us=(\d+)', line)[1])*1000)
                sample[mode] = capture, last, commit
                acks = [ts for ts, _ in rows[seq:] if capture < ts < commit]
                require(acks, ('no concurrent writes', line))
                gaps = [(t-u)/1e6 for (u, _), (t, _) in zip(rows, rows[1:]) if capture < t and u < commit]
                print(line, 'last_ms', round((last-capture)/1e6, 2), 'commit_ms', round((commit-capture)/1e6, 2),
                      'held_ms', round((commit-cut)/1e6, 2),
                      'acks', len(acks), 'ack_ms', dist(gaps), flush=True)
        elif i < copies:
            if load:
                sample.update(save_store(a, sizes, True))
            else:
                start = time.monotonic_ns()
                require(call(source, 'copy '+sizes).endswith('ARCHIVE'), 'incomplete copy')
                sample['read'] = start, time.monotonic_ns()
            follow(sample['read'][1])
            if load:
                require(load == 'smoke' or 'stream' in sample, 'missing stream progress')
                lo, hi = sample.get('stream', sample['read'])
                sample['stream_acks'] = sum(lo < t < hi for t, _ in rows[seq:])
                if load != 'smoke' or hi-lo >= 10**9:
                    require(sample['stream_acks'], ('no ACK during save', label, i))
        health = call(source, 'health')
        require('Invalid' not in health and len(re.findall(r'^vg-s[012]: ', health, re.M)) == 3, health)
        drop = time.monotonic_ns()
        if thin_delta and i:
            call(a, 'delta-drop')
        call(source, 'delta-rotate' if thin_delta and i+1 < cycles else 'drop')
        sample['drop'] = drop, time.monotonic_ns()
        if thin_delta:
            print(call(a, 'delta-end'), flush=True)
        if load:
            sample['hold_ms'] = round((sample['drop'][1]-end)/1e6, 2)
            reserve = []
            for line in health.splitlines():
                if ' snapshot ' in line or ' thin-pool ' in line:
                    # The last ratio is COW sectors or thin data blocks (not metadata).
                    used, total = re.findall(r'(\d+)/(\d+)', line)[-1]
                    reserve.append((int(total)-int(used)) * (65536 if ' thin-pool ' in line else 512))
            require(reserve and min(reserve) > 0, health)
            sample['free_bytes'] = reserve
        follow(sample['drop'][1])
        samples.append(sample)
        print(label, i, sample, flush=True)
        if 'read' in sample or load == 'delta':
            if load and load != 'delta':
                recover_store(a, rows, seq, token)
            else:
                result = call(source, 'delta-restore' if load == 'delta' else 'restore')
                require(result == f'SNAP-READY {seq} {token}', (seq, token, result))
                print('RESTORE', result, flush=True)
            sample['restored'] = seq


def parse_ack(line):
    require(re.fullmatch(rb'SNAP-ACK [1-9]\d* [0-9a-f]{32} \d+ \d+(?: \d+)?', line), line)
    return line.decode().split()


def freeze(a, tag, latest):
    result = call(a, 'freeze '+tag)
    match = re.fullmatch(r'SNAP-FROZEN '+re.escape(tag)+r' ([1-9]\d*) ([0-9a-f]{32})', result)
    require(match, result)
    seq, token = match.groups()
    deadline = time.monotonic()+1
    while latest() != (int(seq), token):
        require(time.monotonic() < deadline, (result, latest()))
        time.sleep(.001)
    return int(seq), token


def check_prefix(lines, confirmed, end, pending):
    rows = [line.split() for line in lines if line.startswith(b'SNAP-ROW ')]
    require(len(rows) == end and pending in (0, end+1), (end, pending))
    tokens = {}
    for seq, row in enumerate(rows, 1):
        require(len(row) == 3 and int(row[1]) == seq and re.fullmatch(rb'[0-9a-f]{32}', row[2]), row)
        tokens[seq] = row[2].decode()
    for seq, token in confirmed.items():
        require(tokens.get(seq) == token, ('lost or changed ACK', seq, end, pending))
    return tokens


def faults(a, b, witness, launch, kind, role, sizes):
    source = a if role == 'primary' else b
    path, offset, confirmed = a.acks, 0, {}

    def lines():
        with path.open('rb') as f:
            f.seek(offset)
            return f.read().split(b'\n')[:-1]

    def latest():
        nonlocal offset
        for line in lines():
            offset += len(line)+1
            if line.startswith(b'SNAP-ACK '):
                _, seq, token, _, _ = parse_ack(line)
                require(int(seq) == len(confirmed)+1, ('ACK discontinuity', seq, len(confirmed)))
                confirmed[int(seq)] = token
        return len(confirmed), confirmed.get(len(confirmed))

    def recover(host):
        nonlocal path, offset, confirmed
        if host.acks == path:
            drain(path)
        last, _ = latest()  # The old writer and its serial logger have exited.
        path = host.acks
        offset = path.stat().st_size  # exclude any incomplete line from the killed process
        prefix = call(host, 'crash-boot').splitlines()[-1]
        require(re.fullmatch(r'SNAP-PREFIX \d+ \d+', prefix), prefix)
        _, end, pending = prefix.split()
        deadline = time.monotonic()+10
        while prefix.encode() not in (report := lines()):
            require(time.monotonic() < deadline, prefix)
            time.sleep(.01)
        confirmed = check_prefix(report, confirmed, int(end), int(pending))
        ready = call(host, f'accept {end} {pending}')
        require(ready == f'SNAP-READY {end} {confirmed[int(end)]}', ready)
        print('RECOVERY', kind, role, last, prefix, flush=True)
        call(host, 'run 0')
        progress(int(end))

    def progress(previous):
        deadline = time.monotonic()+15
        while time.monotonic() < deadline:
            seq, _ = latest()
            if seq > previous:
                return seq
            time.sleep(.05)
        raise RuntimeError(('no further transactions', previous, path))

    def cleanup():
        call(source, 'clean')
        call(source, 'clean')
        require('vg-s' not in call(source, 'health'), 'snapshot left behind')

    def passed(name):
        print('PASS', kind, role, name, flush=True)

    require(call(a, 'boot').splitlines()[-1] == 'SNAP-READY 0 empty', 'dirty fixture')
    call(a, 'run 0')
    seq = progress(5)
    call(a, 'crash')
    recover(a)
    passed('guest crash without snapshot')
    for count in range(4):
        seq, _ = freeze(a, f'kill{count}', latest)
        call(source, f'interrupt {count}')
        require(call(a, f'timeout kill{count}') == f'SNAP-TIMEOUT kill{count}', count)
        require(len(re.findall(r'^vg-s[012]: ', call(source, 'health'), re.M)) == count, count)
        progress(seq)
        cleanup()
        passed(f'worker killed after {count} snapshots, automatic thaw')
    seq, _ = freeze(a, 'partial', latest)
    require(call(source, 'partial').endswith('FAILED-CREATE-1'), 'expected allocation error')
    require(call(a, 'thaw partial') == 'SNAP-THAW partial', 'partial timeout')
    call(source, 'unpublished')
    require(re.findall(r'^vg-s[012]:', call(source, 'health'), re.M) == ['vg-s0:'], 'expected a partial set')
    cleanup()
    progress(seq)
    passed('second allocation failed')

    def capture(tag):
        require(healthy(call(a, 'status')) and healthy(call(b, 'status')), tag)
        seq, _ = freeze(a, tag, latest)
        call(source, 'take')
        require(call(a, 'thaw '+tag) == 'SNAP-THAW '+tag, tag)
        return progress(seq)

    seq = capture('reader')
    call(source, 'busy')
    require('vg-s1:' in call(source, 'health'), 'open snapshot removed')
    call(source, 'release')
    call(source, 'read-error')
    require(call(source, 'copy '+sizes).endswith('FAILED-READ-1'), 'expected copy error')
    call(source, 'unpublished')
    progress(seq)
    cleanup()
    passed('busy reader and read error')

    seq = capture('witness')
    witness.advance('reboot-witness')
    require(witness.until('READY witness') != witness.boot_marker, 'same witness boot')
    wait(a, healthy)
    wait(b, healthy)
    progress(seq)
    cleanup()
    passed('witness reboot')

    seq = capture('link')
    call(b, 'throttle')
    call(b, 'disconnect')
    wait(a, lambda s: s.count('replication:Off') == 3)
    progress(seq)
    call(a, 'dirty')
    call(b, 'connect')
    state = wait(a, lambda s: 'replication:SyncSource' in s)
    require(not healthy(state), 'accepted resync')
    cleanup()
    wait(a, healthy)
    wait(b, healthy)
    passed('data link loss and resync')

    seq = capture('quorum')
    call(a, 'isolate')
    wait(a, lambda s: s.count(' quorum:no') == 3 and 'suspended:quorum' in s)
    before = latest()
    time.sleep(.5)
    require(latest() == before, 'writes acknowledged without quorum')
    call(a, 'heal')
    wait(a, healthy)
    wait(b, healthy)
    progress(before[0])
    cleanup()
    passed('quorum loss and recovery')

    seq = capture('guest')
    call(a, 'crash')
    cleanup()
    recover(a)
    passed('guest crash')

    if kind == 'thin':
        seq = capture('pressure')
        call(source, 'pressure')
        deadline = time.monotonic()+30
        while 'out_of_data_space' not in call(source, 'pool'):
            require(time.monotonic() < deadline, 'pool not exhausted')
            time.sleep(.1)
        call(source, 'extend')
    else:
        seq = progress(0)
        call(source, 'pressure')
        call(a, 'dirty')
        require('Invalid' in call(source, 'health'), 'COW still valid')
    cleanup()
    progress(seq)
    passed('pool full' if kind == 'thin' else 'COW overflow')

    seq = capture('standby')
    power_cut(b)
    wait(a, lambda s: s.count('replication:Off') == 3)
    progress(seq)
    b = launch('b', True)
    source = a if role == 'primary' else b
    cleanup()
    call(b, 'connect')
    wait(a, healthy)
    wait(b, healthy)
    call(a, 'stop')
    hashes = call(a, 'hashes')
    call(a, 'secondary')
    call(b, 'primary')
    require(call(b, 'hashes') == hashes, 'replicas diverged')
    call(b, 'secondary')
    call(a, 'primary')
    passed('standby power loss, restart, full comparison and switch')

    recover(a)
    seq = capture('owner')
    power_cut(a)
    wait(b, lambda s: s.count('replication:Off') == 3 and s.count(' quorum:yes') == 3)
    call(b, 'primary')
    recover(b)
    call(b, 'stop')
    drain(path)
    latest()
    if source == b:
        cleanup()
    passed('primary power loss and takeover')
    b.advance('finish')
    witness.advance('finish')


def run_snapshots(base, guest, args, archive):
    digest = hashlib.sha256()
    for name in ('drbd_snapshot.py', 'drbd_snap_guest.go', 'drbd_snap_store.go', 'drbd-snapshot.sh', 'drbd_vm.py', 'run.py'):
        digest.update(Path(__file__).with_name(name).read_bytes())
    if args.snapshot_load == 'delta':
        digest.update(Path(__file__).with_name('ha-reserve.sh').read_bytes())
        digest.update((Path(__file__).resolve().parents[2]/'internal/vmrunner/ha_delta_qemu_test.go').read_bytes())
        print('DELTA BINARY', hashlib.sha256((base/'initroot/vmrunner.test').read_bytes()).hexdigest(), flush=True)
    print('SNAPSHOT SOURCE', digest.hexdigest(), flush=True)
    if args.snapshot_load == 'delta':
        for kind in (('thin', 'thick') if args.delta_gib else ('thin',)):
            with ExitStack() as stack:
                label = f'{kind}-{args.delta_gib}G' if args.delta_gib else 'delta'
                interval = {8: 20, 100: 100, 1024: 250}.get(args.delta_gib, 0)
                result = run_case(base, guest, args, archive, kind, label, 'primary', interval, stack)
                require(result == (args.live_snapshot, False), result)
        return
    cases = [(n, interval, role) for n in (1, 2) for interval in (100, 0)
             for role in (('primary', 'secondary') if n == 1 else ('secondary', 'primary'))]
    if args.snapshot_load:
        cases = [(args.snapshot_load, interval, 'primary') for interval in (100, 0)]
    for kind in ('thin', 'thick'):
        for n, interval, role in ([(0, 0, args.snapshot_faults)] if args.snapshot_faults else cases):
            label = f'{kind}-{role}-{interval}-{n}'
            with ExitStack() as stack:
                result = run_case(base, guest, args, archive, kind, label, role, interval, stack)
            if args.snapshot_faults:
                continue
            if not args.snapshot_load:
                expected = (0 if args.snapshot_large else min(5, args.live_snapshot), False)
            elif n == 'smoke':
                expected = (2, True)
            elif args.snapshot_endurance:
                expected = (5, True)
            else:
                expected = (1, interval == 0)
            require(result == expected, (label, 'live/stopped restores', result, expected))


def run_case(base, guest, args, archive, kind, label, role, interval, stack):
    def launch(node, returning=False):
        disks = []
        if node != 'witness':
            path = base / node / 'pv'
            path.parent.mkdir(exist_ok=True)
            if not returning:
                with path.open('wb') as f:
                    large = 112 if args.snapshot_load else 102 if kind == 'thick' else 1
                    gib = args.delta_gib + 4 if args.delta_gib else large if args.snapshot_large else 1
                    f.truncate(gib << 30)
            disks.append(path)
            if node == 'a' and args.snapshot_load:
                store = base / 'store'
                with store.open('wb') as f:
                    gib = 4 * args.delta_gib + 4 if args.delta_gib else 208 if args.snapshot_large else 1
                    f.truncate(gib << 30)
                subprocess.run(['mkfs.ext4', '-q', '-F', '-m', '0', store], check=True)
                disks.append(store)
        suffix = '-return' if returning else ''
        log = base / f'{label}-{node}{suffix}.log'
        host = stack.enter_context(guest(args, archive, log, 'quorum-'+node,
                                         extra_disks=disks, link=base, cut='live'+suffix, boot=kind))
        host.acks = log.with_suffix('.acks.log')
        host.boot_marker = host.until('READY '+node)
        return host

    w, b, a = launch('witness'), launch('b'), launch('a')
    for host in (a, b):
        wait(host, lambda s: s.count('peer-disk:Diskless') == 3 and s.count('replication:Established') == 3)
    for host in (a, b):
        call(host, 'connect')
    wait(a, lambda s: s.count('replication:Established') == 6)
    blank = args.snapshot_large or args.delta_gib
    call(a, 'blank' if blank else 'bootstrap')
    wait(a, healthy)
    if blank:
        call(a, 'primary')
    sizes = ' '.join(call(a, 'images').splitlines()[-3:])
    if args.snapshot_faults:
        faults(a, b, w, launch, kind, role, sizes)
        return
    result = bench(a, b, a if role == 'primary' else b, None if args.snapshot_large and not args.snapshot_load else sizes,
                   args.live_snapshot, label, interval, args.snapshot_load, args.snapshot_endurance, kind)
    for host in (a, b, w):
        host.advance('finish')
    return result
