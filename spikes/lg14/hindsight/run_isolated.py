"""Host watchdog: create, inspect, stop and remove only one uniquely owned container."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import time
import threading

from model_manifest import validate
import uuid

import runner

IMAGE = 'sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7'
PYTHON = Path('/home/hev/.local/share/mise/installs/python/3.14.7')


def run(runtime, checkout, output):
    runtime, checkout, output = runtime.resolve(), checkout.resolve(), output.resolve()
    runner.verify(checkout)
    prior = list(runtime.glob('attempt-*/execution.json'))
    spent = sum(json.loads(p.read_text()).get('elapsed_seconds', 0) for p in prior)
    remaining = min(180, 180 - spent)
    if remaining <= 0:
        raise ValueError('cumulative 180s runtime budget exhausted')
    if any(runtime.glob('attempt-*/pre-run.json')) or any(runtime.glob('attempt-*/execution.json')) or (runtime / 'execution-admitted').exists():
        raise ValueError('previous execution admission exists; no model/experiment retry in this runtime')
    if any(p.stat().st_size for p in runtime.glob('attempt-*/ledger.jsonl')):
        raise ValueError('previous model admission exists; no model/experiment retry in this runtime')
    validate(runtime / 'models')
    for directory in (runtime, checkout, runner.ROOT.parents[2]):
        if not directory.stat().st_mode & 0o005 == 0o005:
            raise ValueError('rootless nonroot container needs public source/runtime directories readable and traversable')
    # Atomic and persistent even after launch failure/crash; never auto-clear.
    with (runtime / 'execution-admitted').open('x') as marker:
        marker.write(str(output) + '\n')
    output.mkdir(exist_ok=False)
    # Rootless Docker maps its nonroot UID outside the host UID. Public output only.
    output.chmod(0o777)
    passwd = runtime / 'container-passwd'
    group = runtime / 'container-group'
    passwd.write_text(f'root:x:0:0:root:/root:/bin/sh\nruntime:x:{os.getuid()}:{os.getgid()}:runtime:/home/runtime:/bin/sh\n')
    group.write_text(f'root:x:0:\nruntime:x:{os.getgid()}:\n')
    passwd.chmod(0o644)
    group.chmod(0o644)
    source = runner.ROOT.parents[2]
    name = 'lg14-hindsight-' + uuid.uuid4().hex
    command = ['docker', 'run', '--detach', '--name', name, '--label', 'owner=lg14-hindsight',
               '--network=none', '--read-only', '--cpus=2', '--memory=8g', '--memory-swap=8g',
               '--pids-limit=128', '--cap-drop=ALL', '--security-opt=no-new-privileges',
               '--user', f'{os.getuid()}:{os.getgid()}',
               '--tmpfs', f'/tmp:rw,exec,size=2g,uid={os.getuid()},mode=1777',
               '--tmpfs', f'/home/runtime:rw,exec,size=2g,uid={os.getuid()}',
               '-e', 'HOME=/home/runtime', '-e', 'HF_HUB_OFFLINE=1', '-e', 'TRANSFORMERS_OFFLINE=1',
               '-e', 'OMP_NUM_THREADS=1', '-e', 'MKL_NUM_THREADS=1', '-e', 'OPENBLAS_NUM_THREADS=1',
               '-e', 'PYTHONDONTWRITEBYTECODE=1', '-e', 'TOKENIZERS_PARALLELISM=false']
    for path, writable in [(runtime, False), (checkout, False), (source, False), (PYTHON, False), (output, True)]:
        command += ['--mount', f'type=bind,source={path},target={path}' + ('' if writable else ',readonly')]
    command += ['--mount', f'type=bind,source={passwd},target=/etc/passwd,readonly',
                '--mount', f'type=bind,source={group},target=/etc/group,readonly']
    command += ['--workdir', str(source), '--entrypoint', str(runtime / 'venv/bin/python'), IMAGE,
                str(runner.ROOT / 'isolated_smoke.py'), '--runtime', str(runtime), '--checkout', str(checkout), '--output', str(output)]
    manifest = {'command': command, 'image': IMAGE, 'watchdog_seconds': remaining, 'prior_runtime_seconds': spent, 'stop_grace_seconds': 5,
                'upstream': runner.verify(checkout)['revision'], 'scripts': {}, 'error': None}
    for path in runner.ROOT.glob('*.py'):
        manifest['scripts'][path.name] = runner.digest(path.read_bytes())
    manifest['model_manifest_sha256'] = runner.digest((runtime / 'models/manifest.json').read_bytes())
    (output / 'pre-run.json').write_text(json.dumps(manifest, indent=2) + '\n')
    started = time.monotonic()
    created = False
    deadline = started + remaining
    def expire():
        # Independent of blocked launch/inspect/log calls; stop workload first.
        manifest['error'] = 'hard total watchdog expired; no retry'
        try:
            subprocess.run(['docker', 'kill', name], capture_output=True, timeout=2)
        except Exception:
            pass  # finally force-removes and records cleanup failure.
    watchdog = threading.Timer(remaining, expire)
    watchdog.start()
    def left(cap):
        seconds = deadline - time.monotonic()
        if seconds <= 0:
            raise TimeoutError('hard total watchdog expired; no retry')
        return min(cap, seconds)
    try:
        launch = subprocess.run(command, capture_output=True, text=True, timeout=left(15))
        (output / 'launch-stderr.log').write_text(launch.stderr)
        created = subprocess.run(['docker', 'inspect', name], capture_output=True, timeout=left(10)).returncode == 0
        launch.check_returncode()
        try:
            waited = subprocess.run(['docker', 'wait', name], capture_output=True, text=True, timeout=left(180))
            manifest['container_exit'] = int(waited.stdout.strip())
        except subprocess.TimeoutExpired:
            expire()
            raise TimeoutError('hard total watchdog expired; no retry')
        manifest['inspection'] = json.loads(subprocess.check_output(['docker', 'inspect', name], timeout=left(10)))[0]
        (output / 'container.log').write_bytes(subprocess.check_output(['docker', 'logs', name], stderr=subprocess.STDOUT, timeout=left(10)))
    except Exception as exc:
        manifest['error'] = f'{type(exc).__name__}: {exc}'
        if isinstance(exc, subprocess.CalledProcessError):
            manifest['launch_stderr'] = exc.stderr
    finally:
        # Force stop before diagnostics, including uncertain/failed detached launches.
        # Cleanup has a separate 2s control-plane bound and never grants model time.
        try:
            removed = subprocess.run(['docker', 'rm', '--force', name], capture_output=True, timeout=2)
            manifest['removed'] = removed.returncode == 0
        except Exception as exc:
            manifest['removed'] = False
            manifest['cleanup_error'] = str(exc)
        watchdog.cancel()
        watchdog.join()
        manifest['elapsed_seconds'] = time.monotonic() - started
        (output / 'execution.json').write_text(json.dumps(manifest, indent=2) + '\n')
    return 2 if manifest['error'] or manifest.get('container_exit') != 0 or not manifest.get('removed') else 0


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--runtime', type=Path, required=True)
    p.add_argument('--checkout', type=Path, required=True)
    p.add_argument('--output', type=Path, required=True)
    a = p.parse_args()
    raise SystemExit(run(a.runtime, a.checkout, a.output))
