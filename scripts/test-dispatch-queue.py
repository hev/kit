#!/usr/bin/env python3
"""Isolated Unix FIFO acceptance: real CLI/git, gated fake harness."""
import concurrent.futures
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time

hev = str(Path(sys.argv[1]).resolve())
with tempfile.TemporaryDirectory(prefix="kq-", dir="/tmp") as tmp:
    root = Path(tmp)
    env = dict(os.environ, HOME=tmp, USERPROFILE=tmp)
    env.pop("HEV_ORCHESTRATOR", None)
    # Fixture issue tags must not inherit the dispatch run invoking this test.
    env.pop("HEV_DISPATCH_TAG", None)
    env.pop("TMUX", None)
    bin_dir = root / "bin"
    bin_dir.mkdir()
    def script(name, body):
        p = bin_dir / name
        p.write_text("#!/bin/sh\n" + body)
        p.chmod(0o700)
    script("tmux", ': > "$HOME/tmux-called"\nexit 99\n')
    script("gh", "exit 1\n")
    script("codex", 'name=$(basename "$(dirname "$PWD")")\n'
           'echo "$name"\n'
           'echo "$HEV_DISPATCH_TAG" > "$HOME/tag-$name"\n'
           'echo "$name" >> "$HOME/starts"\n'
           'while [ ! -f "$HOME/release-$name" ]; do sleep 0.05; done\n')
    env["PATH"] = str(bin_dir) + os.pathsep + env["PATH"]
    cfg = root / "dispatch.toml"
    cfg.write_text('cap=1\n[hosts.local]\nlocal=true\n')
    env["HEV_DISPATCH_CONFIG"] = str(cfg)
    source = root / "source"
    source.mkdir()
    def run(*args, cwd=None):
        return subprocess.check_output(args, cwd=cwd, env=env, text=True, stderr=subprocess.STDOUT, timeout=30)
    run("git", "init", "-b", "main", cwd=source)
    run("git", "-c", "user.name=Test", "-c", "user.email=test@example.test",
        "commit", "--allow-empty", "-m", "initial", cwd=source)
    repo = root / "repo"
    run("git", "clone", str(source), str(repo))
    def cli(*args):
        return run(hev, "dispatch", *args)
    def submit(name):
        order = root / (name + ".md")
        issue = "MAP-42" if name in ("first", "second") else "MAP-420"
        order.write_text(f"---\nissue: {issue}\nname: {name}\nrepo: {repo}\nhost: local\n---\nTask\n## Acceptance\n- done\n")
        return cli(str(order))
    def wait_for(check, label):
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            if check():
                return
            time.sleep(0.05)
        raise AssertionError("timed out: " + label)
    def starts():
        p = root / "starts"
        return p.read_text().splitlines() if p.exists() else []
    def supervisors():
        return list((root / ".hev/orders").glob("*/supervisor.json"))
    def peers(*args):
        # Keep the peers adapter on a genuinely empty PATH. The dispatch
        # commands above separately prove they never call the failing stub.
        empty_path = root / "empty-path"
        empty_path.mkdir(exist_ok=True)
        peer_env = dict(env, PATH=str(empty_path), HEV_PEERS_ENGINE="", HEV_PEERS_BACKEND="")
        return subprocess.check_output([hev, "peers", *args], env=peer_env,
                                       text=True, stderr=subprocess.STDOUT, timeout=15)
    def alive(pid):
        result = subprocess.run(["ps", "-p", str(pid), "-o", "stat="],
                                capture_output=True, text=True, timeout=5)
        return result.returncode == 0 and not result.stdout.lstrip().startswith("Z")
    def inventory():
        return json.loads(cli("ls", "--json"))["local"]["rows"]
    try:
        assert "started first" in submit("first")
        # submit captured stdout/stderr and returned while the detached child
        # was still running with a gated harness.
        assert any(r["name"] == "first" and r["state"] == "running" for r in inventory())
        wait_for(lambda: starts() == ["first"], "first start")
        assert cli("attach", "first").splitlines() == [
            "Log: ~/.hev/orders/first/log", "Use hev dispatch logs first -f"]
        assert "position 1" in submit("second")
        assert "position 2" in submit("third")
        rows = inventory()
        assert [(r["name"], r["position"]) for r in rows if r["state"] == "queued"] == [("second", 1), ("third", 2)], rows
        # Exact grouping must survive FIFO handoff. A longer issue ID is distinct.
        for flags in ([], ["--live"]):
            grouped = json.loads(cli("ls", "--all", "--tag", "MAP-42", "--json", *flags))["local"]["rows"]
            assert sorted((r["name"], r["tag"]) for r in grouped) == [("first", "map-42"), ("second", "map-42")]
        print(cli("ls"), end="")
        (root / "release-first").touch()
        wait_for(lambda: starts() == ["first", "second"], "completion starts second")
        (root / "release-second").touch()
        wait_for(lambda: starts() == ["first", "second", "third"], "completion starts third")
        tags = [(root / ("tag-" + n)).read_text().strip() for n in ("first", "second", "third")]
        assert tags == ["map-42", "map-42", "map-420"], tags
        print("worker tags:", tags)
        assert "d-third" in peers("ls", "--json")
        assert "third" in peers("read", "d-third")
        peers("send", "d-third", "message without tmux", "--from", "d-first")
        assert "message without tmux" in (root / ".hev/orders/third/inbox.md").read_text()
        # Kill the actual supervisor while its harness is still gated. A
        # backstop invocation must recover capacity and stop the orphan.
        assert "position 1" in submit("after-crash")
        supervisor = json.loads((root / ".hev/orders/third/supervisor.json").read_text())["pid"]
        os.kill(supervisor, signal.SIGKILL)
        wait_for(lambda: not alive(supervisor), "dead supervisor")
        cli("sweep")
        wait_for(lambda: starts()[-1:] == ["after-crash"], "backstop starts after crash")
        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
            results = list(pool.map(submit, ["cancel-one", "cancel-two"]))
        assert sorted("position 1" in r for r in results) == [False, True], results
        assert all("queued" in r for r in results), results
        assert "cancelled queued" in cli("stop", "cancel-one")
        assert "cancelled queued" in cli("stop", "cancel-two")
        assert not [r for r in inventory() if r["state"] == "queued"]
        assert "stopping after-crash" in cli("stop", "after-crash")
        wait_for(lambda: (root / ".hev/orders/after-crash/result.json").exists() and json.loads((root / ".hev/orders/after-crash/result.json").read_text()).get("end", "0001").startswith("20"), "last result")
        assert starts() == ["first", "second", "third", "after-crash"], starts()
        # result.json's end is not the supervisor's exit: it still writes the
        # attention notice, removes its records and drains the queue in HOME.
        # Removing HOME under it fails rmtree, so wait for every supervisor.
        wait_for(lambda: not [path for path in supervisors() if path.parent.name != "third"], "supervisors exit after the last result")
        print("PASS: FIFO completion, positions/list, killed-supervisor sweep, concurrent enqueue, cancel")
    finally:
        for name in ["first", "second", "third", "after-crash"]:
            (root / ("release-" + name)).touch()
        # After a failure, let released supervisors finish before the backstop.
        deadline = time.monotonic() + 30
        while any(alive(json.loads(path.read_text())["pid"]) for path in supervisors() if path.exists()) and time.monotonic() < deadline:
            time.sleep(0.05)
        assert not (root / "tmux-called").exists(), "dispatch invoked tmux"
        # Remove the temporary worktrees/branches through their owner repo.
        subprocess.run(["git", "-C", str(repo), "worktree", "prune"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5)
