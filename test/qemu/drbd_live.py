"""Disposable DRBD 9.2.21 handshake and live Firecracker resync pilot."""

from contextlib import ExitStack
import json
import math
import os
from pathlib import Path
import queue
import re
import signal
import socket
import subprocess
import threading
import time

from cluster import require


def prepare_live(base, inner):
    for file, dest in [('guest', inner / 'live-init'), ('check', base / 'check')]:
        subprocess.run(['go', 'build', '-o', dest, Path(__file__).with_name(f'drbd_live_{file}.go')],
                       env={**os.environ, 'CGO_ENABLED': '0'}, check=True)
    subprocess.run([base / 'check', '-test'], check=True)


def call(host, cmd):
    host.advance(cmd)
    lines = []
    while True:
        try:
            line = host.lines.get(timeout=35)
        except queue.Empty:
            raise RuntimeError((cmd, lines[-10:])) from None
        require(line not in (None, 'SRV-FAIL'), (cmd, lines[-10:]))
        if line == 'DONE ' + cmd:
            return '\n'.join(lines)
        lines.append(line)


def wait(host, predicate, *, resync_peer=None):
    deadline = time.monotonic() + 150
    limit = deadline + 150
    remaining = None
    while True:
        status = call(host, 'status')
        if predicate(status):
            return status
        now = time.monotonic()
        require(now < deadline, status)
        # A busy writer can stretch the throttled crash resync. Give only
        # measured progress on the data link more time, never a stalled link.
        if resync_peer is not None:
            dirty = re.findall(fr'peer-node-id:{resync_peer} .*?volume:\d+ .*?out-of-sync:(\d+)', status)
            if len(dirty) == 2 and 'replication:SyncSource' in status:
                current = sum(map(int, dirty))
                if remaining is not None and current < remaining:
                    deadline = min(limit, now + 150)
                remaining = current if remaining is None else min(remaining, current)
        time.sleep(.08)


def synced(status):
    return (status.count('replication:Established') == 4 and status.count('peer-disk:UpToDate') == 2
            and status.count(' disk:UpToDate') == 2 and status.count(' quorum:yes') == 2
            and status.count('peer-disk:Diskless') == 2 and ' suspended:no ' in status)


def sample(host, peer):
    gi = dict(re.findall(r'^GI (\d) (\S+)', call(host, 'gi'), re.M))
    status = call(host, 'status')
    require(status.count(' size:131032 ') == 2, status)
    dirty = dict(re.findall(fr'peer-node-id:{peer} .*?volume:(\d) .*?out-of-sync:(\d+)', status))
    return [dict(gi=gi[v], out_of_sync_kib=int(dirty[v])) for v in '01']


def direction(base, owner, target, source, blocked_volume=None):
    state = call(owner, 'status')
    require(' role:Primary suspended:no' in state and state.count(' quorum:yes') == 2 and
            state.count(' disk:UpToDate') == 2 and state.count('peer-disk:Diskless') == 2, state)
    state = call(target, 'status')
    require(' role:Secondary ' in state and state.count('connection:StandAlone') == 2, state)
    proof = dict(source=source, owner=sample(owner, 1-source), returning=sample(target, source))
    checked = subprocess.run([base / 'check'], input=json.dumps(proof), capture_output=True, text=True)
    if blocked_volume is not None:
        require(checked.returncode and f'volume {blocked_volume} equality not proven' in checked.stderr,
                (proof, checked.stderr))
        return
    require(checked.returncode == 0 and 'PASS direct' in checked.stdout, (proof, checked.stderr))
    return proof


def reconnect(base, owner, target, source):
    options(target)
    before = direction(base, owner, target, source)
    for host in (owner, target):
        call(host, 'trace')
    after = direction(base, owner, target, source)
    for side in ('owner', 'returning'):
        for old, new in zip(before[side], after[side]):
            require(old['gi'] == new['gi'], (before, after))
    start = time.monotonic()
    call(target, 'connect')
    call(target, 'witness-on')
    return start, [x['out_of_sync_kib'] for x in after['owner']]


def boot(host, ledger, crash=False):
    output = call(host, 'boot')
    rows = re.findall(r'^LIVE-ROW (\d+) (\w+)', output, re.M)
    if crash and rows[:len(ledger)] == ledger:
        # More transactions may have committed after the external observer's last read.
        ledger.extend(rows[len(ledger):])
    require(rows == ledger and 'LIVE-READY' in output, (len(rows), len(ledger), output[-200:]))
    return re.search(r'LIVE-BOOT (\S+)', output)[1]


def ack(host):
    out = call(host, 'ack')
    match = re.search(r'PID (\d+)\nLIVE-ACK (\d+) (\w+) (\d+) (\d+)', out)
    require(match, out)
    return int(match[1]), int(match[2]), int(match[5])


def collect(host, ledger, cmd='report'):
    rows = re.findall(r'^LIVE-ACK (\d+) (\w{32}) (\d+) (\d+)$', call(host, cmd), re.M)
    require(rows, cmd)
    for seq, token, _, _ in rows:
        require(int(seq) == len(ledger)+1, (seq, len(ledger)))
        ledger.append((seq, token))
    return rows


def stats(host):
    tx, root, data = call(host, 'stats').splitlines()
    return int(tx), 512 * (int(root.split()[2]) + int(data.split()[2]))


def metrics(rows):
    fs = sorted(int(r[2]) for r in rows)
    times = [int(r[3]) for r in rows]
    return dict(acks=len(rows), p99_ms=fs[math.ceil(.99*len(fs))-1]/1000,
                gap_ms=max(b-a for a, b in zip(times, times[1:]))/1000)


def options(host):
    config = call(host, 'config')
    for key, value in [('auto-promote', 'no'), ('protocol', 'C'), ('allow-two-primaries', 'no'),
                       ('rr-conflict', 'disconnect'), ('after-sb-0pri', 'disconnect'),
                       ('after-sb-1pri', 'disconnect'), ('after-sb-2pri', 'disconnect')]:
        require(re.findall(rf'^\s*{key}\s+(\w+);', config, re.M) == [value]*(1 if key == 'auto-promote' else 2), key)


def progress(owner, target):
    wait(owner, lambda s: 'replication:SyncSource' in s)
    wait(target, lambda s: 'replication:SyncTarget' in s)
    first = ack(owner)[1]
    deadline = time.monotonic()+30
    while ack(owner)[1] <= first + 1:
        require(time.monotonic() < deadline and 'replication:SyncSource' in call(owner, 'status'), 'no writes in resync')
        time.sleep(.05)
    require('replication:SyncTarget' in call(target, 'status') and
            'replication:SyncSource' in call(owner, 'status'), 'resync already finished')


def trial(base, owner, target, source, ledger, size, live):
    call(target, 'down')
    call(target, 'attach')
    wait(owner, lambda s: s.count('replication:Off') == 2)
    ident = boot(owner, ledger)
    call(owner, f'dirty {size}')
    call(owner, 'run')
    time.sleep(4.3)
    pid, first, _ = ack(owner)
    before = time.monotonic()
    if not live:
        call(owner, 'stop')
        baseline = collect(owner, ledger)
    tx, reads = stats(owner)
    start, delta = reconnect(base, owner, target, source)
    if live:
        progress(owner, target)
    wait(owner, synced)
    wait(target, synced)
    elapsed = time.monotonic()-start
    tx2, reads2 = stats(owner)
    check_trace(owner, target)
    if live:
        require(pid == ack(owner)[0] and 'LIVE-BOOT '+ident in call(owner, 'report'), 'guest changed')
        call(owner, 'stop')
        rows = collect(owner, ledger)
        baseline = [r for r in rows if int(r[0]) <= first]
        sample_rows = rows[len(baseline)-1:]
    else:
        require(boot(owner, ledger) != ident, 'guest did not restart')
        call(owner, 'run')
        restart = time.monotonic()-before
        time.sleep(4.3)
        ack(owner)
        call(owner, 'stop')
        sample_rows = collect(owner, ledger)
    result = dict(source=source, size=size, live=live, delta_kib=delta, resync_s=round(elapsed, 3),
                  tx=tx2-tx, read=reads2-reads, baseline=metrics(baseline), load=metrics(sample_rows))
    if not live:
        result['restart_s'] = round(restart, 3)
    call(owner, 'secondary')
    call(target, 'primary')
    boot(target, ledger)
    call(target, 'stop')
    print('RESULT', json.dumps(result), flush=True)


def check_trace(owner, target):
    for host, right, wrong in [(owner, 'source', 'target'), (target, 'target', 'source')]:
        events = call(host, 'end-trace')
        require('replication:Sync'+wrong.title() not in events and 'skipped' not in events and
                'uuid_compare()='+wrong+'-' not in events, events[-1000:])
        for v in '01':
            require(re.search(rf'drbd{v} .*uuid_compare\(\)={right}-use-bitmap', events), events[-1500:])


def power_cut(host):
    host.proc.kill()
    require(host.proc.wait(timeout=10) == -signal.SIGKILL, 'host was not fenced')


def failover(base, hosts, launch, source):
    old, new = 'ab'[1-source], 'ab'[source]
    target, owner = hosts[old], hosts[new]
    ledger = []
    boot(target, ledger)
    call(target, 'run')
    time.sleep(.8)
    collect(target, ledger, 'prefix')
    power_cut(target)
    wait(owner, lambda s: s.count('replication:Off') == 2 and s.count(' quorum:yes') == 2)
    call(owner, 'primary')
    ident = boot(owner, ledger, crash=True)
    call(owner, 'dirty 24')
    call(owner, 'run')
    target = launch(old, 'return')
    pid, first, _ = ack(owner)
    reconnect(base, owner, target, source)
    progress(owner, target)
    call(owner, 'overlap')
    require('replication:SyncSource' in call(owner, 'status'), 'overlap missed resync')
    if source:
        call(target, 'disconnect')
        wait(owner, lambda s: s.count('replication:Off') == 2)
        require(' role:Secondary ' in call(target, 'status'), old)
        call(target, 'connect')
        progress(owner, target)
    else:
        call(target, 'witness-off')
        wait(target, lambda s: 'conn-name:witness connection:StandAlone' in s)
        call(target, 'witness-on')
        witness = hosts['witness']
        witness.advance('reboot-witness')
        require(witness.until('READY witness') != witness.boot_marker, 'witness did not reboot')
        options(witness)
    wait(owner, synced, resync_peer=1-source)
    wait(target, synced)
    check_trace(owner, target)
    current, last, _ = ack(owner)
    require(current == pid and last > first and 'LIVE-BOOT '+ident in call(owner, 'report'), 'writer changed')
    call(owner, 'stop')
    collect(owner, ledger)
    hashes = call(owner, 'hashes')
    call(owner, 'secondary')
    call(target, 'primary')
    require(call(target, 'hashes') == hashes, 'replicas differ after resync')
    boot(target, ledger)
    call(target, 'stop')
    print('PASS takeover', old, new, 'transactions', len(ledger), flush=True)


def interrupted(base, hosts, launch, case):
    owner, target = hosts['a'], hosts['b']
    ledger = []
    call(target, 'down')
    call(target, 'attach')
    wait(owner, lambda s: s.count('replication:Off') == 2)
    direction(base, owner, target, 0, blocked_volume=0)
    call(owner, 'first-write')
    # One changed volume cannot authorize a set with an unproven second disk.
    direction(base, owner, target, 0, blocked_volume=1)
    boot(owner, ledger)
    call(owner, 'dirty 32')
    call(owner, 'run')
    reconnect(base, owner, target, 0)
    progress(owner, target)
    if case == 'guest-stop':
        call(owner, 'stop')
        require('replication:SyncSource' in call(owner, 'status'), 'guest outlasted sync')
        collect(owner, ledger)
        wait(owner, synced)
        wait(target, synced)
        check_trace(owner, target)
        call(owner, 'secondary')
        call(target, 'primary')
        boot(target, ledger)
        call(target, 'stop')
    elif case == 'lost-owner':
        collect(owner, ledger, 'prefix')
        require('replication:SyncTarget' in call(target, 'status'), case)
        power_cut(owner)
        state = wait(target, lambda s: s.count('replication:Off') == 2)
        require(' role:Secondary ' in state and ' disk:Inconsistent' in state, state)
        returned = launch('a', 'return')
        require(call(returned, 'status').count('connection:StandAlone') == 2, case)
    else:
        pid, first, _ = ack(owner)
        power_cut(target)
        wait(owner, lambda s: s.count('replication:Off') == 2)
        returned = launch('b', 'return')
        state = call(returned, 'status')
        require(' role:Secondary ' in state and state.count('connection:StandAlone') == 2, state)
        current, last, _ = ack(owner)
        require(pid == current and last > first, (pid, first, current, last))
        call(owner, 'stop')
        collect(owner, ledger)
        boot(owner, ledger)
        call(owner, 'stop')
    print('PASS', case, len(ledger), flush=True)


def handshake_link(stack, base):
    # Delay only the data-peer UUID exchange, never modify a packet. Both
    # kernels must have sent P_UUIDS110 before we trigger the first write.
    folder = base / 'delay'
    folder.mkdir()
    listener = stack.enter_context(socket.socket(socket.AF_UNIX))
    listener.bind(str(folder / 'a.sock'))
    listener.listen(1)
    hub = stack.enter_context(socket.socket(socket.AF_UNIX))
    hub.connect(str(base / 'a.sock'))
    armed, release = threading.Event(), threading.Event()
    seen = [threading.Event(), threading.Event()]

    def forward(src, dst, ready):
        try:
            # QEMU stream frames start with a big-endian Ethernet length.
            # A recv can otherwise split the header or hold earlier packets
            # that the other end needs before it sends its own UUIDs.
            while header := src.recv(4, socket.MSG_WAITALL):
                buf = src.recv(int.from_bytes(header, 'big'), socket.MSG_WAITALL)
                if armed.is_set() and bytes.fromhex('8620ec20 0000 0042') in buf:
                    ready.set()
                    if src is hub and not release.wait(10):
                        return
                dst.sendall(header + buf)
        except OSError:
            return  # Guest teardown closes both endpoints.

    # Both directions must be serviced while the first one is blocked.
    def relay():
        with listener.accept()[0] as client:
            sender = threading.Thread(target=forward, args=(hub, client, seen[1]), daemon=True)
            sender.start()
            forward(client, hub, seen[0])
            hub.shutdown(socket.SHUT_RDWR)
            sender.join()

    worker = threading.Thread(target=relay, daemon=True)
    worker.start()
    stack.callback(worker.join, 5)
    stack.callback(release.set)
    return folder, armed, seen, release


def handshake(base, owner, target, link):
    _, armed, seen, release = link
    call(target, 'down')
    call(target, 'attach')
    wait(owner, lambda s: s.count('replication:Off') == 2)
    direction(base, owner, target, 0, blocked_volume=0)
    # Negative control only. Both hosts are disposable and still byte-identical.
    call(owner, 'trace')
    before = sample(owner, 1)
    armed.set()
    call(target, 'connect')
    try:
        require(all(evt.wait(20) for evt in seen), ('missing handshake packets', [e.is_set() for e in seen]))
        call(owner, 'first-write')
        after = sample(owner, 1)
        old = before[0]['gi'].split(':')[0]
        current, parent = after[0]['gi'].split(':')[:2]
        require(current != old and parent == old and after[0]['out_of_sync_kib'] == 4, (before, after))
    finally:
        release.set()
    call(target, 'witness-on')
    wait(owner, synced)
    events = call(owner, 'end-trace')
    require('drbd0 b: uuid_compare()=source-use-bitmap' in events and 'replication:SyncTarget' not in events, events[-2000:])
    hashes = call(owner, 'hashes')
    call(owner, 'secondary')
    call(target, 'primary')
    require(call(target, 'hashes') == hashes, 'first write lost')
    print('PASS UUID change during handshake', flush=True)


def run_live(base, guest, args, archive):
    for repeat in ['ab', 'ba', 'guest-stop', 'lost-owner', 'lost-target', 'handshake', *range(args.live_rejoin)]:
        with ExitStack() as stack:
            hosts = {}

            def launch(node, suffix=''):
                disks = []
                if node != 'witness':
                    folder = base / node
                    folder.mkdir(exist_ok=True)
                    for name in ('root', 'data'):
                        path = folder / name
                        if not suffix:
                            with path.open('wb') as f:
                                f.truncate(128 << 20)
                        disks.append(path)
                link = delayed[0] if node == 'a' and repeat == 'handshake' else base
                host = stack.enter_context(guest(args, archive, base / f'{repeat}-{node}{suffix}.log', 'quorum-'+node,
                                                 extra_disks=disks, link=link, cut='live-return' if suffix else 'live'))
                host.boot_marker = host.until('READY '+node)
                hosts[node] = host
                return host

            launch('witness')
            if repeat == 'handshake':
                delayed = handshake_link(stack, base)
            launch('b')
            launch('a')
            a, b = hosts['a'], hosts['b']
            wait(a, lambda s: s.count('connection:Connected') == 2)
            call(a, 'bootstrap')
            wait(a, synced)
            call(a, 'images')
            for host in hosts.values():
                options(host)
            if repeat == 'handshake':
                handshake(base, a, b, delayed)
            elif repeat in ('ab', 'ba'):
                if repeat == 'ba':
                    call(a, 'secondary')
                    call(b, 'primary')
                failover(base, hosts, launch, int(repeat == 'ab'))
            elif isinstance(repeat, str):
                interrupted(base, hosts, launch, repeat)
            else:
                ledger = []
                for size in (4, 40):
                    trial(base, a, b, 0, ledger, size, repeat % 2 == 0)
                    trial(base, b, a, 1, ledger, size, repeat % 2 != 0)
            for host in hosts.values():
                host.advance('finish')
    print('PASS live rejoin')
