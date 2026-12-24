"""Development-only input projection, ranking validation and frozen scorer."""
from datetime import datetime


def public_input(case):
    """Construct a new object; metadata and future sessions cannot cross boundary."""
    cutoff = datetime.fromisoformat(case['cutoff'])
    sessions = case['sessions']
    if any(datetime.fromisoformat(s['date']) > cutoff for s in sessions):
        raise ValueError('future session: reject instead of shifting positions')
    return {'question': case['question'], 'sessions': [
        {'date': s['date'], 'messages': [
            {'role': m['role'], 'content': m['content']} for m in s['messages']
        ]} for s in sessions
    ]}


def ranking(positions, size):
    if not isinstance(positions, list) or len(positions) > 10:
        raise ValueError('expected list with at most 10 results')
    if any(type(p) is not int or not 0 <= p < size for p in positions):
        raise ValueError('invalid occurrence position')
    if len(set(positions)) != len(positions):
        raise ValueError('duplicate occurrence position')
    return positions


def score(case, positions):
    positions = ranking(positions, len(case['sessions']))
    support = set(case['gold']['support'])
    if not case['gold']['answerable']:
        return {'complete@5': None, 'complete@10': None, 'ceiling': None}
    if not support or not support <= set(range(len(case['sessions']))):
        raise ValueError('invalid answerable gold')
    return {'complete@5': int(support <= set(positions[:5])),
            'complete@10': int(support <= set(positions[:10])),
            'ceiling': 1}


def recency(case):
    public = public_input(case)
    return sorted(range(len(public['sessions'])), key=lambda p: (
        -datetime.fromisoformat(public['sessions'][p]['date']).timestamp(), p))[:10]


def paired_recall(cases, runs):
    """Missing/error rankings score zero; keep identical answerable denominators."""
    answerable = [c for c in cases if c['gold']['answerable']]
    if not answerable:
        raise ValueError('empty answerable population')
    result = {}
    for arm, outputs in runs.items():
        totals = {'complete@5': 0, 'complete@10': 0}
        failures = 0
        for case in answerable:
            try:
                observed = score(case, outputs.get(case['id']))
            except ValueError:
                failures += 1
                continue
            for metric in totals:
                totals[metric] += observed[metric]
        result[arm] = {metric: total / len(answerable) for metric, total in totals.items()}
        result[arm].update(n=len(answerable), failures=failures, ceiling=1.0)
    return result


def development_response(case, answer, citations, paths):
    """Exact dev gold checks only. This is not an independent natural-language judge."""
    ranking(citations, len(case['sessions']))
    for path in paths:
        ranking(path, len(case['sessions']))
    gold = case['gold']
    support = set(gold['support'])
    abstained = answer == 'ABSTAIN'
    return {
        'abstention_correct': abstained == (not gold['answerable']),
        'answer_exact': answer == gold['answer'],
        'stale_answer': answer in gold['stale_answers'],
        'citation_precision': (len(set(citations) & support) / len(citations)
                               if citations else 0.0),
        'support_coverage': bool(support) and support <= set(citations),
        'path_exact': paths == gold['paths'] and all(
            p in citations for path in paths for p in path),
    }
