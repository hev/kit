//go:build !windows

package dispatch

import (
	"os/exec"
	"path/filepath"
)

func launchOrchestratorDetached(exe, name string) (bool, error) {
	unlock, err := lockRoot()
	if err != nil {
		return true, err
	}
	defer unlock()
	dir := OrchestratorDir(name)
	if processRecordMayBeLive(filepath.Join(dir, "supervisor.json")) {
		return true, nil
	}
	c := exec.Command(exe, "orchestrate", "supervise", name)
	c.Dir = dir
	c.Env = withoutPluginOnlyEnv(controlEnvironment())
	return true, startDetachedSupervisor(c, dir)
}
