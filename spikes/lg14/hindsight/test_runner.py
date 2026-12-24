import copy
import json
from pathlib import Path
import unittest
import runner


class RunnerTests(unittest.TestCase):
    def setUp(self):
        self.public = json.loads((Path(__file__).parent / 'synthetic.json').read_text())
        self.cutoff = '2026-01-03T00:00:00+00:00'

    def test_occurrences_and_dates(self):
        items = runner.project(self.public, self.cutoff)
        self.assertEqual(items[1]['content'], items[2]['content'])
        self.assertNotEqual(items[1]['document_id'], items[2]['document_id'])
        self.assertEqual(items[1]['timestamp'], self.public['sessions'][1]['date'])

    def test_leakage_and_future_rejected(self):
        for key in ('gold', 'id', 'support', 'source_ids'):
            value = copy.deepcopy(self.public)
            value[key] = 'secret'
            with self.assertRaises(ValueError):
                runner.project(value, self.cutoff)
        value = copy.deepcopy(self.public)
        value['sessions'][0]['source_id'] = 'hidden'
        with self.assertRaises(ValueError):
            runner.project(value, self.cutoff)
        with self.assertRaises(ValueError):
            runner.project(self.public, '2025-01-01T00:00:00+00:00')

    def test_caps_no_truncation(self):
        self.public['sessions'][0]['messages'][0]['content'] = 'x' * 32769
        with self.assertRaises(ValueError):
            runner.project(self.public, self.cutoff)

    def test_fact_aggregation(self):
        facts = {'results': [{'document_id': f'occurrence-{i}'} for i in (2, 1, 2, 0)]}
        self.assertEqual(runner.positions(facts, 3), [2, 1, 0])
        for doc in (None, 'gold-id', 'occurrence-3', 'occurrence-01', 'occurrence--1'):
            with self.assertRaises(ValueError):
                runner.positions({'results': [{'document_id': doc}]}, 3)

    def test_failure_once_cleanup_and_no_fabricated_ranking(self):
        calls = []
        def transport(base, method, path, payload, timeout):
            calls.append((method, path, timeout))
            if method == 'POST':
                raise TimeoutError('intentional unit-test timeout')
            return {}
        result = runner.smoke('http://127.0.0.1:18888', self.public, self.cutoff, transport)
        self.assertIsNone(result['positions'])
        self.assertIn('TimeoutError', result['error'])
        self.assertEqual([c[0] for c in calls], ['POST', 'DELETE'])
        self.assertIsNone(result['query_seconds'])
        self.assertIsNotNone(result['ingestion_seconds'])

    def test_real_wire_contract_plumbing_only(self):
        calls = []
        def transport(base, method, path, payload, timeout):
            calls.append((method, path, payload, timeout))
            if path.endswith('/recall'):
                return {'results': [{'document_id': 'occurrence-2'}]}
            return {}
        result = runner.smoke('http://127.0.0.1:18888', self.public, self.cutoff, transport)
        self.assertEqual(result['positions'], [2])
        self.assertFalse(result['eligible'])
        self.assertIsNone(result['ingest_tokens'])
        self.assertEqual(calls[0][3], 60)
        self.assertEqual(calls[1][3], 30)
        self.assertEqual(calls[1][2]['query_timestamp'], self.cutoff)
        self.assertEqual(calls[2][0], 'DELETE')
        second = runner.smoke('http://127.0.0.1:18888', self.public, self.cutoff, transport)
        self.assertNotEqual(calls[0][1], calls[3][1])
        self.assertIsNotNone(second['positions'])

    def test_query_failure_and_cleanup_failure(self):
        def transport(base, method, path, payload, timeout):
            if path.endswith('/recall'):
                raise TimeoutError('query timeout')
            if method == 'DELETE':
                raise OSError('cleanup failed')
            return {}
        result = runner.smoke('http://127.0.0.1:18888', self.public, self.cutoff, transport)
        self.assertIsNotNone(result['query_seconds'])
        self.assertIn('query timeout', result['error'])
        self.assertIn('cleanup failed', result['cleanup_error'])
        self.assertEqual(runner.p95([result]), result['query_seconds'])
        self.assertIsNone(runner.p95([]))

    def test_no_remote_or_ambiguous_server(self):
        for base in ('https://example.com', 'http://localhost:8888', 'http://127.0.0.1:8888/v1',
                     'http://user@127.0.0.1:8888', 'http://127.0.0.1:8888?x=1'):
            with self.assertRaises(ValueError):
                runner.smoke(base, self.public, self.cutoff)


if __name__ == '__main__':
    unittest.main()
