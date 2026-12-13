#!/usr/bin/env python3
"""Exercise terminal cleanup during discovery and while following a BOH log."""
import fcntl
import os
from pathlib import Path
import pty
import select
import struct
import subprocess
import sys
import tempfile
import termios
import time


def exercise(root, mode):
    master, slave = pty.openpty()
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 24, 120, 0, 0))
    initial = termios.tcgetattr(slave)
    pid = root / mode
    env = dict(HOME=str(root), TMUX_TMPDIR=str(root), PATH=f"{root}:/usr/bin:/bin",
               TMUX_HOSTNAME="local", MODE=mode, PID=str(pid))
    proc = subprocess.Popen([sys.argv[1], "--wall", "2x1"], env=env, stdin=slave,
                            stdout=slave, stderr=slave)
    try:
        deadline = time.monotonic() + 6
        data = b""
        while time.monotonic() < deadline:
            if select.select([master], [], [], 0.1)[0]:
                data += os.read(master, 65536)
            if pid.exists() and b"agents" in data and (mode == "slow" or b"stream-marker" in data):
                break
        else:
            raise AssertionError(f"{mode} did not draw a live frame")
        if mode == "follow":
            os.write(master, b"\r")
            assert select.select([master], [], [], 2)[0]
            assert b"stream-marker" in os.read(master, 65536)
        os.write(master, b"q")
        assert proc.wait(timeout=2) == 0
        assert termios.tcgetattr(slave) == initial
        try:
            os.kill(int(pid.read_text()), 0)
        except ProcessLookupError:
            pass
        else:
            raise AssertionError(f"left {mode} child running")
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(timeout=2)
        os.close(master)
        os.close(slave)


with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    for name, body in {
        "tmux": "exit 1",
        "ps": "exit 0",
        "hev": r"""
case "$*" in
    "dispatch ls --json")
        if [ "$MODE" = slow ]; then echo $$ > "$PID"; exec sleep 15; fi
        echo '{"host":{"rows":[{"name":"task","state":"running","harness":"pi"}]}}' ;;
    "dispatch logs --host host -f task")
        echo $$ > "$PID"; echo stream-marker; exec sleep 15 ;;
    *) exit 1 ;;
esac""",
    }.items():
        tool = root / name
        tool.write_text("#!/bin/sh\n" + body + "\n")
        tool.chmod(0o700)
    for mode in ("slow", "follow"):
        exercise(root, mode)
