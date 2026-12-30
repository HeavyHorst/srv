import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from ha_bench import availability, cases, overload, payload, summarize


def evidence(spec):
    db, load = spec['db_mib'], spec['load']
    n = 640 if load == 'overload' else load//4
    samples = [(1, 'old', 0), (2, 'old', n), (3, 'old', n), (4, None, None), (5, None, None)]
    if load == 'overload':
        samples = [(1, 'old', 0), (2, 'old', 64), (3, 'old', 256), (3.1, 'old', 270),
                   (4, 'old', 400), (5, 'old', 540), (5.5, 'old', n)]
        if spec['direction'] == 'disable' and spec['method'] == 'precopy':
            spec = dict(spec, freezes=[(2.1, 2.5), (3.2, 3.8)])
    samples.extend([(6, None, None), (7, None, None), (8, None, None), (9, 'new', n)])
    size, digest = payload(n)
    disks = [dict(id=k, written_bytes=m << 20, verified_bytes=m << 20) for k, m in [('root', 80), ('db', db)]]
    stats = dict(tx_bytes=1, rx_bytes=1, read_bytes=2, write_bytes=3, pool_used_bytes=65536)
    return dict(spec, boots=['old', 'new'], launch=7, snapshot=6, abort=None, resource_id='test',
                logical_bytes=(80+db) << 20, payload_boot='new', payload_count=n, drain_boot='old', drain=n,
                payload_bytes=size, payload_sha256=digest, sync_disks=disks, load_disks=disks,
                samples=samples, begin_at=1.25, handoff_at=3, drain_at=5.6,
                before={h: dict(stats, uptime=1) for h in 'ab'}, after={h: dict(stats, uptime=10) for h in 'ab'},
                comparisons=[dict(source=f'srv-{m}', target=f'cut{m}', size=m << 20, result='equal') for m in (80, db)],
                command_total_s=30, handoff_s=8, copy_s=4, stop_s=1, start_s=3, load_s=1, reserve_s=1, sync_s=2, pause_s=3,
                writer_window=(2, 3))


class HandoffTest(unittest.TestCase):
    def test_latency_is_one_validated_sample(self):
        row, = map(evidence, cases('latency'))
        result, = summarize([row])
        self.assertEqual(result['http_s'], 6)
        self.assertNotIn('median_http_s', result)
        row['comparisons'].pop()
        with self.assertRaises(RuntimeError):
            list(summarize([row]))

    def test_matrix_reverses_every_pair(self):
        matrix = list(cases('all'))
        self.assertEqual(len(matrix), 160)
        quick = list(cases('quick'))
        self.assertEqual(quick, [dict(r, suite='quick') for r in matrix if r['repeat'] == 1])
        results = list(summarize(list(map(evidence, quick))))
        self.assertEqual(len(results), 32)
        self.assertTrue(all('http_s' in r and not any(k.startswith('median_') for k in r) for r in results))
        for size in (384, 8192):
            for load in (0, 4, 256, 'overload'):
                for direction in ('enable', 'disable'):
                    methods = [r['method'] for r in matrix if (r['db_mib'], r['load'], r['direction']) ==
                               (size, load, direction)]
                    self.assertEqual(len(methods), 10)
                    self.assertEqual(set(methods), {'offline', 'precopy'})
                    pairs = [methods[i:i+2] for i in range(0, 10, 2)]
                    self.assertNotEqual(*pairs[0])
                    for a, b in zip(pairs, pairs[1:]):
                        self.assertEqual(a, b[::-1])

    def test_replay_requires_all_checks(self):
        rows = list(map(evidence, cases('smoke')))
        results = list(summarize(rows))
        self.assertEqual(len(results), 4)
        self.assertEqual(results[0]['http_s'], 6)
        self.assertEqual(results[0]['boot_s'], 2)
        self.assertNotIn('median_http_s', results[0])
        with self.assertRaises(RuntimeError):
            list(summarize(rows[:-1]))
        for change in [lambda r: r.pop('command_total_s'), lambda r: r.update(begin_at=7),
                       lambda r: r['before']['a'].pop('pool_used_bytes'),
                       lambda r: r.update(logical_bytes=1), lambda r: r.update(payload_bytes=0),
                       lambda r: r.update(payload_sha256='wrong'), lambda r: r.update(drain=2),
                       lambda r: r.update(pause_s=0), lambda r: r['comparisons'].pop(),
                       lambda r: r['comparisons'][1].update(result='failed'),
                       lambda r: r['comparisons'][0].update(size=1)]:
            rows[1] = evidence(list(cases('smoke'))[1])
            change(rows[1])
            with self.assertRaises(RuntimeError):
                list(summarize(rows))
        for n in (0, 2):
            with self.assertRaises(RuntimeError):
                availability(rows[0]['samples'][:-1]+[(9, 'new', n)], ['old', 'new'], 7, 4, 1)

    def test_refusal_suppresses_both_medians(self):
        rows = list(map(evidence, cases('small')))
        row = next(r for r in rows if r['load'] == 'overload' and r['method'] == 'precopy')
        row.update(boots=['old'], samples=row['samples'][:-4], launch=None, snapshot=None,
                   payload_boot='old', comparisons=[], abort='not converging')
        with self.assertRaisesRegex(RuntimeError, 'coverage at refusal'):
            list(summarize(rows))
        row['samples'].extend((t, 'old', row['drain']) for t in range(6, 11))
        pair = [r for r in summarize(rows) if r['load'] == 'overload' and r['direction'] == row['direction']]
        self.assertEqual(len(pair), 2)
        self.assertTrue(all('median_http_s' not in r for r in pair))
        row['abort'] = 'unknown'
        with self.assertRaises(RuntimeError):
            list(summarize(rows))

    def test_saturated_working_set_and_distinct_generations(self):
        row = evidence(next(r for r in cases('small') if r['load'] == 'overload' and r['method'] == 'precopy'))
        self.assertEqual(overload(row)['unique_changed_mib'], 256)
        self.assertEqual(overload(row)['gross_mib'], 768)
        self.assertNotEqual(payload(64), payload(192))
        row['load_disks'][1]['written_bytes'] = 4 << 20
        with self.assertRaises(RuntimeError):
            overload(row)

    def test_http_total_ends_at_first_new_response(self):
        rows = list(map(evidence, cases('smoke')))
        rows[0]['samples'][-1:] = [(t, None, None) for t in range(9, 33)] + [(33, 'new', 1), (34, 'new', 1)]
        result = next(summarize(rows))
        self.assertEqual(result['command_total_s'], 30)
        self.assertEqual(result['total_s'], 33-1.25)

    def test_recompute_whole_run_http_gap_from_historical_samples(self):
        row, = map(evidence, cases('latency'))
        row.update(max_gap_s=0, http_s=0, snapshot=3.1, launch=3.2,
                   samples=[(1, 'old', 0), (2.1, None, None), (2.5, 'old', 64),
                            (3, 'old', 64), (3.15, None, None), (3.5, 'new', 64)])
        result, = summarize([row])
        self.assertEqual(result['max_http_gap_s'], 1.5)
        self.assertEqual(result['http_s'], .5)
        row['samples'][2] = (2.51, 'old', 64)
        with self.assertRaisesRegex(RuntimeError, 'outside boot'):
            list(summarize([row]))

    def test_reject_missing_probes_and_preparation_outage(self):
        idle = list(map(evidence, cases('quick')))
        live = next(r for r in idle if r['method'] == 'precopy' and r['load'] == 0)
        live['samples'][1:3] = [(2, None, None), (3, None, None)]
        with self.assertRaisesRegex(RuntimeError, 'coverage before handoff'):
            list(summarize(idle))
        rows = list(map(evidence, cases('smoke')))
        row = rows[1]
        row['samples'][0] = (1.5, 'old', 0)
        with self.assertRaisesRegex(RuntimeError, 'baseline'):
            list(summarize(rows))
        row['samples'][0] = (1, 'old', 0)
        row['samples'][1] = (2, None, None)
        with self.assertRaisesRegex(RuntimeError, 'outside boot'):
            list(summarize(rows))
        row['samples'][1] = (2, 'old', 1)
        del row['samples'][-2]
        with self.assertRaisesRegex(RuntimeError, 'missing HTTP probes'):
            list(summarize(rows))

    def test_replay_exit_status_requires_overload(self):
        rows = list(map(evidence, cases('small')))
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'ha-bench.jsonl'

            def replay():
                path.write_text(''.join(json.dumps(r) + '\n' for r in rows))
                return subprocess.run([sys.executable, '-B', Path(__file__).with_name('ha_bench.py'), path],
                                      capture_output=True, text=True)

            result = replay()
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('median_max_http_gap_s', result.stdout)
            row = next(r for r in rows if r['load'] == 'overload' and r['method'] == 'precopy')
            row['sync_s'] = .5
            result = replay()
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('overload not reached', result.stderr)
            self.assertIn('"underdriven": 1', result.stdout)

    def test_window_includes_unsampled_edges_and_rejects_stalls(self):
        row = evidence(next(r for r in cases('small') if r['load'] == 'overload' and r['method'] == 'precopy'))
        row['writer_window'] = (1.75, 3)
        self.assertEqual(overload(row)['writer_mib_s'], 768/1.25)
        row.update(writer_window=(2, 32), drain_at=36, snapshot=37, samples=row['samples'][:3])
        with self.assertRaisesRegex(RuntimeError, 'coverage'):
            overload(row)
        row['writer_window'] = (2, 3)
        row['samples'] += [(t, 'old', 256) for t in range(4, 36)]
        with self.assertRaisesRegex(RuntimeError, 'stalled'):
            overload(row)
        row.update(drain_at=4.2, drain=256)
        with self.assertRaisesRegex(RuntimeError, 'no progress'):
            overload(row)

    def test_only_confirmed_freeze_time_can_explain_a_write_gap(self):
        row = evidence(next(r for r in cases('quick') if r.get('candidate_write_bps') and r['method'] == 'precopy'))
        row['samples'][4] = (4, 'old', 270)
        result = overload(row)
        self.assertAlmostEqual(result['writer_max_gap_s'], 1.9)
        self.assertAlmostEqual(result['writer_active_max_gap_s'], 1.3)
        self.assertAlmostEqual(result['post_sync_writer_mib_s'], (640-270)*4/2.6)
        row['freezes'][1] = (3.2, 3.4)
        with self.assertRaisesRegex(RuntimeError, 'stalled'):
            overload(row)
        row['freezes'][1] = (3.2, 3.8)
        del row['samples'][4]
        with self.assertRaisesRegex(RuntimeError, 'missing writer probes'):
            overload(row)

    def test_slow_tail_disqualifies_pair_despite_fast_initial_burst(self):
        rows = list(map(evidence, cases('small')))
        row = next(r for r in rows if r['load'] == 'overload' and r['method'] == 'precopy')
        row['samples'][3:6] = [(3.1, 'old', 620), (4, 'old', 625), (5, 'old', 630)]
        pair = [r for r in summarize(rows) if r['load'] == 'overload' and r['direction'] == row['direction']]
        self.assertEqual({r['method']: r['underdriven'] for r in pair}, {'offline': 0, 'precopy': 1})
        self.assertTrue(all('median_http_s' not in r for r in pair))

    def test_reference_comes_from_same_repetition_not_delta_or_offline(self):
        rows = list(map(evidence, cases('small')))
        selected = [r for r in rows if r['direction'] == 'enable' and r['load'] == 'overload']
        for row in selected:
            row['copy_s'] = .01
        pair = [r for r in summarize(rows) if r['direction'] == 'enable' and r['load'] == 'overload']
        self.assertTrue(all(r['median_reference_mib_s'] == 232 for r in pair))
        for row in selected:
            if row['method'] == 'precopy' and row['repeat'] == 2:
                row['sync_s'] = .5
        pair = [r for r in summarize(rows) if r['direction'] == 'enable' and r['load'] == 'overload']
        for result in pair:
            self.assertEqual(result['reference_mib_s_by_repeat'], [232, 928, 232, 232, 232])
            self.assertEqual(result['underdriven'], 1)
            self.assertNotIn('median_http_s', result)
