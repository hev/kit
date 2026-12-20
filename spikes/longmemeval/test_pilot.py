#!/usr/bin/env python3
import copy
import importlib.util
import json
import io
import tempfile
from unittest.mock import patch
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location('pilot', Path(__file__).with_name('run.py'))
p = importlib.util.module_from_spec(spec)
spec.loader.exec_module(p)


def fixture():
    return {'question_id': 'q', 'question_type': 'multi-session', 'question': 'Where did I travel?',
            'answer': 'LABEL_SECRET', 'answer_session_ids': ['source1', 'source2'],
            'haystack_session_ids': ['source1', 'source2', 'source3'],
            'haystack_dates': ['2023/01/01 (Sun) 12:00'] * 3,
            'haystack_sessions': [[{'role': 'user', 'content': 'Public history',
                                    'has_answer': True, 'future_question': 'LEAK'}]] * 3}


class PilotTests(unittest.TestCase):
    def test_labels_and_source_ids_never_enter_retriever(self):
        q = fixture()
        payload = p.sanitized(q)
        text = json.dumps(payload)
        for secret in ('LABEL_SECRET', 'source1', 'source2', 'source3', 'has_answer', 'future_question', 'LEAK', 'question_type'):
            self.assertNotIn(secret, text)
        changed = copy.deepcopy(q)
        changed.update(answer='other', answer_session_ids=['other'], question_id='different_abs', question_type='other')
        changed['haystack_session_ids'] = ['x', 'y', 'z']
        changed['haystack_sessions'][0][0]['has_answer'] = False
        self.assertEqual(payload, p.sanitized(changed))
        self.assertEqual(payload['sessions'][0]['messages'][0], {'role': 'user', 'content': 'Public history'})
        self.assertEqual(payload['sessions'][0]['date'], '2023-01-01T12:00:00Z')

    def test_multi_evidence_and_duplicate_ids(self):
        q = fixture()
        self.assertEqual(p.score(q, [0], 5)['recall'], .5)
        self.assertEqual(p.score(q, [0], 5)['all_required'], 0)
        self.assertEqual(p.score(q, [1, 0], 5)['all_required'], 1)
        q['haystack_session_ids'][2] = 'source1'
        self.assertEqual(p.score(q, [0, 2], 5)['recall'], .5)
        with self.assertRaises(ValueError):
            p.score(q, [99], 5)

    def test_abstention_nonempty_gold_and_empty_gold_never_succeed(self):
        q = fixture()
        q['question_id'] += '_abs'
        self.assertIsNone(p.score(q, [0, 1], 5))
        q['question_id'] = 'ordinary'
        q['answer_session_ids'] = []
        self.assertIsNone(p.score(q, [], 5))
        self.assertIsNone(p.score(q, [0], 5))

    def test_top_five_ceiling_and_top_ten(self):
        q = fixture()
        q['haystack_session_ids'] = list('abcdef')
        q['answer_session_ids'] = list('abcdef')
        self.assertEqual(p.score(q, list(range(6)), 5)['all_required'], 0)
        self.assertEqual(p.score(q, list(range(6)), 10)['all_required'], 1)

    def test_stratified_sample_deterministic_under_reorder(self):
        data = [{'question_id': f'q{i}' + ('_abs' if i % 17 == 0 else ''),
                 'question_type': f'cat{i % 6}'} for i in range(500)]
        selected = p.sample(data, 50)
        self.assertEqual(selected, p.sample(list(reversed(data)), 50))
        self.assertEqual(len({q['question_id'] for q in selected}), 50)
        self.assertEqual({p.stratum(q) for q in selected}, {p.stratum(q) for q in data})
        self.assertEqual(len(p.sample(data, 500)), 500)

    def test_fetch_preserves_existing_files_and_concurrent_destination(self):
        body = b'public fixture'
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / 'longmemeval_s'
            leftover = Path(tmp) / 'longmemeval_s.partial'
            leftover.write_bytes(b'owned by another run')
            patches = (patch.object(p, 'SIZE', len(body)),
                       patch.object(p, 'SHA256', p.hashlib.sha256(body).hexdigest()))
            with patches[0], patches[1], patch.object(p.urllib.request, 'urlopen', return_value=io.BytesIO(body)):
                p.fetch(target)
            self.assertEqual(target.read_bytes(), body)
            self.assertEqual(leftover.read_bytes(), b'owned by another run')
            with self.assertRaises(ValueError):
                p.fetch(target)
            target.unlink()

            def competing_download(*args, **kwargs):
                target.write_bytes(b'concurrent owner')
                return io.BytesIO(body)

            with patch.object(p, 'SIZE', len(body)), patch.object(p, 'SHA256', p.hashlib.sha256(body).hexdigest()), patch.object(p.urllib.request, 'urlopen', side_effect=competing_download):
                with self.assertRaises(FileExistsError):
                    p.fetch(target)
            self.assertEqual(target.read_bytes(), b'concurrent owner')
            self.assertEqual(leftover.read_bytes(), b'owned by another run')
            self.assertEqual(sorted(x.name for x in Path(tmp).iterdir()), ['longmemeval_s', 'longmemeval_s.partial'])

    def test_metric_denominators_exclude_abstention_and_empty_gold(self):
        q = fixture()
        records = []
        for abstention, gold in [(False, ['source1', 'source2']), (True, ['source1']), (False, [])]:
            q['question_id'] = 'q_abs' if abstention else 'q'
            q['answer_session_ids'] = gold
            record = {'abstention': abstention, 'gold_count': len(gold)}
            for method in ('starter', 'recency'):
                record[method] = {'positions': [0], **{str(k): p.score(q, [0], k) for k in (5, 10)}}
            records.append(record)
        a = p.aggregate(records)
        self.assertEqual(a['questions'], 3)
        self.assertEqual(a['abstention'], 1)
        self.assertEqual(a['answerable_empty_gold'], 1)
        self.assertEqual(a['starter']['5']['denominator'], 1)
        self.assertEqual(a['starter']['5']['macro_recall'], .5)
        self.assertEqual(a['starter']['5']['all_required_count'], 0)
        self.assertIsNone(p.aggregate(records[1:])['starter']['5']['all_required_rate'])

    def test_parsed_dates_and_isolated_environment(self):
        self.assertGreater(p.date('2023/02/01 (Wed) 00:00'), p.date('2023/01/31 (Tue) 23:59'))
        env = p.clean_env('/tmp/owned')
        for name in ('TMUX', 'TMUX_PANE', 'HEVLAYER_API_KEY', 'HEV_ARCHIVE_DIR', 'HEV_CONFIG'):
            self.assertNotIn(name, env)
        self.assertEqual(env['HOME'], '/tmp/owned')
        with self.assertRaises(ValueError):
            p.outside_repo(p.REPO / 'raw.json')


if __name__ == '__main__':
    unittest.main()
