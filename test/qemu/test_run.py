import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import MagicMock, Mock, patch

import run


class ClusterTest(unittest.TestCase):
    def test_capacity_includes_parent_limits(self):
        files = {Path('/proc/meminfo'): f'MemTotal: {32 << 20} kB',
                 Path('/proc/self/cgroup'): '0::/jobs/test\n',
                 Path('/sys/fs/cgroup/jobs/test/memory.max'): 'max',
                 Path('/sys/fs/cgroup/jobs/cpu.max'): '1200000 100000'}

        def read(path):
            if path not in files:
                raise FileNotFoundError(path)
            return files[path]

        with patch.object(Path, 'read_text', read), patch.object(os, 'sched_getaffinity', return_value=range(16)):
            self.assertEqual(run.cluster_slots(), 3)
            files[Path('/sys/fs/cgroup/jobs/memory.max')] = str(24 * 2**30 - 1)
            self.assertEqual(run.cluster_slots(), 2)
            files[Path('/sys/fs/cgroup/cpu.max')] = '200000 100000'
            self.assertEqual(run.cluster_slots(), 1)

    def test_cluster_slot_released_on_crash(self):
        prefix = f'\0srv-test-{os.getpid()}-'
        code = f'''import run, signal
run.SLOT_PREFIX = {prefix!r}
run.cluster_slots = lambda: 1
with run.cluster_slot('ha-cluster'):
    print('locked', flush=True)
    signal.pause()
'''
        with patch.object(run, 'SLOT_PREFIX', prefix), patch.object(run, 'cluster_slots', return_value=1):
            with subprocess.Popen([sys.executable, '-B', '-c', code], cwd=Path(__file__).parent,
                                  stdout=subprocess.PIPE, text=True) as owner:
                try:
                    self.assertTrue(any(line.strip() == 'locked' for line in owner.stdout))
                    with patch.object(run, 'SLOT_TIMEOUT', 0.1), self.assertRaises(TimeoutError):
                        with run.cluster_slot('drbd-runner'):
                            self.fail('concurrent cluster entered the occupied slot')
                finally:
                    owner.kill()
            with patch.object(run, 'SLOT_TIMEOUT', 1), run.cluster_slot('drbd-runner'):
                pass

    def test_timing_write_error_preserves_abort(self):
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / 'timings.log').mkdir()
            with self.assertRaises(SystemExit) as caught, run.timed_action(Path(tmp), 'stress', 'a', 'owned'):
                raise SystemExit(143)
            self.assertEqual(caught.exception.code, 143)

    def test_abort_collects_before_kill(self):
        args = Mock(mode='drbd-runner', ha_cluster=False, guests={}, diagnosed=False, logs=True)
        proc = MagicMock(stdout=(), **{'poll.return_value': None})
        with tempfile.TemporaryDirectory() as tmp, patch.object(run.subprocess, 'Popen') as popen:
            popen.return_value.__enter__.return_value = proc

            def snapshot(base, guests):
                self.assertIn(proc, guests)
                proc.kill.assert_not_called()
                raise OSError('disk full')

            with patch.object(run, 'diagnose', side_effect=snapshot) as diagnose, self.assertRaises(SystemExit) as caught:
                with run.guest(args, 'archive', Path(tmp) / 'a.log', 'runner-a'):
                    raise SystemExit(143)
            self.assertEqual(caught.exception.code, 143)
            diagnose.assert_called_once()
            proc.kill.assert_called_once()
            self.assertFalse(args.guests)

    def test_unresponsive_guest_does_not_hide_peer(self):
        stalled, silent = socket.socketpair()
        healthy, peer = socket.socketpair()
        exited, last = socket.socketpair()
        with stalled, silent, healthy, peer, exited, last, tempfile.TemporaryDirectory() as tmp:
            def respond(request):
                healthy.sendall(request)
                self.assertEqual(peer.recv(32), b'status\n')
                peer.sendall(b'exists resource name:test\nSRV-DIAG-END\n')

            channel_b = Mock(wraps=healthy, sendall=respond)
            last.sendall(b'final snapshot\nSRV-DIAG-END\n')
            guests = {Mock(pid=os.getpid(), **{'poll.return_value': result}): (name, channel)
                      for name, channel, result in [('a', stalled, None), ('b', channel_b, None), ('c', exited, 1)]}
            with patch.object(run.time, 'monotonic', side_effect=[0, 5, 5, 5]):
                run.diagnose(Path(tmp), guests)
            self.assertEqual(healthy.gettimeout(), 0)
            log = (Path(tmp) / 'diagnostics.log').read_text()
            self.assertEqual(log.count('incomplete guest diagnostics'), 1)
            self.assertIn('exists resource name:test', log)
            self.assertIn('final snapshot', log)
            for name in ('MemTotal', 'diskstats', 'stat cpu'):
                self.assertIn(name, log)
