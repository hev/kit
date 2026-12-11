#!/usr/bin/env python3
"""Runner CLI rules: isolated HOME, loopback HTTP, no AWS/KVM required."""
import http.client
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import time

binary = str(Path(sys.argv[1]).resolve())
with tempfile.TemporaryDirectory(prefix='hev-runner-cli-') as root:
    home = Path(root)
    with socket.socket() as reservation:
        reservation.bind(('127.0.0.1', 0))
        port = reservation.getsockname()[1]
    config = home / 'config.toml'
    config.write_text(f'driver="sandbox"\nlisten="127.0.0.1:{port}"\nscratch="{root}"\ndrain_timeout="100ms"\n')
    env = {k: v for k, v in os.environ.items() if not k.startswith(('AWS_', 'HEV_', 'SANDBOX_'))}
    env.update(HOME=root, HEV_CONFIG=str(config), SANDBOX_RUNNER_TOKEN='fixture-token', TMPDIR=root)
    env.pop('TMUX', None)
    env.pop('TMUX_PANE', None)
    process = subprocess.Popen([binary, 'daemon', '--config', str(config)], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    def request(path, body=None, token=None):
        conn = http.client.HTTPConnection('127.0.0.1', port, timeout=3)
        try:
            headers = {'Content-Type': 'application/json'}
            if token:
                headers['Authorization'] = 'Bearer ' + token
            conn.request('POST' if body is not None else 'GET', path, body, headers)
            response = conn.getresponse()
            return response.status, json.loads(response.read())
        finally:
            conn.close()
    try:
        deadline = time.monotonic() + 10
        while True:
            try:
                status, body = request('/healthz')
                break
            except (OSError, http.client.HTTPException):
                if process.poll() is not None or time.monotonic() > deadline:
                    raise RuntimeError('runner failed to start')
                time.sleep(.05)
        # Refused: absent/unusable KVM or unconfigured snapshot bucket cannot
        # turn healthy. Kept: the server still exposes initialization state.
        assert status == 503 and body == {'healthy': False}
        for path in ('/health', '/dispatch', '/cancel'):
            assert request(path, '{"org_id":"org-a"}')[0] == 401
            assert request(path, '{"org_id":"org-a"}', 'wrong')[0] == 401
        assert request('/health', '{"org_id":"org-a"}', 'fixture-token') == (503, {'healthy': False})
        assert request('/drain') == (200, {'drained': True})
        assert request('/healthz')[0] == 503
        # Kept: SIGTERM after preStop uses the same drain and exits promptly.
        process.send_signal(signal.SIGTERM)
        out, err = process.communicate(timeout=5)
        assert process.returncode == 0, 'signal did not exit cleanly'
        assert b'fixture-token' not in out + err and root.encode() not in out + err
    finally:
        if process.poll() is None:
            process.kill()
            process.communicate(timeout=5)
print('Sandbox runner CLI rules passed')
