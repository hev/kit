#!/usr/bin/env python3
"""Real Firecracker benchmark. No networking, mounts, sudo or live hev config."""
import argparse
import base64
import concurrent.futures
import http.client
import json
import math
import os
from pathlib import Path
import platform
import shutil
import signal
import socket
import subprocess
import tempfile
import time
import uuid

class UnixHTTP(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.host)

def ms(start):
    return (time.monotonic_ns()-start)/1e6

def host_health():
    mem = {}
    for line in Path('/proc/meminfo').read_text().splitlines():
        k, v = line.split(':', 1)
        if k in ['MemAvailable','MemTotal','SwapFree']:
            mem[k+'_kib'] = int(v.split()[0])
    mem['oom_kill'] = int(next(x.split()[1] for x in Path('/proc/vmstat').read_text().splitlines() if x.startswith('oom_kill ')))
    return mem

def fc_pids():
    return sorted(int(p.parent.name) for p in Path('/proc').glob('[0-9]*/comm') if p.exists() and p.read_text().strip() == 'firecracker')

class VM:
    def __init__(self, root, artifacts, name):
        self.path = root/name
        self.path.mkdir()
        for f in ['rootfs.ext4','vmlinux']:
            (self.path/f).symlink_to(artifacts/f)
        self.log = (self.path/'serial.log').open('wb')
        self.start = time.monotonic_ns()
        self.proc = subprocess.Popen([str(artifacts/'firecracker'),'--api-sock','api.sock'], cwd=self.path, stdout=self.log, stderr=subprocess.STDOUT)
        try:
            self.wait(lambda: (self.path/'api.sock').exists(), 5)
        except BaseException:
            self.close()
            raise
    def wait(self, check, seconds):
        until = time.monotonic()+seconds
        while time.monotonic()<until:
            if self.proc.poll() is not None:
                raise RuntimeError('VMM exited: '+(self.path/'serial.log').read_text(errors='replace')[-4096:])
            try:
                result = check()
                if result: return result
            except (OSError, ValueError):
                pass
            time.sleep(.005)
        raise TimeoutError('VM operation deadline')
    def api(self, method, path, body):
        c=UnixHTTP(str(self.path/'api.sock'), timeout=30)
        try:
            c.request(method,path,json.dumps(body),{'Content-Type':'application/json'})
            r=c.getresponse(); data=r.read()
            if r.status != 204: raise RuntimeError(f'{path}: {r.status}: {data.decode()}')
        finally: c.close()
    def boot(self, cpus, ram):
        self.api('PUT','/machine-config',{'vcpu_count':cpus,'mem_size_mib':ram,'track_dirty_pages':True})
        self.api('PUT','/boot-source',{'kernel_image_path':'vmlinux','boot_args':'console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda ro init=/init random.trust_cpu=on'})
        self.api('PUT','/drives/rootfs',{'drive_id':'rootfs','path_on_host':'rootfs.ext4','is_root_device':True,'is_read_only':True})
        self.api('PUT','/vsock',{'guest_cid':3,'uds_path':'vsock.sock'})
        self.api('PUT','/actions',{'action_type':'InstanceStart'})
    def rpc(self, request, events=None):
        with socket.socket(socket.AF_UNIX) as s:
            s.settimeout(65); s.connect(str(self.path/'vsock.sock'))
            with s.makefile('rwb') as f:
                f.write(b'CONNECT 5000\n');f.flush()
                if not f.readline().startswith(b'OK '): raise RuntimeError('vsock handshake')
                f.write((json.dumps(request)+'\n').encode());f.flush()
                while True:
                    line=f.readline(65537)
                    if not line: raise ConnectionError('guest disconnected')
                    if len(line)>65536: raise ValueError('response limit')
                    obj=json.loads(line)
                    if 'error' in obj: raise RuntimeError(obj['error'])
                    if 'result' in obj: return obj['result']
                    if events is not None: events.append(obj)
                    print(json.dumps(obj),flush=True)
    def reachable(self):
        return self.wait(lambda:self.rpc({'op':'ping'}), 20)
    def activate(self):
        return self.rpc({'op':'activate','identity':'worker-'+uuid.uuid4().hex,'entropy':base64.b64encode(os.urandom(64)).decode(),'epoch':time.time()})
    def snapshot(self, kind, state, memory):
        start=time.monotonic_ns()
        self.api('PATCH','/vm',{'state':'Paused'})
        self.api('PUT','/snapshot/create',{'snapshot_type':kind,'snapshot_path':str(state),'mem_file_path':str(memory)})
        capture_ms=ms(start)
        self.api('PATCH','/vm',{'state':'Resumed'})
        return {'pause_capture_ms':capture_ms,'state_bytes':state.stat().st_size,'memory_bytes':memory.stat().st_size,'memory_allocated_bytes':memory.stat().st_blocks*512}
    def restore(self, state, memory):
        start=time.monotonic_ns()
        self.api('PUT','/snapshot/load',{'snapshot_path':str(state),'mem_backend':{'backend_type':'File','backend_path':str(memory)},'enable_diff_snapshots':False,'resume_vm':False})
        self.api('PATCH','/vm',{'state':'Resumed'})
        api_ms=ms(start)
        self.reachable();reachable_ms=ms(start)
        identity=self.activate(); ready_ms=ms(start)
        return {'load_resume_ms':api_ms,'reachable_ms':reachable_ms,'hevd_ready_ms':ready_ms,'worker':identity}
    def close(self):
        if self.proc.poll() is None:
            self.proc.terminate()
            try:self.proc.wait(timeout=5)
            except subprocess.TimeoutExpired:self.proc.kill();self.proc.wait(timeout=5)
        self.log.close()

def percentiles(rows):
    result={}
    for key in ['load_resume_ms','reachable_ms','hevd_ready_ms']:
        vals=sorted(row[key] for row in rows)
        result[key]={'p50':vals[math.ceil(.5*len(vals))-1],'p95':vals[math.ceil(.95*len(vals))-1],'max':max(vals)}
    return result

def main():
    p=argparse.ArgumentParser()
    p.add_argument('artifacts',type=Path);p.add_argument('evidence',type=Path)
    p.add_argument('--cpus',type=int,default=2);p.add_argument('--ram',type=int,default=2048)
    a=p.parse_args();a.artifacts=a.artifacts.resolve();a.evidence.mkdir(parents=True,exist_ok=True)
    for name in ['build.json', 'firecracker', 'vmlinux', 'rootfs.ext4']:
        if not (a.artifacts/name).is_file():
            raise SystemExit('build incomplete: missing '+name+'; wait for build.sh to finish')
    if not os.access('/dev/kvm',os.R_OK|os.W_OK):raise SystemExit('blocked: hev needs read/write /dev/kvm access')
    def deadline_signal(signum, frame):
        raise TimeoutError('benchmark interrupted; cleanup required')
    signal.signal(signal.SIGTERM, deadline_signal)
    root=Path(tempfile.mkdtemp(prefix='fc-bench-'))
    live=[]; result={'host':'oven','cpu':platform.processor(),'kernel':platform.release(),'cpus':a.cpus,'ram_mib':a.ram,'restore_n':5,'cache':'warm host page cache; no drop_caches','baseline_firecracker_pids':fc_pids(),'host_before':host_health()}
    try:
        golden=VM(root,a.artifacts,'golden');live.append(golden)
        golden.boot(a.cpus,a.ram)
        golden.wait(lambda:'INIT_READY' in (golden.path/'serial.log').read_text(errors='replace'),30)
        init_ms=ms(golden.start);golden.reachable()
        # Capture before activation. No live SWIM/daemon identity enters the image.
        state=root/'golden.state';memory=root/'golden.mem'
        result['full_capture']=golden.snapshot('Full',state,memory)
        result['diff_capture']=golden.snapshot('Diff',root/'diff.state',root/'diff.mem')
        golden.close()
        cold=VM(root,a.artifacts,'cold-control');live.append(cold);cold.boot(a.cpus,a.ram)
        cold.wait(lambda:'INIT_READY' in (cold.path/'serial.log').read_text(errors='replace'),30)
        init_ms=ms(cold.start);cold.reachable();worker=cold.activate()
        result['cold']={'init_ms':init_ms,'hevd_ready_ms':ms(cold.start),'worker':worker}
        cold.close()
        rows=[]
        for i in range(5):
            vm=VM(root,a.artifacts,f'restore-{i}');live.append(vm)
            rows.append(vm.restore(state,memory));vm.close()
        result['restores']=rows;result['percentiles_ms']=percentiles(rows)
        clones=[VM(root,a.artifacts,f'clone-{i}') for i in range(2)];live.extend(clones)
        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
            result['concurrent_clones']=list(pool.map(lambda vm:vm.restore(state,memory),clones))
        identities=[row['worker']['identity'] for row in result['concurrent_clones']]
        assert len(set(identities))==2, 'duplicate clone identity'
        events=[];result['task']=clones[0].rpc({'op':'task'},events);result['task_stream']=events
        result['host_before_oom']=host_health()
        result['oom']=clones[1].rpc({'op':'oom'})
        result['host_after_oom']=host_health()
        assert result['oom']['allocator_exit']==-9, 'guest allocator was not OOM killed'
        assert 'Out of memory: Killed process' in result['oom']['kernel_log'], 'missing guest OOM evidence'
        assert result['host_before_oom']['oom_kill']==result['host_after_oom']['oom_kill'], 'host OOM counter changed'
        result['after_oom_ping']=clones[0].rpc({'op':'ping'})
        result['success']=True
    except Exception as e:
        result['success']=False;result['failure']=str(e)
        raise
    finally:
        for vm in live:
            vm.close()
            # Serial logs contain scratch paths in Firecracker errors; redact them.
            raw=(vm.path/'serial.log').read_text(errors='replace')
            raw=raw.replace(str(root),'<scratch>').replace(str(a.artifacts),'<artifacts>')
            raw='\n'.join(line.rstrip() for line in raw.splitlines())+'\n'
            (a.evidence/(vm.path.name+'.log')).write_text(raw)
        shutil.rmtree(root)
        result['cleanup']={'scratch_removed':not root.exists(),'firecracker_pids':fc_pids(),'owned_processes_alive':sum(vm.proc.poll() is None for vm in live),'tap_devices_created':0}
        encoded=json.dumps(result,indent=2).replace(str(root),'<scratch>').replace(str(a.artifacts),'<artifacts>')
        (a.evidence/'results.json').write_text(encoded+'\n')
    if not result['success']:raise SystemExit(1)

if __name__=='__main__':main()
