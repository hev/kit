#!/usr/bin/env python3
"""Real KVM dispatch rejection: real Codex, no provider credentials or API spend.

A credential-free Codex launch must return logs and a receipt, finish with a
failure/timeout result, and leave no running VM. Uses an existing disposable
sandbox store built with `hev sandbox build`.
"""
import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import time

p=argparse.ArgumentParser()
p.add_argument('hev',type=Path)
p.add_argument('--store',type=Path,required=True)
a=p.parse_args();hev=str(a.hev.resolve())
with tempfile.TemporaryDirectory(prefix='sandbox-dispatch-') as tmp:
    root=Path(tmp);home=root/'home';home.mkdir();tmux=root/'tmux';tmux.mkdir()
    env={k:v for k,v in os.environ.items() if k in ('PATH','LANG','LC_ALL','SHELL')}
    env.update(HOME=str(home),USERPROFILE=str(home),TMUX_TMPDIR=str(tmux),
               HEV_SANDBOX_DIR=str(a.store.resolve()),HEV_ORDERS_DIR=str(root/'orders'))
    config=root/'dispatch.toml'
    workspace=root/'workspace';target=workspace/'acceptance/target';target.parent.mkdir(parents=True)
    source=root/'source';source.mkdir()
    def command(*args,cwd=None,timeout=30):
        return subprocess.run(args,env=env,cwd=cwd,text=True,capture_output=True,timeout=timeout)
    def git(*args):
        r=command('git','-C',str(source),*args)
        assert r.returncode==0,(args,r.stderr)
    git('init','-b','main')
    (source/'hello.txt').write_text('bounded dispatch source\n')
    (source/'.hev').mkdir()
    (source/'.hev/sandbox.toml').write_text('size="small"\nnetwork="none"\nidle_timeout="15s"\n')
    git('add','.')
    git('-c','user.name=Acceptance','-c','user.email=acceptance@example.invalid','commit','-m','source')
    r=command('git','clone',str(source),str(target));assert r.returncode==0,r.stderr
    config.write_text(f'cap=1\nworkspace="{workspace}"\n[hosts.kit-cloud]\nlocal=true\ndriver="sandbox"\n')
    env['HEV_DISPATCH_CONFIG']=str(config)
    order=root/'order.md'
    order.write_text('---\nname: sandbox-dispatch-probe\nrepo: acceptance/target\nhost: kit-cloud\nbase: main\nharness: codex\nmodel: gpt-6.1-sol\ntimeout: 1\nvalidation: none\n---\nPrint the source file.\n## Acceptance\n- Return a bounded result.\n')
    r=command(hev,'dispatch',str(order),timeout=60)
    assert r.returncode==0,(r.stdout,r.stderr)
    assert re.search(r'\[sbx-[a-f0-9]+ · \d+ms\]',r.stdout),r.stdout
    run=root/'orders/sandbox-dispatch-probe';deadline=time.monotonic()+80
    while time.monotonic()<deadline:
        try:result=json.loads((run/'result.json').read_text())
        except (OSError,json.JSONDecodeError):result={}
        if result.get('end') and not result['end'].startswith('0001-'):
            break
        time.sleep(.05)
    else:
        command(hev,'dispatch','stop','sandbox-dispatch-probe')
        raise AssertionError('sandbox dispatch did not finish')
    assert result['exit_code']!=0 or result['timeout'],result
    if not result['timeout']:assert not result.get('error'), 'host result delivery failed: '+result.get('error','')
    log=(run/'log').read_text()
    assert log, 'guest harness output did not stream back'
    assert not json.loads(command(hev,'sandbox','ls','--json').stdout)['active']
    print(json.dumps({'receipt':r.stdout.strip(),'credential_free_rejection':True,
                      'logs_returned':True,'exit_code':result['exit_code'],
                      'timeout':result['timeout'],'active_after':0}))
