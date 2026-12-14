package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func setupChild(c *exec.Cmd) {}
func killTree(c *exec.Cmd) {
	if c.Process != nil {
		_ = helperExec("taskkill", "/PID", strconv.Itoa(c.Process.Pid), "/T", "/F").Run()
	}
}

type pidRecord struct {
	PID     int    `json:"pid"`
	Created uint64 `json:"created"`
}

// Process probes and detached launches are replaced in tests.
var created = processCreated
var launch = launchSupervisor

var errWindowsProcessExited = errors.New("process exited")

func isWindowsProcessGoneError(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER) ||
		errors.Is(err, errWindowsProcessExited)
}

func processCreated(pid int) (uint64, error) {
	if !validProcessPID(pid) {
		return 0, fmt.Errorf("out-of-range Windows PID %d", pid)
	}
	h, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if e != nil {
		return 0, e
	}
	defer windows.CloseHandle(h)
	var exit uint32
	if e = windows.GetExitCodeProcess(h, &exit); e != nil {
		return 0, e
	}
	if exit != 259 {
		return 0, errWindowsProcessExited
	}
	var a, b, c, d windows.Filetime
	e = windows.GetProcessTimes(h, &a, &b, &c, &d)
	if e != nil {
		return 0, e
	}
	ts := uint64(a.HighDateTime)<<32 | uint64(a.LowDateTime)
	if ts == 0 {
		return 0, fmt.Errorf("process creation time unavailable")
	}
	return ts, nil
}
func writeProcessRecord(path string, pid int) error {
	t, e := created(pid)
	if e != nil {
		return e
	}
	return WriteJSON(path, pidRecord{pid, t})
}
func writePID(dir string) error {
	return writeProcessRecord(filepath.Join(dir, "supervisor.json"), os.Getpid())
}
func processRecordLiveContext(_ context.Context, path string) bool { return processRecordLive(path) }

func processRecordLive(path string) bool {
	var p pidRecord
	if readJSON(path, &p) != nil || !validProcessPID(p.PID) || p.Created == 0 {
		return false
	}
	t, e := created(p.PID)
	return e == nil && t > 0 && t == p.Created
}
func terminationSignals() []os.Signal { return []os.Signal{os.Interrupt, syscall.SIGTERM} }
func recordHarness(dir string, c *exec.Cmd) error {
	return writeProcessRecord(filepath.Join(dir, "harness.json"), c.Process.Pid)
}
func stopHarness(dir string) error {
	path := filepath.Join(dir, "harness.json")
	if !processRecordLive(path) {
		return nil
	}
	var p pidRecord
	if readJSON(path, &p) != nil || !validProcessPID(p.PID) {
		return nil
	}
	return helperExec("taskkill", "/PID", strconv.Itoa(p.PID), "/T", "/F").Run()
}
func liveNames() (map[string]bool, error) {
	m := map[string]bool{}
	dirs, e := os.ReadDir(Root())
	if os.IsNotExist(e) {
		return m, nil
	}
	if e != nil {
		return nil, e
	}
	for _, d := range dirs {
		var p pidRecord
		if orchestratorStateDir(d.Name()) {
			continue
		}
		if readJSON(filepath.Join(Root(), d.Name(), "supervisor.json"), &p) == nil {
			if t, e := created(p.PID); e == nil && t == p.Created {
				m[d.Name()] = true
			}
		}
	}
	return m, nil
}
func WindowsLaunch(exe, name string) []string {
	return []string{exe, "dispatch", "supervise", "--", name}
}

// launchSupervisor starts a run's supervisor through its own scheduled task,
// outside the launching console and job: an SSH session's, or the job an
// orchestrator round's harness runs in.
func launchSupervisor(dir, name string) error {
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	// Started by its task, the supervisor must adopt the launch file.
	args := []string{"dispatch", "supervise", scheduledFlag, "--", name}
	t, e := newSupervisorTask(runTaskName(name), exe, args, dir, childEnvironment(""))
	if e != nil {
		return e
	}
	t.Log = filepath.Join(dir, "supervisor.log")
	return startSupervisorTask(supervisorTasks, t, supervisorConfirmWait)
}
func lockRoot() (func(), error) { return lockDirectory(Root()) }

func lockDirectory(dir string) (func(), error) {
	p := filepath.Join(dir, ".lockdir")
	for i := 0; i < 300; i++ {
		if e := os.Mkdir(p, 0700); e == nil {
			return func() { _ = os.Remove(p) }, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, fmt.Errorf("admission lock busy; inspect %s", p)
}

// A job retains the complete descendant tree even after its root exits.
func startChild(c *exec.Cmd) (func(), error) { return startJobChild(c, "") }

// startSourceChild runs a plugin inside a kill-on-close job. Cancellation
// closes the job, which terminates grandchildren that inherited its pipes.
func startSourceChild(c *exec.Cmd, cmdline string) (func(), error) {
	var mu sync.Mutex
	var closeJob func()
	c.Cancel = func() error {
		mu.Lock()
		f := closeJob
		mu.Unlock()
		if f != nil {
			f()
		}
		return c.Process.Kill()
	}
	cleanup, e := startJobChild(c, cmdline)
	if e != nil {
		return nil, e
	}
	mu.Lock()
	closeJob = cleanup
	mu.Unlock()
	return cleanup, nil
}

func startJobChild(c *exec.Cmd, cmdline string) (func(), error) {
	job, e := windows.CreateJobObject(nil, nil)
	if e != nil {
		return nil, e
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, e = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); e != nil {
		windows.CloseHandle(job)
		return nil, e
	}
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windowsHarnessFlags()}
	configureHarnessCommandLine(c)
	if cmdline != "" {
		c.SysProcAttr.CmdLine = cmdline
	}
	if e = c.Start(); e != nil {
		windows.CloseHandle(job)
		return nil, e
	}
	p, e := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(c.Process.Pid))
	if e == nil {
		e = windows.AssignProcessToJobObject(job, p)
		if e == nil {
			e = resumePrimaryThread(uint32(c.Process.Pid))
		}
		windows.CloseHandle(p)
	}
	if e != nil {
		killTree(c)
		_ = c.Wait()
		windows.CloseHandle(job)
		return nil, e
	}
	var once sync.Once
	return func() { once.Do(func() { _ = windows.CloseHandle(job) }) }, nil
}

// The primary thread is the only thread in a newly created suspended process.
func resumePrimaryThread(pid uint32) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(thread)
		_, err = windows.ResumeThread(thread)
		return err
	}
	return fmt.Errorf("suspended primary thread not found: %w", err)
}

func windowsHarnessFlags() uint32 { return windows.CREATE_SUSPENDED }

func configureHarnessCommandLine(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.CmdLine = windows.ComposeCommandLine(c.Args)
}

func notificationSessionExists(name string) bool { return false }

// processRecordMayBeLive is processRecordLive, except a hev process Windows
// will not let this token query (another logon's, or a higher integrity
// level's) also counts: unknown is not gone. A recorded process that has
// exited is gone, and so is one whose PID now names a different process:
// a different creation time, or, when that cannot be read, a different
// executable in the process snapshot (which needs no access to the process),
// as when Windows has reused the PID for a service.
func processRecordMayBeLive(path string) bool {
	var p pidRecord
	if readJSON(path, &p) != nil || !validProcessPID(p.PID) || p.Created == 0 {
		return false
	}
	t, e := created(p.PID)
	if e == nil {
		return t > 0 && t == p.Created
	}
	if isWindowsProcessGoneError(e) {
		return false
	}
	if !errors.Is(e, windows.ERROR_ACCESS_DENIED) {
		return true
	}
	image, e := processImage(p.PID)
	if errors.Is(e, os.ErrNotExist) {
		return false
	}
	return e != nil || hevImage(image)
}

// processPIDMayBeLive reports whether pid is a valid positive 32-bit PID whose
// process is currently running or cannot be proven exited on Windows. It never
// grants termination authority.
func processPIDMayBeLive(pid int) bool {
	if !validProcessPID(pid) {
		return false
	}
	_, e := created(pid)
	if e == nil {
		return true
	}
	if isWindowsProcessGoneError(e) {
		return false
	}
	if !errors.Is(e, windows.ERROR_ACCESS_DENIED) {
		return true
	}
	image, ie := processImage(pid)
	if errors.Is(ie, os.ErrNotExist) {
		return false
	}
	return ie != nil || hevImage(image)
}

// processImage is replaced in tests, which must not read the process table.
var processImage = snapshotProcessImage

// snapshotProcessImage names pid's executable from a process snapshot.
func snapshotProcessImage(pid int) (string, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(snap)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		if int(entry.ProcessID) == pid {
			return windows.UTF16ToString(entry.ExeFile[:]), nil
		}
	}
	if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return "", os.ErrNotExist
	}
	return "", err
}

// hevImage is true for hev's own executable name, installed or as running.
func hevImage(image string) bool {
	if strings.EqualFold(image, "hev.exe") {
		return true
	}
	self, err := os.Executable()
	return err == nil && strings.EqualFold(image, filepath.Base(self))
}

func currentProcessIdentity() (int, string, error) {
	pid := os.Getpid()
	t, err := created(pid)
	if err != nil || t == 0 {
		return 0, "", fmt.Errorf("current process identity unavailable: %w", err)
	}
	return pid, strconv.FormatUint(t, 10), nil
}

func inspectProcessIdentity(pid int, createdToken string) processRecordState {
	want, ok := parseDecimalProcessCreatedToken(createdToken)
	if !validProcessPID(pid) || !ok {
		return processRecordMalformed
	}
	t, e := created(pid)
	if e == nil {
		if t == 0 {
			return processRecordAmbiguous
		}
		if t == want {
			return processRecordLiveNow
		}
		return processRecordDead
	}
	if isWindowsProcessGoneError(e) {
		return processRecordDead
	}
	if !errors.Is(e, windows.ERROR_ACCESS_DENIED) {
		return processRecordAmbiguous
	}
	image, ie := processImage(pid)
	if errors.Is(ie, os.ErrNotExist) {
		return processRecordDead
	}
	if ie != nil || hevImage(image) {
		return processRecordAmbiguous
	}
	return processRecordDead
}

func childTerminatedByShutdownSignal(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	ee, ok := err.(*exec.ExitError)
	if !ok {
		return "", false
	}
	switch uint32(ee.ExitCode()) {
	case 0x40010004:
		return "windows-shutdown", true
	}
	return "", false
}
