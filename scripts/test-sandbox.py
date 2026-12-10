#!/usr/bin/env python3
"""Sandbox CLI rules; --kvm additionally builds/restores real Firecracker VMs.

No live HOME, tmux socket, hevd configuration or snapshot store is used.
"""
import argparse
import json
import os
from pathlib import Path
import subprocess
import socket
import urllib.request
import urllib.error
import tempfile
import time

p = argparse.ArgumentParser()
p.add_argument('hev', type=Path)
p.add_argument('--kvm', action='store_true')
p.add_argument('--store', type=Path, help='Already built disposable store (KVM only)')
a = p.parse_args()
hev = str(a.hev.resolve())
with tempfile.TemporaryDirectory(prefix='hev-sandbox-accept-') as root:
    root = Path(root)
    # No ambient provider tokens, SSH agent, workspace config or subscriptions.
    env = {k:v for k,v in os.environ.items() if k in ('PATH','LANG','LC_ALL','SHELL','SYSTEMROOT','WINDIR','PATHEXT')}
    env.update(HOME=str(root/'home'), USERPROFILE=str(root/'home'), TMUX_TMPDIR=str(root/'tmux'),
               HEV_SANDBOX_DIR=str(a.store.resolve() if a.store else root/'store'),
               HEV_ORDERS_DIR=str(root/'orders'))
    for d in ('home', 'tmux', 'orders'):
        (root/d).mkdir()
    def run(*args, timeout=60, ok=True):
        r = subprocess.run([hev, *args], env=env, text=True, capture_output=True, timeout=timeout)
        if ok:
            assert r.returncode == 0, (args, r.stdout, r.stderr)
        else:
            assert r.returncode != 0, args
        return r
    def inventory():
        return json.loads(run('sandbox', 'ls', '--json').stdout)
    def wait_count(n):
        deadline = time.monotonic()+10
        while time.monotonic()<deadline:
            inv=inventory()
            if len(inv['active'])==n:
                # The host status snapshot served by hevd is the same peers
                # inventory document. A private tmux socket protects live agents.
                req=urllib.request.Request(status_url,data=b'{"label":"sandbox-test"}',
                    headers={'Authorization':'Bearer '+token,'Content-Type':'application/json'})
                with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(req,timeout=10) as response:
                    encoded=response.read().decode()
                assert token not in encoded and env['HEV_SANDBOX_DIR'] not in encoded
                status=json.loads(encoded)
                assert status['sandboxes_running']==n, status.get('sandboxes_running')
                assert len(status['sandboxes'])==n
                for sb in status['sandboxes']:
                    assert set(sb)=={'id','name','repo','size','state','age_seconds'}
                return inv
            time.sleep(.05)
        raise AssertionError(f'sandbox count did not reach {n}')
    for action in ('push', 'pull'):
        help_text = run('sandbox', action, '--help').stdout
        for flag in ('--profile', '--size', '--repo', '--base'):
            assert flag in help_text, (action, flag)
        refused = run('sandbox', action, '--repo', '../escape', '--base', 'main', ok=False)
        assert str(root) not in refused.stderr, 'sync error exposed local host paths'
        disabled = run('sandbox', action, ok=False)
        assert 'remote disabled' in disabled.stderr, disabled.stderr
    run('sandbox','rm','../../outside',ok=False)
    run('sandbox','warm','--repo','../escape','--base','main',ok=False)
    if not a.kvm:
        assert inventory()=={'active':[], 'snapshots':[]}
        run('sandbox','prune')
        print('sandbox CLI rules: PASS')
    else:
        if not a.store:
            run('sandbox','build',timeout=900)
        before=inventory()
        assert not before['active']
        assert {s['size'] for s in before['snapshots']} >= {'small','standard','large'}
        repo=root/'repo';repo.mkdir()
        def git(*args):
            return subprocess.run(['git','-C',str(repo),*args],check=True,capture_output=True,timeout=15)
        git('init','-b','main')
        (repo/'hello.txt').write_text('bounded-real-task\n')
        (repo/'.hev').mkdir()
        (repo/'.hev/sandbox.toml').write_text('size="small"\nnetwork="none"\nwarm_cmd="git status --porcelain && test -f hello.txt"\n')
        git('add','.')
        git('-c','user.name=Acceptance','-c','user.email=acceptance@example.invalid','commit','-m','fixture')
        prior_warm=sum(s.get('repo')=='acceptance/test' for s in inventory()['snapshots'])
        run('sandbox','warm','--repo','acceptance/test','--base','main','--dir',str(repo),timeout=90)
        warm=[s for s in inventory()['snapshots'] if s.get('repo')=='acceptance/test']
        assert len(warm)==prior_warm+1
        pointer=Path(env['HEV_SANDBOX_DIR'])/'repos/acceptance-test/main/current'
        prior_target=os.readlink(pointer)
        (repo/'.hev/sandbox.toml').write_text('size="small"\nnetwork="none"\nwarm_cmd="exit 42"\n')
        run('sandbox','warm','--repo','acceptance/test','--base','main','--dir',str(repo),timeout=60,ok=False)
        assert os.readlink(pointer)==prior_target, 'failed warm replaced current'
        # Removed secrets still exist in Git history and must never be captured.
        (repo/'.hev/sandbox.toml').write_text('size="small"\nnetwork="none"\n')
        fake_secret='sk-abcdefghijklmnopqrstuv'
        (repo/'secret.txt').write_text(fake_secret)
        git('add','secret.txt');git('-c','user.name=Acceptance','-c','user.email=acceptance@example.invalid','commit','-m','fixture credential')
        git('rm','secret.txt');git('-c','user.name=Acceptance','-c','user.email=acceptance@example.invalid','commit','-m','remove credential')
        refused=run('sandbox','warm','--repo','acceptance/test','--base','main','--dir',str(repo),timeout=60,ok=False)
        assert 'history contains credentials' in refused.stderr and fake_secret not in refused.stderr
        assert os.readlink(pointer)==prior_target, 'credential rejection replaced current'
        token=os.urandom(32).hex()
        with socket.socket() as listener:
            listener.bind(('127.0.0.1',0));port=listener.getsockname()[1]
        config=root/'host.toml'
        config.write_text(f'[peers]\nlisten="127.0.0.1:{port}"\ntoken="{token}"\n')
        config.chmod(0o600);env['HEV_CONFIG']=str(config)
        env['HEV_PEERS_BACKEND']='';env['HEV_PEERS_ENGINE']=''
        status_url=f'http://127.0.0.1:{port}/v1/peers/inventory'
        daemon=subprocess.Popen([hev,'daemon','--peers-only'],env=env,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        processes=[]
        try:
            deadline=time.monotonic()+10
            while True:
                try:
                    with socket.create_connection(('127.0.0.1',port),timeout=1):break
                except OSError:
                    if time.monotonic()>deadline:raise AssertionError('isolated hevd did not start')
                    time.sleep(.02)
            for i in range(2):
                cmd=[hev,'sandbox','exec','--repo','acceptance/test','--base','main','--size','small','--timeout','30s','--',
                     'sh','-c','set -e; hostname; hev cluster status --json; test -f hello.txt; echo bounded-real-task; sleep 12']
                processes.append(subprocess.Popen(cmd,env=env,text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE))
                inv=wait_count(i+1)
            ids=[sb['id'] for sb in inv['active']]
            assert len(set(ids))==2
            reported=[]
            for proc in processes:
                out,err=proc.communicate(timeout=35)
                assert proc.returncode==0, (out,err)
                assert 'bounded-real-task' in out
                reported.append(out.splitlines()[0].strip())
                cluster=json.loads(out[out.index('{'):out.rindex('}')+1])
                assert cluster['self']==reported[-1]
            assert len(set(reported))==2 and set(reported)==set(ids), 'duplicate guest identity'
            wait_count(0)
            for identity in ids:
                assert not list(Path('/tmp').glob('hev-'+identity+'-*')), 'runtime directory leaked'
            # Timeout is a required rejection, followed by zero owned VMs.
            run('sandbox','exec','--size','small','--timeout','2s','--','sleep','10',timeout=15,ok=False)
            wait_count(0)
            owned=[]
            for cmdline in Path('/proc').glob('[0-9]*/cmdline'):
                try:
                    if 'firecracker' in cmdline.read_text(errors='replace') and env['HEV_SANDBOX_DIR']+'/' in cmdline.read_text(errors='replace'):
                        owned.append(int(cmdline.parent.name))
                except (OSError,ProcessLookupError):pass
            assert not owned, 'owned Firecracker PIDs leaked: '+str(owned)
            print(json.dumps({'kvm':True,'identities':ids,'warm_snapshots':len(warm),
                              'status_counts':[1,2,0],'timeout_refused':True,'active_after':0,'owned_pids_after':0,'runtime_dirs_after':0}))
        finally:
            daemon.terminate()
            try:daemon.wait(timeout=5)
            except subprocess.TimeoutExpired:daemon.kill();daemon.wait(timeout=5)
            for proc in processes:
                if proc.poll() is None:
                    proc.kill();proc.wait(timeout=5)
