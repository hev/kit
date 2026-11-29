package dispatch

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/hev/kit/internal/update"
)

func orchestratorExecutable() (string, error) {
	home, _ := os.UserHomeDir()
	return resolveOrchestratorExecutable(home, update.Invoked(), os.Executable)
}

func resolveOrchestratorExecutable(home, invoked string, executable func() (string, error)) (string, error) {
	binary := update.BinaryName(runtime.GOOS)
	if filepath.IsAbs(home) {
		installed := filepath.Join(home, ".local", "bin", binary)
		// LookPath checks executability while retaining the launcher spelling.
		if path, err := exec.LookPath(installed); err == nil {
			return path, nil
		}
	}
	// An installation may use a launcher outside the default bin directory.
	// Only reuse an explicitly invoked symlink, never a versioned real binary.
	if filepath.IsAbs(invoked) && filepath.Base(invoked) == binary &&
		(!filepath.IsAbs(home) || !withinWorkspaceHome(filepath.Join(home, ".hev", "versions"), invoked)) {
		if info, err := os.Lstat(invoked); err == nil && info.Mode()&os.ModeSymlink != 0 {
			if path, err := exec.LookPath(invoked); err == nil {
				return path, nil
			}
		}
	}
	return executable()
}
