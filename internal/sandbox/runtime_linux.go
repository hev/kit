//go:build linux

package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"debug/elf"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed assets/*
var assets embed.FS

type VM struct {
	ID       string
	Dir      string
	proc     *exec.Cmd
	serial   cappedLog
	done     chan error
	lease    *os.File
	once     sync.Once
	closeErr error
	onFiles  func(map[string]string)
	registry string
	cancel   context.CancelFunc
	life     context.Context
}
type RunRequest struct {
	OnFiles func(map[string]string) `json:"-"`
	Argv    []string                `json:"argv"`
	Env     map[string]string       `json:"env"`
	Input   string                  `json:"input"`
	Timeout int                     `json:"timeout"`
}
type RunResult struct {
	Code   int               `json:"code"`
	Files  map[string]string `json:"files"`
	Bundle string            `json:"bundle"`
}

func bounded(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}
func (v *VM) api(ctx context.Context, method, path string, body any) error {
	b, _ := json.Marshal(body)
	deadline := 30 * time.Second
	if path == "/snapshot/create" {
		deadline = 3 * time.Minute
	}
	ctx, cancel := bounded(ctx, deadline)
	defer cancel()
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", filepath.Join(v.Dir, "api.sock"))
	}}
	defer tr.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(ctx, method, "http://firecracker"+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	r, e := (&http.Client{Transport: tr}).Do(req)
	if e != nil {
		return errors.New("sandbox: VMM API " + path + " unavailable: " + Redact(e.Error()+" "+v.serial.String()))
	}
	defer r.Body.Close()
	io.Copy(io.Discard, io.LimitReader(r.Body, 65536))
	if r.StatusCode != 204 {
		return errors.New("sandbox: VMM API rejected operation")
	}
	return nil
}
func (v *VM) rpc(ctx context.Context, req any, event func([]byte)) (json.RawMessage, error) {
	ctx, cancel := bounded(ctx, 31*time.Minute)
	defer cancel()
	c, e := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", filepath.Join(v.Dir, "vsock.sock"))
	if e != nil {
		return nil, errors.New("sandbox: guest unavailable")
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	c.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	r := bufio.NewReader(c)
	if _, e = io.WriteString(c, "CONNECT 5000\n"); e != nil {
		return nil, errors.New("sandbox: guest handshake failed")
	}
	line, e := r.ReadString('\n')
	if e != nil || !strings.HasPrefix(line, "OK ") {
		return nil, errors.New("sandbox: guest handshake failed")
	}
	if e = json.NewEncoder(c).Encode(req); e != nil {
		return nil, errors.New("sandbox: guest request failed")
	}
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 65536), 96<<20)
	for scan.Scan() {
		var msg struct {
			Result json.RawMessage   `json:"result"`
			Error  string            `json:"error"`
			Output string            `json:"output"`
			Files  map[string]string `json:"files"`
		}
		if json.Unmarshal(scan.Bytes(), &msg) != nil {
			return nil, errors.New("sandbox: invalid guest response")
		}
		if msg.Error == "timeout" {
			return nil, context.DeadlineExceeded
		}
		if msg.Error != "" {
			phase := "request"
			switch msg.Error {
			case "warm-checkout", "warm-command", "warm-sanitize", "checkout-decode", "checkout-clone", "checkout-switch", "checkout-clean":
				phase = msg.Error
			}
			return nil, errors.New("sandbox: guest operation failed (" + phase + ")")
		}
		if len(msg.Result) > 0 {
			return msg.Result, nil
		}
		if v.onFiles != nil && len(msg.Files) > 0 {
			v.onFiles(msg.Files)
		}
		if event != nil && msg.Output != "" {
			event([]byte(msg.Output))
		}
	}
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	if end, ok := ctx.Deadline(); ok && !time.Now().Before(end) {
		return nil, context.DeadlineExceeded
	}
	var timeout net.Error
	if errors.As(scan.Err(), &timeout) && timeout.Timeout() {
		return nil, context.DeadlineExceeded
	}
	return nil, errors.New("sandbox: guest connection ended")
}
func (s Store) spawn(ctx context.Context, snapshot string, m Manifest) (*VM, error) {
	unlock, err := s.lock(ctx, ".active.lock")
	if err != nil {
		return nil, err
	}
	defer unlock()
	s.cleanStale()
	if len(activeList(s)) >= 16 {
		return nil, errors.New("sandbox: active worker ceiling (16) reached")
	}
	if e := mRecipe(m).Validate(); e != nil {
		return nil, e
	}
	if e := os.MkdirAll(filepath.Join(s.Dir, "active"), 0700); e != nil {
		return nil, errors.New("sandbox: cannot create active store")
	}
	id := ID()
	dir, e := os.MkdirTemp(runtimeScratch(ctx), "hev-"+id+"-")
	if e != nil {
		return nil, errors.New("sandbox: cannot create runtime")
	}
	v := &VM{ID: id, Dir: dir, done: make(chan error, 1)}
	fail := func() (*VM, error) {
		v.Close()
		return nil, errors.New("sandbox: cannot start Firecracker (Linux x86_64 and writable KVM required)")
	}
	v.lease, e = os.OpenFile(filepath.Join(snapshot, ".lease"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return fail()
	}
	if syscall.Flock(int(v.lease.Fd()), syscall.LOCK_SH) != nil {
		return fail()
	}
	for _, f := range []string{"rootfs.ext4", "vmlinux"} {
		if os.Symlink(filepath.Join(snapshot, f), filepath.Join(dir, f)) != nil {
			return fail()
		}
	}
	v.proc = exec.Command(filepath.Join(snapshot, "firecracker"), "--api-sock", "api.sock")
	v.proc.Dir = dir
	v.proc.Env = []string{"PATH=/usr/bin:/bin"}
	v.proc.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	// Keep a bounded diagnostic tail, redacted before returning to callers.
	v.proc.Stdout = &v.serial
	v.proc.Stderr = &v.serial
	started := make(chan error, 1)
	go func() {
		// Linux binds Pdeathsig to the creating OS thread. Keep that thread alive
		// until the VMM exits, so Go thread retirement cannot kill a healthy guest.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		err := v.proc.Start()
		started <- err
		if err == nil {
			v.done <- v.proc.Wait()
		}
	}()
	if <-started != nil {
		v.proc = nil
		return fail()
	}
	end := time.Now().Add(5 * time.Second)
	for {
		if _, e = os.Stat(filepath.Join(dir, "api.sock")); e == nil {
			break
		}
		if time.Now().After(end) {
			return fail()
		}
		select {
		case <-ctx.Done():
			return fail()
		case <-time.After(5 * time.Millisecond):
		}
	}
	v.registry = filepath.Join(s.Dir, "active", id+".json")
	record := runtimeRecord{PID: v.proc.Process.Pid, Start: processStart(v.proc.Process.Pid), Dir: dir, Snapshot: snapshot, Active: Active{ID: id, Name: id, Repo: m.Repo, Size: m.Size, State: "starting"}, Created: time.Now()}
	b, _ := json.Marshal(record)
	if os.WriteFile(filepath.Join(s.Dir, "active", id+".json"), b, 0600) != nil {
		return fail()
	}
	life, cancel := context.WithCancel(ctx)
	v.cancel = cancel
	v.life = life
	go func() { <-life.Done(); v.Close() }()
	return v, nil
}

func (v *VM) Close() error {
	v.once.Do(func() {
		if v.cancel != nil {
			v.cancel()
		}
		if v.proc != nil && v.proc.Process != nil {
			v.proc.Process.Kill()
			select {
			case <-v.done:
			case <-time.After(5 * time.Second):
				v.closeErr = errors.New("sandbox: VMM teardown deadline; runtime retained for pruning")
				return
			}
		}
		if v.lease != nil {
			syscall.Flock(int(v.lease.Fd()), syscall.LOCK_UN)
			v.lease.Close()
		}
		if os.RemoveAll(v.Dir) != nil {
			v.closeErr = errors.New("sandbox: runtime cleanup failed")
		}
		// Remove only the registration for this unpredictable runtime ID.
		// The store path is independent of caller environment changes.
		if v.registry != "" {
			os.Remove(v.registry)
		}
	})
	return v.closeErr
}
func (v *VM) boot(ctx context.Context, r Recipe) error {
	cpu, ram := r.Resources()
	ops := []struct {
		method, path string
		body         any
	}{
		{"PUT", "/machine-config", map[string]any{"vcpu_count": cpu, "mem_size_mib": ram}},
		{"PUT", "/boot-source", map[string]any{"kernel_image_path": "vmlinux", "boot_args": "console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda ro init=/init random.trust_cpu=off"}},
		{"PUT", "/drives/rootfs", map[string]any{"drive_id": "rootfs", "path_on_host": "rootfs.ext4", "is_root_device": true, "is_read_only": true}},
		{"PUT", "/vsock", map[string]any{"guest_cid": 3, "uds_path": "vsock.sock"}},
		{"PUT", "/actions", map[string]string{"action_type": "InstanceStart"}},
	}
	for _, op := range ops {
		if e := v.api(ctx, op.method, op.path, op.body); e != nil {
			return e
		}
	}
	end := time.Now().Add(30 * time.Second)
	for {
		if _, e := v.rpc(ctx, map[string]string{"op": "ping"}, nil); e == nil {
			return nil
		}
		if time.Now().After(end) {
			return errors.New("sandbox: guest readiness deadline")
		}
		select {
		case <-ctx.Done():
			return errors.New("sandbox: boot canceled")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
func (v *VM) capture(ctx context.Context, dir string) error {
	if e := v.api(ctx, "PATCH", "/vm", map[string]string{"state": "Paused"}); e != nil {
		return e
	}
	// Full snapshots contain mostly zero pages. Capture into private tmpfs, then
	// sparsify the immutable disk copy rather than writing every zero to the host
	// disk. This also keeps the API deadline independent of host disk congestion.
	memory := filepath.Join(v.Dir, "capture.memory")
	defer os.Remove(memory)
	if err := v.api(ctx, "PUT", "/snapshot/create", map[string]string{"snapshot_type": "Full", "snapshot_path": filepath.Join(dir, "state"), "mem_file_path": memory}); err != nil {
		return err
	}
	return sparseCopy(memory, filepath.Join(dir, "memory"))
}
func sparseCopy(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return errors.New("sandbox: capture memory unavailable")
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("sandbox: cannot stage snapshot memory")
	}
	defer out.Close()
	buf := make([]byte, 1<<20)
	zero := make([]byte, len(buf))
	var total int64
	for {
		n, readErr := in.Read(buf)
		if n > 0 {
			total += int64(n)
			if bytes.Equal(buf[:n], zero[:n]) {
				_, err = out.Seek(int64(n), io.SeekCurrent)
			} else {
				_, err = out.Write(buf[:n])
			}
			if err != nil {
				return errors.New("sandbox: cannot write snapshot memory")
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return errors.New("sandbox: cannot read snapshot memory")
		}
	}
	if out.Truncate(total) != nil || out.Sync() != nil {
		return errors.New("sandbox: cannot sync snapshot memory")
	}
	return nil
}

func linkArtifacts(from, to string) error {
	for _, name := range []string{"rootfs.ext4", "vmlinux", "firecracker"} {
		src, dst := filepath.Join(from, name), filepath.Join(to, name)
		if err := os.Link(src, dst); err == nil {
			continue
		} else if !errors.Is(err, syscall.EXDEV) {
			return errors.New("sandbox: cannot retain image artifacts")
		}
		if name == "rootfs.ext4" {
			if err := sparseCopy(src, dst); err != nil {
				return err
			}
			continue
		}
		in, err := os.Open(src)
		if err != nil {
			return errors.New("sandbox: image unavailable")
		}
		st, err := in.Stat()
		if err != nil || st.Size() > 2<<30 {
			in.Close()
			return errors.New("sandbox: image exceeds size limit")
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, st.Mode().Perm())
		if err != nil {
			in.Close()
			return errors.New("sandbox: cannot stage image")
		}
		_, err = io.Copy(out, in)
		in.Close()
		if err == nil {
			err = out.Sync()
		}
		ce := out.Close()
		if err != nil || ce != nil {
			return errors.New("sandbox: image copy failed")
		}
	}
	return nil
}

func (s Store) Build(ctx context.Context, profile string) error {
	binary, err := os.Executable()
	if err != nil {
		return errors.New("sandbox: cannot locate static hev binary")
	}
	imageELF, err := elf.Open(binary)
	if err != nil {
		return errors.New("sandbox: Linux ELF binary required")
	}
	dynamic := false
	for _, p := range imageELF.Progs {
		if p.Type == elf.PT_INTERP {
			dynamic = true
		}
	}
	machine := imageELF.Machine
	imageELF.Close()
	if dynamic || machine != elf.EM_X86_64 {
		return errors.New("sandbox: build requires a static Linux amd64 hev binary (CGO_ENABLED=0 go build ./cmd/hev)")
	}
	if Component(profile) != nil {
		return errors.New("sandbox: invalid profile")
	}
	if f, e := os.OpenFile("/dev/kvm", os.O_RDWR, 0); e != nil {
		return errors.New("sandbox: writable /dev/kvm required")
	} else {
		f.Close()
	}
	scratch, e := os.MkdirTemp("", "hev-sandbox-build-")
	if e != nil {
		return errors.New("sandbox: build staging failed")
	}
	defer os.RemoveAll(scratch)
	for _, f := range []string{"build.sh", "guest.py", "init.sh"} {
		b, _ := assets.ReadFile("assets/" + f)
		if os.WriteFile(filepath.Join(scratch, f), b, 0600) != nil {
			return errors.New("sandbox: stage recipe failed")
		}
	}
	ctx, cancel := bounded(ctx, 12*time.Minute)
	defer cancel()
	image := filepath.Join(scratch, "image")
	cmd := exec.CommandContext(ctx, "bash", filepath.Join(scratch, "build.sh"), image, scratch)
	// Never pass provider credentials, SSH agent sockets or operator config to builds.
	home := filepath.Join(scratch, "home")
	os.Mkdir(home, 0700)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "HEV_SANDBOX_BINARY=" + binary}
	// Rootless Docker is selected without copying ~/.docker configuration.
	dockerHost := os.Getenv("DOCKER_HOST")
	if dockerHost == "" {
		sock := filepath.Join("/run/user", strconv.Itoa(os.Getuid()), "docker.sock")
		if _, err := os.Stat(sock); err == nil {
			dockerHost = "unix://" + sock
		}
	}
	if dockerHost != "" {
		if !strings.HasPrefix(dockerHost, "unix://") {
			return errors.New("sandbox: build requires a local Unix Docker endpoint")
		}
		cmd.Env = append(cmd.Env, "DOCKER_HOST="+dockerHost)
	}
	// Reuse only artifacts from a validated, immutable generation; the shell
	// verifies both pinned hashes again before using them.
	slot, _ := s.slot("", "", profile)
	if target, err := os.Readlink(filepath.Join(slot, "current-small")); err == nil && Component(target) == nil {
		cmd.Env = append(cmd.Env, "HEV_SANDBOX_PINNED_FROM="+filepath.Join(slot, target))
	}
	var buildLog cappedLog
	cmd.Stdout = &buildLog
	cmd.Stderr = &buildLog
	if e = cmd.Run(); e != nil {
		return errors.New("sandbox: pinned image build failed: " + Redact(buildLog.String()))
	}
	localImage := filepath.Join(s.Dir, ".image-"+ID())
	if os.MkdirAll(localImage, 0700) != nil {
		return errors.New("sandbox: cannot stage image store")
	}
	defer os.RemoveAll(localImage)
	if err := linkArtifacts(image, localImage); err != nil {
		return err
	}
	// All sizes have independent vmstate; Firecracker cannot resize a restored VM.
	for _, size := range []string{"small", "large", "standard"} {
		m := Manifest{Profile: profile, Size: size}
		r := Defaults()
		r.Size = size
		pointer := "current"
		if size != "standard" {
			pointer = "current-" + size
		}
		_, e = s.publish(m, pointer, func(stage string) (captureErr error) {
			if e := linkArtifacts(localImage, stage); e != nil {
				return e
			}
			v, e := s.spawn(ctx, stage, m)
			if e != nil {
				return e
			}
			defer func() {
				if closeErr := v.Close(); closeErr != nil {
					captureErr = closeErr
				}
			}()
			if e = v.boot(ctx, r); e != nil {
				return e
			}
			return v.capture(ctx, stage)
		})
		if e != nil {
			return e
		}
	}
	return nil
}
func (s Store) resolveSize(repo, base, profile, size string) (string, error) {
	p, e := s.Resolve(repo, base, profile)
	if e != nil {
		return "", e
	}
	b, e := os.ReadFile(filepath.Join(p, "manifest.json"))
	if e != nil {
		return "", errors.New("sandbox: manifest unavailable")
	}
	var m Manifest
	json.Unmarshal(b, &m)
	if m.Size == size {
		return p, nil
	}
	if repo != "" && m.Repo != "" {
		return s.resolveSize("", "", profile, size)
	}
	slot, _ := s.slot("", "", profile)
	name := "current-" + size
	if size == "standard" {
		name = "current"
	}
	target, e := os.Readlink(filepath.Join(slot, name))
	if e != nil || Component(target) != nil {
		return "", errors.New("sandbox: requested size snapshot unavailable")
	}
	resolved := filepath.Join(slot, target)
	raw, err := os.ReadFile(filepath.Join(resolved, "manifest.json"))
	var check Manifest
	if err != nil || json.Unmarshal(raw, &check) != nil || check.Version != 1 || check.Size != size || check.Profile != profile || check.Repo != "" || check.Base != "" {
		return "", errors.New("sandbox: requested size snapshot invalid")
	}
	return resolved, nil
}
func (s Store) Restore(ctx context.Context, repo, base, profile string, r Recipe) (*VM, time.Duration, error) {
	if e := r.Validate(); e != nil {
		return nil, 0, e
	}
	remote, err := s.RemoteSync()
	if err != nil {
		return nil, 0, err
	}
	return s.restoreWithSync(ctx, repo, base, profile, r, remote)
}

// restoreWithSync is the same restore path with an explicit remote, allowing
// protocol tests to exercise pull-on-miss without AWS or KVM.
func (s Store) restoreWithSync(ctx context.Context, repo, base, profile string, r Recipe, remote Sync) (*VM, time.Duration, error) {
	if e := r.Validate(); e != nil {
		return nil, 0, e
	}
	// Download outside the prune lock: each snapshot has its own bounded file
	// lock and a second existence check after acquiring it.
	if _, err := remote.ResolveSnapshot(ctx, SnapshotRef{Repo: repo, Base: base, Profile: profile, Size: r.Size}); err != nil {
		return nil, 0, err
	}
	unlock, err := s.lock(ctx, ".prune.lock")
	if err != nil {
		return nil, 0, err
	}
	defer unlock()
	local := remote
	local.Config.Bucket = ""
	p, e := local.ResolveSnapshot(ctx, SnapshotRef{Repo: repo, Base: base, Profile: profile, Size: r.Size})
	if e != nil {
		return nil, 0, e
	}
	b, _ := os.ReadFile(filepath.Join(p, "manifest.json"))
	var m Manifest
	if json.Unmarshal(b, &m) != nil {
		return nil, 0, errors.New("sandbox: invalid manifest")
	}
	start := time.Now()
	v, e := s.spawn(ctx, p, m)
	if e != nil {
		return nil, 0, e
	}
	fail := func(e error) (*VM, time.Duration, error) {
		if closeErr := v.Close(); closeErr != nil {
			return nil, 0, closeErr
		}
		return nil, 0, e
	}
	if e = v.api(ctx, "PUT", "/snapshot/load", map[string]any{"snapshot_path": filepath.Join(p, "state"), "mem_backend": map[string]string{"backend_type": "File", "backend_path": filepath.Join(p, "memory")}, "resume_vm": false}); e != nil {
		return fail(e)
	}
	if e = v.api(ctx, "PATCH", "/vm", map[string]string{"state": "Resumed"}); e != nil {
		return fail(e)
	}
	entropy := make([]byte, 64)
	if _, e = rand.Read(entropy); e != nil {
		return fail(errors.New("sandbox: entropy unavailable"))
	}
	if _, e = v.rpc(ctx, map[string]any{"op": "activate", "identity": v.ID, "epoch": float64(time.Now().UnixNano()) / 1e9, "entropy": base64.StdEncoding.EncodeToString(entropy), "network": r.Network}, nil); e != nil {
		return fail(e)
	}
	var rec runtimeRecord
	b, _ = os.ReadFile(v.registry)
	json.Unmarshal(b, &rec)
	rec.Active.State = "running"
	if repo != "" {
		rec.Active.Repo = repo
	}
	b, _ = json.Marshal(rec)
	os.WriteFile(v.registry, b, 0600)
	if r.Network == "egress" {
		go v.proxy(v.life)
	}
	return v, time.Since(start), nil
}

// Warm never activates a daemon or receives runtime credentials. Repository
// input is a bounded Git bundle, not a host directory/configuration mount.
func (s Store) Warm(ctx context.Context, repo, base, profile, dir string) error {
	if _, e := RepoKey(repo); e != nil {
		return e
	}
	if Component(base) != nil {
		return errors.New("sandbox: invalid base")
	}
	r, e := LoadRecipe(dir)
	if e != nil {
		return e
	}
	ctx, cancel := bounded(ctx, r.Timeout())
	defer cancel()
	if e := auditRepo(ctx, dir, base); e != nil {
		return e
	}
	bundle, e := Bundle(ctx, dir, base)
	if e != nil {
		return e
	}
	p, e := s.resolveSize("", "", profile, r.Size)
	if e != nil {
		return e
	}
	m := Manifest{Repo: repo, Base: base, Profile: profile, Size: r.Size}
	_, e = s.Publish(m, func(stage string) (captureErr error) {
		if e := linkArtifacts(p, stage); e != nil {
			return e
		}
		v, e := s.spawn(ctx, stage, m)
		if e != nil {
			return e
		}
		defer func() {
			if closeErr := v.Close(); closeErr != nil {
				captureErr = closeErr
			}
		}()
		if e = v.api(ctx, "PUT", "/snapshot/load", map[string]any{"snapshot_path": filepath.Join(p, "state"), "mem_backend": map[string]string{"backend_type": "File", "backend_path": filepath.Join(p, "memory")}, "resume_vm": true}); e != nil {
			return e
		}
		// The warm phase is deliberately offline; fetching dependency caches requires
		// the same explicit egress proxy but never a credential-bearing activation.
		if r.Network == "egress" {
			go v.proxy(v.life)
		}
		if _, e = v.rpc(ctx, map[string]any{"op": "warm", "bundle": bundle, "base": base, "command": r.WarmCmd, "timeout": int(r.Timeout().Seconds()), "network": r.Network}, nil); e != nil {
			return e
		}
		return v.capture(ctx, stage)
	})
	return e
}
func Bundle(ctx context.Context, dir, base string) (string, error) {
	if Component(base) != nil {
		return "", errors.New("sandbox: invalid base")
	}
	f, e := os.CreateTemp("", "hev-bundle-")
	if e != nil {
		return "", errors.New("sandbox: bundle staging failed")
	}
	path := f.Name()
	f.Close()
	os.Remove(path)
	defer os.Remove(path)
	ctx, cancel := bounded(ctx, 30*time.Second)
	defer cancel()
	ref := base
	if len(base) == 40 {
		verify := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD")
		head, err := verify.Output()
		if err != nil || strings.TrimSpace(string(head)) != base {
			return "", errors.New("sandbox: admitted revision is not HEAD")
		}
		ref = "HEAD"
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "bundle", "create", path, ref)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if cmd.Run() != nil {
		return "", errors.New("sandbox: cannot bundle repository base")
	}
	st, e := os.Stat(path)
	if e != nil || st.Size() > 48<<20 {
		return "", errors.New("sandbox: repository bundle exceeds 48 MiB limit")
	}
	b, e := os.ReadFile(path)
	if e != nil {
		return "", errors.New("sandbox: cannot read bundle")
	}
	return base64.StdEncoding.EncodeToString(b), nil
}
func (v *VM) Run(ctx context.Context, q RunRequest, output func([]byte)) (RunResult, error) {
	v.onFiles = q.OnFiles
	defer func() { v.onFiles = nil }()
	var r RunResult
	if q.Timeout <= 0 || q.Timeout > 1800 {
		return r, errors.New("sandbox: task timeout must be 1..1800 seconds")
	}
	if q.Env == nil {
		q.Env = map[string]string{}
	}
	b, e := v.rpc(ctx, map[string]any{"op": "run", "request": q}, output)
	if e == nil && json.Unmarshal(b, &r) != nil {
		e = errors.New("sandbox: invalid task result")
	}
	return r, e
}
func (v *VM) Checkout(ctx context.Context, bundle, base string) error {
	_, e := v.rpc(ctx, map[string]any{"op": "checkout", "bundle": bundle, "base": base}, nil)
	return e
}

type cappedLog struct {
	mu   sync.Mutex
	data []byte
}

func (b *cappedLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	b.data = append(b.data, p...)
	if len(b.data) > 4096 {
		b.data = b.data[len(b.data)-4096:]
	}
	return n, nil
}
func (b *cappedLog) String() string { b.mu.Lock(); defer b.mu.Unlock(); return string(b.data) }

// The runner chooses its scratch root without mutating process-wide TMPDIR.
type runtimeScratchKey struct{}

func runtimeScratch(ctx context.Context) string {
	dir, _ := ctx.Value(runtimeScratchKey{}).(string)
	return dir
}
