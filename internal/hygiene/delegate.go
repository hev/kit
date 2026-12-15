package hygiene

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"time"
)

const (
	// DefaultHelperRunTimeout bounds a delegated `sudo -n system_helper run`.
	// Pruning a large build cache can take minutes; the helper keeps its own
	// per-command timeouts, so this only stops an unprivileged caller waiting forever.
	DefaultHelperRunTimeout = 15 * time.Minute
	// DefaultHelperStatusTimeout allows two maximum-duration df queries and
	// the ancillary Docker queries when no fresh snapshot is available.
	DefaultHelperStatusTimeout = 22 * time.Minute
	maxHelperErrors            = 8
	maxHelperErrorLen          = 200
)

// SystemVersionDrift checks the binary used by the Linux system helper.
func (r Runner) SystemVersionDrift(ctx context.Context, cfg Config, currentVersion string) bool {
	if r.resolvedOS() != "linux" || cfg.SystemHelper == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := r.systemExec(ctx, SystemHevBinary, "--version")
	systemVersion := strings.TrimSpace(string(out))
	return err == nil && systemVersion != "" && systemVersion != currentVersion
}

// HelperArgs returns the fixed sudo argv for the system helper. The helper
// path comes from validated configuration; nothing is passed through a shell.
func HelperArgs(helper, verb string, dryRun bool) []string {
	args := []string{"-n", helper, verb}
	if verb == "run" && dryRun {
		args = append(args, "--dry-run")
	}
	return append(args, "--json")
}

// helperFailure turns a sudo/helper failure into a fixed message that carries
// no command output, paths or secrets.
func helperFailure(err error, ctx context.Context) string {
	var exitErr *exec.ExitError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "system helper timed out"
	case errors.Is(err, exec.ErrNotFound):
		return "system helper unavailable: sudo is not installed"
	case errors.As(err, &exitErr):
		return "system helper unavailable: sudo -n was refused or the helper failed (check the sudoers rule and helper install)"
	default:
		return "system helper could not be started"
	}
}

// callHelper runs the helper and decodes its JSON report into into. It returns
// "" on success or a redacted failure message.
func (r Runner) callHelper(ctx context.Context, cfg Config, verb string, dryRun bool, timeout time.Duration, into any) string {
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := r.systemExec(tctx, "sudo", HelperArgs(cfg.SystemHelper, verb, dryRun)...)
	if jsonErr := json.Unmarshal(out, into); jsonErr != nil || len(out) == 0 {
		if err != nil {
			return helperFailure(err, tctx)
		}
		return "system helper returned unreadable output"
	}
	// The helper printed a report; a nonzero exit only means it recorded errors.
	return ""
}

func helperErrors(errs []string) []string {
	var out []string
	for _, e := range errs {
		if len(out) >= maxHelperErrors {
			break
		}
		out = append(out, "system: "+truncate(e, maxHelperErrorLen))
	}
	return out
}

// mergeHelperRun runs the system pass through `sudo -n system_helper run` and
// merges its Docker report and bytes freed into rep. Failures never fail the
// unprivileged pass; they become a redacted warning.
func (r Runner) mergeHelperRun(ctx context.Context, cfg Config, dryRun bool, rep *Report) {
	timeout := r.HelperRunTimeout
	if timeout <= 0 {
		timeout = DefaultHelperRunTimeout
	}
	var hr Report
	if msg := r.callHelper(ctx, cfg, "run", dryRun, timeout, &hr); msg != "" {
		rep.Docker = &DockerReport{Delegated: true, Error: msg}
		rep.Errors = append(rep.Errors, "system: "+msg)
		return
	}
	if hr.Docker == nil || !hr.System {
		msg := "system helper returned no system report"
		rep.Docker = &DockerReport{Delegated: true, Error: msg}
		rep.Errors = append(rep.Errors, "system: "+msg)
		return
	}
	if dryRun && !hr.DryRun {
		rep.Errors = append(rep.Errors, "system: system helper ignored --dry-run")
	}
	d := *hr.Docker
	d.Delegated = true
	rep.Docker = &d
	if !dryRun && hr.BytesFreed > 0 {
		rep.BytesFreed += hr.BytesFreed
	}
	rep.Errors = append(rep.Errors, helperErrors(hr.Errors)...)
}

// mergeHelperStatus asks the root helper for Docker usage through
// `sudo -n system_helper status` and merges it into out.
func (r Runner) mergeHelperStatus(ctx context.Context, cfg Config, out *StatusReport) {
	snapshot := r.readSystemSnapshot()
	if snapshot.fresh(r.now(), cfg) {
		snapshot.apply(out, true)
		return
	}
	timeout := r.HelperStatusTimeout
	if timeout <= 0 {
		timeout = DefaultHelperStatusTimeout
	}
	var hs StatusReport
	if msg := r.callHelper(ctx, cfg, "status", false, timeout, &hs); msg != "" {
		if snapshot != nil {
			snapshot.apply(out, true)
			return
		}
		out.Docker = &DockerReport{Delegated: true, Error: msg}
		out.Errors = append(out.Errors, "system: "+msg)
		return
	}
	if hs.Docker == nil || !hs.System {
		msg := "system helper returned no system report"
		out.Docker = &DockerReport{Delegated: true, Error: msg}
		out.Errors = append(out.Errors, "system: "+msg)
		return
	}
	if snapshot != nil && hs.Docker.usageUnavailable() && !hs.Cached {
		snapshot.apply(out, true)
		return
	}
	out.Cached, out.CachedAt = hs.Cached, hs.CachedAt
	out.SystemFreeBytes = &hs.CurrentFreeBytes
	d := *hs.Docker
	d.Delegated = true
	out.Docker = &d
	out.Errors = append(out.Errors, helperErrors(hs.Errors)...)
}
