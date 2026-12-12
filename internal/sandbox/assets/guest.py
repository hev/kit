"""Credential-free snapshot agent. Only the owning host can reach virtio-vsock."""
import base64
import ctypes
import fcntl
import json
import os
import selectors
import signal
import socket
import struct
import subprocess
import tempfile
import shutil
import threading
import time

os.environ.clear()
os.environ.update(HOME='/run/home', XDG_CONFIG_HOME='/run/home/.config',
                  TMUX_TMPDIR='/run/tmp', HEV_DISPATCH_CONFIG='/run/home/dispatch.toml',
                  PATH='/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin')
phase = "request"
identity = None
network = 'none'
proxy_started = False
proxy_stop = threading.Event()
proxy_sockets = set()
proxy_thread = None

def pipe(a, b):
    a.settimeout(1800); b.settimeout(1800)
    def copy(src, dst):
        try:
            while True:
                data = src.recv(65536)
                if not data: break
                dst.sendall(data)
        except OSError: pass
        finally:
            try: dst.shutdown(socket.SHUT_WR)
            except OSError: pass
    t = threading.Thread(target=copy, args=(a,b), daemon=True); t.start()
    copy(b,a); a.close(); b.close(); t.join(timeout=2)

def proxy_loop():
    local = socket.socket(); local.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
    local.bind(('127.0.0.1',3128)); local.listen(16);local.settimeout(.2);proxy_sockets.add(local)
    host = socket.socket(socket.AF_VSOCK,socket.SOCK_STREAM)
    host.bind((socket.VMADDR_CID_ANY,5001)); host.listen(16);host.settimeout(.2);proxy_sockets.add(host)
    # Bound workers. Connections are accepted sequentially; forwarding threads
    # are capped, with deadlines at both ends of every tunnel.
    slots = threading.BoundedSemaphore(16)
    def serve(client):
        tunnel = None
        try:
            client.settimeout(30)
            f = client.makefile('rb'); line = f.readline(8193)
            if len(line)>8192: raise ValueError()
            method, dest, _ = line.decode().strip().split(' ',2)
            headers=[]
            for _ in range(100):
                h=f.readline(8193)
                if len(h)>8192: raise ValueError()
                if h in (b'\r\n',b'\n',b''):break
                headers.append(h)
            else: raise ValueError()
            if method=='CONNECT':
                hostname,port=dest.rsplit(':',1); initial=b''
            else:
                from urllib.parse import urlsplit
                url=urlsplit(dest)
                if url.scheme!='http' or url.username or url.password:raise ValueError()
                hostname=url.hostname;port=str(url.port or 80)
                initial=(method+' '+(url.path or '/')+('?' + url.query if url.query else '')+' HTTP/1.1\r\n').encode()+b''.join(headers)+b'\r\n'
            tunnel,_=host.accept();tunnel.settimeout(30);proxy_sockets.add(tunnel)
            tunnel.sendall((json.dumps({'host':hostname,'port':int(port)})+'\n').encode())
            reply=b''
            while not reply.endswith(b'\n') and len(reply)<16:
                byte=tunnel.recv(1)
                if not byte:raise ConnectionError()
                reply+=byte
            if reply!=b'OK\n':raise ValueError()
            if method=='CONNECT':client.sendall(b'HTTP/1.1 200 Connection Established\r\n\r\n')
            else:tunnel.sendall(initial)
            pipe(client,tunnel)
        except Exception:
            try:client.sendall(b'HTTP/1.1 502 Egress refused\r\nContent-Length: 0\r\n\r\n')
            except OSError:pass
            client.close()
            if tunnel:tunnel.close()
        finally:
            proxy_sockets.discard(client)
            if tunnel:proxy_sockets.discard(tunnel)
            slots.release()
    while not proxy_stop.is_set():
        try:client,_=local.accept()
        except (socket.timeout,OSError):continue
        proxy_sockets.add(client)
        if not slots.acquire(blocking=False):client.close();continue
        threading.Thread(target=serve,args=(client,),daemon=True).start()

def configure_network(mode):
    global proxy_started, network, proxy_thread
    if mode not in ('none','egress'):raise ValueError()
    network=mode
    if mode=='egress' and not proxy_started:
        proxy_stop.clear();proxy_thread=threading.Thread(target=proxy_loop,daemon=True);proxy_thread.start();proxy_started=True
        os.environ.update(HTTP_PROXY='http://127.0.0.1:3128',HTTPS_PROXY='http://127.0.0.1:3128',
                          http_proxy='http://127.0.0.1:3128',https_proxy='http://127.0.0.1:3128',NO_PROXY='localhost,127.0.0.1')

def stop_proxy():
    global proxy_started
    proxy_stop.set()
    for conn in list(proxy_sockets):
        try:conn.shutdown(socket.SHUT_RDWR)
        except OSError:pass
        conn.close()
    if proxy_thread:proxy_thread.join(timeout=3)
    proxy_sockets.clear();proxy_started=False
    for key in ('HTTP_PROXY','HTTPS_PROXY','http_proxy','https_proxy','NO_PROXY'):os.environ.pop(key,None)

def run(argv, timeout=20, env=None, cwd=None):
    # Tool output goes to private tmpfs with a hard cap; process trees are
    # killed even when a warm command exits while leaving a child behind.
    with tempfile.TemporaryFile(dir='/run/tmp') as output:
        p=subprocess.Popen(argv,stdout=output,stderr=subprocess.DEVNULL,env=env,cwd=cwd,start_new_session=True)
        deadline=time.monotonic()+timeout
        try:
            while p.poll() is None:
                if time.monotonic()>deadline or output.tell()>16*1024*1024:raise TimeoutError()
                time.sleep(.01)
            if p.returncode:raise ValueError('command failed')
            output.seek(0);data=output.read(16*1024*1024+1)
            if len(data)>16*1024*1024:raise ValueError()
            return data
        finally:
            try:os.killpg(p.pid,signal.SIGKILL)
            except ProcessLookupError:pass
            p.wait(timeout=5)

def sanitize_warm():
    # Every executable process in this dedicated guest was started by this
    # agent. Never retain a daemon, background build, identity or host config.
    for item in os.listdir('/proc'):
        if not item.isdigit() or int(item)==os.getpid():continue
        try:
            os.readlink('/proc/'+item+'/exe')
            os.kill(int(item),signal.SIGKILL)
        except (OSError,ProcessLookupError):pass
    deadline=time.monotonic()+3
    while time.monotonic()<deadline:
        try:
            pid,_=os.waitpid(-1,os.WNOHANG)
            if pid==0:time.sleep(.01)
        except ChildProcessError:break
    shutil.rmtree('/run/home');os.mkdir('/run/home')
    for entry in os.listdir('/run/tmp'):
        path='/run/tmp/'+entry
        if os.path.isdir(path) and not os.path.islink(path):shutil.rmtree(path)
        else:os.unlink(path)

def checkout(bundle, base):
    if not base or len(base)>100 or any(c not in 'abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-' for c in base):raise ValueError()
    global phase
    phase='checkout-decode'
    data=base64.b64decode(bundle,validate=True)
    if len(data)>48*1024*1024:raise ValueError()
    with open('/run/source.bundle','wb') as f:f.write(data)
    phase='checkout-clone'
    if not os.path.exists('/run/repo'):
        run(['git','init','/run/repo'])
    run(['git','-C','/run/repo','fetch','/run/source.bundle',base])
    phase='checkout-switch'
    run(['git','-C','/run/repo','checkout','-B',base,'FETCH_HEAD'])
    phase='checkout-clean'
    run(['git','-C','/run/repo','remote','remove','origin']) if b'origin' in run(['git','-C','/run/repo','remote']) else None
    os.remove('/run/source.bundle')

def handle(req, stream):
    global identity, phase
    op=req['op']
    if op=='ping':return {'ready':True,'identity':identity}
    if op=='warm':
        if identity is not None:raise ValueError()
        phase='warm-checkout';configure_network(req['network']);checkout(req['bundle'],req['base'])
        command=req['command'];timeout=min(1800,max(1,int(req['timeout'])))
        phase='warm-command'
        if command:run(['sh','-c',command],timeout=timeout,cwd='/run/repo')
        phase='warm-sanitize';stop_proxy();sanitize_warm()
        # No credentials, daemon, SWIM key or activation state exists at capture.
        # Warm commands cannot persist arbitrary operator config: no host HOME,
        # env, SSH agent, local config or credential input was made available.
        return {'warm':True}
    if op=='activate':
        if identity is not None:raise ValueError()
        name=req['identity']
        if len(name)!=20 or not name.startswith('sbx-') or any(c not in '0123456789abcdef' for c in name[4:]):raise ValueError()
        entropy=base64.b64decode(req['entropy'],validate=True)
        if len(entropy)!=64:raise ValueError()
        with open('/dev/urandom','wb',buffering=0) as f:
            fcntl.ioctl(f,0x40085203,struct.pack('ii',512,64)+entropy)
        time.clock_settime(time.CLOCK_REALTIME,req['epoch'])
        libc=ctypes.CDLL(None,use_errno=True)
        if libc.sethostname(name.encode(),len(name)):raise ValueError()
        os.makedirs('/run/home/.hev',exist_ok=True)
        key=base64.b64encode(os.getrandom(32)).decode()
        env=dict(os.environ,HEV_SANDBOX_RING_KEY=key)
        with open('/run/home/.hev/config.toml','w') as f:
            f.write('[cluster]\nname = "'+name+'"\nbind = "127.0.0.1:7946"\nkey_ref = "env://HEV_SANDBOX_RING_KEY"\n')
        with open('/run/home/dispatch.toml','w') as f:f.write('cap=1\n[hosts.local]\nlocal=true\n')
        daemon=subprocess.Popen(['hev','daemon'],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,env=env)
        deadline=time.monotonic()+20
        while time.monotonic()<deadline:
            try:
                st=json.loads(run(['hev','cluster','status','--json'],3))
                if st.get('self')==name and st.get('running') and st.get('key_loaded'):break
            except Exception:pass
            if daemon.poll() is not None:raise ValueError()
            time.sleep(.02)
        else:raise ValueError()
        identity=name;configure_network(req['network'])
        return {'identity':name,'clock_reseeded':True,'entropy_bits':512,'swim':st['self']}
    if op=='checkout':
        if identity is None:raise ValueError()
        checkout(req['bundle'],req['base']);return {'checkout':True}
    if op=='run':
        if identity is None:raise ValueError()
        q=req['request'];timeout=int(q['timeout'])
        if not 0<timeout<=1800:raise ValueError()
        os.makedirs('/run/repo',exist_ok=True)
        env=dict(os.environ)
        for key,value in q.get('env',{}).items():
            if not key or any(c not in 'ABCDEFGHIJKLMNOPQRSTUVWXYZ_0123456789' for c in key) or key in ('HOME','PATH','XDG_CONFIG_HOME','TMUX_TMPDIR','LD_PRELOAD','LD_LIBRARY_PATH'):raise ValueError()
            env[key]=value
        p=subprocess.Popen(q['argv'],cwd='/run/repo',env=env,stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.STDOUT,start_new_session=True)
        def feed():
            try:p.stdin.write(q.get('input','').encode());p.stdin.close()
            except (BrokenPipeError,OSError):pass
        threading.Thread(target=feed,daemon=True).start()
        until=time.monotonic()+timeout;total=0;last_files={}
        def publish_files():
            changed={}
            for name in ('status.md','report.md'):
                try:
                    with open('/run/'+name) as f:text=f.read(1024*1024)
                    if text!=last_files.get(name):changed[name]=text;last_files[name]=text
                except OSError:pass
            if changed:stream.write((json.dumps({'files':changed})+'\n').encode());stream.flush()
        selector=selectors.DefaultSelector();selector.register(p.stdout,selectors.EVENT_READ)
        try:
            while True:
                publish_files()
                if time.monotonic()>until:raise TimeoutError()
                ready=selector.select(timeout=min(1,max(.01,until-time.monotonic())))
                if not ready:continue
                data=os.read(p.stdout.fileno(),8192)
                if not data:break
                total+=len(data)
                if total>16*1024*1024:raise ValueError()
                stream.write((json.dumps({'output':data.decode(errors='replace')})+'\n').encode());stream.flush()
            code=p.wait(timeout=max(.01,until-time.monotonic()))
        finally:
            selector.close()
            try:os.killpg(p.pid,signal.SIGKILL)
            except ProcessLookupError:pass
            p.wait(timeout=5)
        files={}
        for name in ('status.md','report.md','review-notes.json'):
            path='/run/'+name
            if os.path.isfile(path):
                with open(path) as f:files[name]=f.read(1024*1024)
        # Return commits independently of network/push credentials.
        bundle=''
        try:
            run(['git','-C','/run/repo','bundle','create','/run/result.bundle','--all'])
            if os.stat('/run/result.bundle').st_size<=48*1024*1024:
                with open('/run/result.bundle','rb') as f:bundle=base64.b64encode(f.read()).decode()
        except Exception:pass
        return {'code':code,'files':files,'bundle':bundle}
    raise ValueError()

server=socket.socket(socket.AF_VSOCK,socket.SOCK_STREAM)
server.bind((socket.VMADDR_CID_ANY,5000));server.listen(4)
print('INIT_READY',flush=True)
while True:
    conn,_=server.accept();conn.settimeout(1860)
    with conn:
        stream=conn.makefile('rwb')
        try:
            line=stream.readline(72*1024*1024+1)
            if len(line)>72*1024*1024:raise ValueError()
            req=json.loads(line);result=handle(req,stream)
            stream.write((json.dumps({'result':result})+'\n').encode());stream.flush()
            # Drop request buffers (including credentials) before another request.
            req=None;result=None;line=None
        except (TimeoutError, subprocess.TimeoutExpired):
            stream.write(b'{"error":"timeout"}\n');stream.flush()
        except Exception:
            stream.write((json.dumps({"error":phase})+"\n").encode());stream.flush()
