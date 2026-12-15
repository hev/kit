"""Run against the extracted release binary or CI build, with no helpers."""
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile


with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    home = root / "home"
    home.mkdir()
    cwd = root / "unrelated"
    cwd.mkdir()
    binary = shutil.copy2(sys.argv[1], root / "hev")
    env = {"HOME": str(home), "PATH": ""}

    def run(*args, ok=True):
        result = subprocess.run([binary, *args], cwd=cwd, env=env, timeout=5,
                                capture_output=True, text=True)
        assert (result.returncode == 0) == ok, args
        for text in (result.stdout, result.stderr):
            assert "PRIVATE_CANARY" not in text and tmp not in text, args
        return result.stdout

    # All discovery must work before setup, independent of local instructions.
    guide = run("ask")
    assert "hev ask" in run("--help")
    intro, tasks = guide.split("\n### Agent task guide\n\n")
    positioning = (
        "hev kit is becoming the **Software Factory OS**. Pick up work across agents and machines. "
        "Search traces for what others tried, check the board for decisions, coordinate with peers, "
        "then dispatch the next task and verify the evidence."
    )
    assert intro.startswith(f"## Explore Kit offline\n\n{positioning}\n\nRun `hev ask`")
    assert guide.count("Software Factory OS") == 1
    assert "no login, daemon, model or network" in " ".join(intro.split())
    for example in ["hev ask tree", 'hev ask grep "search"', "hev ask cat dispatch"]:
        assert example in intro, example
    tree = run("ask", "tree")
    assert "dispatch" in tree and "_meta" not in tree
    assert not list(home.iterdir()) and not list(cwd.iterdir())
    fake = cwd / ".hev-ask"
    fake.mkdir()
    for path in [cwd / "AGENTS.md", fake / "_meta.md", fake / "dispatch.md",
                 fake / "unlisted.md"]:
        path.write_text("PRIVATE_CANARY")
    env["HEV_WORKSPACE"] = "PRIVATE_CANARY"
    assert run("ask") == guide and run("ask", "tree") == tree
    assert "dispatch" in run("ask", "grep", "--match")
    assert "traces" in run("ask", "grep", "--order")
    assert "hev traces search --order" in run("ask", "cat", "traces")
    assert "hev traces search --order NAME QUERY" in run("ask", "cat", "dispatch")
    assert "No matching" in run("ask", "grep", "PRIVATE_CANARY")
    for row in tree.splitlines():
        topic = row.split()[0]
        assert "https://hevkit.com/docs/" + topic in run("ask", "cat", topic)
    for topic in ["", "unlisted", "../AGENTS.md", str(cwd / "AGENTS.md"),
                  r"..\PRIVATE_CANARY", "dispatch/../dispatch", "%2e%2e", "_meta"]:
        run("ask", "cat", topic, ok=False)
    run("ask", "grep", " ", ok=False)
    run("ask", "PRIVATE_CANARY", ok=False)
    assert not list(home.iterdir())

    # Pin the examples to the installed command surface, including manual parsers.
    del env["HEV_WORKSPACE"]
    assert "--order" not in guide and "hev peers show" not in guide
    assert "brew upgrade hev/tap/hev" in tasks
    for command, example, tokens in [
        ("peers", "peers read SESSION", ["peers read"]),
        ("traces search", "traces search --since 7d", ["--since"]),
        ("board", "board search", ["board search"]),
        ("dispatch ls", "dispatch ls --all --match", ["--all", "--match"]),
        ("dispatch show", "dispatch show NAME --host HOST", ["--host"]),
        ("dispatch hosts", "dispatch hosts", []),
        ("dispatch", "dispatch ORDER.md", []),
        ("evidence search", "evidence search", []),
        ("evidence show", "evidence show", []),
        ("skills shelf", "skills shelf", []),
        ("skills search", "skills search", []),
        ("update", "update --check", ["--check"]),
    ]:
        assert "hev " + example in tasks, example
        help_text = run(*command.split(), "--help")
        for token in [command, *tokens]:
            assert token in help_text, (command, token)
