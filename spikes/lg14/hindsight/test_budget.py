"""Budget checks exercise failure boundaries without model/network calls."""
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from budget import Budget


class BudgetTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = Path(self.temp.name) / 'ledger.jsonl'

    def test_reservations_survive_failures_and_cap_next_call(self):
        budget = Budget(self.path, inputs=10, outputs=4)
        budget.reserve('generation', 8, 4, 'a')
        # No completion/refund on failure: failed work still spends its reservation.
        with self.assertRaisesRegex(ValueError, 'cumulative'):
            budget.reserve('embedding', 3, 0, 'b')
        self.assertEqual(budget.used, {'calls': 1, 'inputs': 8, 'outputs': 4})
        self.assertIn('denied', json.loads(self.path.read_text().splitlines()[-1]))

    def test_duplicate_and_call_limit(self):
        budget = Budget(self.path, calls=2)
        budget.reserve('embedding', 2, 0, 'a')
        with self.assertRaisesRegex(ValueError, 'retry denied'):
            budget.reserve('embedding', 2, 0, 'a')
        budget.reserve('embedding', 2, 0, 'b')
        with self.assertRaisesRegex(ValueError, 'cumulative'):
            budget.reserve('embedding', 2, 0, 'c')

    def test_hard_deadline_checked_before_reservation(self):
        budget = Budget(self.path)
        with patch('budget.time.monotonic', return_value=budget.deadline):
            with self.assertRaisesRegex(ValueError, 'deadline'):
                budget.reserve('generation', 1, 1, 'a')
        self.assertEqual(budget.used['calls'], 0)

    def test_combined_phase_budget_includes_prompt_output_and_embeddings(self):
        budget = Budget(self.path)
        budget.phase = 'ingestion'
        budget.reserve('generation', 7000, 512, 'a')
        with self.assertRaisesRegex(ValueError, 'phase token'):
            budget.reserve('embedding', 681, 0, 'b')
        budget.phase = 'query'
        budget.reserve('embedding', 681, 0, 'b')
        self.assertEqual(budget.phase_tokens['query'], 681)

    def test_invalid_counts_fail_before_spending(self):
        budget = Budget(self.path)
        for count in (-1, True, 1.5):
            with self.assertRaisesRegex(ValueError, 'invalid'):
                budget.reserve('embedding', count, 0, 'a')
        self.assertEqual(budget.used['calls'], 0)
