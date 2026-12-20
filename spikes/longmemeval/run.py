#!/usr/bin/env python3
"""Opt-in, stdlib-only LongMemEval_S retrieval pilot. Never starts services."""
import argparse
from collections import Counter, defaultdict
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import statistics
import subprocess
import tempfile
import time
import urllib.request

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
REVISION = '2ec2a557f339b6c0369619b1ed5793734cc87533'
SHA256 = '08d8dad4be43ee2049a22ff5674eb86725d0ce5ff434cde2627e5e8e7e117894'
SIZE = 278025796
URL = f'https://huggingface.co/datasets/xiaowu0162/longmemeval/resolve/{REVISION}/longmemeval_s'
SEED = 'kit-longmemeval-v1'


def digest(path):
    h = hashlib.sha256()
    with Path(path).open('rb') as f:
        for block in iter(lambda: f.read(1024 * 1024), b''):
            h.update(block)
    return h.hexdigest()


def outside_repo(path):
    path = Path(path).resolve()
    if path == REPO or REPO in path.parents:
        raise ValueError('dataset and raw artifacts must be outside the worktree')
    return path


def fetch(path):
    path = outside_repo(path)
    if path.exists():
        raise ValueError('download destination already exists; verify or remove it explicitly')
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, owned = tempfile.mkstemp(prefix=path.name + '.', suffix='.partial', dir=path.parent)
    os.close(fd)
    partial = Path(owned)
    started = time.monotonic()
    try:
        with urllib.request.urlopen(URL, timeout=30) as response, partial.open('wb') as out:
            total = 0
            while block := response.read(1024 * 1024):
                total += len(block)
                if total > SIZE or time.monotonic() - started > 600:
                    raise ValueError('download size/time cap exceeded')
                out.write(block)
        if partial.stat().st_size != SIZE or digest(partial) != SHA256:
            raise ValueError('official LFS size/checksum mismatch')
        # Atomic create without replacing a destination another run created.
        os.link(partial, path)
    finally:
        partial.unlink(missing_ok=True)


def date(value):
    # Official dates use a space before the time and a parenthesized weekday.
    parsed = datetime.strptime(value, '%Y/%m/%d (%a) %H:%M')
    return parsed.replace(tzinfo=timezone.utc)


def stratum(q):
    return (q['question_type'], q['question_id'].endswith('_abs'))


def sample(data, n):
    groups = defaultdict(list)
    for q in data:
        groups[stratum(q)].append(q)
    if not len(groups) <= n <= len(data):
        raise ValueError('sample must cover each stratum and fit dataset')
    # Minimum one per stratum; distribute remaining seats proportionally to
    # remaining capacity, then largest fractional remainder, lexical tie break.
    keys = sorted(groups)
    seats = {k: 1 for k in keys}
    remaining = n - len(keys)
    capacity = len(data) - len(keys)
    exact = {k: remaining * (len(groups[k]) - 1) / capacity for k in keys}
    for k in keys:
        seats[k] += int(exact[k])
    for k in sorted(keys, key=lambda k: (-(exact[k] % 1), k))[:n - sum(seats.values())]:
        seats[k] += 1
    selected = []
    for k in keys:
        ranked = sorted(groups[k], key=lambda q: hashlib.sha256(
            (SEED + ':' + q['question_id']).encode()).hexdigest())
        selected.extend(ranked[:seats[k]])
    return selected


def sanitized(q):
    """Allowlist both levels; original session IDs never cross this boundary."""
    sessions = q['haystack_sessions']
    dates = q['haystack_dates']
    ids = q['haystack_session_ids']
    if not len(sessions) == len(dates) == len(ids):
        raise ValueError('history length mismatch')
    result = {'question': q['question'], 'sessions': []}
    for stamp, turns in zip(dates, sessions):
        result['sessions'].append({
            'date': date(stamp).isoformat().replace('+00:00', 'Z'),
            'messages': [{'role': t['role'], 'content': t['content']} for t in turns]})
    return result


def score(q, positions, k):
    if any(type(i) is not int or not 0 <= i < len(q['haystack_session_ids']) for i in positions):
        raise ValueError('foreign session position')
    # Abstention is defined by suffix, NOT empty gold: original release has
    # nonempty answer_session_ids even for abstention questions.
    gold = set(q['answer_session_ids'])
    if q['question_id'].endswith('_abs') or not gold:
        return None
    if not gold <= set(q['haystack_session_ids']):
        raise ValueError('missing gold session')
    retrieved = {q['haystack_session_ids'][i] for i in positions[:k]}
    found = len(gold & retrieved)
    return {'found': found, 'required': len(gold), 'recall': found / len(gold),
            'all_required': int(gold <= retrieved)}


def aggregate(records):
    out = {'questions': len(records),
           'abstention': sum(r['abstention'] for r in records),
           'answerable_empty_gold': sum(not r['abstention'] and r['gold_count'] == 0 for r in records),
           'requires_more_than_5': sum(not r['abstention'] and r['gold_count'] > 5 for r in records)}
    for method in ('starter', 'recency'):
        out[method] = {'empty_hits': sum(not r[method]['positions'] for r in records),
                       'abstention_empty_hits': sum(r['abstention'] and not r[method]['positions'] for r in records)}
        for k in (5, 10):
            scores = [r[method][str(k)] for r in records if r[method][str(k)] is not None]
            found, required = sum(s['found'] for s in scores), sum(s['required'] for s in scores)
            out[method][str(k)] = {'denominator': len(scores), 'found': found, 'required': required,
                'macro_recall': statistics.mean(s['recall'] for s in scores) if scores else None,
                'micro_recall': found / required if required else None,
                'all_required_count': sum(s['all_required'] for s in scores),
                'all_required_rate': statistics.mean(s['all_required'] for s in scores) if scores else None}
    return out


def clean_env(home):
    # Allowlist: credentials, service endpoints, agent configuration and archive
    # overrides from the worker environment cannot affect the adapter.
    return {'PATH': os.environ.get('PATH', '/usr/bin:/bin'), 'HOME': str(home),
            'TMPDIR': str(home), 'TMUX_TMPDIR': str(home), 'HEV_GREP': 'go',
            'LANG': 'C.UTF-8'}


def run(args):
    data_path = outside_repo(args.dataset)
    output = outside_repo(args.output)
    if data_path.stat().st_size != SIZE or digest(data_path) != SHA256:
        raise ValueError('dataset is not the pinned official suffixless longmemeval_s')
    data = json.loads(data_path.read_text())
    if len(data) != 500 or len({q['question_id'] for q in data}) != 500:
        raise ValueError('expected 500 unique questions')
    chosen = sample(data, args.count)
    # Snapshot policy and checksums before starting any retrieval/scoring.
    output.mkdir(parents=True, exist_ok=False)
    policy = json.loads((HERE / 'policy.json').read_text())
    manifest = {'dataset': URL, 'dataset_revision': REVISION, 'dataset_sha256': SHA256,
                'kit_revision': subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=REPO, timeout=10, text=True).strip(),
                'source_sha256': {str(p.relative_to(REPO)): digest(p) for p in
                                  [HERE / 'run.py', HERE / 'policy.json', HERE / 'adapter/main.go']},
                'adapter_sha256': digest(args.adapter), 'policy': policy, 'seed': SEED,
                'question_ids': [q['question_id'] for q in chosen],
                'strata': dict(Counter(f'{stratum(q)[0]}|abs={stratum(q)[1]}' for q in chosen)),
                'engine': 'go', 'per_question_timeout_seconds': args.timeout,
                'total_timeout_seconds': args.total_timeout, 'paid_cost_usd': 0,
                'answer_accuracy': 'not measured; retrieval only'}
    (output / 'manifest.json').write_text(json.dumps(manifest, indent=2) + '\n')
    started = time.monotonic()
    records = []
    with (output / 'results.jsonl').open('x') as raw:
        for q in chosen:
            if time.monotonic() - started > args.total_timeout:
                raise TimeoutError('benchmark total wall cap exceeded')
            request = sanitized(q)
            before = time.monotonic()
            with tempfile.TemporaryDirectory(prefix='kit-lme-home-') as home:
                completed = subprocess.run([str(Path(args.adapter).resolve())],
                    input=json.dumps(request), text=True, capture_output=True,
                    env=clean_env(home), timeout=min(args.timeout, max(0.1, args.total_timeout-(time.monotonic()-started))), check=True)
            result = json.loads(completed.stdout)
            positions = result['sessions']
            if len(positions) > 10 or len(set(positions)) != len(positions):
                raise ValueError('invalid distinct top ten')
            # Baseline is independent of retrieval and gold; parsed date order.
            baseline_started = time.monotonic()
            recency = sorted(range(len(q['haystack_dates'])),
                             key=lambda i: (date(q['haystack_dates'][i]), i), reverse=True)[:10]
            baseline_ms = (time.monotonic() - baseline_started) * 1000
            record = {'question_id': q['question_id'], 'category': q['question_type'],
                      'abstention': q['question_id'].endswith('_abs'),
                      'gold_count': len(set(q['answer_session_ids'])),
                      'history_sessions': len(q['haystack_sessions']),
                      'elapsed_ms': (time.monotonic() - before) * 1000,
                      'adapter': result}
            for method, hits in [('starter', positions), ('recency', recency)]:
                record[method] = {'positions': hits, **{str(k): score(q, hits, k) for k in (5, 10)}}
            record['recency_ms'] = baseline_ms
            raw.write(json.dumps(record) + '\n'); raw.flush()
            records.append(record)
            print(f'{len(records)}/{len(chosen)} {q["question_id"]}', flush=True)
    summary = {'overall': aggregate(records), 'by_category': {},
               'wall_seconds': time.monotonic() - started,
               'timing_ms': {}, 'manifest_sha256': digest(output / 'manifest.json')}
    for category in sorted({r['category'] for r in records}):
        summary['by_category'][category] = aggregate([r for r in records if r['category'] == category])
    summary['abstention_only'] = aggregate([r for r in records if r['abstention']])
    for field in ('replay_ms', 'search_ms'):
        values = sorted(r['adapter'][field] for r in records)
        summary['timing_ms'][field] = {'median': statistics.median(values),
            'p95': values[max(0, (95 * len(values) + 99) // 100 - 1)], 'sum': sum(values)}
    summary['timing_ms']['recency_ms_sum'] = sum(r['recency_ms'] for r in records)
    (output / 'summary.json').write_text(json.dumps(summary, indent=2) + '\n')
    print(json.dumps(summary['overall'], indent=2))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--fetch', type=Path, help='download pinned public file outside worktree then exit')
    parser.add_argument('--dataset', type=Path)
    parser.add_argument('--adapter', type=Path)
    parser.add_argument('--output', type=Path)
    parser.add_argument('--count', type=int, choices=(50, 500), default=50)
    parser.add_argument('--timeout', type=float, default=60)
    parser.add_argument('--total-timeout', type=float, default=1800)
    args = parser.parse_args()
    if args.fetch:
        fetch(args.fetch)
    else:
        if not all((args.dataset, args.adapter, args.output)) or min(args.timeout, args.total_timeout) <= 0:
            parser.error('--dataset, --adapter, --output and positive time caps required')
        run(args)


if __name__ == '__main__':
    main()
