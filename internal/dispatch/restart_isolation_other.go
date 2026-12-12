//go:build !linux

package dispatch

// restartExposure is Linux's: elsewhere a daemon restart reaches no run.
// On macOS the daemon re-executes in place inside its launchd job, and every
// supervisor starts in its own session, outside the job's process group that
// launchd would signal if the job exited. On Windows the daemon exits and its
// watchdog task starts it again; every supervisor is its own scheduled task.
func restartExposure([]WorkDir) ([]string, error) { return nil, nil }

// WorkExecutables is Linux's: elsewhere a supervisor runs hev from the path
// it was started as (the installed link), not from a version directory, and
// Windows cannot remove a running binary anyway.
func WorkExecutables() []string { return nil }
