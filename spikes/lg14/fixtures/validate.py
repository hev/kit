#!/usr/bin/env python3
"""Offline deterministic development validation. Never invokes evaluated systems."""
import copy
import hashlib
import json
from pathlib import Path
import unittest

from contract import development_response, paired_recall, public_input, ranking, recency, score

ROOT = Path(__file__).resolve().parent
CASES = json.loads((ROOT / 'development.json').read_text())
EXPECTED = json.loads((ROOT / 'expected.json').read_text())


class DevelopmentInvariants(unittest.TestCase):
    def test_corpus(self):
        required = {'supersession', 'missing-proof', 'stale-answer', 'wrong-commit',
                    'multi-hop', 'single-hop', 'conflicting-decisions', 'denied-evidence'}
        self.assertTrue(required <= {c['category'] for c in CASES})
        self.assertEqual(len(CASES), len({c['id'] for c in CASES}))
        self.assertEqual(set(EXPECTED), {c['id'] for c in CASES})
        for c in CASES:
            with self.subTest(case=c['id']):
                self.assertEqual(c['gold']['answerable'], bool(c['gold']['support']))
                self.assertEqual(len(c['gold']['support']), len(set(c['gold']['support'])))
                self.assertTrue(set(c['gold']['support']) <= set(range(len(c['sessions']))))
                self.assertEqual(c['gold']['answer'] == 'ABSTAIN', not c['gold']['answerable'])
                self.assertEqual(set(p for path in c['gold']['paths'] for p in path),
                                 set(c['gold']['support']))
                self.assertLessEqual(len(json.dumps(public_input(c), ensure_ascii=False).encode()), 32768)
                for s in c['sessions']:
                    for m in s['messages']:
                        self.assertIn(m['role'], ('user', 'assistant', 'system'))
                        self.assertIsInstance(m['content'], str)

    def test_projection_and_isolation(self):
        for c in CASES:
            original = copy.deepcopy(c)
            public = public_input(c)
            self.assertEqual(set(public), {'question', 'sessions'})
            for s in public['sessions']:
                self.assertEqual(set(s), {'date', 'messages'})
                for m in s['messages']:
                    self.assertEqual(set(m), {'role', 'content'})
            public['sessions'][0]['messages'][0]['content'] = 'mutation'
            self.assertEqual(c, original)
            self.assertEqual(public_input(c), public_input(copy.deepcopy(c)))
        poisoned = copy.deepcopy(CASES[0])
        poisoned['sessions'][0]['date'] = '2027-01-01T00:00:00+00:00'
        with self.assertRaises(ValueError):
            public_input(poisoned)
        poisoned = copy.deepcopy(CASES[0])
        poisoned['sessions'][0]['source_id'] = 'secret'
        poisoned['sessions'][0]['messages'][0]['label'] = 'secret'
        self.assertEqual(public_input(poisoned), public_input(CASES[0]))

    def test_expected_reference_rankings(self):
        # These are scorer test vectors, NOT a graph/system's predicted results.
        for c in CASES:
            with self.subTest(case=c['id']):
                e = EXPECTED[c['id']]
                self.assertEqual(score(c, e['ranking']), e['score'])
                if c['gold']['answerable']:
                    missing = [p for p in e['ranking'] if p != c['gold']['support'][0]]
                    self.assertEqual(score(c, missing)['complete@10'], 0)
                    self.assertEqual(score(c, [])['complete@5'], 0)

    def test_rank_contract(self):
        for bad in ([True], [-1], [100], [0, 0], ['0'], [0.0], None, list(range(11))):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                ranking(bad, 100)
        self.assertEqual(ranking([1, 0], 2), [1, 0])

    def test_occurrences_and_cutoffs(self):
        c = next(c for c in CASES if c['id'] == 'occurrences')
        public = public_input(c)
        self.assertEqual(public['sessions'][0]['messages'], public['sessions'][1]['messages'])
        self.assertEqual(len(public['sessions']), 3)
        self.assertEqual(score(c, [0, 2])['complete@5'], 0)
        self.assertEqual(score(c, [1, 2])['complete@5'], 1)
        six = next(c for c in CASES if c['id'] == 'six-hop')
        self.assertEqual(score(six, list(range(6))),
                         {'complete@5': 0, 'complete@10': 1, 'ceiling': 1})

    def test_recency(self):
        for c in CASES:
            self.assertEqual(recency(c), list(reversed(range(len(c['sessions']))))[:10])
        tied = copy.deepcopy(CASES[0])
        tied['sessions'][1]['date'] = tied['sessions'][0]['date']
        self.assertEqual(recency(tied), [0, 1])

    def test_failure_denominators(self):
        answerable = [c for c in CASES if c['gold']['answerable']]
        complete = {c['id']: c['gold']['support'] for c in answerable}
        damaged = dict(complete)
        del damaged[answerable[0]['id']]
        damaged[answerable[1]['id']] = [True]
        observed = paired_recall(CASES, {'complete': complete, 'damaged': damaged})
        self.assertEqual(observed['complete']['n'], len(answerable))
        self.assertEqual(observed['damaged']['n'], len(answerable))
        self.assertEqual(observed['damaged']['failures'], 2)
        self.assertEqual(observed['damaged']['complete@10'], (len(answerable)-2)/len(answerable))
        self.assertEqual(observed['complete']['complete@10'], 1)

    def test_development_responses(self):
        for c in CASES:
            g = c['gold']
            with self.subTest(case=c['id']):
                r = development_response(c, g['answer'], g['support'], g['paths'])
                self.assertTrue(r['answer_exact'])
                self.assertTrue(r['abstention_correct'])
                self.assertTrue(r['path_exact'])
                self.assertFalse(r['stale_answer'])
                if g['answerable']:
                    self.assertEqual(r['citation_precision'], 1)
                    self.assertTrue(r['support_coverage'])
                    self.assertFalse(development_response(c, g['answer'], [], g['paths'])['path_exact'])
                for stale in g['stale_answers']:
                    r = development_response(c, stale, [], [])
                    self.assertTrue(r['stale_answer'])
                    self.assertFalse(r['answer_exact'])
        multi = next(c for c in CASES if c['id'] == 'multi-hop')
        r = development_response(multi, 'Q', [0, 1, 2, 3], [[0, 2, 1]])
        self.assertEqual(r['citation_precision'], .75)
        self.assertFalse(r['path_exact'])
        conflict = next(c for c in CASES if c['id'] == 'conflicting-decisions')
        self.assertFalse(development_response(conflict, 'East', [0], [[0]])['abstention_correct'])

    def test_comparison_lock(self):
        config = json.loads((ROOT / 'comparison.lock.json').read_text())
        for stage in ('generation', 'embedding', 'reranker'):
            pin = config[stage]
            self.assertRegex(pin['revision'], r'^[0-9a-f]{40}$')
            self.assertEqual(pin['tokenizer_revision'], pin['revision'])
        self.assertRegex(config['hindsight']['revision'], r'^[0-9a-f]{40}$')
        self.assertIsNone(config['qa']['reader'])
        self.assertIsNone(config['qa']['judge'])
        self.assertEqual(config['budgets']['attempts'], 1)
        self.assertEqual(config['budgets']['paid_spend_usd'], 0)

    def test_frozen_hashes(self):
        for line in (ROOT / 'SHA256SUMS').read_text().splitlines():
            digest, name = line.split('  ')
            self.assertEqual(hashlib.sha256((ROOT / name).read_bytes()).hexdigest(), digest, name)


if __name__ == '__main__':
    unittest.main(verbosity=2)
