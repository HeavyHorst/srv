#!/usr/bin/env python3
"""Root-only, opt-in probe of the Orb RAM cache on real Firecracker.

Proves that a paused Orb's disk is complete without its saved RAM:

  write a file, pause, evict the RAM, offload the disk, wake, read the file.

It runs the real srv runner, jailer, guest agent, btrfs send/receive and
srv-cold-store in a disposable sandbox: two loop-mounted btrfs filesystems and
a transient systemd unit. It never talks to an installed srv. Only the SSH hop
to the cold store is replaced, by a local `ssh` that runs srv-cold-store.

Supply a prepared Orb rootfs image and its kernel (see amp-orbs.md). The image
is copied, never edited. The file is written without fsync and the pause
follows at once, so only the guest's freeze can put it on disk.
"""
import argparse, hashlib, json, os, select, shutil, socket, sqlite3, subprocess, tempfile, time, uuid
import http.client
from contextlib import closing
from datetime import datetime, timezone
from pathlib import Path

parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
for name in ('runner', 'cold-store', 'firecracker', 'jailer', 'kernel', 'rootfs'):
    parser.add_argument('--' + name, required=True, type=Path)
parser.add_argument('--scratch-root', type=Path, default=Path('/var/lib'),
                    help='root-owned directory for the disposable filesystems (default: /var/lib)')
parser.add_argument('--keep', action='store_true', help='leave the sandbox mounted for inspection')
parser.add_argument('--control-without-freeze', action='store_true',
                    help='negative control: the guest acknowledges freeze without doing it; the probe must then FAIL at step 4')
parser.add_argument('--service-recovery', type=Path, metavar='SERVICE_TEST_BINARY',
                    help='run the two bound-stop crash cases instead; build with go test -c ./internal/service')
args = parser.parse_args()
if args.service_recovery and args.control_without_freeze:
    parser.error('--service-recovery and --control-without-freeze are separate suites')
assert os.geteuid() == 0 and Path('/proc/1/comm').read_text().strip() == 'systemd'
if not Path('/dev/kvm').exists():
    parser.error('real Firecracker requires /dev/kvm')
if not shutil.which('mkfs.btrfs') or 'btrfs' not in Path('/proc/filesystems').read_text().split():
    parser.error('requires btrfs-progs and a kernel with Btrfs loaded (modprobe btrfs)')
repo = Path(__file__).resolve().parents[1]
MEMORY_MIB = 512
PORT = 5005
PAUSE_SECONDS = 20
# The cold store requires root-owned credential paths, so not a shared /tmp.
base = Path(tempfile.mkdtemp(prefix='orb-ram-cache-e2e-', dir=args.scratch_root.resolve()))
base.chmod(0o711)
unit = 'srv-orb-ram-cache-' + uuid.uuid4().hex[:8]
data = base / 'hot/data'
instances = data / 'instances'
names = ['cache-a', 'cache-b']
taps = {name: 'orc' + uuid.uuid4().hex[:8] for name in names}
print('Disposable test artifacts:', base, flush=True)

GUEST_SERVER = r'''#!/usr/bin/python3
import json, socket, time
from pathlib import Path
proof = Path('/home/user/proof.txt')
boot = Path('/proc/sys/kernel/random/boot_id').read_text().strip()
listener = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)
listener.bind((socket.VMADDR_CID_ANY, %d))
listener.listen(8)
while True:
    conn, _ = listener.accept()
    with conn:
        request = json.loads(conn.makefile('rb').readline())
        if 'write' in request:
            # No fsync: the data reaches the disk only through the freeze.
            proof.write_text(request['write'])
        text = proof.read_text() if proof.exists() else None
        conn.sendall(json.dumps({'text': text, 'boot': boot, 'clock': time.time()}).encode() + b'\n')
''' % PORT


def run(*command, **options):
    return subprocess.run([str(c) for c in command], check=True, **options)


def subvolume_identity(path):
    show = subprocess.check_output(['btrfs', 'subvolume', 'show', str(path)], text=True)
    fields = dict(line.strip().split(':', 1) for line in show.splitlines()[1:] if ':' in line)
    value = lambda key: '' if fields[key].strip() == '-' else fields[key].strip()
    return {'uuid': value('UUID'), 'id': value('Subvolume ID'),
            'parent_uuid': value('Parent UUID'), 'received_uuid': value('Received UUID')}


def api(endpoint, payload, ok=True):
    c = http.client.HTTPConnection('localhost', timeout=300)
    c.sock = socket.socket(socket.AF_UNIX)
    c.sock.connect(str(base / 'runner.sock'))
    c.request('POST', endpoint, json.dumps(payload), {'Content-Type': 'application/json'})
    response = c.getresponse()
    body = response.read().decode()
    print(endpoint, payload.get('name'), payload.get('action', ''), response.status, body.strip(), flush=True)
    if ok:
        assert response.status < 300, body
    return response.status, (json.loads(body) if body else None)


def guest(name, port, payload):
    s = socket.socket(socket.AF_UNIX)
    s.settimeout(30)
    s.connect(str(instances / name / 'orb.vsock'))
    s.sendall(b'CONNECT %d\n' % port)
    f = s.makefile('rb')
    assert f.readline().startswith(b'OK')
    s.sendall(json.dumps(payload).encode() + b'\n')
    reply = json.loads(f.readline())
    s.close()
    return reply


def retry(call, what):
    for _ in range(300):
        try:
            return call()
        except (OSError, ValueError, AssertionError):
            time.sleep(0.2)
    raise RuntimeError(what + ' unavailable')


class Orb:
    def __init__(self, name, index):
        self.name, self.generation = name, 0
        self.identity = dict(name=name, instance_id=str(uuid.uuid4()),
                             host_boot_id=Path('/proc/sys/kernel/random/boot_id').read_text().strip())
        self.network = dict(tap_device=taps[name], guest_mac='02:fc:aa:bb:cc:%02x' % index,
                            guest_addr='198.18.%d.2/30' % index, gateway_addr='198.18.%d.1' % index,
                            nameservers=['198.18.%d.1' % index])

    def start(self):
        self.request_id = str(uuid.uuid4())
        _, result = api('/vm/start', dict(kind='orb', vcpu_count=1, memory_mib=MEMORY_MIB, request_id=self.request_id,
                                         kernel_args='console=ttyS0 reboot=k panic=1 root=/dev/vda rw TERM=dumb i8042.dumbkbd',
                                         bootstrap={'hostname': self.name}, **self.identity, **self.network))
        self.pid = result['pid']
        # Every srv start pings, then sets the clock. The ping also thaws a
        # guest resumed from RAM.
        retry(lambda: self.agent({'action': 'ping'}), 'guest agent')
        self.agent({'action': 'clock', 'unix_ns': time.time_ns()})

    def agent(self, payload):
        reply = guest(self.name, 4050, payload)
        assert reply['ok'], reply
        return reply

    def bootstrap(self):
        self.generation += 1
        self.agent(dict(action='bootstrap', token='synthetic', generation=self.generation))

    def workload(self, payload):
        return retry(lambda: guest(self.name, PORT, payload), 'guest workload')

    def cache_stop(self):
        api('/vm/stop', dict(cache_state=True, request_id=self.request_id, **self.identity))

    def cached(self):
        state = instances / self.name / 'ram-state/state.json'
        return json.loads(state.read_text()) if state.exists() else None

    def cold(self, action):
        payload = dict(name=self.name, instance_id=self.identity['instance_id'], action=action)
        if action == 'offload':
            payload['expected_disk'] = subvolume_identity(instances / self.name / 'disk')
        status, body = api('/vm/cold-disk-v1', payload)
        assert not body.get('error'), body
        return body['phase']


def service(*command, seed=None, barrier='', runner='runner.sock'):
    network = base / 'network.sock'
    network.unlink(missing_ok=True)  # The killed worker cannot unlink its socket.
    request = dict(Data=str(data), Runner=str(base / runner), Network=str(network),
                   Seed=seed, Args=command, Barrier=barrier)
    env = {'PATH': os.defpath + ':/sbin:/usr/sbin', 'SRV_FIRECRACKER_RECOVERY_WORKER': '1'}
    # Read only the barrier line; do not prefetch and hide a premature reply.
    with subprocess.Popen([str(args.service_recovery.resolve()), '-test.run=^TestFirecrackerRecoveryWorker$'],
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE, bufsize=0, env=env) as worker:
        try:
            worker.stdin.write(json.dumps(request).encode() + b'\n')
            worker.stdin.flush()
            if barrier:
                # The real service budgets four minutes for the runner RPC.
                assert select.select([worker.stdout], [], [], 270)[0], 'service did not reach ' + barrier
                line = worker.stdout.readline()
                assert json.loads(line) == {'barrier': barrier}, line
                worker.kill()
                stdout, _ = worker.communicate(timeout=10)
                assert worker.returncode == -9 and not stdout, (worker.returncode, stdout)
                return None
            stdout, _ = worker.communicate(timeout=270)
            assert worker.returncode == 0, stdout.decode(errors='replace')
            return json.loads(stdout.splitlines()[0])
        finally:
            if worker.poll() is None:
                worker.kill()
                worker.wait()


def recover_service_stop(orb, barrier):
    name, iid = orb.name, orb.identity['instance_id']
    start, host_boot, pid = orb.request_id, orb.identity['host_boot_id'], orb.pid
    directory = instances / name
    rootfs = directory / 'disk/rootfs.img'
    created = datetime.now(timezone.utc).isoformat().replace('+00:00', 'Z')
    seeded = service(seed=dict(
        ID=iid, Name=name, Kind='orb', Image='amp-orb', State='ready', CreatedAt=created, UpdatedAt=created,
        CreatedByUser='recovery@example.com', CreatedByNode='fixture', VCPUCount=1, MemoryMiB=MEMORY_MIB,
        MemoryMode='fixed', RootFSPath=str(rootfs), RootFSSizeBytes=rootfs.stat().st_size,
        KernelPath=str(base / 'kernel'), SerialLogPath=str(directory / 'serial.log'),
        TapDevice=orb.network['tap_device'], GuestMAC=orb.network['guest_mac'], GuestAddr=orb.network['guest_addr'],
        HostAddr=orb.network['gateway_addr'] + '/30', GatewayAddr=orb.network['gateway_addr'],
        NetworkCIDR=orb.network['gateway_addr'].rsplit('.', 1)[0] + '.0/30',
        FirecrackerPID=pid, StartRequestID=start, StartBootID=host_boot,
    ))
    stop = str(uuid.uuid4())
    identity = [iid, created, seeded['backend'], 'amp-orb']
    binding = ['--expect', stop, *identity]

    def state(phase, instance, want_pid):
        with closing(sqlite3.connect((data / 'state/app.db').as_uri() + '?mode=ro', uri=True)) as db:
            assert db.execute('SELECT phase, exit_code FROM lifecycle_requests WHERE id=?', (stop,)).fetchone() == (phase, 0)
            assert db.execute('SELECT start_request_id, host_boot_id FROM orb_cache_stops WHERE request_id=?', (stop,)).fetchone() == (start, host_boot)
            assert db.execute('SELECT state, firecracker_pid, start_request_id, start_boot_id FROM instances WHERE id=?', (iid,)).fetchone() == (instance, want_pid, start, host_boot)

    def receipt(phase, **options):
        response = service('operation-result', stop, **options)
        assert not response['error'], response
        actual = json.loads(response['stdout'])
        assert (actual['phase'], actual['exit_code'], actual['id'], actual['actor']) == (phase, 0, stop, 'recovery@example.com'), actual
        assert json.loads(actual['arguments']) == ['stop', name, *identity], actual

    token = 'before-' + barrier + '-' + uuid.uuid4().hex
    guest_boot = orb.workload({'write': token})['boot']
    service('stop', name, '--cache-state', *binding, barrier=barrier)
    assert Path('/proc/sys/kernel/random/boot_id').read_text().strip() == host_boot
    digest = lambda value: hashlib.sha256(value.encode()).hexdigest()
    journal = data / 'jailer/.start-receipts' / digest(name) / (digest(start) + '.json')
    proof = json.loads(journal.read_text())
    assert (proof['State'], proof['CacheStopID'], proof['CacheStopAccepted']) == ('closed', stop, True), proof
    assert orb.cached()['Cache'], 'the real runner did not save RAM'

    if barrier == 'after-done':
        state('done', 'stopped', 0)
        # Receipt resolution and replay refusal must not require runner access.
        receipt('done', runner='absent.sock')
        replay = service('stop', name, '--cache-state', *binding, runner='absent.sock')
        assert 'operation already admitted' in replay['error'], replay
    else:
        state('executing', 'stopping', pid)
        receipt('executing')  # New process ran the service startup sweep.
        foreign = service('stop', name, '--cache-state', '--expect', str(uuid.uuid4()), *identity)
        assert 'original cache stop' in foreign['error'], foreign
        resumed = service('stop', name, '--resume-cache-stop', *binding)
        assert not resumed['error'], resumed
        receipt('done')
        replay = service('stop', name, '--resume-cache-stop', *binding)
        assert 'no matching executing stop' in replay['error'], replay
    state('done', 'stopped', 0)

    # Force disk-only recovery, not a read from the old guest's RAM.
    disk = directory / 'disk'
    original_uuid = subvolume_identity(disk)['uuid']
    assert orb.cold('offload') == 'cold' and not rootfs.exists() and orb.cached() is None
    assert orb.cold('hydrate') == 'hot'
    assert subvolume_identity(disk)['uuid'] != original_uuid and rootfs.is_file()
    orb.start()
    orb.bootstrap()
    after = orb.workload({})
    assert after['text'] == token and after['boot'] != guest_boot, after
    print('PASS:', barrier, 'recovered original stop and booted its Btrfs disk without RAM', flush=True)


try:
    for name, size in (('hot', '16G'), ('cold', '8G')):
        run('truncate', '-s', size, base / (name + '.img'))
        run('mkfs.btrfs', '-q', base / (name + '.img'))
        (base / name).mkdir()
        run('mount', '-o', 'loop', base / (name + '.img'), base / name)
    run('btrfs', 'subvolume', 'create', data, stdout=subprocess.DEVNULL)
    run('btrfs', 'subvolume', 'create', base / 'cold/store', stdout=subprocess.DEVNULL)
    instances.mkdir()
    # The installer's payload lock, required by cold transfers.
    (data / '.host-locks').mkdir()
    (data / '.host-locks/payload.lock').touch()
    (data / '.host-locks/payload.lock').chmod(0o660)

    # The branch's guest agent and a synthetic workload replace the image's.
    image = data / 'rootfs.img'
    run('cp', '--sparse=always', args.rootfs, image)
    (base / 'mnt').mkdir()
    run('mount', '-o', 'loop', image, base / 'mnt')
    try:
        agent = (repo / 'contrib/amp/orbs/guest-agent.py').read_text()
        if args.control_without_freeze:
            assert agent.count('            freeze()\n') == 1
            agent = agent.replace('            freeze()\n', '            pass\n')
        (base / 'mnt/usr/local/lib/srv/orb-guest.py').write_text(agent)
        amp = base / 'mnt/usr/local/bin/amp'
        amp.unlink(missing_ok=True)
        amp.write_text(GUEST_SERVER)
        amp.chmod(0o755)
    finally:
        run('umount', base / 'mnt')

    for name in names:
        directory = instances / name
        directory.mkdir()
        os.chown(directory, 0, 65534)
        directory.chmod(0o770)
        run('btrfs', 'subvolume', 'create', directory / 'disk', stdout=subprocess.DEVNULL)
        run('cp', '--reflink=always', image, directory / 'disk/rootfs.img')
        os.chown(directory / 'disk/rootfs.img', 65534, 65534)
        (directory / 'disk/rootfs.img').chmod(0o660)
    image.unlink()

    for name in ('firecracker', 'jailer', 'kernel'):
        shutil.copyfile(getattr(args, name), base / name)
        (base / name).chmod(0o755)
    (base / 'bin').mkdir()
    (base / 'bin/ssh').write_text(
        '#!/bin/sh\n# Stand-in for the SSH hop: run the forced command locally.\n'
        'for last; do :; done\nunset SRV_VM_RUNNER_SOCKET\nSRV_TRANSFER_STANDALONE=1 SSH_ORIGINAL_COMMAND="$last" exec %s --root %s\n'
        % (args.cold_store.resolve(), base / 'cold/store'))
    (base / 'bin/ssh').chmod(0o755)
    for name, mode in (('cold-key', 0o600), ('cold-known-hosts', 0o644)):
        (base / name).write_text('unused by the local ssh stand-in\n')
        (base / name).chmod(mode)

    for index, name in enumerate(names, start=1):
        subnet = '198.18.%d.0/30' % index
        assert not json.loads(subprocess.check_output(['ip', '-j', 'route', 'show', subnet])), subnet + ' already in use'
        run('ip', 'tuntap', 'add', 'dev', taps[name], 'mode', 'tap')
        run('ip', 'addr', 'add', '198.18.%d.1/30' % index, 'dev', taps[name])
        run('ip', 'link', 'set', taps[name], 'up')

    # Room for one guest's RAM: saving the second image must evict the first.
    budget = (MEMORY_MIB + 128) * 1024 * 1024
    run('systemd-run', '--unit=' + unit, '--property=Delegate=yes',
        '--setenv=PATH=%s:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin' % (base / 'bin'),
        args.runner.resolve(), '--client-group=', '--socket=' + str(base / 'runner.sock'),
        '--instances-dir=' + str(instances), '--base-kernel=' + str(base / 'kernel'),
        '--jailer-bin=' + str(base / 'jailer'), '--firecracker-bin=' + str(base / 'firecracker'),
        '--jailer-base-dir=' + str(data / 'jailer'), '--jailer-user=nobody', '--jailer-group=nogroup',
        '--cold-storage-host=sandbox-cold', '--cold-storage-key=' + str(base / 'cold-key'),
        '--cold-storage-known-hosts=' + str(base / 'cold-known-hosts'),
        '--ram-cache-size=%d' % budget)
    retry(lambda: os.stat(base / 'runner.sock'), 'runner socket')

    a, b = Orb(names[0], 1), Orb(names[1], 2)
    for orb in (a, b):
        orb.start()
        orb.bootstrap()
        assert orb.workload({})['text'] is None

    if args.service_recovery:
        recover_service_stop(a, 'after-done')
        recover_service_stop(b, 'before-done')
        raise SystemExit(0)

    token_a = 'written-just-before-pause-' + uuid.uuid4().hex
    boot_a = a.workload({'write': token_a})['boot']
    a.cache_stop()
    saved = a.cached()
    assert saved and saved['Cache'], 'cache stop did not keep RAM for the first Orb'
    print('STEP 1: wrote a file without fsync, then paused; RAM cached', flush=True)

    token_b = 'second-orb-' + uuid.uuid4().hex
    boot_b = b.workload({'write': token_b})['boot']
    b.cache_stop()
    assert b.cached(), 'cache stop did not keep RAM for the second Orb'
    assert a.cached() is None, 'the older image was not evicted to make room'
    print('STEP 2: the second pause evicted the first Orb\'s RAM (least recently saved)', flush=True)

    assert a.cold('offload') == 'cold'
    assert not (instances / a.name / 'disk').exists(), 'offload kept the local disk'
    print('STEP 3: offloaded the first Orb\'s disk to cold storage', flush=True)

    assert a.cold('hydrate') == 'hot'
    a.start()
    a.bootstrap()
    after = a.workload({})
    assert after['boot'] != boot_a, 'expected a cold boot after eviction'
    assert after['text'] == token_a, 'file lost: %r' % (after,)
    print('STEP 4: woke from disk only (new boot ID); file read back intact', flush=True)

    # Cold storage also outranks an image that is still cached.
    assert b.cold('offload') == 'cold'
    assert b.cached() is None, 'offload kept cached RAM'
    assert b.cold('hydrate') == 'hot'
    b.start()
    b.bootstrap()
    after = b.workload({})
    assert after['boot'] != boot_b and after['text'] == token_b, after
    print('STEP 5: offload discarded RAM that was still cached; file intact after wake', flush=True)

    # With room in the cache, the same pause resumes processes from RAM.
    token = 'resumed-' + uuid.uuid4().hex
    boot = a.workload({'write': token})['boot']
    a.cache_stop()
    assert a.cached()
    time.sleep(PAUSE_SECONDS)
    a.start()
    after = a.workload({})
    lag = time.time() - after['clock']
    assert (after['text'], after['boot']) == (token, boot), after
    assert abs(lag) < 1, 'guest clock is %.1fs behind the host after a %ds pause' % (lag, PAUSE_SECONDS)
    assert a.workload({'write': 'thawed'})['text'] == 'thawed', 'resumed guest is still frozen'
    print('STEP 6: with room in the cache the Orb resumed from RAM (same boot ID), thawed and has the host\'s time', flush=True)
    print('PASS: a paused Orb\'s disk is complete without its cached RAM', flush=True)
finally:
    if args.keep:
        print('Kept for inspection: unit', unit, 'and', base, flush=True)
    else:
        subprocess.run(['systemctl', 'stop', unit], check=False)
        for tap in taps.values():
            subprocess.run(['ip', 'link', 'del', tap], check=False, stderr=subprocess.DEVNULL)
        for name in ('mnt', 'hot', 'cold'):
            subprocess.run(['umount', '-R', str(base / name)], check=False, stderr=subprocess.DEVNULL)
        shutil.rmtree(base, ignore_errors=True)
