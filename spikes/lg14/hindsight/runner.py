"""Real upstream HTTP smoke plumbing. NOT eligible for scored comparison yet."""
import argparse
from datetime import datetime
import hashlib
import json
import math
from pathlib import Path
import time
import urllib.request
from urllib.parse import urlsplit
import uuid

ROOT = Path(__file__).resolve().parent


def digest(data):
    return hashlib.sha256(data).hexdigest()


def verify(checkout):
    import subprocess
    lock = json.loads((ROOT / 'upstream.lock.json').read_text())
    head = subprocess.check_output(['git', '-C', str(checkout), 'rev-parse', 'HEAD'], text=True).strip()
    if head != lock['revision']:
        raise ValueError('upstream revision mismatch')
    if subprocess.run(['git', '-C', str(checkout), 'diff', '--quiet', 'HEAD', '--']).returncode:
        raise ValueError('upstream tracked source is modified')
    for name, expected in lock['files'].items():
        if digest((Path(checkout) / name).read_bytes()) != expected:
            raise ValueError('upstream file mismatch: ' + name)
    return lock


def project(public, cutoff):
    # Reject extra fields rather than passing or silently stripping scorer metadata.
    if set(public) != {'question', 'sessions'} or not isinstance(public['question'], str):
        raise ValueError('expected public question/sessions only')
    end = datetime.fromisoformat(cutoff)
    items = []
    for position, session in enumerate(public['sessions']):
        if set(session) != {'date', 'messages'}:
            raise ValueError('unexpected session metadata')
        if datetime.fromisoformat(session['date']) > end:
            raise ValueError('future session')
        for message in session['messages']:
            if set(message) != {'role', 'content'} or message['role'] not in ('user', 'assistant', 'system'):
                raise ValueError('unexpected message metadata/role')
            if not isinstance(message['content'], str):
                raise ValueError('message content must be text')
        # Locally derived occurrence handles, never dataset source IDs. Distinct
        # identical sessions must stay distinct upstream documents.
        items.append({'document_id': f'occurrence-{position}', 'timestamp': session['date'],
                      'content': json.dumps(session['messages'], ensure_ascii=False)})
    if len(json.dumps(public, ensure_ascii=False).encode()) > 32768:
        raise ValueError('corpus byte cap exceeded; no truncation')
    return items


def positions(response, size):
    result = []
    for fact in response['results']:
        doc = fact.get('document_id')
        if not isinstance(doc, str) or not doc.startswith('occurrence-'):
            raise ValueError('missing/unmapped source provenance')
        suffix = doc[len('occurrence-'):]
        if not suffix.isdecimal() or str(int(suffix)) != suffix:
            raise ValueError('invalid occurrence handle')
        position = int(suffix)
        if not 0 <= position < size:
            raise ValueError('out of range occurrence')
        # Fact ranking -> session ranking: first fact wins. This is explicit
        # aggregation, not repair of an invalid adapter session ranking.
        if position not in result:
            result.append(position)
    return result[:10]


def request(base, method, path, payload, timeout):
    data = None if payload is None else json.dumps(payload).encode()
    req = urllib.request.Request(base + path, data=data, method=method,
                                 headers={'Content-Type': 'application/json'})
    # Never use ambient HTTP proxies or follow redirects outside loopback.
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *args, **kwargs):
            raise ValueError('redirect denied')
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    with opener.open(req, timeout=timeout) as response:
        raw = response.read(4 * 1024 * 1024 + 1)
        if len(raw) > 4 * 1024 * 1024:
            raise ValueError('response size cap exceeded')
        return json.loads(raw) if raw else {}


def smoke(base, public, cutoff, transport=request):
    url = urlsplit(base)
    if (url.scheme != 'http' or url.hostname != '127.0.0.1' or not url.port
            or url.path or url.query or url.fragment or url.username or url.password):
        raise ValueError('explicit dedicated loopback HTTP port required')
    items = project(public, cutoff)
    bank = 'lg14-smoke-' + uuid.uuid4().hex
    path = '/v1/default/banks/' + bank
    record = {'eligible': False, 'kind': 'upstream-smoke', 'positions': None,
              'ingestion_seconds': None, 'query_seconds': None,
              'input_sha256': digest(json.dumps(public, sort_keys=True).encode()),
              'ingest_tokens': None, 'query_tokens': None, 'cost_usd': None,
              'cpu_seconds': None, 'gpu_seconds': None,
              'accounting_gaps': ['actual model tokenizer counts', 'all internal extraction/consolidation calls',
                                  'embedding/rerank usage', 'CPU/GPU allocation and cost',
                                  'hard cumulative model token budget enforcement'],
              'error': None, 'cleanup_error': None}
    phase = 'ingestion_seconds'
    started = time.monotonic()
    try:
        transport(base, 'POST', path + '/memories', {'items': items, 'async': False}, 60)
        record[phase] = time.monotonic() - started
        phase = 'query_seconds'
        started = time.monotonic()
        response = transport(base, 'POST', path + '/memories/recall', {
            'query': public['question'], 'query_timestamp': cutoff,
            'budget': 'low', 'max_tokens': 8192, 'include': {}, 'trace': True}, 30)
        record[phase] = time.monotonic() - started
        record['positions'] = positions(response, len(items))
    except Exception as exc:
        record[phase] = time.monotonic() - started
        record['error'] = type(exc).__name__ + ': ' + str(exc)
    finally:
        try:
            transport(base, 'DELETE', path, None, 10)
        except Exception as exc:
            record['cleanup_error'] = type(exc).__name__ + ': ' + str(exc)
            record['error'] = record['error'] or 'cleanup failed'
    return record


def p95(records):
    times = [r['query_seconds'] for r in records if r['query_seconds'] is not None]
    return sorted(times)[math.ceil(.95 * len(times)) - 1] if times else None


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--checkout', type=Path, required=True)
    parser.add_argument('--base-url')
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--synthetic-smoke', action='store_true')
    args = parser.parse_args()
    lock = verify(args.checkout)
    if not args.synthetic_smoke:
        result = {'status': 'blocked', 'upstream': lock['revision'],
                  'reason': 'No frozen local model/tokenizer/embedding/rerank manifest or cumulative usage enforcement. No competitor executed.'}
    else:
        if not args.base_url:
            parser.error('--base-url required for dedicated owned server')
        public = json.loads((ROOT / 'synthetic.json').read_text())
        result = smoke(args.base_url, public, '2026-01-03T00:00:00+00:00')
        result['upstream'] = lock['revision']
    result['runner_sha256'] = digest(Path(__file__).read_bytes())
    result['lock_sha256'] = digest((ROOT / 'upstream.lock.json').read_bytes())
    args.output.write_text(json.dumps(result, indent=2) + '\n')
    return 0 if result.get('positions') is not None and not result.get('error') else 2


if __name__ == '__main__':
    raise SystemExit(main())
