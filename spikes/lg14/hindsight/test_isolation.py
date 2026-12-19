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

    def test_failed_setup_cannot_be_retried(self):
        (self.prior / 'execution.json').write_text('{"elapsed_seconds":1,"container_exit":2}')
        with patch('run_isolated.runner.verify'), patch('run_isolated.subprocess.run') as launch:
            with self.assertRaisesRegex(ValueError, 'no model/experiment retry'):
                run_isolated.run(self.root, self.root, self.root / 'attempt-2')
        launch.assert_not_called()

    def test_crashed_admission_cannot_be_retried(self):
        (self.root / 'execution-admitted').touch()
        with patch('run_isolated.runner.verify'), patch('run_isolated.subprocess.run') as launch:
            with self.assertRaisesRegex(ValueError, 'no model/experiment retry'):
                run_isolated.run(self.root, self.root, self.root / 'attempt-2')
        launch.assert_not_called()

    def test_empty_manifest_fails_before_process_or_output(self):
        models = self.root / 'models'
        models.mkdir()
        (models / 'manifest.json').write_text('{"models":[],"error":null}')
        with patch('run_isolated.runner.verify'), patch('run_isolated.subprocess.run') as launch:
            with self.assertRaisesRegex(ValueError, 'incomplete model manifest'):
                run_isolated.run(self.root, self.root, self.root / 'attempt-2')
        launch.assert_not_called()
        self.assertFalse((self.root / 'attempt-2').exists())

    def test_watchdog_kills_before_diagnostics_and_force_removes(self):
        import subprocess
        import types
        output = self.root / 'attempt-2'
        calls = []
        timer = None
        def fake_run(command, **kwargs):
            calls.append(command[1])
            self.assertLessEqual(kwargs['timeout'], 180)
            if command[1] == 'wait':
                timer.function()
                raise subprocess.TimeoutExpired(command, kwargs['timeout'])
            return subprocess.CompletedProcess(command, 0, stdout='', stderr='')
        with patch('run_isolated.runner.verify', return_value={'revision':'frozen'}), \
             patch('run_isolated.validate'), patch.object(Path, 'stat', return_value=types.SimpleNamespace(st_mode=0o755)), \
             patch('run_isolated.subprocess.run', side_effect=fake_run), \
             patch('run_isolated.subprocess.check_output', return_value=b'[{}]'), \
             patch('run_isolated.threading.Timer') as timer_type:
            timer = timer_type.return_value
            timer_type.side_effect = lambda seconds, function: (setattr(timer, 'function', function) or timer)
            models = self.root / 'models'
            models.mkdir()
            (models / 'manifest.json').write_text('{}')
            self.assertEqual(run_isolated.run(self.root, self.root, output), 2)
        self.assertLess(calls.index('kill'), calls.index('rm'))
        self.assertTrue(json.loads((output / 'execution.json').read_text())['removed'])
        timer.cancel.assert_called_once()
