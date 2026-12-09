#!/usr/bin/env python3
"""Acceptance rules for recorded runs; failed experiments remain separate."""
import copy
import json
import math
from pathlib import Path
import re
import sys
import unittest


def validate(d):
    assert d['success'], 'experiment failed'
    assert d['host']=='oven', 'wrong measurement host'
    assert len(d['restores'])==d['restore_n']==5, 'five restores required'
    for r in d['restores']+d['concurrent_clones']+[d['cold']]:
        w=r['worker']; s=w['cluster']
        assert w['identity']==s['self'] and s['running'] and s['key_loaded'], 'identity/health mismatch'
        assert w['clock_reseeded'] and w['entropy_bits']>=256, 'missing reseeding'
        assert w['dispatch_capacity']==1, 'dispatch not ready'
        assert any(m['name']==w['identity'] and m['dispatch'] and m['cap']==1 for m in w['members']), 'no advertised capacity'
    clones=d['concurrent_clones']
    assert len(clones)==2 and len({r['worker']['identity'] for r in clones})==2, 'clones collide'
    assert d['task']['dispatch_status']=='done', 'dispatch did not complete'
    assert any('dispatched-bounded-task' in e.get('output','') for e in d['task_stream']), 'missing streamed dispatch trace'
    assert d['oom']['allocator_exit']==-9 and 'Out of memory: Killed process' in d['oom']['kernel_log'], 'no guest OOM'
    assert d['host_before_oom']['oom_kill']==d['host_after_oom']['oom_kill'], 'host OOM'
    assert d['after_oom_ping']['ready'], 'surviving clone unavailable'
    c=d['cleanup']
    assert c['scratch_removed'] and c['owned_processes_alive']==0 and c['firecracker_pids']==[] and c['tap_devices_created']==0, 'leaked resources'
    for key in ['load_resume_ms','reachable_ms','hevd_ready_ms']:
        xs=sorted(r[key] for r in d['restores'])
        assert all(math.isfinite(x) and x>0 for x in xs), 'invalid latency'
        assert d['percentiles_ms'][key]=={'p50':xs[2],'p95':xs[4],'max':xs[4]}, 'incorrect percentile'
    # Evidence must not disclose operator home directories or credential values.
    raw=json.dumps(d)
    assert not re.search(r'/(?:home|Users)/|(?:gh[pousr]_|sk-proj-)[A-Za-z0-9_-]{16,}',raw), 'private data in evidence'


class EvidenceRules(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.valid=json.loads((Path(__file__).parent/'evidence/final-2cpu-2048m/results.json').read_text())
    def test_keeps_valid_measurements(self):
        validate(self.valid)
    def refused(self, change):
        d=copy.deepcopy(self.valid);change(d)
        with self.assertRaises(AssertionError): validate(d)
    def test_refuses_duplicate_clone_identity(self):
        self.refused(lambda d:d['concurrent_clones'].__setitem__(1,d['concurrent_clones'][0]))
    def test_refuses_host_oom(self):
        self.refused(lambda d:d['host_after_oom'].__setitem__('oom_kill',d['host_before_oom']['oom_kill']+1))
    def test_refuses_leaked_process(self):
        self.refused(lambda d:d['cleanup'].__setitem__('owned_processes_alive',1))
    def test_refuses_partial_sample(self):
        self.refused(lambda d:d['restores'].pop())
    def test_refuses_wrong_percentile(self):
        self.refused(lambda d:d['percentiles_ms']['hevd_ready_ms'].__setitem__('p95',0))
    def test_refuses_private_path(self):
        self.refused(lambda d:d.__setitem__('unexpected','/home/operator/private'))
    def test_refuses_secret(self):
        self.refused(lambda d:d.__setitem__('unexpected','sk-proj-'+'x'*32))
    def test_refuses_unready_dispatch(self):
        self.refused(lambda d:d['restores'][0]['worker'].__setitem__('dispatch_capacity',0))

if __name__=='__main__':
    if len(sys.argv)==1: unittest.main()
    else:
        for arg in sys.argv[1:]:
            validate(json.loads(Path(arg).read_text()))
            print('PASS:',Path(arg).parent.name)
