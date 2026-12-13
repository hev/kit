"""Check archive contents and tap wiring without publishing or cross-compiling."""
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import zipfile

root = Path(__file__).resolve().parents[1]
with tempfile.TemporaryDirectory() as tmp:
    work = Path(tmp)
    dist = work / "dist"
    env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", HOME=tmp,
               GITHUB_REF_NAME="v1.2.3", DIST_DIR=str(dist), PICKER_BUILDS=tmp,
               FORMULA_OUTPUT_DIR=tmp)
    for name, body in {
        "go": 'while [ "$1" != -o ]; do shift; done; echo hev > "$2"',
        "curl": 'while [ "$1" != -o ]; do shift; done; echo source > "$2"',
    }.items():
        tool = work / name
        tool.write_text("#!/bin/sh\nset -eu\n" + body + "\n")
        tool.chmod(0o700)
    platforms = ["linux_amd64", "linux_arm64", "darwin_amd64", "darwin_arm64"]
    for platform in platforms:
        path = work / f"picker-{platform}" / "hev-pick"
        path.parent.mkdir()
        path.write_text(platform)
    subprocess.run(["bash", ".github/build-release.sh"], cwd=root, env=env, check=True, timeout=30)
    subprocess.run(["bash", ".github/bump-tap.sh", "--dry-run"], cwd=root, env=env,
                   stdout=subprocess.DEVNULL, check=True, timeout=30)
    sums = {name: sha for sha, name in (line.split() for line in (dist / "checksums.txt").read_text().splitlines())}
    assert len(sums) == 9
    for platform in platforms:
        for prefix, formula in [("kit", "hev"), ("hev-pick", "hev-pick")]:
            archive = f"{prefix}_1.2.3_{platform}.tar.gz"
            with tarfile.open(dist / archive) as tar:
                assert tar.extractfile("hev-pick").read().decode() == platform
                assert tar.getmember("hev-pick").mode & 0o111
                assert ("hev" in tar.getnames()) == (prefix == "kit")
            assert sums[archive] in (work / f"{formula}.rb").read_text()
    with zipfile.ZipFile(dist / "kit_1.2.3_windows_amd64.zip") as z:
        assert z.namelist() == ["hev.exe"]
    assert 'depends_on "hev/tap/hev-pick"' in (work / "hev.rb").read_text()
    assert 'depends_on "hev/tap/hev"' in (work / "kit.rb").read_text()
