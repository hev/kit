"""Fetch/verify owned source, optionally install frozen dependencies; never start services."""
import argparse
from pathlib import Path
import subprocess
import runner

p = argparse.ArgumentParser(description=__doc__)
p.add_argument('destination', type=Path)
p.add_argument('--install', action='store_true')
a = p.parse_args()
lock = __import__('json').loads((runner.ROOT / 'upstream.lock.json').read_text())
if not a.destination.exists():
    subprocess.run(['git', 'clone', '--no-checkout', '--filter=blob:none', lock['upstream'], str(a.destination)], check=True, timeout=180)
    subprocess.run(['git', '-C', str(a.destination), 'checkout', '--detach', lock['revision']], check=True, timeout=180)
runner.verify(a.destination)
if a.install:
    subprocess.run(['uv', 'sync', '--project', str(a.destination), '--frozen', '--package', 'hindsight-api', '--python', '3.14.7'], check=True, timeout=300)
print('Verified pinned source' + (' and installed dependencies' if a.install else ''))
