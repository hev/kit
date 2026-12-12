#!/usr/bin/env python3
"""Tests for scripts/ci-shards.py, the Go test shards CI runs under -race.

Rules, each checked from both sides:
  1. Every package `go list ./...` reports is in exactly one shard: a missing
     package or a package in two shards fails, a full partition passes.
  2. Every shard selects at least one package: an empty shard fails.
  3. Every shard is run by ci.yml: a shard ci.yml never lists fails, and so
     does a shard name ci.yml lists that is not defined.
  4. The required `go` job keeps its name, runs always(), and needs and
     checks every go-* job; it passes only when all of them succeeded and
     fails on any failed, cancelled, skipped or missing job.
  5. The Windows inventory check always gates all native jobs.
  6. The real repository and ci.yml satisfy 1-5.

  python3 scripts/test-ci-shards.py
"""
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import unittest

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("ci_shards", HERE / "ci-shards.py")
cs = importlib.util.module_from_spec(spec)
sys.modules["ci_shards"] = cs
spec.loader.exec_module(cs)

M = "example.com/kit"
PACKAGES = [
    M,
    M + "/cmd/hev",
    M + "/internal/intake",
    M + "/internal/secrets/cache",
    M + "/internal/board",
    M + "/internal/intakex",  # shares a prefix with intake, must not match it
    M + "/pkg/redact",
]


def shards():
    return {
        "cmd": {"include": ["./cmd/..."], "exclude": []},
        "heavy": {"include": ["./internal/intake/...", "./internal/secrets/..."], "exclude": []},
        "rest": {
            "include": [".", "./internal/...", "./pkg/..."],
            "exclude": ["./internal/intake/...", "./internal/secrets/..."],
        },
    }


class PatternTest(unittest.TestCase):
    def test_root_pattern_selects_only_the_module_package(self):
        self.assertTrue(cs.matches(".", M, M))
        self.assertFalse(cs.matches(".", M, M + "/pkg/redact"))

    def test_recursive_pattern_keeps_subpackages_and_refuses_prefix_siblings(self):
        self.assertTrue(cs.matches("./internal/intake/...", M, M + "/internal/intake"))
        self.assertTrue(cs.matches("./internal/secrets/...", M, M + "/internal/secrets/cache"))
        self.assertFalse(cs.matches("./internal/intake/...", M, M + "/internal/intakex"))

    def test_absolute_pattern_is_refused(self):
        with self.assertRaises(ValueError):
            cs.matches("internal/...", M, M + "/internal/board")

    def test_exclude_removes_heavy_packages_from_rest(self):
        rest = cs.shard_packages(shards()["rest"], M, PACKAGES)
        self.assertEqual(rest, [M, M + "/internal/board", M + "/internal/intakex", M + "/pkg/redact"])


class PartitionTest(unittest.TestCase):
    def test_full_partition_passes(self):
        self.assertEqual(cs.partition_errors(shards(), M, PACKAGES), [])

    def test_new_top_level_directory_fails(self):
        errors = cs.partition_errors(shards(), M, PACKAGES + [M + "/adapters/codex"])
        self.assertEqual(errors, [f"package {M}/adapters/codex is in no shard"])

    def test_package_in_two_shards_fails(self):
        s = shards()
        s["rest"]["exclude"] = ["./internal/intake/..."]  # secrets now in heavy and rest
        errors = cs.partition_errors(s, M, PACKAGES)
        self.assertEqual(errors, [f"package {M}/internal/secrets/cache is in several shards: heavy, rest"])

    def test_empty_shard_fails(self):
        s = shards()
        s["stale"] = {"include": ["./adapters/..."], "exclude": []}
        self.assertEqual(cs.partition_errors(s, M, PACKAGES), ["shard stale selects no packages"])


GATE = """
  go:
    name: go
    if: always()
    needs: [go-checks, go-test]
    runs-on: ubuntu-latest
    steps:
      - run: python3 scripts/ci-shards.py needs go-checks go-test
"""

WINDOWS_GATE = """
  windows-inventory-core:
    runs-on: windows-latest
  windows-inventory-observer:
    runs-on: windows-latest
  windows-secrets:
    runs-on: windows-latest
  windows-inventory:
    name: windows-inventory
    if: always()
    needs: [windows-inventory-core, windows-inventory-observer, windows-secrets]
    runs-on: ubuntu-latest
    steps:
      - run: python3 scripts/ci-shards.py needs windows-inventory-core windows-inventory-observer windows-secrets
"""


def workflow(gate=GATE, extra_jobs=""):
    return (
        "on: push\n"
        "jobs:\n"
        "  go-checks:\n"
        "    steps:\n"
        "      - run: python3 scripts/ci-shards.py list cmd\n"
        "  go-test:\n"
        "    strategy:\n"
        "      matrix:\n"
        "        include:\n"
        "          - shard: heavy\n"
        "          - shard: rest\n"
        + extra_jobs
        + gate
        + "  update-windows:\n"
        "    runs-on: windows-latest\n"
        + WINDOWS_GATE
    )


class WorkflowTest(unittest.TestCase):
    def test_workflow_running_every_shard_passes(self):
        self.assertEqual(cs.workflow_errors(shards(), workflow()), [])

    def test_shard_missing_from_workflow_fails(self):
        text = workflow().replace("- shard: rest", "- shard: heavy")
        self.assertEqual(cs.workflow_errors(shards(), text), ["shard rest is not run by ci.yml"])

    def test_unknown_shard_in_workflow_fails(self):
        text = workflow().replace("- shard: rest", "- shard: rest\n          - shard: adapters")
        self.assertEqual(cs.workflow_errors(shards(), text), ["ci.yml runs unknown shard adapters"])


class GateTest(unittest.TestCase):
    """Rule: the required `go` job keeps its name, runs always() and both
    needs and checks exactly the go-* jobs."""

    def test_gate_over_every_go_job_passes(self):
        self.assertEqual(cs.gate_errors(workflow()), [])

    def test_new_go_job_left_out_of_gate_fails(self):
        extra = "  go-extra:\n    runs-on: ubuntu-latest\n"
        errors = cs.gate_errors(workflow(extra_jobs=extra))
        self.assertEqual(len(errors), 2, errors)
        self.assertIn("needs", errors[0])
        self.assertIn("checks", errors[1])

    def test_gate_without_always_fails(self):
        errors = cs.gate_errors(workflow(gate=GATE.replace("    if: always()\n", "")))
        self.assertEqual(errors, ["job go must run if: always()"])

    def test_renamed_gate_fails(self):
        errors = cs.gate_errors(workflow(gate=GATE.replace("name: go\n", "name: tests\n")))
        self.assertEqual(errors, ["job go must keep the check name go"])

    def test_missing_gate_fails(self):
        self.assertEqual(cs.gate_errors(workflow(gate="")), ["ci.yml has no job named go"])


    def test_windows_gate_requires_all_children(self):
        text = workflow()
        self.assertEqual(cs.gate_errors(text, "windows-inventory"), [])
        for incomplete in (
            text.replace("needs: [windows-inventory-core, windows-inventory-observer, windows-secrets]", "needs: [windows-inventory-core]"),
            text.replace("needs windows-inventory-core windows-inventory-observer windows-secrets", "needs windows-inventory-core"),
        ):
            self.assertEqual(len(cs.gate_errors(incomplete, "windows-inventory")), 1)


class NeedsTest(unittest.TestCase):
    """Rule: the `go` gate passes only when every expected job succeeded."""

    EXPECTED = ["go-checks", "go-test"]

    def needs(self, **results):
        return {k.replace("_", "-"): {"result": v, "outputs": {}} for k, v in results.items()}

    def test_all_success_passes(self):
        self.assertEqual(cs.needs_errors(self.needs(go_checks="success", go_test="success"), self.EXPECTED), [])

    def test_failed_cancelled_or_skipped_job_fails(self):
        for result in ("failure", "cancelled", "skipped"):
            errors = cs.needs_errors(self.needs(go_checks="success", go_test=result), self.EXPECTED)
            self.assertEqual(errors, [f"go-test: {result}"])

    def test_missing_job_fails(self):
        errors = cs.needs_errors(self.needs(go_checks="success"), self.EXPECTED)
        self.assertEqual(errors, ["go-test: not in needs"])

    def test_needs_command_exit_status(self):
        def run(payload):
            env = dict(os.environ, NEEDS=payload)
            return subprocess.run(
                [sys.executable, str(HERE / "ci-shards.py"), "needs", *self.EXPECTED],
                capture_output=True, text=True, timeout=60, env=env,
            )
        ok = json.dumps(self.needs(go_checks="success", go_test="success"))
        self.assertEqual(run(ok).returncode, 0)
        bad = json.dumps(self.needs(go_checks="success", go_test="cancelled"))
        r = run(bad)
        self.assertEqual(r.returncode, 1)
        self.assertIn("::error::go-test: cancelled", r.stdout)
        self.assertEqual(run("not json").returncode, 1)


class RepositoryTest(unittest.TestCase):
    def test_repository_shards_cover_every_package_once(self):
        root = HERE.parent
        module, packages = cs.go_list(root)
        self.assertEqual(cs.partition_errors(cs.SHARDS, module, packages), [])
        union = sorted(p for n in cs.SHARDS for p in cs.shard_packages(n, module, packages))
        self.assertEqual(union, sorted(packages))
        workflow = (root / ".github/workflows/ci.yml").read_text()
        self.assertEqual(cs.workflow_errors(cs.SHARDS, workflow), [])

    def test_check_command_exit_status(self):
        r = subprocess.run(
            [sys.executable, str(HERE / "ci-shards.py"), "check"],
            capture_output=True, text=True, timeout=300,
        )
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        r = subprocess.run(
            [sys.executable, str(HERE / "ci-shards.py"), "list", "nope"],
            capture_output=True, text=True, timeout=60,
        )
        self.assertEqual(r.returncode, 2)


if __name__ == "__main__":
    unittest.main()
