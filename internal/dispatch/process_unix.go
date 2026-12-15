//go:build !windows

package dispatch

import (
	"context"
	"errors"
	"fmt"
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

var errProcessExited = errors.New("process exited")

var (
	unixKillProbe     = syscall.Kill
	linuxReadProcStat = func(pid int) ([]byte, error) {
		return os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	}
	psLstartOutput = func(ctx context.Context, pid int) ([]byte, error) {
		cmd := helperCommand(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "lstart=")
		cmd.Env = utcLocaleEnv(cmd.Env)
		return cmd.Output()
	}
)

// isUnixProcessGoneError reports whether err carries the explicit sentinel
// confirming a process is positively gone (verified absent via kill(pid, 0) ==
// ESRCH or confirmed zombie state). Raw syscall errnos (ESRCH, ENOENT, EIO,
// EPERM) and os.ErrNotExist never qualify on their own.
func isUnixProcessGoneError(err error) bool {
	return errors.Is(err, errProcessExited)
}

func setupChild(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
func killTree(c *exec.Cmd) {
	if c.Process != nil {
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	}
}

type pidRecord struct {
	PID     int    `json:"pid"`
	Created string `json:"created"`
}

// Include the kernel start identity: a recycled PID never grants kill authority.
func processIdentity(pid int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return processIdentityContext(ctx, pid)
}

func utcLocaleEnv(env []string) []string {
	out := make([]string, 0, len(env)+3)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		switch {
		case strings.EqualFold(key, "TZ"),
			strings.EqualFold(key, "LC_ALL"),
			strings.EqualFold(key, "LC_TIME"),
			strings.EqualFold(key, "LANG"):
			continue
		}
		out = append(out, entry)
	}
	return append(out, "LC_ALL=C", "LANG=C", "TZ=UTC")
}

func psTaggedUTCIdentityContext(ctx context.Context, pid int) (string, error) {
	if !validProcessPID(pid) {
		return "", fmt.Errorf("out-of-range PID %d", pid)
	}
	out, err := psLstartOutput(ctx, pid)
	if err != nil {
		if ctx.Err() == nil && errors.Is(probeProcessSignalZero(pid), syscall.ESRCH) {
			return "", errProcessExited
		}
		return "", fmt.Errorf("ps lstart query for pid %d failed: %s", pid, err.Error())
	}
	raw := strings.TrimSpace(string(out))
	if raw == "" {
		if errors.Is(probeProcessSignalZero(pid), syscall.ESRCH) {
			return "", errProcessExited
		}
		return "", fmt.Errorf("ps lstart returned empty output while pid %d is still present", pid)
	}
	tUTC, _, ok := parseCanonicalLstartProcessCreatedToken(raw)
	if !ok {
		return "", fmt.Errorf("noncanonical UTC ps lstart %q", raw)
	}
	identity, ok := formatTaggedUTCProcessIdentitySec(tUTC)
	if !ok {
		return "", fmt.Errorf("invalid UTC ps lstart %q", raw)
	}
	return identity, nil
}

func processIdentityContext(ctx context.Context, pid int) (string, error) {
	if !validProcessPID(pid) {
		return "", fmt.Errorf("out-of-range PID %d", pid)
	}
	if processIdentityGOOS == "linux" {
		identity, alive, err := linuxProcessStat(pid)
		if err != nil {
			return "", err
		}
		if !alive {
			return "", errProcessExited
		}
		return identity, nil
	}
	if darwinKernelNative && processIdentityGOOS == "darwin" {
		identity, alive, err := darwinKernelProcessStat(pid)
		if err != nil {
			return "", err
		}
		if !alive {
			return "", errProcessExited
		}
		return identity, nil
	}
	if runtime.GOOS == "linux" {
		_, alive, err := linuxProcessStat(pid)
		if err != nil {
			return "", err
		}
		if !alive {
			return "", errProcessExited
		}
	}
	return psTaggedUTCIdentityContext(ctx, pid)
}

func linuxProcessStat(pid int) (identity string, alive bool, err error) {
	if !validProcessPID(pid) {
		return "", false, fmt.Errorf("out-of-range Linux PID %d", pid)
	}
	data, err := linuxReadProcStat(pid)
	if err != nil {
		if errors.Is(probeProcessSignalZero(pid), syscall.ESRCH) {
			return "", false, errProcessExited
		}
		return "", false, fmt.Errorf("linux /proc/%d/stat query failed: %s", pid, err.Error())
	}
	raw := string(data)
	closeIdx := strings.LastIndexByte(raw, ')')
	if closeIdx < 0 {
		return "", false, fmt.Errorf("invalid process stat for pid %d", pid)
	}
	fields := strings.Fields(raw[closeIdx+1:])
	if len(fields) < 20 || !validDecimalProcessCreatedToken(fields[19]) {
		return "", false, fmt.Errorf("invalid process stat for pid %d", pid)
	}
	return fields[19], fields[0] != "Z" && fields[0] != "X", nil
}
func writeProcessRecord(path string, pid int) error {
	identity, err := processIdentity(pid)
	if err != nil {
		return err
	}
	return WriteJSON(path, pidRecord{PID: pid, Created: identity})
}
func liveProcessRecord(path string) (pidRecord, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return liveProcessRecordContext(ctx, path)
}

func liveProcessRecordContext(ctx context.Context, path string) (pidRecord, bool) {
	var p pidRecord
	if readJSON(path, &p) != nil || !validProcessPID(p.PID) || !isAuthoritativeProcessCreatedToken(p.Created) {
		return p, false
	}
	identity, err := processIdentityContext(ctx, p.PID)
	return p, err == nil && isAuthoritativeProcessCreatedToken(identity) && processCreatedTokensEqual(identity, p.Created) && probeProcessSignalZero(p.PID) == nil
}

func processRecordLive(path string) bool {
	_, live := liveProcessRecord(path)
	return live
}

func processRecordLiveContext(ctx context.Context, path string) bool {
	_, live := liveProcessRecordContext(ctx, path)
	return live
}

func writePID(dir string) error {
	unlock, err := lockDirectory(dir)
	if err != nil {
		return err
	}
	defer unlock()
	path := filepath.Join(dir, "supervisor.json")
	var p pidRecord
	if readJSON(path, &p) == nil && p.PID == os.Getpid() && processRecordLive(path) {
		return nil
	}
	return writeProcessRecord(path, os.Getpid())
}
func terminationSignals() []os.Signal {
	return []os.Signal{syscall.SIGINT, syscall.SIGHUP, syscall.SIGTERM}
}
func recordHarness(dir string, c *exec.Cmd) error {
	if processIdentityGOOS == "linux" {
		// Until Wait reaps our child, its PID and start identity are still
		// available even if it already exited. Let Wait report its result.
		pid := c.Process.Pid
		identity, _, err := linuxProcessStat(pid)
		if err != nil {
			return err
		}
		return WriteJSON(filepath.Join(dir, "harness.json"), pidRecord{PID: pid, Created: identity})
	}
	if darwinKernelNative && processIdentityGOOS == "darwin" {
		pid := c.Process.Pid
		identity, _, err := darwinKernelProcessStat(pid)
		if err != nil {
			return err
		}
		return WriteJSON(filepath.Join(dir, "harness.json"), pidRecord{PID: pid, Created: identity})
	}
	return writeProcessRecord(filepath.Join(dir, "harness.json"), c.Process.Pid)
}
func stopHarness(dir string) error {
	path := filepath.Join(dir, "harness.json")
	p, live := liveProcessRecord(path)
	if !live || !validProcessPID(p.PID) {
		return nil
	}
	err := syscall.Kill(-p.PID, syscall.SIGKILL)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

func liveNames() (map[string]bool, error) {
	root := Root()
	names := map[string]bool{}
	dirs, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return names, nil
	}
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		if dir.IsDir() && !orchestratorStateDir(dir.Name()) && supervisorLive(filepath.Join(root, dir.Name())) {
			names[dir.Name()] = true
		}
	}
	return names, nil
}

func launch(dir, name string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	env, err := launchEnvironment(dir)
	if err != nil {
		return err
	}
	c := exec.Command(exe, "dispatch", "supervise", "--", name)
	c.Dir = filepath.Join(dir, "wt")
	c.Env = append(childEnvironment(""), env...)
	return startDetachedSupervisor(c, dir)
}

func startDetachedSupervisor(c *exec.Cmd, dir string) error {
	// Serialize publishing the record with the child's own registration.
	unlock, err := lockDirectory(dir)
	if err != nil {
		return err
	}
	defer unlock()
	log, err := os.OpenFile(filepath.Join(dir, "supervisor.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	c.Stdout, c.Stderr = log, log
	// Nil stdin connects to /dev/null.
	if err := c.Start(); err != nil {
		return err
	}
	if err := writeProcessRecord(filepath.Join(dir, "supervisor.json"), c.Process.Pid); err != nil {
		_ = c.Process.Kill()
		_ = c.Wait()
		return err
	}
	go func() { _ = c.Wait() }()
	return nil
}

func lockRoot() (func(), error) { return lockDirectory(Root()) }

func lockDirectory(dir string) (func(), error) {
	f, e := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); e != nil {
		f.Close()
		return nil, e
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}
func WindowsLaunch(exe, name string) []string {
	return []string{exe, "dispatch", "supervise", "--", name}
}

func startChild(c *exec.Cmd) (func(), error) {
	if e := c.Start(); e != nil {
		return nil, e
	}
	return func() { killTree(c) }, nil
}

func configureHarnessCommandLine(c *exec.Cmd) {}

func notificationSessionExists(name string) bool {
	return ValidName(name) && supervisorLive(filepath.Join(Root(), name))
}

// signalProcessGroup sends SIGKILL to a process group. Tests replace it to
// check that the group is still owned when signalled.
var signalProcessGroup = func(pgid int) error { return syscall.Kill(-pgid, syscall.SIGKILL) }

// startSourceChild runs a plugin in a process group so cancellation and
// cleanup reach grandchildren that inherited its pipes. Wait reaps the plugin,
// after which its PID may be reused, so the plugin cannot name the group.
// Instead an owned holder process leads it and is reaped only after the final
// group kill: every signal targets a group number that is still reserved.
func startSourceChild(c *exec.Cmd, cmdline string) (func(), error) {
	if cmdline != "" {
		return nil, fmt.Errorf("batch exec commands require Windows")
	}
	h, e := startGroupHolder()
	if e != nil {
		return nil, e
	}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: h.cmd.Process.Pid}
	c.Cancel = func() error { h.kill(); return nil }
	if e := c.Start(); e != nil {
		h.release()
		return nil, e
	}
	return h.release, nil
}

// groupHolder leads a process group and keeps its number reserved until
// release. Its stdin is a pipe only this process writes, so the holder exits
// on EOF if this process dies, and never holds the plugin's output pipes.
type groupHolder struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	keep   *os.File
	reaped bool
}

func startGroupHolder() (*groupHolder, error) {
	r, w, e := os.Pipe()
	if e != nil {
		return nil, e
	}
	defer r.Close()
	c := exec.Command("/bin/sh", "-c", "read _")
	c.Stdin = r
	c.Env = []string{}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if e = c.Start(); e != nil {
		w.Close()
		return nil, e
	}
	return &groupHolder{cmd: c, keep: w}, nil
}

// kill signals the group unless release has already reaped the holder.
func (h *groupHolder) kill() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.reaped {
		_ = signalProcessGroup(h.cmd.Process.Pid)
	}
}

// release makes the final group kill, then reaps the holder.
func (h *groupHolder) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reaped {
		return
	}
	_ = signalProcessGroup(h.cmd.Process.Pid)
	_ = h.keep.Close()
	_ = h.cmd.Wait()
	h.reaped = true
}

// processRecordMayBeLive is processRecordLive, except any process whose
// identity is ambiguous (another user's EPERM, unexpected query error,
// same-second mixed-precision UTC, or an unzoned legacy civil-time token on a
// still-present PID) also counts: unknown is not gone.
func processRecordMayBeLive(path string) bool {
	state, _, _ := inspectProcessRecord(path)
	return state == processRecordLiveNow || state == processRecordAmbiguous
}

// processPIDMayBeLive reports whether pid is a valid positive 32-bit PID whose
// process is currently present and non-zombie in the kernel. It never grants
// signal authority.
func processPIDMayBeLive(pid int) bool {
	if !validProcessPID(pid) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := processIdentityContext(ctx, pid)
	if err != nil {
		return !isUnixProcessGoneError(err) && !errors.Is(probeProcessSignalZero(pid), syscall.ESRCH)
	}
	return !errors.Is(probeProcessSignalZero(pid), syscall.ESRCH)
}

func currentProcessIdentity() (int, string, error) {
	pid := os.Getpid()
	id, err := processIdentity(pid)
	if err != nil {
		return 0, "", err
	}
	canon, ok := canonicalProcessCreatedToken(id)
	if !ok || !isAuthoritativeProcessCreatedToken(canon) {
		return 0, "", fmt.Errorf("noncanonical current process identity %q", id)
	}
	return pid, canon, nil
}

func inspectProcessIdentity(pid int, createdToken string) processRecordState {
	createdCanon, ok := canonicalProcessCreatedToken(createdToken)
	if !validProcessPID(pid) || !ok {
		return processRecordMalformed
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	identity, err := processIdentityContext(ctx, pid)
	if err != nil {
		if isUnixProcessGoneError(err) {
			return processRecordDead
		}
		return processRecordAmbiguous
	}
	switch classifyObservedProcessIdentity(identity, createdCanon) {
	case processRecordMalformed:
		return processRecordMalformed
	case processRecordDead:
		return processRecordDead
	case processRecordAmbiguous:
		if kerr := probeProcessSignalZero(pid); errors.Is(kerr, syscall.ESRCH) {
			return processRecordDead
		}
		return processRecordAmbiguous
	case processRecordLiveNow:
		kerr := probeProcessSignalZero(pid)
		if kerr == nil {
			return processRecordLiveNow
		}
		if errors.Is(kerr, syscall.ESRCH) {
			return processRecordDead
		}
		return processRecordAmbiguous
	default:
		return processRecordAmbiguous
	}
}

func childTerminatedByShutdownSignal(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	ee, ok := err.(*exec.ExitError)
	if !ok {
		return "", false
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		sig := ws.Signal()
		if sig == syscall.SIGTERM || sig == syscall.SIGHUP {
			return sig.String(), true
		}
	}
	switch ee.ExitCode() {
	case 129:
		return syscall.SIGHUP.String(), true
	case 143:
		return syscall.SIGTERM.String(), true
	}
	return "", false
}
