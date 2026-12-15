#!/usr/bin/env python3
"""Run two scripted agent roles against an isolated, real Git v1 gateway.

Usage: smoke-code-search.py HEV SANDBOX ADMISSION
SANDBOX must start a disposable gateway and store, run the child after -- with
a synthetic LAYER_ENDPOINT and LAYER_API_KEY, then tear down both. ADMISSION is
the v1 loopback fixture. Only a temporary copy is ever changed. Requires Git,
rustc and a POSIX host. Set RUSTC to the actual compiler when using rustup.
"""
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import time


class Failure(Exception):
    """Only fixed diagnostics may leave the test."""


def check(condition, rule):
    if not condition:
        raise Failure(rule)


def run(command, env, cwd, rule, *, data=None, refused=False, timeout=30):
    result = subprocess.run(command, cwd=cwd, env=env, input=data, capture_output=True, timeout=timeout)
    check((result.returncode != 0) == refused, rule)
    if refused:
        check(not result.stdout and b"code service unavailable or access denied" in result.stderr,
              "denial must contain no results and a fixed diagnostic")
    return result.stdout.decode()


def isolated(home):
    home.mkdir(exist_ok=True)
    tmux = home / "tmux"
    tmux.mkdir(exist_ok=True)
    return {"PATH": os.environ["PATH"], "HOME": str(home), "TMUX_TMPDIR": str(tmux),
            "TMPDIR": str(home), "LANG": "C.UTF-8", "GH_TELEMETRY": "disabled",
            "GH_NO_UPDATE_NOTIFIER": "1", "GIT_CONFIG_NOSYSTEM": "1"}


def exercise(hev, admission):
    root = admission.parent
    env = isolated(root / "git-home")
    a, b = root / "a", root / "b"
    a.mkdir()

    def git(cwd, *args):
        return run(["git", *args], env, cwd, "synthetic Git setup failed")

    git(a, "init", "-b", "main")
    git(a, "config", "user.name", "Synthetic")
    git(a, "config", "user.email", "demo@example.invalid")
    base = "pub fn baseline_only() -> i32 { 1 }\n"
    (a / "api.rs").write_text(base)
    (a / "staged.rs").write_text("// unchanged\n")
    (a / "shared.rs").write_text("pub fn surviving_ref() {}\n")
    (a / ".gitignore").write_text("ignored.rs\n")
    git(a, "add", ".")
    git(a, "commit", "-m", "synthetic baseline")
    sha = git(a, "rev-parse", "HEAD").strip()
    git(a, "worktree", "add", "-b", "consumer", str(b))
    git(b, "mv", "shared.rs", "copy.rs")
    endpoint = os.environ["HEVLAYER_ENDPOINT"]
    key = os.environ["HEVLAYER_API_KEY"]

    def agent(name, worktree, cwd, *, no_upload=False):
        home = root / ("home-" + name)
        client = isolated(home)
        config = home / "config.toml"
        client.update(HEV_CONFIG=str(config), HEVLAYER_ENDPOINT=endpoint, HEVLAYER_API_KEY=key,
                      HEV_SESSION_ID=name)
        temporary = home / "next.toml"
        temporary.write_text(f"""[capture]
scan_interval = "1s"
instructions = false
scan_roots = [{json.dumps(str(home))}]
[update]
auto = false
[code]
enabled = true
no_upload = {str(no_upload).lower()}
workspace_id = "workspace-demo"
host_id = "host-demo"
[[code.worktrees]]
root = {json.dumps(str(cwd))}
repo_id = "repo-demo"
worktree_id = {json.dumps(worktree)}
session_id = {json.dumps(name)}
untracked = ["opted.rs", "ignored.rs", ".env", "binary.rs", "vendor/skip.rs", "link.rs", "large.rs", "opaque.rs"]
""")
        temporary.chmod(0o600)
        temporary.replace(config)
        return client

    alice = agent("agent-a", "worktree-demo", a)
    bob = agent("agent-b", "second", b)
    denied = agent("unadmitted", "unknown", b)

    def code(client, cwd, *args, refused=False):
        return run([hev, "code", *args], client, cwd, "unexpected CLI outcome for " + args[0], refused=refused)

    def search(term, *flags):
        response = json.loads(code(bob, b, "search", term, "--json", *flags))
        check(response["version"] == 1 and not response["versions_complete"], "unexpected result envelope")
        return response["results"]

    def post(body, status):
        conn = http.client.HTTPConnection("127.0.0.1", int(endpoint.rsplit(":", 1)[1]), timeout=10)
        try:
            conn.request("POST", "/v2/git/snapshots", json.dumps(body), {
                "Authorization": "Bearer " + key, "Content-Type": "application/json"})
            response = conn.getresponse()
            check(response.status == status, "gateway snapshot status mismatch")
            reply = json.loads(response.read(8192))
            if status != 200:
                check("error" in reply and "results" not in reply and "count" not in reply,
                      "forbidden snapshot disclosed data")
            else:
                check(reply["generation"] == body["generation"] and reply["accepted_files"] == len(body["files"]),
                      "committed source receipt mismatch")
        finally:
            conn.close()

    wide = ("--scope", "workspace")
    # Admission is checked on both actual wire routes. An admitted but missing
    # current snapshot also fails instead of silently consulting another ref.
    code(denied, b, "publish", refused=True)
    code(denied, b, "search", "baseline_only", *wide, refused=True)
    code(bob, b, "search", "baseline_only", refused=True)
    code(bob, b, "publish")
    check(len(search("baseline_only")) == 1, "B baseline missing")
    code(bob, b, "search", "baseline_only", "--branch", "main", refused=True)

    # Seed synthetic committed refs using bytes read from Git, through a separate
    # source admission. Kit worktree publication never claims this capability.
    content = git(a, "show", sha + ":api.rs")
    now = int(time.time())
    source = dict(version=1, generation=1, complete=True, ref_kind="branch", base_sha=sha, branch="main",
                  observed_at=now, expires_at=now+900, context=dict(workspace_id="workspace-demo",
                  repo_id="repo-demo", host_id="github", worktree_id="committed"),
                  files=[dict(path="api.rs", dirty=False, content=content,
                              content_hash=hashlib.sha256(content.encode()).hexdigest())])
    post(source, 200)
    post(source, 409)
    post(dict(source, complete=False, generation=2, files=[]), 422)
    post(dict(source, ref_kind="commit", branch=None), 200)
    for selector, kind in [(("--branch", "main"), "branch"), (("--commit", sha), "commit"), (("--history",), "commit")]:
        versions = search("baseline_only", *selector)[0]["versions"]
        check(len(versions) == 1 and versions[0]["ref_kind"] == kind and not versions[0]["dirty"] and
              versions[0]["base_sha"] == sha, "explicit committed selection failed")

    # A has a staged edit and an independent unstaged change with a fresh symbol.
    symbol = "fixture_scale_" + secrets.token_hex(5)
    definition = f"pub fn {symbol}(n: i32) -> i32 {{ n * 7 }}\n"
    (a / "staged.rs").write_text("pub fn staged_marker() {}\n")
    (a / "guide.md").write_text("reference_canary op://Synthetic/Demo/field\n")
    (a / "short.md").write_text("prefix_canary xOxZ-\n")
    git(a, "add", "staged.rs", "guide.md", "short.md")
    (a / "api.rs").write_text(definition)
    (a / "opted.rs").write_text("pub fn explicitly_included() {}\n")
    (a / "vendor").mkdir()
    for path in ["omitted.rs", "ignored.rs", ".env", "vendor/skip.rs"]:
        (a / path).write_text("private_canary\n")
    (a / "binary.rs").write_bytes(b"private_canary\x00")
    (a / "link.rs").symlink_to("omitted.rs")
    (a / "large.rs").write_text("private_canary" + "x" * (256 * 1024))
    (a / "opaque.rs").write_text("private_canary " + "sk-" + "a" * 24)
    check(git(a, "rev-parse", "HEAD").strip() == sha, "A changed the commit")
    check(" M api.rs" in git(a, "status", "--porcelain") and
          "M  staged.rs" in git(a, "status", "--porcelain"), "A edits are not staged and unstaged")

    # Wait for an acknowledged generation, never retry an assertion until green.
    state = Path(alice["HOME"]) / ".hev" / "code" / "generations.json"

    def receipt(previous=0, withdrawn=False):
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            check(daemon.poll() is None, "daemon exited unexpectedly")
            if state.exists():
                ledger = json.loads(state.read_text())
                rows = list(ledger["active"].values())
                if ledger["generation"] > previous and ((not rows and withdrawn) or
                        (not withdrawn and len(rows) == 1 and rows[0]["digest"])):
                    return ledger["generation"]
            time.sleep(0.1)
        raise Failure("daemon did not acknowledge generation")

    daemon = subprocess.Popen([hev, "daemon"], env=alice, cwd=a, stdin=subprocess.DEVNULL,
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        generation = receipt()
        check(not search("fixture_scale_"), "B default exposed A")
        # Keep the port allocated without a listener. An offline request
        # must fail even when B's own tracked bytes contain the search term.
        with socket.socket() as offline:
            offline.bind(("127.0.0.1", 0))
            unavailable = dict(bob, HEVLAYER_ENDPOINT=f"http://127.0.0.1:{offline.getsockname()[1]}")
            code(unavailable, b, "search", "surviving_ref", "--json", refused=True)
        check(not search("fixture_scale_", "--branch", "main"), "branch leaked a worktree")
        check(not search("private_canary", *wide), "excluded bytes were searchable")
        check(not search("reference_canary", *wide), "a vault reference was searchable")
        check(not search("prefix_canary", *wide), "an abbreviated token prefix was searchable")
        check(len(search("explicitly_included", *wide)) == 1, "eligible new file missing")
        check(search("staged_marker", *wide)[0]["versions"][0]["dirty"], "staged edit missing")
        check(not json.loads(code(alice, a, "search", "baseline_only", "--json"))["results"],
              "old content survived the worktree edit")
        hits = search("fixture_scale_", *wide, "--agent", "agent-a", "--host", "host-demo",
                      "--worktree", "worktree-demo", "--repo", "repo-demo")
        check(len(hits) == 1 and len(hits[0]["versions"]) == 1, "filtered workspace hit missing")
        hit = hits[0]
        version = hit["versions"][0]
        check(version["path"] == hit["path"] == "api.rs" and version["base_sha"] == sha and
              version["ref_kind"] == "worktree" and version["worktree_id"] == "worktree-demo" and
              version["dirty"] and version["session_id"] == "agent-a" and version["branch"] == "main" and
              version["availability"] == "available" and version["observed_at"] >= now and
              hit["start_line"] == hit["end_line"] == 1, "wrong worktree provenance")
        # Verify the hit against the known synthetic checkout before using its
        # symbol. No received snippet is ever evaluated or written to a file.
        check((a / version["path"]).read_text() == hit["content"] == definition and hit["symbol"] == symbol,
              "cannot verify the hit in A")
        consumer = b / "dependent.rs"
        consumer.write_text("extern crate producer;\n#[test]\nfn depends_on_dirty_api() {\n"
                            f"    assert_eq!(producer::{hit['symbol']}(6), 42);\n}}\n")
        rustc = os.environ["RUSTC"]
        lib = root / "libproducer.rlib"
        test = root / "dependent-test"
        run([rustc, "--crate-name", "producer", "--crate-type", "rlib", "api.rs", "-o", lib],
            env, a, "compiling verified A failed")
        run([rustc, "--test", consumer, "--extern", f"producer={lib}", "-o", test],
            env, b, "compiling B failed")
        check("1 passed" in run([test], env, b, "dependent test failed"), "dependent test did not run")
        check(git(b, "rev-parse", "HEAD").strip() == sha, "B changed the commit")

        shared = search("surviving_ref", *wide)
        check(len(shared) == 1 and {v["path"] for v in shared[0]["versions"]} == {"shared.rs", "copy.rs"},
              "equal content lost provenance")
        text = code(bob, b, "search", "surviving_ref", *wide)
        check("repo-demo/shared.rs:1-1" in text and "repo-demo/copy.rs:1-1" in text,
              "human output lost per-version paths")
        # Revoke A without deleting its content. B can see neither A's unique
        # hit nor its provenance on B's identical bytes. Restore the fixture.
        saved = json.loads(admission.read_text())
        restricted = dict(saved, admissions=[row for row in saved["admissions"]
                                               if row["worktree_id"] != "worktree-demo"])
        replace_admission(admission, restricted)
        check(not search("fixture_scale_", *wide), "revoked result still visible")
        visible = search("surviving_ref", *wide)[0]["versions"]
        check([v["worktree_id"] for v in visible] == ["second"], "revoked provenance still visible")
        code(alice, a, "search", "fixture_scale_", refused=True)
        replace_admission(admission, saved)

        git(a, "mv", "staged.rs", "renamed.rs")
        generation = receipt(generation)
        check(search("staged_marker", *wide)[0]["path"] == "renamed.rs", "rename not reflected")
        (a / "shared.rs").unlink()
        generation = receipt(generation)
        visible = search("surviving_ref", *wide)[0]["versions"]
        check([v["path"] for v in visible] == ["copy.rs"], "deletion lost surviving ref")
        (a / "api.rs").unlink()
        generation = receipt(generation)
        check(not search("fixture_scale_", *wide), "deleted content survived")
        agent("agent-a", "worktree-demo", a, no_upload=True)
        receipt(generation, withdrawn=True)
        code(alice, a, "search", "staged_marker", refused=True)
        check(not search("staged_marker", *wide), "withdrawal failed")
        check(len(search("surviving_ref", *wide)) == 1, "withdrawal affected B")
    finally:
        if daemon.poll() is None:
            daemon.terminate()
            try:
                daemon.wait(timeout=10)
            except subprocess.TimeoutExpired:
                daemon.kill()
                daemon.wait(timeout=5)
                raise Failure("daemon did not stop on cancellation")

    # Use a short lease on the synthetic committed source to test real expiry.
    observed = int(time.time())
    short = dict(source, generation=2, observed_at=observed, expires_at=observed+3)
    post(short, 200)
    check(search("baseline_only", "--branch", "main"), "fresh branch unavailable")
    time.sleep(3.1)
    code(bob, b, "search", "baseline_only", "--branch", "main", refused=True)
    post(source, 409)
    check(search("baseline_only", "--commit", sha), "independent pinned commit expired")
    code(bob, b, "search", "missing_marker", "--disappointing", "--json")
    rows = json.loads((Path(bob["HOME"]) / ".hev/code/usage.json").read_text())
    check(any(r["disappointing"] == 1 and r["empty"] and r["failures"] and r["freshness_samples"]
              and r["workspace"] and r["invocations"] > r["searches"] for r in rows.values()),
          "usage counters missing")
    for client in [alice, bob, denied]:
        store = Path(client["HOME"]) / ".hev"
        for file in [store / "hev.log", store / "code/usage.json", store / "code/generations.json"]:
            if file.exists():
                value = file.read_text()
                for canary in [symbol, "fixture_scale_", "missing_marker", "private_canary", "reference_canary",
                               "prefix_canary", key,
                               str(a) + "/", str(b) + "/", "pub fn ", "dependent.rs"]:
                    check(canary not in value, "private material in log or local state")
    print(json.dumps(dict(
        roles="two scripted agents in linked worktrees", publisher="hev daemon",
        no_commit=True, default_hits=0, workspace_hits=1, dependent_tests_passed=1,
        checks=["staged", "unstaged", "explicit-untracked", "exclusions", "vault-reference", "short-prefix",
                "offline", "per-version-paths",
                "repo-host-worktree-agent-intersection", "branch", "commit", "history",
                "unadmitted-read-write", "revoked-hit-and-provenance", "partial", "replay",
                "rename", "deletion", "same-content-survivor", "withdrawal", "expiry",
                "local-counters", "redaction"])), flush=True)


def replace_admission(path, data):
    tmp = path.with_suffix(".next")
    tmp.write_text(json.dumps(data))
    tmp.replace(path)


def main():
    # Keep process arguments, logs, and files free of the ephemeral bearer.
    # Only the sandbox starts services, on loopback with synthetic data.
    if len(sys.argv) == 4 and sys.argv[1] == "--inside":
        hev, admission = Path(sys.argv[2]), Path(sys.argv[3])
        endpoint, key = os.environ["LAYER_ENDPOINT"], os.environ["LAYER_API_KEY"]
        check(re.fullmatch(r"http://127\.0\.0\.1:[0-9]{1,5}", endpoint) and
              re.fullmatch(r"[a-f0-9]{32}", key), "requires a fresh loopback sandbox")
        clean = isolated(admission.parent / "secrets-home")
        clean.update(RUSTC=os.environ["RUSTC"], HEVLAYER_ENDPOINT=endpoint)
        result = subprocess.run([hev, "secrets", "run", "--env-file", "/dev/stdin", "--",
                                 sys.executable, __file__, "--exercise", hev, admission],
                                env=clean, input=f"HEVLAYER_API_KEY={key}\n".encode(), timeout=300)
        return result.returncode
    if len(sys.argv) == 4 and sys.argv[1] == "--exercise":
        exercise(Path(sys.argv[2]), Path(sys.argv[3]))
        return 0
    check(len(sys.argv) == 4, "usage: smoke-code-search.py HEV SANDBOX ADMISSION")
    hev, sandbox, fixture = (Path(arg).resolve(strict=True) for arg in sys.argv[1:])
    compiler = os.environ.get("RUSTC") or shutil.which("rustc")
    check(compiler and Path(compiler).is_absolute(), "set RUSTC to the real rustc executable")
    with tempfile.TemporaryDirectory(prefix="code-smoke-") as tmp:
        root = Path(tmp)
        admission = root / "admission.json"
        replace_admission(admission, json.loads(fixture.read_text()))
        env = isolated(root / "sandbox-home")
        env["RUSTC"] = compiler
        for var in ("DOCKER_HOST", "CARGO_TARGET_DIR"):
            if var in os.environ:
                env[var] = os.environ[var]
        result = subprocess.run([sandbox, admission, "--", sys.executable, Path(__file__).resolve(),
                                 "--inside", hev, admission], env=env, cwd=root, timeout=420)
        return result.returncode


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Failure as exc:
        sys.exit(str(exc))
    except Exception as exc:
        sys.exit("smoke failed (" + type(exc).__name__ + ")")
