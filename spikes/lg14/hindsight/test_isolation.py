"""Host preflight refuses further execution after model admission or exhausted time."""
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import run_isolated


class IsolationTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.prior = self.root / 'attempt-1'
        self.prior.mkdir()

    def test_previous_model_admission_blocks_all_process_launches(self):
        (self.prior / 'ledger.jsonl').write_text('{"event":"reservation"}\n')
        with patch('run_isolated.runner.verify'), patch('run_isolated.subprocess.run') as launch:
            with self.assertRaisesRegex(ValueError, 'no model/experiment retry'):
                run_isolated.run(self.root, self.root, self.root / 'attempt-2')
        launch.assert_not_called()
        self.assertFalse((self.root / 'attempt-2').exists())

    def test_cumulative_wall_budget_cannot_reset_on_a_new_output_directory(self):
        (self.prior / 'execution.json').write_text(json.dumps({'elapsed_seconds': 180}))
        with patch('run_isolated.runner.verify'), patch('run_isolated.subprocess.run') as launch:
            with self.assertRaisesRegex(ValueError, 'cumulative 180s'):
                run_isolated.run(self.root, self.root, self.root / 'attempt-2')
        launch.assert_not_called()
        self.assertFalse((self.root / 'attempt-2').exists())
