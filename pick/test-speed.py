#!/usr/bin/env python3
"""Budget full list startup with 100 sessions, independent of the host's tmux."""
from pathlib import Path
import statistics
import subprocess
import sys
import tempfile
import time

binary = Path(sys.argv[1] if len(sys.argv) > 1 else
              Path(__file__).parent / "target/release/hev-pick").resolve()
with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    for tool, rows in {
        "tmux": [f"${i}|foh-tools-{i}|0|100|1|1|{i}|foh|/project".replace("|", "\x1f")
                 for i in range(1, 101)],
        "ps": [f"{i} 0 codex" for i in range(1, 101)],
    }.items():
        path = root / tool
        path.write_text("#!/bin/sh\nprintf '%s\\n' '" + "\n".join(rows) + "'\n")
        path.chmod(0o700)
    env = dict(HOME=tmp, PATH=tmp, TMUX_HOSTNAME="local", TMUX_PICKER_PS="1",
               TMUX_TMPDIR=tmp, TMUX_FOH_LAUNCHER="reception-agent")
    for flag in ("--emit-list", "--emit-items"):
        samples = []
        for _ in range(25):
            start = time.perf_counter()
            output = subprocess.check_output([binary, flag], env=env, timeout=5)
            samples.append(1000 * (time.perf_counter() - start))
            if b"foh-tools-100" not in output or b"codex" not in output:
                raise SystemExit("missing session or harness")
        median = statistics.median(samples)
        print(f"{flag} median {median:.2f} ms, max {max(samples):.2f} ms")
        if median >= 20:
            raise SystemExit(f"{flag} exceeded the 20 ms median budget")
