#!/usr/bin/env python3
"""Tests for scripts/edge-build.py: the edge version, the manifest, pruning,
the image tags, and that edge tags stay invisible to the release scripts.

  python3 scripts/test-edge-build.py
"""
import contextlib
import hashlib
import importlib.util
import io
import json
import os
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("edge_build", HERE / "edge-build.py")
eb = importlib.util.module_from_spec(spec)
sys.modules["edge_build"] = eb
spec.loader.exec_module(eb)

ENV = {**os.environ, "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
       "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com",
       "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com"}
SHA = "0123456789abcdef0123456789abcdef01234567"
V = "0.9.0-edge.0123456"


def fake_dist(root: Path, version: str = V, skip=None, corrupt=None) -> Path:
    dist = root / "dist"
    dist.mkdir()
    lines = []
    for os_, arch in sorted(eb.PLATFORMS):
        if (os_, arch) == skip:
            continue
        name = f"kit_{version}_{os_}_{arch}." + ("zip" if os_ == "windows" else "tar.gz")
        body = f"archive {os_} {arch}".encode()
        (dist / name).write_bytes(body)
        digest = hashlib.sha256(body).hexdigest()
        if name == corrupt:
            digest = "0" * 64
        lines.append(f"{digest}  {name}")
    (dist / "checksums.txt").write_text("\n".join(lines) + "\n")
    (dist / "unrelated.txt").write_text("not an asset")
    return dist


class ManifestTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="edge-build-test-")
        self.root = Path(self.tmp.name)

    def tearDown(self):
        self.tmp.cleanup()

    def test_manifest_names_version_commit_and_every_digest(self):
        dist = fake_dist(self.root)
        m = eb.manifest(dist, V, "main", SHA, 42, built="2026-12-12T00:00:00Z")
        self.assertEqual((m["schema"], m["version"], m["channel"], m["train"], m["commit"], m["sequence"]),
                         (1, V, "edge", "main", SHA, 42))
        self.assertEqual({(a["os"], a["arch"]) for a in m["assets"]}, eb.PLATFORMS)
        for a in m["assets"]:
            body = (dist / a["name"]).read_bytes()
            self.assertEqual(a["sha256"], hashlib.sha256(body).hexdigest())
            self.assertEqual(a["size"], len(body))
        # Both --branch main and --train main CLI flags write manifest.json beside the archives.
        for flag in ("--branch", "--train"):
            with contextlib.redirect_stdout(io.StringIO()):
                rc = eb.main(["manifest", "--dist", str(dist), "--version", V, flag, "main",
                              "--commit", SHA, "--sequence", "42"])
            self.assertEqual(rc, 0)
            written = json.loads((dist / "manifest.json").read_text())
            self.assertEqual((written["version"], written["train"]), (V, "main"))

    def test_manifest_refuses_inconsistent_dist_and_non_main_branch(self):
        with self.assertRaisesRegex(eb.EdgeError, "checksums.txt says"):
            eb.manifest(fake_dist(self.root, corrupt=f"kit_{V}_linux_amd64.tar.gz"), V, "main", SHA, 1)
        other = self.root / "o"
        other.mkdir()
        with self.assertRaisesRegex(eb.EdgeError, "want"):
            eb.manifest(fake_dist(other, skip=("windows", "amd64")), V, "main", SHA, 1)
        third = self.root / "t"
        third.mkdir()
        with self.assertRaisesRegex(eb.EdgeError, "not built as"):
            eb.manifest(fake_dist(third, version="0.9.0-edge.fffffff"), V, "main", SHA, 1)
        for bad in [("0.9.0", "main", SHA), (V, "v0.9", SHA), (V, "feature", SHA),
                    (V, "main\n", SHA), (V, "main", "abc")]:
            with self.assertRaises(eb.EdgeError):
                eb.manifest(fake_dist(Path(tempfile.mkdtemp(dir=self.root))), *bad, 1)


def rel(tag, at, prerelease=True, draft=False):
    return {"tag_name": tag, "published_at": at, "prerelease": prerelease, "draft": draft}


class PruneTest(unittest.TestCase):
    def test_keeps_newest_edge_builds_and_never_touches_releases_or_drafts(self):
        edges = [rel(f"edge-0.9.0-edge.{i:07x}", f"2026-12-{i + 1:02d}T00:00:00Z") for i in range(12)]
        older_minor = [rel("edge-0.8.0-edge.aaaaaaa", "2026-11-01T00:00:00Z")]
        protected = [
            rel("v0.8.0", "2026-11-15T00:00:00Z", prerelease=False),             # a release
            rel("v0.9.0", "", prerelease=False, draft=True),                      # the next release draft
            rel("edge-0.9.0-edge.bbbbbbb", "2026-11-03T00:00:00Z", prerelease=False),  # not a pre-release
            rel("edge-0.9.0-edge.ccccccc", "", draft=True),                       # a half-published draft
            rel("v0.9.0-edge.ddddddd", "2026-11-04T00:00:00Z"),                   # not our tag shape
        ]
        doomed = eb.plan_prune(protected + older_minor + edges, "main", 10)
        self.assertEqual(doomed, ["edge-0.9.0-edge.0000001", "edge-0.9.0-edge.0000000", "edge-0.8.0-edge.aaaaaaa"])
        self.assertEqual(eb.plan_prune(protected + older_minor + edges, "main", 20), [])
        # A patch line's edge builds (0.8.1-edge) are also ordered in the single edge stream.
        self.assertEqual(eb.plan_prune([rel("edge-0.8.1-edge.eeeeeee", "2026-12-30T00:00:00Z")] + edges, "main", 1),
                         [r["tag_name"] for r in reversed(edges)])
        with self.assertRaises(eb.EdgeError):
            eb.plan_prune(edges, "main", 0)
        for bad_branch in ("v0.9", "v0.8", "feature", "main\n"):
            with self.assertRaises(eb.EdgeError):
                eb.plan_prune(edges, bad_branch, 3)


def heads(main_sha=None, **others):
    """git ls-remote output for main (and optional other branches)."""
    lines = []
    if main_sha is not None:
        lines.append(f"{main_sha}\trefs/heads/main")
    lines += [f"{sha}\trefs/heads/{name.replace('_', '.')}" for name, sha in others.items()]
    return "\n".join(lines) + ("\n" if lines else "")


OLD = "fedcba9876543210fedcba9876543210fedcba98"


class ImageTagsTest(unittest.TestCase):
    def test_tags_are_the_edge_version_and_edge_only(self):
        self.assertEqual(eb.image_tags(V), [f"hevlayer/kit:{V}", "hevlayer/kit:edge"])
        self.assertEqual(eb.image_tags(V, move_edge=False), [f"hevlayer/kit:{V}"])

    def test_never_latest_or_a_bare_version(self):
        for bad in ["0.9.0", "v0.9.0", "latest", "edge", "0.9.0-edge", "0.9.0-edge.XYZ1234", "0.9.0-rc.1",
                    f"{V}\nlatest", f"{V} latest",
                    # A trailing newline ($ matches before it) and non-ASCII digits (\d matches them).
                    f"{V}\n", "0.\u0669.0-edge.0123456", "\uff10.9.0-edge.0123456"]:
            with self.subTest(version=bad):
                with self.assertRaises(eb.EdgeError):
                    eb.image_tags(bad)
                with self.assertRaises(eb.EdgeError):
                    eb.build_image_tags(bad, SHA, "main", heads(main_sha=SHA))
                with contextlib.redirect_stderr(io.StringIO()), contextlib.redirect_stdout(io.StringIO()):
                    self.assertEqual(eb.main(["image-tags", "--version", bad, "--commit", SHA, "--branch", "main"]), 1)
        for move in (True, False):
            for t in eb.image_tags(V, move):
                tag = t.rsplit(":", 1)[1]
                self.assertNotEqual(tag, "latest")
                self.assertIsNone(re.fullmatch(r"v?\d+\.\d+\.\d+", tag))
                self.assertIn(tag, (V, "edge"))

    def test_version_must_be_built_from_the_commit(self):
        with self.assertRaisesRegex(eb.EdgeError, "not built from"):
            eb.build_image_tags(V, OLD, "main", heads(main_sha=OLD))


class MovesEdgeTest(unittest.TestCase):
    """:edge moves only to the tip of main, so it never moves back."""

    def tags(self, ls_remote, commit=SHA, branch="main"):
        return eb.build_image_tags(V, commit, branch, ls_remote)[0]

    def test_tip_of_main_moves_edge(self):
        self.assertEqual(self.tags(heads(main_sha=SHA)), [f"hevlayer/kit:{V}", "hevlayer/kit:edge"])
        # Other branches (e.g. old or maintenance vX.Y branches) do not block main from moving :edge.
        self.assertEqual(self.tags(heads(main_sha=SHA, v0_8=OLD, v0_9=OLD)), [f"hevlayer/kit:{V}", "hevlayer/kit:edge"])

    def test_rerun_of_an_older_build_leaves_edge_alone(self):
        # Build N's image job is re-run after N+1 landed on main: the tip is N+1.
        move, why = eb.moves_edge(SHA, "main", eb.parse_heads(heads(main_sha=OLD)))
        self.assertFalse(move)
        self.assertIn("no longer the tip of main", why)
        self.assertEqual(self.tags(heads(main_sha=OLD)), [f"hevlayer/kit:{V}"])

    def test_missing_main_or_bad_input_leaves_edge_alone_or_refuses(self):
        self.assertFalse(eb.moves_edge(SHA, "main", eb.parse_heads(""))[0])
        self.assertFalse(eb.moves_edge(SHA, "main", eb.parse_heads(heads(v0_9=SHA)))[0])
        for commit, branch in [(SHA[:7], "main"), (SHA, "v0.9"), (SHA, "feature"), (SHA, "main\n")]:
            with self.assertRaises(eb.EdgeError):
                eb.moves_edge(commit, branch, {"main": SHA})

    def test_cli_asks_the_remote(self):
        with tempfile.TemporaryDirectory(prefix="edge-remote-") as tmp:
            remote, work = Path(tmp) / "remote.git", Path(tmp) / "work"
            run = lambda *a: subprocess.check_output(["git", *a], env=ENV, text=True).strip()
            run("init", "-q", "--bare", str(remote))
            run("init", "-q", "-b", "main", str(work))
            run("-C", str(work), "commit", "-q", "--allow-empty", "-m", "n")
            run("-C", str(work), "remote", "add", "origin", str(remote))
            run("-C", str(work), "push", "-q", "origin", "main")
            n = run("-C", str(work), "rev-parse", "HEAD")
            vn = f"0.9.0-edge.{n[:7]}"

            def cli(version, commit, flag="--branch", branch="main"):
                out, err = io.StringIO(), io.StringIO()
                with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                    rc = eb.main(["image-tags", "--version", version, "--commit", commit, flag, branch,
                                  "--repo-dir", str(work)])
                return rc, out.getvalue().split(), err.getvalue()

            rc, tags, err = cli(vn, n)
            self.assertEqual(rc, 0, err)
            self.assertEqual(tags, [f"hevlayer/kit:{vn}", "hevlayer/kit:edge"])
            # --train main compatibility alias works identically.
            rc, tags, err = cli(vn, n, flag="--train", branch="main")
            self.assertEqual(rc, 0, err)
            self.assertEqual(tags, [f"hevlayer/kit:{vn}", "hevlayer/kit:edge"])
            # Non-main branch is refused.
            rc, _, _ = cli(vn, n, flag="--branch", branch="v0.9")
            self.assertEqual(rc, 1)
            # N+1 lands on main; re-running N's image job pushes N's own tag only.
            run("-C", str(work), "commit", "-q", "--allow-empty", "-m", "n+1")
            run("-C", str(work), "push", "-q", "origin", "main")
            rc, tags, err = cli(vn, n)
            self.assertEqual(rc, 0, err)
            self.assertEqual(tags, [f"hevlayer/kit:{vn}"])
            n1 = run("-C", str(work), "rev-parse", "HEAD")
            rc, tags, err = cli(f"0.9.0-edge.{n1[:7]}", n1)
            self.assertEqual(rc, 0, err)
            self.assertEqual(tags, [f"hevlayer/kit:0.9.0-edge.{n1[:7]}", "hevlayer/kit:edge"])


class StrictPatternTest(unittest.TestCase):
    def test_versions_and_branches_are_ascii_and_whole(self):
        self.assertTrue(eb.EDGE_VERSION.fullmatch(V))
        for bad in [V + "\n", "0.\u0669.0-edge.0123456"]:
            self.assertIsNone(eb.EDGE_VERSION.fullmatch(bad))
        with self.assertRaises(eb.EdgeError):
            eb.manifest(Path("."), V + "\n", "main", SHA, 1)
        with self.assertRaises(eb.EdgeError):
            eb.plan_prune([], "main\n", 10)


class EdgeWorkflowTest(unittest.TestCase):
    """edge.yml triggers on main and pushes only the tags image-tags prints."""

    def setUp(self):
        self.text = (HERE.parent / ".github" / "workflows" / "edge.yml").read_text()
        # Everything that runs (comments dropped), and the image job alone.
        self.code = "\n".join(l for l in self.text.splitlines() if not l.lstrip().startswith("#"))
        m = re.search(r"^  image:\n(.*?)(?=^  \S|\Z)", self.code, re.M | re.S)
        self.assertIsNotNone(m, "edge.yml has no image job")
        self.image = m.group(1)

    def test_triggers_on_main_only(self):
        self.assertIn("branches: [main]", self.code)
        self.assertNotIn("v[0-9]+.[0-9]+", self.code)

    def test_image_job_pushes_only_image_tags_output(self):
        self.assertIn("needs: edge", self.image)
        self.assertIn('edge-build.py image-tags --version "$VERSION" --commit "$GITHUB_SHA" --branch "$GITHUB_REF_NAME"',
                      self.image)
        self.assertEqual(self.code.count("edge-build.py image-tags"), 1)
        self.assertIn("--platform linux/amd64,linux/arm64", self.image)
        self.assertIn('--build-arg VERSION="$VERSION"', self.image)
        self.assertIn("--push", self.image)
        # The only tag flag is -t "$t", built from image-tags' output; quoted or
        # spelled --tag, any other is caught.
        self.assertEqual(re.findall(r"""["']?(?:-t|--tag)\b["']?[ =]["']?[^\s);]*""", self.image), ['-t "$t"'])
        self.assertNotIn("--tag", self.code)
        self.assertEqual(self.code.count("docker buildx build"), 1)
        self.assertEqual(self.code.count("--push"), 1)

    def test_never_names_latest_or_a_bare_version(self):
        self.assertNotRegex(self.code, r"kit:latest|:latest\b")
        # Any image the workflow names literally is the edge version itself,
        # and the repo is never named on its own (as in R=hevlayer/kit; "$R:...").
        self.assertEqual(set(re.findall(r"hevlayer/kit:([\w.${}-]+)", self.code)), {"$VERSION"})
        self.assertEqual(self.code.count("hevlayer/kit"), self.code.count("hevlayer/kit:$VERSION"))
        self.assertNotIn("docker tag", self.code)
        self.assertNotIn("docker push", self.code)
        self.assertNotIn("imagetools create", self.code)
        self.assertNotRegex(self.code, r"\$\{\w+%")  # no tags cut down from $VERSION

    def test_check_compares_edge_with_the_pushed_image(self):
        # :edge is checked against the pushed version's digest whenever this run moved it.
        self.assertIn("edge_tag=", self.image)
        self.assertIn("EDGE_TAG: ${{ steps.push.outputs.edge_tag }}", self.image)
        self.assertIn('if [ -n "$EDGE_TAG" ]; then', self.image)
        self.assertIn('retry digest "$EDGE_TAG"', self.image)
        self.assertIn('if [ "$got" != "$want" ]', self.image)
        self.assertIn("for platform in linux/amd64 linux/arm64", self.image)

    def test_publish_does_not_wait_on_the_image(self):
        edge = re.search(r"^  edge:\n(.*?)(?=^  \S)", self.code, re.M | re.S).group(1)
        self.assertNotIn("docker", edge)
        self.assertIn("version: ${{ steps.version.outputs.version }}", edge)


class VersionAndTagTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="edge-build-git-")
        self.work = Path(self.tmp.name)
        self.git("init", "-q", "-b", "main")
        self.git("commit", "-q", "--allow-empty", "-m", "release")
        self.git("tag", "v0.8.0")
        self.git("commit", "-q", "--allow-empty", "-m", "feature")

    def tearDown(self):
        self.tmp.cleanup()

    def git(self, *args):
        return subprocess.check_output(["git", "-C", str(self.work), *args], env=ENV, text=True).strip()

    def test_version_is_next_minor_on_main_plus_the_commit(self):
        short = self.git("rev-parse", "--short=7", "HEAD")
        self.assertEqual(eb.edge_version(str(self.work), "main"), f"0.9.0-edge.{short}")
        for bad in ("v0.9", "v0.8", "feature", "main\n"):
            with self.assertRaises(eb.EdgeError):
                eb.edge_version(str(self.work), bad)

    def test_edge_tags_are_invisible_to_the_release_scripts(self):
        # release-draft.py finds the last release with this glob; an edge tag
        # on a later commit must not become the base of the next draft.
        sys.path.insert(0, str(HERE))
        spec = importlib.util.spec_from_file_location("release_draft", HERE / "release-draft.py")
        rd = importlib.util.module_from_spec(spec)
        sys.modules["release_draft"] = rd
        spec.loader.exec_module(rd)
        self.git("tag", f"edge-0.9.0-edge.{self.git('rev-parse', '--short=7', 'HEAD')}")
        out = self.git("describe", "--tags", "--abbrev=0", "--match", rd.TAG_GLOB, "HEAD")
        self.assertEqual(out, "v0.8.0")
        self.assertNotIn("edge", " ".join(self.git("tag", "-l", rd.TAG_GLOB).split()))
        # The Go updater and this script agree on the tag shape.
        self.assertTrue(eb.EDGE_TAG.match("edge-" + V))


if __name__ == "__main__":
    unittest.main()
