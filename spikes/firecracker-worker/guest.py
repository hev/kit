"""Trusted, bounded spike control plane; not a production command service."""
import base64
import ctypes
import json
import os
import socket
import subprocess
import time

os.environ.update(HOME='/run/home', XDG_CONFIG_HOME='/run/home/.config', TMUX_TMPDIR='/run/tmp', HEV_DISPATCH_CONFIG='/run/home/dispatch.toml', PATH='/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin')
server = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)
server.bind((socket.VMADDR_CID_ANY, 5000))
server.listen(4)
print('INIT_READY', flush=True)
identity = None
daemon = None

def run(argv, timeout=10):
    p = subprocess.run(argv, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout)
    return {'code': p.returncode, 'output': p.stdout.decode(errors='replace')[-16384:]}

def handle(req, stream):
    global identity, daemon
    op = req['op']
    if op == 'ping':
        return {'ready': True, 'identity': identity}
    if op == 'activate':
        if identity is not None:
            raise ValueError('identity already assigned')
        name = req['identity']
        if not name.startswith('worker-') or not name[7:].isalnum() or len(name) > 60:
            raise ValueError('invalid identity')
        # The golden snapshot contains neither a daemon nor a worker key.
        # Credit fresh host entropy before starting any identity-bearing process.
        entropy = base64.b64decode(req['entropy'], validate=True)
        if len(entropy) != 64:
            raise ValueError('invalid entropy')
        import fcntl, struct
        with open('/dev/urandom', 'wb', buffering=0) as random:
            fcntl.ioctl(random, 0x40085203, struct.pack('ii', 512, 64) + entropy)
        time.clock_settime(time.CLOCK_REALTIME, req['epoch'])
        libc = ctypes.CDLL(None, use_errno=True)
        if libc.sethostname(name.encode(), len(name)) != 0:
            raise OSError(ctypes.get_errno(), 'sethostname')
        os.makedirs('/run/home/.hev', exist_ok=True)
        os.environ['SPIKE_RING_KEY'] = base64.b64encode(os.getrandom(32)).decode()
        with open('/run/home/.hev/config.toml', 'w') as f:
            f.write('[cluster]\nname = "'+name+'"\nbind = "127.0.0.1:7946"\nkey_ref = "env://SPIKE_RING_KEY"\n')
        with open('/run/home/dispatch.toml', 'w') as f:
            f.write('cap=1\n[hosts.local]\nlocal=true\n')
        daemon = subprocess.Popen(['/usr/bin/hev', 'daemon'], stdout=open('/run/daemon.log','w'), stderr=subprocess.STDOUT)
        deadline = time.monotonic()+20
        while time.monotonic() < deadline:
            r = run(['/usr/bin/hev', 'cluster', 'status', '--json'], 3)
            if r['code'] == 0:
                status = json.loads(r['output'])
                if status.get('running') and status.get('key_loaded') and status.get('self') == name:
                    members = run(['/usr/bin/hev', 'cluster', 'ls', '--json'])
                    facts = json.loads(members['output'])
                    if not any(m.get('name') == name and m.get('dispatch') and m.get('cap') == 1 for m in facts):
                        time.sleep(.02)
                        continue
                    identity = name
                    return {'identity': name, 'cluster': status, 'daemon_pid': daemon.pid, 'clock_reseeded': True, 'entropy_bits':512, 'dispatch_capacity':1, 'members':facts}
            if daemon.poll() is not None:
                raise RuntimeError('daemon exited: '+open('/run/daemon.log').read()[-4096:])
            time.sleep(.02)
        raise RuntimeError('daemon readiness timeout: '+open('/run/daemon.log').read()[-4096:])
    if op == 'task':
        if identity is None:
            raise ValueError('worker not activated')
        for argv in [['git','--version'], ['hev','cluster','ls','--json'], ['sh','-c','for i in 1 2 3; do echo bounded-task-line-$i; sleep 0.1; done']]:
            r = run(argv)
            stream.write((json.dumps({'event':'task-output', **r})+'\n').encode()); stream.flush()
            if r['code'] != 0:
                raise RuntimeError('task failed')
        # A real hev dispatch lifecycle with a deterministic shell harness. No
        # subscription, model or credentials are embedded in the golden image.
        os.makedirs('/run/bin', exist_ok=True)
        os.environ['PATH'] = '/run/bin:' + os.environ['PATH']
        shim = '/run/bin/codex'
        with open(shim, 'w') as f:
            f.write('#!/bin/sh\ngit --version\necho dispatched-bounded-task\necho done > ../status.md\n')
        os.chmod(shim, 0o755)
        source = '/run/home/source'
        os.mkdir(source)
        for argv in [['git','init','-b','main',source], ['git','-C',source,'-c','user.name=Spike','-c','user.email=spike@example.test','commit','--allow-empty','-m','initial']]:
            r = run(argv)
            if r['code']: raise RuntimeError('guest git setup failed')
        repo = '/run/home/repo'
        cloned = run(['git','clone',source,repo])
        if cloned['code']: raise RuntimeError('guest clone setup failed')
        order = '/run/home/bounded.md'
        with open(order,'w') as f:
            f.write('---\nname: bounded\nrepo: '+repo+'\nhost: local\nharness: codex\nbase: main\n---\nRun bounded shell task.\n## Acceptance\n- Print task marker.\n')
        submitted = run(['hev','dispatch',order], 20)
        if submitted['code']: raise RuntimeError('dispatch submit: '+submitted['output'])
        deadline = time.monotonic()+25
        status_path = '/run/home/.hev/orders/bounded/status.md'
        while time.monotonic()<deadline:
            if os.path.exists(status_path) and open(status_path).read().strip().endswith('done'):
                logs = run(['hev','dispatch','logs','bounded'])
                stream.write((json.dumps({'event':'dispatch-trace', **logs})+'\n').encode()); stream.flush()
                if logs['code'] or 'dispatched-bounded-task' not in logs['output']:
                    raise RuntimeError('dispatch trace missing task marker')
                return {'task':'complete', 'identity':identity, 'dispatch_status':'done', 'harness':'deterministic shell shim'}
            time.sleep(.05)
        raise RuntimeError('dispatch completion timeout: '+run(['hev','dispatch','show','bounded'])['output'])
    if op == 'oom':
        # Only the sacrificial child is OOM-killable; keep PID 1 and hevd alive.
        with open('/proc/self/oom_score_adj','w') as f: f.write('-1000')
        p = subprocess.Popen(['python3','-c', "import os; open('/proc/self/oom_score_adj','w').write('1000'); a=[]\nwhile True: a.append(bytearray(32*1024*1024))"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            code = p.wait(timeout=45)
        except subprocess.TimeoutExpired:
            p.kill(); p.wait(); raise
        return {'allocator_exit':code, 'kernel_log':run(['dmesg'])['output'], 'alive':True}
    raise ValueError('unknown operation')

while True:
    conn, _ = server.accept()
    conn.settimeout(65)
    with conn:
        stream = conn.makefile('rwb')
        try:
            line = stream.readline(4097)
            if len(line)>4096: raise ValueError('request too large')
            result = handle(json.loads(line), stream)
            stream.write((json.dumps({'result':result})+'\n').encode()); stream.flush()
        except Exception as e:
            stream.write((json.dumps({'error':str(e)})+'\n').encode()); stream.flush()
