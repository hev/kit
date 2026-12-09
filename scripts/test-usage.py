#!/usr/bin/env python3
"""Rule: quotas warn at equality, checks fail closed, HUD reads only cache."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time

binary = str(Path(sys.argv[1]).resolve())
with tempfile.TemporaryDirectory(prefix="hev-usage-") as directory:
    home = Path(directory)
    bins = home / "bin"
    bins.mkdir()
    counter = home / "calls"
    agy = bins / "agy"
    response = {"command": {"data": {"groups": [{"id": "gemini", "buckets": [
        {"id": "gemini-5h", "name": "Gemini", "window": "5h", "remaining_fraction": .2,
         "reset_time": "2099-01-01T00:00:00Z"},
        {"id": "gemini-weekly", "window": "weekly", "remaining_fraction": .21,
         "reset_time": "2099-01-01T00:00:00Z"},
        {"id": "placeholder", "window": "weekly", "remaining_fraction": 0,
         "reset_time": "1970-01-01T00:00:00Z"}]}]}}}
    fixture = home / "agy.json"
    fixture.write_text(json.dumps(response))
    agy.write_text('#!/bin/sh\necho call >> "$USAGE_CALLS"\ncat "$USAGE_FIXTURE"\n')
    agy.chmod(0o700)
    env = os.environ.copy()
    env.update(HOME=str(home), USERPROFILE=str(home), HEV_WORKSPACE_HOST_HOME=str(home),
               HEV_CONFIG=str(home / "config.toml"), HEV_WORKSPACE="hev",
               PATH=str(bins) + os.pathsep + env["PATH"], USAGE_CALLS=str(counter),
               USAGE_FIXTURE=str(fixture))
    (home / "config.toml").write_text('[workspaces.hev]\ndir = "' + str(home) + '"\n')
    sessions = home / ".codex" / "sessions"
    sessions.mkdir(parents=True)
    rollout = sessions / "rollout-test.jsonl"

    def codex(reset):
        rollout.write_text(json.dumps({"payload": {"rate_limits": {"primary": {
            "used_percent": 81, "window_minutes": 300, "resets_at": reset}}}}) + "\n")

    def run(*args, code=0):
        result = subprocess.run([binary, *args], env=env, text=True, capture_output=True, timeout=30)
        assert result.returncode == code, (args, result.returncode, result.stderr)
        return result.stdout

    codex(int(time.time()) + 3600)
    sample = json.loads(run("usage", "--json"))
    assert sample["low_quota"] and len(sample["warnings"]) == 2, sample
    buckets = sample["harnesses"][0]["buckets"]
    assert buckets[0]["low"] and not buckets[1]["low"] and not buckets[2]["low"], buckets
    assert "reset_at" not in buckets[2]
    assert json.loads(run("usage", "--json", "--threshold", "18"))["low_quota"] is False
    assert counter.read_text().count("call") == 1
    run("usage", "check", "agy/gemini-5h", "--min-remaining", "19")
    run("usage", "check", "agy/gemini-5h", "--min-remaining", "20", code=1)
    run("usage", "check", "claude", code=2)
    run("usage", "check", "missing", code=2)
    codex(int(time.time()) - 1)
    run("usage", "check", "codex", "--min-remaining", "99")
    run("usage", "--refresh", "--json")
    assert counter.read_text().count("call") == 2
    assert "LowQuota: agy 5h 20%" in run("s", "--brief")
    assert counter.read_text().count("call") == 2
    agy.write_text('#!/bin/sh\necho "Bearer secret-token /Users/private sk-test-key" >&2\nexit 1\n')
    error_sample = run("usage", "--refresh", "--json")
    assert json.loads(error_sample)["harnesses"][0]["status"] == "error"
    for forbidden in ["secret-token", "/Users/private", "sk-test-key", str(home)]:
        assert forbidden not in error_sample
print("PASS: quota boundaries, expired Codex reset, check exits, refresh, cached HUD, redacted failures")
