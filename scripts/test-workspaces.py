#!/usr/bin/env python3
"""Exercise workspace boundaries through the CLI with synthetic host transport."""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time

hev = str(Path(sys.argv[1]).resolve())
with tempfile.TemporaryDirectory(prefix="kit-workspaces-") as directory:
    home = Path(directory)
    client = home / "workspace" / "clients" / "bristlecone"
    client.mkdir(parents=True)
    outside = home / "outside"
    outside.mkdir()
    config = home / "config.toml"
    config.write_text("""
[workspaces.hev]
dir = "~/workspace"
hosts = ["tower", "oven", "mini"]

[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
hosts = ["win-oven"]
login = "own"
""")
    dispatch = home / "dispatch.toml"
    hosts = {"hev": {"tower", "oven", "mini"}, "bcc": {"win-oven"}}
    dispatch.write_text("".join(
        f'[hosts.{host}]\nssh="{host}"\n' for labels in hosts.values() for host in sorted(labels)
    ))
    bin_dir = home / "bin"
    bin_dir.mkdir()
    ssh = bin_dir / "ssh"
    ssh.write_text(r"""#!/usr/bin/env python3
import json, os, sys
host, verb = sys.argv[-2:]
request = json.load(sys.stdin)
workspace = "bcc" if host == "win-oven" else "hev"
with open(os.path.join(os.environ["HOME"], "transport"), "a") as journal:
    journal.write(f"{host} {request['action']}\n")
assert request.get("workspace_name") == workspace
if workspace == "bcc":
    assert "--workspace=bcc" in verb
if request["action"] == "list":
    print(json.dumps({"rows": [
        {"kind": "run", "name": "run-" + host, "workspace": workspace},
        {"kind": "orch", "name": "o-orch-" + host, "workspace": workspace}
    ]}))
elif request["action"] == "show":
    assert host == "oven" and request["name"] == "run-oven"
    print(json.dumps({"files": {
        "meta.json": json.dumps(dict(name="run-oven", host=host, repo="app", workspace=workspace)),
        "result.json": json.dumps(dict(end="2026-01-01T00:00:00Z", head_sha="a"*40, branch="topic",
                                       harness="codex", model=os.getenv("ACTUAL_MODEL", "implementation")))
    }}))
elif request["action"] == "validation-reserve":
    assert host == "oven" and request["name"] == "run-oven"
    assert request["meta"]["revision"] == "a"*40
    assert request.get("orchestrator", "") == os.getenv("HEV_ORCHESTRATOR", "")
    print(json.dumps({"message": "run-oven-v3"}))
elif request["action"] == "validation-result":
    record = request["validation_record"]
    assert host == "oven" and request["name"] == "run-oven"
    assert record["name"] == "run-oven-v3" and record["revision"] == "a"*40
    assert record["host"] == "mini" and record["state"] == os.getenv("EXPECTED_STATE", "running")
    print("{}")
elif request["action"] == "start" and request["meta"].get("parent"):
    m = request["meta"]
    assert host == m["host"] == "mini" and m["workspace"] == workspace
    assert m["parent_host_name"] == "oven" and m["parent"] == "run-oven"
    assert m["name"] == "run-oven-v3" and m["revision"] == "a"*40 and m["branch"] == "topic"
    assert m["model"] == "review" and m["implementer"]["model"] == "implementation"
    assert not m.get("allow_same_model") and request.get("orchestrator", "") == os.getenv("HEV_ORCHESTRATOR", "")
    print(json.dumps({"error": "orchestrator admission refused"} if os.getenv("EXPECTED_STATE") else {"message":"validating"}))
elif request["action"] == "start":
    assert request["meta"]["workspace"] == workspace
    print(json.dumps({"message": "started " + request["name"]}))
else:
    print("{}")
""")
    ssh.chmod(0o700)
    state = home / "peers"
    snapshots = state / "hosts"
    snapshots.mkdir(parents=True)
    for host in hosts["hev"] | hosts["bcc"]:
        (snapshots / f"{host}.json").write_text(json.dumps(
            {"host": host, "panes": [], "at": time.time()}
        ))
    env = dict(os.environ, HOME=directory, USERPROFILE=directory,
               HEV_CONFIG=str(config), HEV_DISPATCH_CONFIG=str(dispatch),
               HEV_PEERS_STATE=str(state), PEERS_SELF="reception",
               HEV_ARCHIVE_DIR=str(home / "legacy-archive"),
               HEV_BOARD_DIR=str(home / "legacy-board"),
               PATH=str(bin_dir) + os.pathsep + os.environ["PATH"])
    for key in list(env):
        if key.startswith(("HEVLAYER_", "LAYER_", "FACTORY_BOARD_", "PEERS_HOST_LABEL")) or key in (
            "GITHUB_ACTIONS", "TMUX", "TMUX_PANE", "HEV_WORKSPACE", "HEV_ORCHESTRATOR",
        ):
            env.pop(key)

    def run(*args, cwd=outside, refusal=None, extra=None):
        result = subprocess.run([hev, *args], cwd=cwd, env=env | (extra or {}),
                                text=True, capture_output=True, timeout=25)
        if refusal is not None:
            assert result.returncode and refusal in result.stderr, result
        else:
            assert result.returncode == 0, result
        return result.stdout

    assert json.loads(run("workspace", "current", "--json", cwd=client))["name"] == "bcc"
    assert json.loads(run("-w", "hev", "workspace", "current", "--json", cwd=client))["source"] == "flag"
    assert json.loads(run("workspace", "current", "--json", cwd=client,
                          extra={"HEV_WORKSPACE": "hev"}))["source"] == "env"
    for args, extra in [(("-w", "missing", "workspace", "current"), {}),
                        (("workspace", "current"), {"HEV_WORKSPACE": "missing"}),
                        (("workspace", "use", "missing"), {})]:
        run(*args, extra=extra, refusal="unknown workspace")
    run("workspace", "use", "bcc")
    assert json.loads(run("workspace", "current", "--json"))["source"] == "active"

    for workspace, allowed in hosts.items():
        argv = ["-w", workspace]
        target, denied = ("win-oven", "oven") if workspace == "bcc" else ("oven", "win-oven")
        for action in ("ls", "hosts"):
            assert set(json.loads(run(*argv, "dispatch", action, "--json"))) == allowed
        assert {row["host"] for row in json.loads(run(*argv, "orchestrate", "ls", "--json"))} == allowed
        peers = json.loads(run(*argv, "peers", "ls", "--json"))
        assert {row["host"] for row in peers["hosts"]} == allowed
        assert not peers["panes"]
        journal = home / "transport"
        before = journal.read_text()
        run(*argv, "dispatch", "run", "repo", "task", "--host", denied, refusal="workspace boundary")
        run(*argv, "dispatch", "rework", f"{denied}/run", "retry", refusal="workspace boundary")
        run(*argv, "dispatch", "validate", "run", "--host", denied, refusal="workspace boundary")
        assert journal.read_text() == before
        run(*argv, "dispatch", "run", "repo", "task", "--host", target)
        assert f"{target} start" in journal.read_text()[len(before):]

        run(*argv, "board", "post", "--title", workspace + "-only", "-m", "fixture")
    for workspace, other in (("hev", "bcc"), ("bcc", "hev")):
        board = run("board", "--workspace=" + workspace, "ls")
        assert workspace + "-only" in board and other + "-only" not in board
    run("-w", "bcc", "traces", "list", "--namespace", "hev-traces", refusal="workspace boundary")
    run("-w", "hev", "traces", "list", "--namespace", "bcc-traces", refusal="workspace boundary")
    run("-w", "bcc", "traces", "list")
    run("-w", "hev", "traces", "list")

    # Refuse invalid selectors and either side of a boundary before any transport.
    validate = ("-w", "hev", "dispatch", "validate")
    qualified = "oven/run-oven"
    before = journal.read_text()
    for args, reason in [
        ((qualified, "--host", "mini"), "disagree"),
        ((qualified, "--host", "oven", "--validator-host", "mini"), "cannot combine"),
        ((qualified, "--validator-host", "tower", "--validator-host", "mini"), "only one"),
        (("run-oven", "--validator-host", "mini"), "SOURCE/NAME"),
        ((qualified, "--validator-host="), "SOURCE/NAME"),
        ((qualified, "--validator-host", "oven", "--allow-same-model"), "separate host"),
        ((qualified, "--validator-host", "win-oven"), "workspace boundary"),
        (("win-oven/run", "--validator-host", "mini"), "workspace boundary"),
    ]:
        run(*validate, *args, refusal=reason)
    assert journal.read_text() == before

    # An explicit validator overrides even a same-host default. No retries on
    # denial, no inventory scan for a pinned source and no model fallback bypass.
    specs = home / ".config/hev/orchestrators"
    specs.mkdir(parents=True, exist_ok=True)
    (specs / "round.md").write_text("---\nkind: orchestrator\nname: round\ngoal: test\nmode: once\nauthority: [validate]\nmanages:\n  runs: {names: [run-oven]}\n---\ntest\n")
    orch = {"HEV_ORCHESTRATOR": "round"}
    base = dispatch.read_text()
    explicit = (qualified, "--validator-host", "mini")
    for args, default, extra, refusal in [
        (explicit, "oven", {}, None),
        (explicit, "oven", orch, None),
        ((qualified,), "mini", {}, None),
        (("run-oven", "--host", "oven"), "mini", orch, None),
        (("run-oven", "--host", "mini"), "oven", {}, None),
        (explicit, "tower", orch | {"EXPECTED_STATE": "fail"}, "admission refused"),
        (explicit, "tower", {"ACTUAL_MODEL": "review"}, "allow-same-model"),
    ]:
        dispatch.write_text(base + f'[validation]\nhost="{default}"\nharness="codex"\nmodel="review"\n')
        before = journal.read_text()
        output = run(*validate, *args, extra=extra, refusal=refusal)
        calls = journal.read_text()[len(before):].splitlines()
        if args[0] == "run-oven" and not extra:
            assert set(calls[:3]) == {h + " list" for h in hosts["hev"]}, calls
            calls = calls[3:]
        expected = ["oven show"]
        if "ACTUAL_MODEL" not in extra:
            expected += ["oven validation-reserve", "mini start", "oven validation-result"]
        assert calls == expected and (refusal or "validating" in output), (args, calls, output)

    (specs / "round.md").unlink()

    # Bilateral host isolation when [workspaces.hev] leaves hosts unset/empty:
    # win-oven claimed by [workspaces.bcc] must still be excluded from hev.
    config.write_text("""
[workspaces.hev]
dir = "~/workspace"

[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
hosts = ["win-oven"]
login = "own"
""")
    before = journal.read_text()
    run(*validate, qualified, "--validator-host", "unknown", refusal="unknown validation host")
    assert journal.read_text() == before
    for action in ("ls", "hosts"):
        assert set(json.loads(run("-w", "hev", "dispatch", action, "--json"))) == hosts["hev"]
        assert set(json.loads(run("-w", "bcc", "dispatch", action, "--json"))) == hosts["bcc"]
    assert {row["host"] for row in json.loads(run("-w", "hev", "orchestrate", "ls", "--json"))} == hosts["hev"]
    assert {row["host"] for row in json.loads(run("-w", "hev", "peers", "ls", "--json"))["hosts"]} == hosts["hev"]
    run("-w", "hev", "dispatch", "run", "repo", "task", "--host", "win-oven", refusal="workspace boundary")
    run("-w", "bcc", "dispatch", "run", "repo", "task", "--host", "oven", refusal="workspace boundary")

print("PASS: workspace resolution, both-sided dispatch and inventory, board data, and trace namespace boundaries")
