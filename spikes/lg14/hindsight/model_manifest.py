"""Validate frozen local artifacts without importing a model runtime."""
import hashlib
import json
from pathlib import Path

from provision_models import PINS


def validate(root):
    manifest = json.loads((root / 'manifest.json').read_text())
    models = manifest['models']
    if manifest['error'] is not None or len(models) != len(PINS):
        raise ValueError('incomplete model manifest')
    if {(m['kind'], m['repository'], m['revision']) for m in models} != set(PINS):
        raise ValueError('model manifest pins mismatch')
    for model in models:
        files = model['files']
        if not {'config.json', 'tokenizer_config.json', 'model.safetensors'} <= files.keys():
            raise ValueError('incomplete model artifacts')
        for name, info in files.items():
            if Path(name).name != name or name in ('.', '..'):
                raise ValueError('invalid artifact path')
            data = (root / model['kind'] / name).read_bytes()
            if not data or len(data) != info['bytes'] or hashlib.sha256(data).hexdigest() != info['sha256']:
                raise ValueError('model content hash/size mismatch')
    return manifest
