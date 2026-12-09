#!/usr/bin/env python3
"""Climb CLI acceptance: fake workers, real Git/scorer/supervisor, private tmux."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time


def main():
    hev = str(Path(sys.argv[1]).resolve())
    with tempfile.TemporaryDirectory(prefix="climb-") as temp:
        root = Path(temp)
        home, binary, workspace, tmux = [root / p for p in ("home", "bin", "workspace", "tmux")]
        for p in (home, binary, workspace, tmux):
            p.mkdir()
        env = {**os.environ, "HOME": str(home), "USERPROFILE": str(home),
               "PATH": str(binary) + os.pathsep + os.environ["PATH"],
               "TMUX_TMPDIR": str(tmux), "HEV_ORCHESTRATOR": "",
               "HEV_CONFIG": str(root / "hev.toml"), "PEERS_SELF": "test-host",
               "HEV_PEERS_BACKEND": "", "HEV_PEERS_STATE": str(root / "peers"),
               "GIT_CONFIG_NOSYSTEM": "1"}
        for k in ("TMUX", "TMUX_PANE"):
            env.pop(k, None)
        config = root / "dispatch.toml"
        config.write_text(f"cap=2\nworkspace='{workspace}'\ndefault_host='local'\n[hosts.local]\nlocal=true\n")
        env["HEV_DISPATCH_CONFIG"] = str(config)
        worker = binary / "codex"
        worker.write_text("""#!/usr/bin/env python3
import pathlib, subprocess
p=pathlib.Path.cwd()
assert not (p/'packet.json').exists(), 'climb must never run model rounds'
(p/'implementation.txt').write_text(p.name + str(p.parent))
for args in (['add','.'], ['-c','user.name=Test','-c','user.email=test@example.invalid','commit','-m','candidate'], ['push','origin','HEAD']):
    subprocess.run(['git',*args],check=True,timeout=20,capture_output=True)
(p.parent/'report.md').write_text('Candidate committed and pushed.\\n')
(p.parent/'status.md').write_text('done\\n')
""")
        worker.chmod(0o700)
        scorer = binary / "metric"
        scorer.write_text("#!/bin/sh\nprintf '%s\\n' '{\"score\":12,\"errors\":0,\"ram_headroom_mb\":1000,\"disk_headroom_mb\":2000}'\n")
        scorer.chmod(0o700)

        def run(*args):
            r = subprocess.run(args, env=env, text=True, capture_output=True, timeout=40)
            assert r.returncode == 0, (args, r.stdout, r.stderr)
            return r.stdout

        repo = workspace / "app"
        run("git", "init", "-b", "main", str(repo))
        run("git", "-C", str(repo), "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "base")
        origin = root / "origin.git"
        run("git", "init", "--bare", "-b", "main", str(origin))
        run("git", "-C", str(repo), "remote", "add", "origin", str(origin))
        run("git", "-C", str(repo), "push", "-u", "origin", "main")
        spec = root / "climb.md"
        spec.write_text(f"""---
kind: climb
name: ascent
host: local
repo: app
base: main
harness: codex
model: fake
reply: owner
goal: Improve throughput
metric: {{command: ['{scorer}'], parser: json, timeout_min: 1}}
direction: max
protect: [fixtures/**]
budget: {{attempts: 3, agent_hours: 1}}
max_generations: 3
width: 1
timeout_min: 1
stop_rules: {{timeout_min: 10}}
rungs:
  - {{name: small, gate: {{metric: 5, min_ram_mb: 500}}}}
  - {{name: large, gate: {{metric: 5}}}}
---
Improve implementation.
""")
        state_dir = home / ".hev/orders/orch-ascent"
        try:
            run(hev, "orchestrate", "climb", "up", str(spec), "--dry-run")
            assert not state_dir.exists(), "dry run wrote state"
            run(hev, "orchestrate", "climb", "up", str(spec))
            deadline = time.monotonic() + 140
            while True:
                st = json.loads(run(hev, "orchestrate", "climb", "status", "ascent", "--json"))
                if st["stopped"]:
                    break
                assert time.monotonic() < deadline, (st, (state_dir / "supervisor.log").read_text())
                time.sleep(0.2)
            assert "final rung ceiling" in st["reason"], st
            assert st["rung"] == 1 and st["attempts"] == 2, st
            assert all(r["best_score"] == 12 and r["gate_passed"] for r in st["scoreboard"]), st
            assert st["scoreboard"][1]["delta"] == 0, st
            lineage = json.loads(run(hev, "orchestrate", "climb", "lineage", "ascent", "--json"))
            assert len(lineage) == 2 and lineage[1]["parent"] == lineage[0]["branch"], lineage
            assert "d/ascent-g2-c1" in run(hev, "orchestrate", "climb", "promote", "ascent")
            assert not list((state_dir / "rounds").glob("*/packet.json")), "model round ran"
            assert run("git", "-C", str(repo), "rev-parse", "main") == run("git", "-C", str(repo), "rev-parse", "origin/main"), "base moved"
            print("PASS: climb dry-run, real supervisor/dispatch/scorer, pinned lineage, rung promotion/delta/ceiling, JSON status/lineage, human promotion, no merge/model round")
        finally:
            if state_dir.exists():
                run(hev, "orchestrate", "climb", "down", "ascent")


if __name__ == "__main__":
    main()
