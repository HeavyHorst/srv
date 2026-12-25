"""Native snapshots below DRBD, never run LVM on the test driver."""
from contextlib import ExitStack
from pathlib import Path
import hashlib
import json
import math
import re
import shutil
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


def bench(a, b, source, sizes, cycles, label, interval):
    from concurrent.futures import ThreadPoolExecutor
    require(call(a, 'boot').splitlines()[-1] == 'SNAP-READY 0 empty', label)
    rows, samples = [], []
    ready, done = threading.Event(), threading.Event()
    with ThreadPoolExecutor(max_workers=1) as pool:
        observer = pool.submit(observe, a.acks, ready, done, rows)
        try:
            require(ready.wait(5), 'observer not ready')
            call(a, f'run {interval}')
            time.sleep(2)
            baseline = len(rows)
            require(baseline >= 2, 'missing external ACKs')
            measure(a, b, source, sizes, cycles, label, rows, samples)
            call(a, 'stop')
            drain(a.acks)
        finally:
            done.set()
            observer.result()
    with a.acks.with_suffix('.timings.log').open('w') as f:
        json.dump(dict(label=label, baseline=baseline, samples=samples, rows=rows), f)
    require([int(row[1]) for _, row in rows] == list(range(1, len(rows)+1)), 'ACK gap or duplicate')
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
    print('RESULT', label, len(rows), 'cut_ack', dist(cuts), 'restores', sum('read' in s for s in samples),
          'guest_ms', dist(guest), 'external_ms', dist(g/1e6 for g in gaps),
          'tx/s baseline,series', rate(rows[:baseline]), rate(rows[baseline-1:]),
          'max_ns', max(gaps), 'gaps_at_least_1s', sum(g >= 10**9 for g in gaps), flush=True)


def measure(a, b, source, sizes, cycles, label, rows, samples):
    def latest():
        row = rows[-1][1]
        return int(row[1]), row[2]

    def follow(boundary):
        deadline = time.monotonic()+10
        while rows[-1][0] <= boundary:
            require(time.monotonic() < deadline, ('no ACK after', boundary))
            time.sleep(.001)

    restored = 0
    for i in range(cycles):
        require(healthy(call(a, 'status')) and healthy(call(b, 'status')), 'unsynchronized')
        start = time.monotonic_ns()
        seq, token = freeze(a, str(i), latest)
        call(source, 'take')
        if call(a, f'thaw {i}') != f'SNAP-THAW {i}':
            call(source, 'clean')
            raise RuntimeError(('watchdog abort', label, i))
        end = time.monotonic_ns()
        sample = dict(seq=seq, freeze=(start, end))
        follow(end)
        copy = sizes and restored < 5
        if copy:
            start = time.monotonic_ns()
            require(call(source, 'copy '+sizes).endswith('ARCHIVE'), 'incomplete copy')
            sample['read'] = start, time.monotonic_ns()
            follow(sample['read'][1])
        health = call(source, 'health')
        require('Invalid' not in health and len(re.findall(r'^vg-s[012]: ', health, re.M)) == 3, health)
        drop = time.monotonic_ns()
        call(source, 'drop')
        sample['drop'] = drop, time.monotonic_ns()
        follow(sample['drop'][1])
        samples.append(sample)
        print(label, i, sample, flush=True)
        if copy:
            result = call(source, 'restore')
            require(result == f'SNAP-READY {seq} {token}', (seq, token, result))
            restored += 1
            print('RESTORE', result, flush=True)
    require(restored == (min(5, cycles) if sizes else 0), ('restore count', restored))


def parse_ack(line):
    require(re.fullmatch(rb'SNAP-ACK [1-9]\d* [0-9a-f]{32} \d+ \d+', line), line)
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
    for name in ('drbd_snapshot.py', 'drbd_snap_guest.go', 'drbd-snapshot.sh', 'drbd_vm.py', 'run.py'):
        digest.update(Path(__file__).with_name(name).read_bytes())
    print('SNAPSHOT SOURCE', digest.hexdigest(), flush=True)
    cases = [(n, interval, role) for n in (1, 2) for interval in (100, 0)
             for role in (('primary', 'secondary') if n == 1 else ('secondary', 'primary'))]
    for kind in ('thin', 'thick'):
        for n, interval, role in ([(0, 0, args.snapshot_faults)] if args.snapshot_faults else cases):
            label = f'{kind}-{role}-{interval}-{n}'
            with ExitStack() as stack:
                run_case(base, guest, args, archive, kind, label, role, interval, stack)


def run_case(base, guest, args, archive, kind, label, role, interval, stack):
    def launch(node, returning=False):
        disks = []
        if node != 'witness':
            path = base / node / 'pv'
            path.parent.mkdir(exist_ok=True)
            if not returning:
                with path.open('wb') as f:
                    f.truncate((102 if args.snapshot_large and kind == 'thick' else 1) << 30)
            disks.append(path)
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
    call(a, 'blank' if args.snapshot_large else 'bootstrap')
    wait(a, healthy)
    if args.snapshot_large:
        call(a, 'primary')
    sizes = ' '.join(call(a, 'images').splitlines()[-3:])
    if args.snapshot_faults:
        faults(a, b, w, launch, kind, role, sizes)
        return
    bench(a, b, a if role == 'primary' else b, None if args.snapshot_large else sizes,
          args.live_snapshot, label, interval)
    for host in (a, b, w):
        host.advance('finish')
