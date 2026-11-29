#!/usr/bin/env python3
"""Isolated E2E acceptance for the complete OSS file-backed loop (no API key, no Pro).

    python3 scripts/test-e2e-oss.py PATH/TO/hev

One temporary HOME, a private tmux socket and a minimal child environment
(no HEVLAYER_*, HEV_API_KEY, HEV_LAYER_*, FACTORY_BOARD_*, HEV_CONFIG, TMUX*).
A fake `claude` harness stands in for the real one; `codex` is a fake reviewer.
No Pro stub exists in this file: any call to a hosted endpoint would fail
because no endpoint is configured, and the checks below prove none is.

Rules (each is checked from both sides):
  R1 hev up/hev s: files-only storage under ~/.hev/traces; no legacy dirs.
  R2 dispatch on host `here` runs the harness, which commits, posts a board
     memory, sends a peer message, and writes report.md, review-notes.json and
     `done`; ls/show/log/review read the run from ~/.hev/orders.
  R3 hevd indexes the worker transcript into ~/.hev/traces; traces ls/search/
     show and the `hev serve` traces API return it; the Evidence tab is absent.
  R4 board ls/search/read/reply/serve work on ~/.hev/board.
  R5 peers send/inbox --pending/ack work on ~/.hev/peers.
  R6 no hosted-endpoint config is written, no legacy dir appears, and the
     Evidence tab (Pro) is absent from `hev serve`.
Every process this script starts is stopped by PID.
"""
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import tomllib
import urllib.request

HEV = str(Path(sys.argv[1]).resolve()) if len(sys.argv) > 1 else sys.exit("usage: test-e2e-oss.py HEV")
TIMEOUT = 90
LEGACY = (".hev/archive", "dispatch", ".local/state/peers-v2")
SURFACES = ("traces", "board", "orders", "peers", "hooks", "evidence")

if not sys.platform.startswith("linux"):
    print("SKIP: test-e2e-oss.py runs on Linux (CI ubuntu-latest)")
    sys.exit(0)

REAL_TMUX = shutil.which("tmux")
assert REAL_TMUX, "tmux required"
children = []


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def wait_for(check, label, timeout=60):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        v = check()
        if v:
            return v
        time.sleep(0.1)
    raise AssertionError("timed out: " + label)


def http_get(url):
    with urllib.request.urlopen(url, timeout=10) as r:
        return r.status, r.read().decode("utf-8", "replace")


def try_get(url):
    try:
        return http_get(url)
    except OSError:
        return None


def stop(p):
    if p.poll() is None:
        p.send_signal(signal.SIGTERM)
        try:
            p.wait(10)
        except subprocess.TimeoutExpired:
            p.kill()
            p.wait(5)


class Home:
    def __init__(self, root, stubbin):
        self.path = Path(root, "HOME")
        self.path.mkdir(mode=0o700)
        self.root = Path(root)
        self.env = {
            "HOME": str(self.path), "USERPROFILE": str(self.path),
            "PATH": str(stubbin) + os.pathsep + os.environ.get("PATH", "/usr/bin:/bin"),
            "TMUX_TMPDIR": str(Path(root, "tmux-tmp")), "LANG": "C.UTF-8",
            "GIT_CONFIG_NOSYSTEM": "1",
        }

    def run(self, *args, check=True, env=None, cwd=None, timeout=TIMEOUT):
        r = subprocess.run([HEV, *args], env=dict(self.env, **(env or {})), cwd=cwd or self.path,
                           stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=timeout)
        if check and r.returncode != 0:
            raise AssertionError(f"hev {' '.join(args)} -> {r.returncode}\n{r.stdout}\n{r.stderr}")
        return r

    def start(self, *args, log):
        out = open(self.root / log, "w")
        p = subprocess.Popen([HEV, *args], env=self.env, cwd=self.path, stdin=subprocess.DEVNULL,
                             stdout=out, stderr=subprocess.STDOUT)
        children.append(p)
        return p


# The fake claude harness. Runs in the worktree (cwd), one dir below the run dir.
HARNESS = r'''#!/bin/sh
set -e
run=$(basename "$(dirname "$PWD")")
echo "$run" >> "$HOME/harness-starts"
echo "change from $run" > e2e-change.txt
git add e2e-change.txt
git -c user.name=E2E -c user.email=e2e@example.test commit -q -m "e2e change"
hev board post --board learnings --title "e2e learning" -m "walrus board memory from $run" > "$HOME/board-post.out"
hev peers send waiting-peer "worker $run says hello" --id e2e-msg
sid=0c0c0c0c-0000-4000-8000-00000000e2e0
f="$HOME/.claude/projects/-e2e-worker/$sid.jsonl"
mkdir -p "$(dirname "$f")"
ts=$(date -u -d '1 minute ago' +%Y-%m-%dT%H:%M:%SZ)
cat > "$f" <<JSON
{"type":"user","uuid":"u1","sessionId":"$sid","timestamp":"$ts","cwd":"$PWD","message":{"role":"user","content":"pelican worker order for $run"}}
{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"$sid","timestamp":"$ts","cwd":"$PWD","requestId":"r1","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"pelican change committed"}],"usage":{"input_tokens":7,"output_tokens":3}}}
JSON
printf '# Report\n\nCommitted e2e-change.txt, posted a board memory and sent a peer message.\n' > ../report.md
git_head=$(git rev-parse HEAD)
printf '{"version":1,"head":"%s","summary":"e2e change","files":[{"path":"e2e-change.txt","summary":"adds the e2e marker","annotations":[]}]}\n' "$git_head" > ../review-notes.json
printf 'done\n' >> ../status.md
'''

# The fake reviewer: `codex ... exec ... -` answers the review schema.
REVIEWER = r'''#!/bin/sh
cat > /dev/null
echo '{"verdict":"pass","summary":"fake reviewer: sound","findings":[]}'
'''


def main():
    with tempfile.TemporaryDirectory(prefix="hev-e2e-oss-") as tmp:
        root = Path(tmp)
        (root / "tmux-tmp").mkdir(mode=0o700)
        stubbin = root / "bin"
        stubbin.mkdir()
        sock = root / "tmux.sock"

        def script(name, body):
            p = stubbin / name
            p.write_text(body if body.startswith("#!") else "#!/bin/sh\n" + body)
            p.chmod(0o755)
        script("tmux", f'exec "{REAL_TMUX}" -S "{sock}" "$@"\n')
        for name in ("systemctl", "launchctl", "gh"):
            script(name, "exit 1\n")
        script("claude", HARNESS)
        script("codex", REVIEWER)
        # `hev` inside the worker must be the binary under test.
        os.symlink(HEV, stubbin / "hev")

        H = Home(root, stubbin)
        for k in H.env:
            assert not k.startswith(("HEVLAYER_", "HEV_LAYER_", "FACTORY_BOARD_", "HEV_CONFIG")) and k not in ("HEV_API_KEY", "TMUX", "TMUX_PANE")
        try:
            r1_up(H)
            peer = start_waiting_peer(H)
            repo = make_repo(H)
            run = dispatch_worker(H, repo)
            r2_read_run(H, run, repo)
            r3_traces(H, repo)
            r4_board(H)
            r5_peers(H, peer)
            r6_invariants(H)
            print("PASS: OSS file-backed loop: up/s files-only; dispatch (fake claude) commits, posts board memory, "
                  "sends peer message, writes report/notes/done; ls/show/log/review from ~/.hev/orders; hevd traces "
                  "ls/search/show + serve API, no Evidence tab; board ls/search/read/reply/serve; peers send/inbox/ack; "
                  "no legacy dirs, no hosted config")
        finally:
            for p in children:
                stop(p)
            subprocess.run([REAL_TMUX, "-S", str(sock), "kill-server"], capture_output=True)


def r1_up(H):
    # Fresh HOME: the storage summary comes first and the 9 missing bundled
    # skills collapse to one line.
    (H.path / ".claude").mkdir(exist_ok=True)  # a harness home with no hev skills yet
    fresh = H.run("s").stdout
    assert ": missing" not in fresh, fresh
    skill_lines = [l for l in fresh.splitlines() if l.startswith("skills:")]
    assert len(skill_lines) == 1 and "0/" in skill_lines[0] and "installed" in skill_lines[0], fresh
    assert str(H.path / ".hev/traces") in fresh and fresh.index(str(H.path / ".hev/traces")) < fresh.index("skills:"), fresh
    assert "claude/hev-" not in fresh, fresh
    r = H.run("up", "--non-interactive")
    for s in SURFACES:
        assert (H.path / ".hev" / s).is_dir(), f"~/.hev/{s} missing"
    for rel in LEGACY:
        assert not (H.path / rel).exists(), f"fresh install created legacy {rel}"
    out = H.run("s").stdout
    assert str(H.path / ".hev/traces") in out, out
    # Installed skills: still one summary line, per-skill detail under -v.
    if "skills:" in out and "0/" not in out.split("skills:")[1].split("\n")[0]:
        assert "claude/hev-" not in out, out
        assert "claude/hev-" in H.run("s", "-v").stdout
    # Refused: a hosted layer. Kept: the local archive.
    assert "layer configured" not in (r.stdout + out).lower(), out
    cfg = H.path / ".hev/config.toml"
    if cfg.exists():
        assert tomllib.loads(cfg.read_text()).get("layer", {}).get("store") != "hosted", cfg.read_text()


def start_waiting_peer(H):
    name = "waiting-peer"
    subprocess.run(["tmux", "-f", "/dev/null", "new-session", "-d", "-s", name, "exec -a claude sleep 600"],
                   env=H.env, check=True)
    pane = subprocess.run(["tmux", "display-message", "-p", "-t", name, "#{pane_id}"], env=H.env,
                          check=True, capture_output=True, text=True).stdout.strip()
    H.run("peers", "inbox", "on", name)
    return pane


def make_repo(H):
    """A test repo with an origin, as dispatch fetches its base from origin."""
    src = H.root / "origin-src"
    src.mkdir()
    git = lambda *a, cwd: subprocess.run(["git", "-c", "user.name=E2E", "-c", "user.email=e2e@example.test", *a],
                                         cwd=cwd, env=H.env, check=True, capture_output=True)
    git("init", "-b", "main", cwd=src)
    git("commit", "--allow-empty", "-m", "initial", cwd=src)
    repo = H.path / "workspace" / "e2e-repo"
    repo.parent.mkdir(parents=True)
    git("clone", str(src), str(repo), cwd=H.path)
    return repo


def dispatch_worker(H, repo):
    order = H.root / "e2e-run.md"
    order.write_text(f"---\nname: e2e-run\nrepo: {repo}\nhost: here\nharness: claude\n---\n"
                     "Commit a change, post a board memory, message waiting-peer.\n## Acceptance\n- done\n")
    r = H.run("dispatch", str(order))
    assert "started e2e-run" in r.stdout, r.stdout + r.stderr
    run_dir = H.path / ".hev/orders/e2e-run"
    wait_for(lambda: (run_dir / "status.md").exists() and (run_dir / "status.md").read_text().strip().endswith("done"),
             "worker status done")
    wait_for(lambda: (run_dir / "result.json").exists(), "result.json")
    wait_for(lambda: subprocess.run(["tmux", "has-session", "-t", "d-e2e-run"], env=H.env,
                                    capture_output=True).returncode != 0, "supervisor exits")
    return "e2e-run"


def r2_read_run(H, run, repo):
    d = H.path / ".hev/orders" / run
    assert (d / "report.md").read_text().startswith("# Report")
    notes = json.loads((d / "review-notes.json").read_text())
    assert notes["version"] == 1 and notes["files"][0]["path"] == "e2e-change.txt"
    assert "e2e-run" in H.run("dispatch", "ls", "--all").stdout
    show = H.run("dispatch", "show", run).stdout
    assert "d/e2e-run" in show, show
    logs = H.run("dispatch", "logs", run)
    assert H.run("dispatch", "log", run).stdout == logs.stdout
    # Refused: a near-miss name is not a subcommand (it is read as an order file).
    bad = H.run("dispatch", "logz", check=False)
    assert bad.returncode != 0 and "no such file" in (bad.stdout + bad.stderr), bad.stderr
    # The commit exists on the run's branch in the test repo.
    log = subprocess.run(["git", "log", "--all", "--format=%s"], cwd=repo, env=H.env, check=True,
                         capture_output=True, text=True).stdout
    assert "e2e change" in log, log
    rv = H.run("review", "run", run)
    assert "fake reviewer: sound" in H.run("review", "ls").stdout + rv.stdout, rv.stdout
    # The repo column names the local repo by basename and never its path.
    ls = H.run("review", "ls").stdout
    assert repo.name in ls and "REDACTED" not in ls, ls
    for leak in (str(repo), str(repo.parent), str(H.path), "/tmp/", "/home/"):
        assert leak not in ls, (leak, ls)


def r3_traces(H, repo):
    sessions = H.path / ".hev/traces"
    daemon = H.start("d", log="hevd.log")
    try:
        wait_for(lambda: any(sessions.rglob("*.json")) and "pelican" in H.run("traces", "search", "pelican").stdout.lower(),
                 "hevd capture")
    finally:
        stop(daemon)
    ls = H.run("traces", "ls", "--all").stdout
    sid = "0c0c0c0c"
    assert sid in ls, ls
    assert "pelican" in H.run("traces", "search", "pelican").stdout.lower()
    assert "pelican" in H.run("traces", "show", sid).stdout.lower()
    # Refused: a query no transcript contains.
    assert "pelican" not in H.run("traces", "search", "zzzquietnomatch").stdout.lower()
    port = free_port()
    serve = H.start("serve", "--port", str(port), log="serve.log")
    status, html = wait_for(lambda: try_get(f"http://127.0.0.1:{port}/"), "hev serve")
    assert status == 200 and 'data-v="traces"' in html, html[:300]
    assert 'data-v="evidence"' not in html and ">Evidence<" not in html
    # The traces API returns the captured session.
    api = None
    for path in ("/api/sessions", "/api/traces", "/api/sessions?limit=20"):
        got = try_get(f"http://127.0.0.1:{port}{path}")
        if got and got[0] == 200 and sid in got[1]:
            api = got
            break
    assert api, "hev serve traces API did not return the captured session"


def r4_board(H):
    ls = H.run("board", "ls").stdout
    assert "e2e learning" in ls, ls
    tid = ls.split("#", 1)[1].split()[0]
    assert "e2e learning" in H.run("board", "search", "walrus").stdout
    assert "e2e learning" not in H.run("board", "search", "zzzquietnomatch").stdout
    assert "walrus board memory" in H.run("board", "read", tid).stdout
    # No server runs here yet: no dead localhost link from post, read or reply.
    posted = (H.path / "board-post.out").read_text()
    assert "opened #" in posted and "127.0.0.1:7700" not in posted and "http://" not in posted, posted
    assert "127.0.0.1:7700" not in H.run("board", "read", tid).stdout
    assert "127.0.0.1:7700" not in H.run("board", "reply", tid, "-m", "no url").stdout
    H.run("board", "reply", tid, "-m", "e2e reply on files")
    assert "e2e reply on files" in H.run("board", "read", tid).stdout
    port = free_port()
    url = f"http://127.0.0.1:{port}"
    p = H.start("board", "serve", "--addr", f"127.0.0.1:{port}", log="board.log")
    wait_for(lambda: try_get(url + "/api/threads?limit=5"), "board serve")
    body = http_get(url + "/api/threads?limit=5")[1]
    assert "e2e learning" in body, body
    # Read/write: a post through the CLI shows up in the served API.
    H.run("board", "post", "--board", "feedback", "--title", "after serve", "-m", "second post")
    # A live server named by FACTORY_BOARD_URL is still linked.
    linked = H.run("board", "post", "--board", "feedback", "--title", "linked", "-m", "third",
                   env={"FACTORY_BOARD_URL": url}).stdout
    assert f"{url}/t/" in linked, linked
    assert "after serve" in http_get(url + "/api/threads?limit=10")[1]
    assert any(f.is_file() for f in (H.path / ".hev/board/threads").rglob("*"))


def r5_peers(H, pane):
    got = json.loads(H.run("peers", "inbox", "--pending", "--json", env={"TMUX_PANE": pane}).stdout)
    ids = [m["id"] for m in got["messages"]]
    assert ids == ["e2e-msg"], got
    assert "hello" in json.dumps(got), got
    H.run("peers", "inbox", "ack", "e2e-msg", env={"TMUX_PANE": pane})
    got = json.loads(H.run("peers", "inbox", "--pending", "--json", env={"TMUX_PANE": pane}).stdout)
    assert got["messages"] == [], got
    assert any((H.path / ".hev/peers").rglob("*.jsonl"))


def r6_invariants(H):
    for rel in LEGACY:
        assert not (H.path / rel).exists(), f"legacy dir created: {rel}"
    assert H.run("s").stdout.count(str(H.path / ".hev/traces")) >= 1
    # No hosted endpoint was ever configured.
    for p in (H.path / ".hev").rglob("*.toml"):
        t = p.read_text()
        assert "HEVLAYER" not in t and "hosted" not in t.lower().replace("not hosted", ""), (p, t)


if __name__ == "__main__":
    main()
