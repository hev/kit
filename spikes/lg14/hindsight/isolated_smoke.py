"""One real upstream synthetic question inside an externally watched offline container."""
import argparse
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import time

import runner


def free_port():
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]


def main(runtime, checkout, output):
    import resource
    resource.setrlimit(resource.RLIMIT_FSIZE, (16 * 1024**2, 16 * 1024**2))
    started = time.monotonic()
    result = {'eligible': False, 'comparison': False, 'attempts': 1, 'error': None,
              'upstream': json.loads((runner.ROOT / 'upstream.lock.json').read_text())['revision'], 'cleanup': {}, 'positions': None}
    children = []
    database = None
    logs = []
    try:
        lock = json.loads((runner.ROOT / 'upstream.lock.json').read_text())
        for name, expected in lock['files'].items():
            if runner.digest((checkout / name).read_bytes()) != expected:
                raise ValueError('read-only source hash mismatch: ' + name)
        # The container has --network=none; only its private loopback is present.
        result['interfaces'] = socket.if_nameindex()
        gateway_log = (output / 'gateway.log').open('w')
        logs.append(gateway_log)
        gateway = subprocess.Popen([sys.executable, str(runner.ROOT / 'local_gateway.py'),
                                    '--models', str(runtime / 'models'), '--output', str(output)], stdout=gateway_log, stderr=subprocess.STDOUT)
        children.append(gateway)
        until = time.monotonic() + 75
        while not (output / 'gateway-ready.json').exists():
            if gateway.poll() is not None:
                raise RuntimeError(f'gateway startup exit {gateway.returncode}')
            if time.monotonic() >= until:
                raise TimeoutError('gateway readiness 75s')
            time.sleep(.2)
        port = json.loads((output / 'gateway-ready.json').read_text())['port']
        model_base = f'http://127.0.0.1:{port}'
        from pg0 import Pg0
        database = Pg0(name='lg14-one-question', port=free_port(), data_dir='/tmp/lg14-db',
                       config={'listen_addresses': '127.0.0.1', 'max_connections': '20', 'shared_buffers': '64MB'})
        db_start = time.monotonic()
        info = database.start()  # Exactly one start attempt, no upstream pg0 retry loop.
        result['database_start_seconds'] = time.monotonic() - db_start
        result['database_port'] = info.port
        api_port = free_port()
        settings = {
            'HINDSIGHT_API_DATABASE_URL': info.uri or f'postgresql://postgres:postgres@127.0.0.1:{info.port}/postgres',
            'HINDSIGHT_API_LLM_PROVIDER': 'openai',
            'HINDSIGHT_API_LLM_BASE_URL': model_base + '/v1',
            'HINDSIGHT_API_LLM_API_KEY': 'unused-local-only',
            'HINDSIGHT_API_LLM_MODEL': 'Qwen2.5-0.5B-Instruct',
            'HINDSIGHT_API_LLM_TEMPERATURE': '0',
            'HINDSIGHT_API_LLM_EXTRA_BODY': '{"seed":0}',
            'HINDSIGHT_API_LLM_MAX_CONCURRENT': '1',
            'HINDSIGHT_API_LLM_MAX_RETRIES': '0',
            'HINDSIGHT_API_RETAIN_LLM_MAX_RETRIES': '0',
            'HINDSIGHT_API_REFLECT_LLM_MAX_RETRIES': '0',
            'HINDSIGHT_API_CONSOLIDATION_LLM_MAX_RETRIES': '0',
            'HINDSIGHT_API_MENTAL_MODEL_REFRESH_LLM_MAX_RETRIES': '0',
            'HINDSIGHT_API_RETAIN_MAX_COMPLETION_TOKENS': '512',
            'HINDSIGHT_API_RETAIN_CHUNK_SIZE': '128',
            'HINDSIGHT_API_SKIP_LLM_VERIFICATION': 'true',
            'HINDSIGHT_API_EMBEDDINGS_PROVIDER': 'tei',
            'HINDSIGHT_API_EMBEDDINGS_TEI_URL': model_base,
            'HINDSIGHT_API_RERANKER_PROVIDER': 'tei',
            'HINDSIGHT_API_RERANKER_TEI_URL': model_base,
            'HINDSIGHT_API_RERANKER_TEI_MAX_CONCURRENT': '1',
            'HINDSIGHT_API_QUERY_ANALYZER': 'dateparser',
            'HINDSIGHT_API_DB_POOL_MIN_SIZE': '1',
            'HINDSIGHT_API_DB_POOL_MAX_SIZE': '4',
            'HINDSIGHT_API_WORKER_ENABLED': 'false',
        }
        # Do not serialize the local DB connection URL (includes throwaway pg0 defaults).
        (output / 'settings.json').write_text(json.dumps(dict(settings, HINDSIGHT_API_DATABASE_URL='owned ephemeral pg0'), indent=2))
        api_log = (output / 'upstream.log').open('w')
        logs.append(api_log)
        api = subprocess.Popen([str(runtime / 'venv/bin/hindsight-api'), '--host', '127.0.0.1', '--port', str(api_port)],
                               env=dict(os.environ, **settings), stdout=api_log, stderr=subprocess.STDOUT)
        children.append(api)
        base = f'http://127.0.0.1:{api_port}'
        until = time.monotonic() + 45
        while True:
            if api.poll() is not None:
                raise RuntimeError(f'upstream startup exit {api.returncode}')
            try:
                runner.request(base, 'GET', '/health', None, 1)
                break
            except Exception:
                # Readiness probes are not model/experiment retries.
                if time.monotonic() >= until:
                    raise TimeoutError('upstream readiness 45s')
                time.sleep(.2)
        # Stage switch is local administration, does not enter model input.
        runner.request(model_base, 'POST', '/phase', {'phase': 'ingestion'}, 1)
        def transport(base, method, path, payload, timeout):
            if path.endswith('/recall'):
                runner.request(model_base, 'POST', '/phase', {'phase': 'query'}, 1)
            import signal
            def expired(signum, frame):
                raise TimeoutError('hard phase deadline')
            previous = signal.signal(signal.SIGALRM, expired)
            signal.setitimer(signal.ITIMER_REAL, timeout)
            try:
                return runner.request(base, method, path, payload, timeout)
            finally:
                signal.setitimer(signal.ITIMER_REAL, 0)
                signal.signal(signal.SIGALRM, previous)
        result['smoke'] = runner.smoke(base, json.loads((runner.ROOT / 'synthetic.json').read_text()),
                                       '2026-01-03T00:00:00+00:00', transport)
        result['error'] = result['smoke']['error']
        result['positions'] = result['smoke']['positions']
    except Exception as exc:
        result['error'] = f'{type(exc).__name__}: {exc}'
        import traceback
        (output / 'failure-traceback.log').write_text(traceback.format_exc())
    finally:
        for process in reversed(children):
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=2)
        if database is not None:
            try:
                database.stop()
                result['cleanup']['database_stopped'] = True
            except Exception as exc:
                result['cleanup']['database_error'] = f'{type(exc).__name__}: {exc}'
        result['cleanup']['children_exited'] = [p.returncode for p in children]
        for log in logs:
            log.close()
        result['cgroup'] = {}
        for name in ('cpu.stat', 'memory.peak', 'memory.events', 'cpu.max', 'memory.max', 'pids.max'):
            path = Path('/sys/fs/cgroup') / name
            result['cgroup'][name] = path.read_text() if path.exists() else None
        result['elapsed_seconds'] = time.monotonic() - started
        (output / 'attempt.json').write_text(json.dumps(result, indent=2) + '\n')
    return 2 if result['error'] else 0


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--runtime', type=Path, required=True)
    p.add_argument('--checkout', type=Path, required=True)
    p.add_argument('--output', type=Path, required=True)
    a = p.parse_args()
    raise SystemExit(main(a.runtime, a.checkout, a.output))
