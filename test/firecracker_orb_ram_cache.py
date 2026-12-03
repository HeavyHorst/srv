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
import argparse, json, os, shutil, socket, subprocess, tempfile, time, uuid
import http.client
from pathlib import Path

parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
for name in ('runner', 'cold-store', 'firecracker', 'jailer', 'kernel', 'rootfs'):
    parser.add_argument('--' + name, required=True, type=Path)
parser.add_argument('--keep', action='store_true', help='leave the sandbox mounted for inspection')
parser.add_argument('--control-without-freeze', action='store_true',
                    help='negative control: the guest acknowledges freeze without doing it; the probe must then FAIL at step 4')
args = parser.parse_args()
assert os.geteuid() == 0 and Path('/proc/1/comm').read_text().strip() == 'systemd'
repo = Path(__file__).resolve().parents[1]
MEMORY_MIB = 512
PORT = 5005
# The cold store requires root-owned credential paths, so not a shared /tmp.
base = Path(tempfile.mkdtemp(prefix='orb-ram-cache-e2e-', dir='/var/lib'))
base.chmod(0o711)
unit = 'srv-orb-ram-cache-' + uuid.uuid4().hex[:8]
data = base / 'hot/data'
instances = data / 'instances'
names = ['cache-a', 'cache-b']
taps = {name: 'orc' + uuid.uuid4().hex[:8] for name in names}
print('Disposable test artifacts:', base, flush=True)

GUEST_SERVER = r'''#!/usr/bin/python3
import json, socket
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
        conn.sendall(json.dumps({'text': text, 'boot': boot}).encode() + b'\n')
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
        api('/vm/start', dict(kind='orb', vcpu_count=1, memory_mib=MEMORY_MIB, request_id=self.request_id,
                              kernel_args='console=ttyS0 reboot=k panic=1 root=/dev/vda rw TERM=dumb i8042.dumbkbd',
                              bootstrap={'hostname': self.name}, **self.identity, **self.network))
        # Every srv start pings. The ping also thaws a guest resumed from RAM.
        retry(lambda: self.agent({'action': 'ping'}), 'guest agent')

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
        'for last; do :; done\nSSH_ORIGINAL_COMMAND="$last" exec %s --root %s\n'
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
    a.start()
    after = a.workload({})
    assert after == {'text': token, 'boot': boot}, after
    assert a.workload({'write': 'thawed'})['text'] == 'thawed', 'resumed guest is still frozen'
    print('STEP 6: with room in the cache the Orb resumed from RAM (same boot ID) and thawed', flush=True)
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
