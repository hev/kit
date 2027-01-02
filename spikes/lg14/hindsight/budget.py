"""Conservative reservation ledger; errors consume their reservation, never retry."""
import json
import time


class Budget:
    def __init__(self, path, calls=32, inputs=8192, outputs=2048, seconds=180):
        self.path = path
        self.limits = {'calls': calls, 'inputs': inputs, 'outputs': outputs}
        self.used = dict.fromkeys(self.limits, 0)
        self.deadline = time.monotonic() + seconds
        self.seen = set()
        self.phase = 'startup'
        self.phase_tokens = {}

    def log(self, record):
        with self.path.open('a') as out:
            out.write(json.dumps(record, sort_keys=True) + '\n')

    def reserve(self, stage, inputs, outputs, payload):
        if type(inputs) is not int or type(outputs) is not int or min(inputs, outputs) < 0:
            raise ValueError('invalid token counts')
        key = (stage, payload)
        cost = {'calls': 1, 'inputs': inputs, 'outputs': outputs}
        error = None
        if time.monotonic() >= self.deadline:
            error = 'wall deadline'
        elif key in self.seen:
            error = 'duplicate call/retry denied'
        elif any(self.used[k] + cost[k] > self.limits[k] for k in cost):
            error = 'cumulative budget exceeded'
        elif self.phase_tokens.get(self.phase, 0) + inputs + outputs > 8192:
            error = 'aggregate phase token budget exceeded'
        if error:
            self.log({'stage': stage, 'phase': self.phase, 'denied': error,
                      'input_tokens': inputs, 'reserved_output_tokens': outputs, 'used': self.used})
            raise ValueError(error)
        self.seen.add(key)
        for k in cost:
            self.used[k] += cost[k]
        self.phase_tokens[self.phase] = self.phase_tokens.get(self.phase, 0) + inputs + outputs
        record = {'stage': stage, 'phase': self.phase, 'input_tokens': inputs,
                  'reserved_output_tokens': outputs, 'used': dict(self.used)}
        self.log(dict(record, event='reservation'))
        return record
