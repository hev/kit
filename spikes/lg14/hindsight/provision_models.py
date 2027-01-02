"""Download only frozen public model artifacts into an owned directory; no retries."""
import argparse
import hashlib
import json
from pathlib import Path
import time
import urllib.request

PINS = [
    ('generation', 'Qwen/Qwen2.5-0.5B-Instruct', '7ae557604adf67be50417f59c2c2f167def9a775'),
    ('embedding', 'sentence-transformers/all-MiniLM-L6-v2', '1110a243fdf4706b3f48f1d95db1a4f5529b4d41'),
    ('reranker', 'cross-encoder/ms-marco-MiniLM-L-6-v2', '233902d25c440f23af6f7d6e94d2946bac0bee0a'),
]


def provision(root):
    root.mkdir(exist_ok=False)
    started = time.monotonic()
    total = 0
    manifest = {'models': [], 'download_bytes': 0, 'error': None}
    try:
        for kind, repo, revision in PINS:
            with urllib.request.urlopen(f'https://huggingface.co/api/models/{repo}/revision/{revision}', timeout=20) as response:
                metadata = json.load(response)
            if metadata['sha'] != revision:
                raise ValueError('revision mismatch')
            target = root / kind
            target.mkdir()
            model = {'kind': kind, 'repository': repo, 'revision': revision,
                     'license': metadata.get('cardData', {}).get('license'), 'files': {}}
            manifest['models'].append(model)
            (target / 'hub-metadata.json').write_text(json.dumps(metadata, indent=2))
            names = [x['rfilename'] for x in metadata['siblings']]
            selected = [n for n in names if '/' not in n and
                        (n.endswith(('.json', '.txt')) or n in ('model.safetensors', 'LICENSE', 'README.md'))]
            for name in selected:
                h = hashlib.sha256()
                size = 0
                with urllib.request.urlopen(f'https://huggingface.co/{repo}/resolve/{revision}/{name}', timeout=30) as response, (target / name).open('xb') as out:
                    while chunk := response.read(1024 * 1024):
                        total += len(chunk)
                        size += len(chunk)
                        if total > 2 * 1024**3 or time.monotonic() - started > 300:
                            raise ValueError('download byte/time cap')
                        out.write(chunk)
                        h.update(chunk)
                model['files'][name] = {'sha256': h.hexdigest(), 'bytes': size}
                print(kind, name, size, flush=True)
    except Exception as exc:
        manifest['error'] = f'{type(exc).__name__}: {exc}'
    manifest.update(download_bytes=total, elapsed_seconds=time.monotonic() - started)
    (root / 'manifest.json').write_text(json.dumps(manifest, indent=2) + '\n')
    return 2 if manifest['error'] else 0


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('destination', type=Path)
    raise SystemExit(provision(parser.parse_args().destination))
