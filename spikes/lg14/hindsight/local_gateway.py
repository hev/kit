"""Owned CPU model gateway. Real weights, strict tokens, single threaded, no retries.

TEI-compatible embedding/rerank and OpenAI-compatible greedy chat. Structured
schema decoding is deliberately rejected: this runtime cannot enforce it.
"""
import argparse
import hashlib
from http.server import HTTPServer, BaseHTTPRequestHandler
import json
from pathlib import Path
import time

from budget import Budget


def serve(root, output):
    import torch
    from transformers import AutoTokenizer, AutoModel, AutoModelForCausalLM, AutoModelForSequenceClassification
    torch.set_num_threads(1)
    torch.set_num_interop_threads(1)
    torch.manual_seed(0)
    manifest = json.loads((root / 'manifest.json').read_text())
    if manifest['error']:
        raise ValueError('incomplete model download')
    for model in manifest['models']:
        for name, info in model['files'].items():
            if hashlib.sha256((root / model['kind'] / name).read_bytes()).hexdigest() != info['sha256']:
                raise ValueError('model content hash mismatch')
    tokens = {k: AutoTokenizer.from_pretrained(root / k, local_files_only=True, trust_remote_code=False)
              for k in ('generation', 'embedding', 'reranker')}
    models = {'generation': AutoModelForCausalLM.from_pretrained(root / 'generation', local_files_only=True, dtype=torch.float32),
              'embedding': AutoModel.from_pretrained(root / 'embedding', local_files_only=True, dtype=torch.float32),
              'reranker': AutoModelForSequenceClassification.from_pretrained(root / 'reranker', local_files_only=True, dtype=torch.float32)}
    for model in models.values():
        model.eval()
    budget = Budget(output / 'ledger.jsonl')

    failures = []

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def reply(self, status, value):
            body = json.dumps(value).encode()
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            if self.path == '/info':
                self.reply(200, {'model_id': 'lg14-owned-minilm', 'max_input_length': 256, 'model_dtype': 'float32'})
            else:
                self.reply(404, {'error': 'unknown endpoint'})

        def do_POST(self):
            record = None
            counts = None
            inference_started = False
            body = None
            started = time.monotonic()
            try:
                size = int(self.headers.get('Content-Length', '0'))
                if not 0 < size <= 128 * 1024:
                    raise ValueError('body cap')
                body = json.loads(self.rfile.read(size))
                if self.path == '/phase':
                    if body['phase'] not in ('ingestion', 'query'):
                        raise ValueError('unknown phase')
                    budget.phase = body['phase']
                    self.reply(200, {})
                    return
                if failures:
                    raise ValueError('gateway halted after first failure: ' + failures[0])
                with (output / 'requests.jsonl').open('a') as raw:
                    raw.write(json.dumps({'path': self.path, 'body': body}, sort_keys=True) + '\n')
                stage = {'/embed': 'embedding', '/rerank': 'reranker', '/v1/chat/completions': 'generation'}[self.path]
                tok = tokens[stage]
                if stage == 'generation':
                    if body.get('temperature') != 0 or body.get('seed', 0) != 0 or body.get('stream', False):
                        raise ValueError('unsupported decoding settings')
                    encoded = tok.apply_chat_template(body['messages'], tokenize=True, add_generation_prompt=True, return_tensors='pt', return_dict=True)
                    counts = [encoded['input_ids'].shape[-1]]
                    requested = body.get('max_completion_tokens', body.get('max_tokens', 512))
                    if not 0 < requested <= 512:
                        raise ValueError('output cap; no silent clamp')
                    reserve = requested
                else:
                    texts = body['inputs'] if stage == 'embedding' else body['texts']
                    if not isinstance(texts, list) or not texts or len(texts) > 32:
                        raise ValueError('batch cap/type')
                    pairs = None if stage == 'embedding' else [body['query']] * len(texts)
                    encoded = tok(texts if pairs is None else pairs, text_pair=None if pairs is None else texts,
                                  padding=True, truncation=False, return_tensors='pt')
                    counts = encoded['attention_mask'].sum(dim=1).tolist()
                    reserve = 0
                if max(counts) > {'generation': 8192, 'embedding': 256, 'reranker': 512}[stage]:
                    raise ValueError('context overflow; no truncation')
                record = budget.reserve(stage, sum(counts), reserve, json.dumps(body, sort_keys=True))
                if stage == 'generation' and body.get('response_format', {}).get('type') in ('json_schema', 'json_object'):
                    raise ValueError('constrained JSON decoding unsupported by this greedy Transformers gateway')
                inference_started = True
                with torch.inference_mode():
                    if stage == 'embedding':
                        hidden = models[stage](**encoded).last_hidden_state
                        mask = encoded['attention_mask'].unsqueeze(-1)
                        pooled = (hidden * mask).sum(1) / mask.sum(1)
                        result = torch.nn.functional.normalize(pooled, p=2, dim=1).tolist()
                        actual = 0
                    elif stage == 'reranker':
                        scores = models[stage](**encoded).logits.view(-1).tolist()
                        result = sorted([{'index': i, 'score': score} for i, score in enumerate(scores)], key=lambda r: (-r['score'], r['index']))
                        actual = 0
                    else:
                        generated = models[stage].generate(**encoded, do_sample=False, max_new_tokens=reserve,
                                                           pad_token_id=tok.eos_token_id)
                        ids = generated[0, encoded['input_ids'].shape[-1]:]
                        actual = len(ids)
                        result = {'id': 'lg14-local', 'object': 'chat.completion', 'model': body['model'],
                                  'choices': [{'index': 0, 'message': {'role': 'assistant', 'content': tok.decode(ids, skip_special_tokens=True)}, 'finish_reason': 'length' if actual == reserve else 'stop'}],
                                  'usage': {'prompt_tokens': sum(counts), 'completion_tokens': actual, 'total_tokens': sum(counts) + actual}}
                budget.log(dict(record, event='complete', actual_output_tokens=actual, seconds=time.monotonic() - started,
                                request_sha256=hashlib.sha256(json.dumps(body, sort_keys=True).encode()).hexdigest()))
                self.reply(200, result)
            except Exception as exc:
                failures.append(str(exc))
                budget.log({'event': 'error', 'input_token_counts': counts, 'actual_output_tokens': None if inference_started else 0, 'record': record, 'path': self.path, 'error': f'{type(exc).__name__}: {exc}', 'seconds': time.monotonic() - started})
                self.reply(400, {'error': {'message': str(exc), 'type': 'invalid_request_error'}})

    server = HTTPServer(('127.0.0.1', 0), Handler)
    (output / 'gateway-ready.json').write_text(json.dumps({'port': server.server_port, 'dtype': 'float32', 'threads': 1, 'seed': 0, 'temperature': 0, 'constrained_decoding': False}))
    server.serve_forever()


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--models', type=Path, required=True)
    p.add_argument('--output', type=Path, required=True)
    a = p.parse_args()
    serve(a.models, a.output)
