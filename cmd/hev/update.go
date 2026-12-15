package main

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/hev/kit/internal/daemon"
	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hygiene"
	"github.com/hev/kit/internal/update"
	"github.com/hev/kit/internal/version"
	"github.com/spf13/cobra"
)

// updateSource is where builds come from: the official repository. Tests
// replace it with a local fake; nothing at run time can.
var updateSource = update.Official

func init() {
	rootCmd.AddCommand(newUpdateCommand())
	dispatch.UpdateHost = func(ctx context.Context, q update.Request, by string) (update.Report, error) {
		u, err := newHostUpdater(by, io.Discard)
		if err != nil {
			return update.Report{}, err
		}
		return runHostUpdate(ctx, u, q)
	}
	dispatch.HostChannel = func() string {
		c, err := update.LoadConfig(daemon.DefaultConfigPath())
		if err != nil {
			return ""
		}
		return c.EffectiveChannel()
	}
	dispatch.HostUpdateStatus = hostUpdateStatus
	dispatch.HoldHost = func(set bool, d time.Duration, reason, by string) (*update.Hold, bool, error) {
		u, err := newHostUpdater(by, io.Discard)
		if err != nil {
			return nil, false, err
		}
		if !set {
			had, err := u.ReleaseHold()
			return nil, had, err
		}
		h, err := u.SetHold(d, reason)
		return &h, true, err
	}
	daemon.AfterCycle = daemonAutoUpdate
	daemon.OnStart = daemonUpdateStart
}

func newUpdateCommand() *cobra.Command {
	var channel, to string
	var check, rollback, asJSON bool
	c := &cobra.Command{
		Use:   "update",
		Short: "Move this host to the newest build on its channel, or a named one",
		Long: `Move this host's hev to another published build of the official repository.

With no flags, the newest build on the host's channel ([update] channel in its
config; release unless set). --channel switches channel and records it.
--to names a version (X.Y.Z or X.Y.Z-edge.<sha>). --check reports only.
--rollback returns to the build the last update replaced.

The build's archive is verified against its published digest before anything
is replaced. It is installed beside the current build and switched in
atomically; runs in progress finish on the binary they started with. The
capture daemon (and anything else kit installed as a service) restarts onto
it, bundled skills are refreshed, and [update] post_update commands run. A
failed restart switches back.

The daemon's automatic updates ([update] auto) defer while a dispatch run or
an orchestrator round runs on this host, or while an update hold is set
(hev update hold), for at most [update] max_defer (24h by default). A
manual hev update does not defer; it warns when the daemon would have.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if rollback && (to != "" || channel != "") {
				return fmt.Errorf("--rollback takes no --to or --channel")
			}
			u, err := newHostUpdater("cli", cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			q := update.Request{Channel: channel, To: to, Check: check, Rollback: rollback}
			if channel != "" && !check {
				q.SaveChannel = channel
			}
			r, err := runHostUpdate(cmd.Context(), u, q)
			if err == nil && !check && u.GOOS == "linux" {
				cfg, cfgErr := hygiene.Load(u.ConfigPath)
				if cfgErr == nil && hygieneRunner.SystemVersionDrift(cmd.Context(), cfg, r.After) {
					executable := r.InstalledExecutable
					if executable == "" {
						executable = u.Exe
					}
					r.Steps = append(r.Steps, "warning: "+systemHygieneUpgradeWarning(executable))
				}
			}
			if asJSON {
				out := struct {
					update.Report
					Error string `json:"error,omitempty"`
				}{Report: r}
				if err != nil {
					out.Error = err.Error()
				}
				if e := json.NewEncoder(cmd.OutOrStdout()).Encode(out); e != nil {
					return e
				}
				if err != nil {
					cmd.SilenceErrors, cmd.SilenceUsage = true, true
				}
				return err
			}
			for _, s := range r.Steps {
				fmt.Fprintf(cmd.OutOrStdout(), "  • %s\n", s)
			}
			if err != nil {
				cmd.SilenceUsage = true
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), r.Message)
			return nil
		},
	}
	c.AddCommand(newUpdateHoldCommand(), newUpdateReleaseCommand())
	c.Flags().StringVar(&channel, "channel", "", "release or edge; recorded as this host's channel")
	c.Flags().StringVar(&to, "to", "", "Move to this version (X.Y.Z or X.Y.Z-edge.<sha>)")
	c.Flags().BoolVar(&check, "check", false, "Report what would change; change nothing")
	c.Flags().BoolVar(&rollback, "rollback", false, "Return to the build the last update replaced")
	c.Flags().BoolVar(&asJSON, "json", false, "Print the report as JSON")
	return c
}

func newUpdateHoldCommand() *cobra.Command {
	var holdFor time.Duration
	var reason string
	c := &cobra.Command{
		Use:   "hold",
		Short: "Hold the daemon's automatic updates on this host",
		Long: `Stop the capture daemon's automatic updates on this host until the hold
expires (--for) or hev update release, and at most [update] max_defer (24h by
default) past the first deferred check. A manual hev update still runs, with
a warning; hev dispatch hosts update refuses a held host unless given
--ignore-hold. hev s and hev dispatch hosts show the hold.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if holdFor < 0 {
				return fmt.Errorf("--for must be positive")
			}
			u, err := newHostUpdater("cli", cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			h, err := u.SetHold(holdFor, reason)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "automatic updates on this host are %s\n", h)
			return nil
		},
	}
	c.Flags().DurationVar(&holdFor, "for", 0, "How long to hold (a Go duration, e.g. 4h); default until released")
	c.Flags().StringVar(&reason, "reason", "", "Why, shown with the hold")
	return c
}

func newUpdateReleaseCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "release",
		Short: "Release this host's update hold",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			u, err := newHostUpdater("cli", cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			had, err := u.ReleaseHold()
			if err != nil {
				return err
			}
			if had {
				fmt.Fprintln(cmd.OutOrStdout(), "update hold released")
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "no update hold was set")
			}
			return nil
		},
	}
}

// hostUpdateStatus is this host's hold, if one applies, and why the daemon
// is deferring a due update, if it is: for hev s and hev dispatch hosts.
func hostUpdateStatus() (*update.Hold, string) {
	u, err := newHostUpdater("status", io.Discard)
	if err != nil {
		return nil, ""
	}
	h, _ := u.LoadHold()
	st, _ := u.LoadState()
	deferred := ""
	if !st.DeferredSince.IsZero() && st.DeferReason != "" {
		deferred = fmt.Sprintf("since %s: %s", st.DeferredSince.UTC().Format(time.RFC3339), st.DeferReason)
	}
	return h, deferred
}

// writeUpdateStatus is hev s's line on automatic updates, when one is held
// or deferred.
func writeUpdateStatus(w io.Writer) {
	h, deferred := hostUpdateStatus()
	if h != nil {
		fmt.Fprintf(w, "Update: %s\n", h)
	}
	if deferred != "" {
		fmt.Fprintf(w, "Update: automatic update deferred %s\n", deferred)
	}
}

// newHostUpdater wires the updater to this host: its home, its config, the
// running binary, kit's services on this OS, the skills sync and the host's
// own post-update hooks.
func newHostUpdater(by string, out io.Writer) (*update.Updater, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	cfgPath := daemon.DefaultConfigPath()
	cfg, err := update.LoadConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	u := &update.Updater{
		Home: home, Source: updateSource, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		Current: version.String(), Invoked: update.Invoked(), Exe: exe,
		Extra: serviceBinaries(home), Config: cfg, ConfigPath: cfgPath,
		Services: hostServices(home), Smoke: update.DefaultSmoke,
		Busy: dispatch.UpdateBlockers, Running: dispatch.BusyWork, Pinned: dispatch.WorkExecutables,
		SyncSkills: syncSkillsFrom(home), RunHook: update.DefaultRunHook,
		By: by, Out: out,
	}
	adjustUpdater(u)
	return u, nil
}

// adjustUpdater lets tests point the updater at a temporary install and fake
// services instead of the test binary and this machine's service managers.
var adjustUpdater = func(*update.Updater) {}

// runHostUpdate runs one request and adds what the updater cannot do itself:
// a daemon running outside any service manager is named, not killed.
func runHostUpdate(ctx context.Context, u *update.Updater, q update.Request) (update.Report, error) {
	// A manual update does not defer, but says when the daemon would have.
	// It also restarts the daemon's service, where the automatic update
	// re-executes in place: say what runs here.
	var warnings []string
	if !q.Self && !q.Check {
		d := u.Deferral()
		if d.Deferred() {
			warnings = append(warnings, "warning: updating although the daemon's automatic update would defer: "+d.String())
		}
		if len(d.Running) > 0 {
			warnings = append(warnings, "warning: restarting the daemon's service while work runs here: "+strings.Join(d.Running, ", "))
		}
	}
	r, err := u.Run(ctx, q)
	if len(warnings) > 0 {
		r.Steps = append(warnings, r.Steps...)
	}
	if err == nil && r.Changed && !q.Self {
		present := false
		for _, s := range u.Services {
			present = present || s.Present()
		}
		if pids := findDaemonPIDs(); !present && len(pids) > 0 {
			r.Steps = append(r.Steps, fmt.Sprintf("hevd is running outside a service manager (pid %v); restart it to move it to %s", pids, r.After))
		}
	}
	return r, err
}

// serviceBinaries are the paths kit's own services run hev from that hold a
// kit binary: hev up installs ~/.local/bin/hev and names it in the service.
func serviceBinaries(home string) []string {
	p := filepath.Join(home, ".local", "bin", update.BinaryName(runtime.GOOS))
	if info, err := buildinfo.ReadFile(p); err == nil && info.Path == "github.com/hev/kit/cmd/hev" {
		return []string{p}
	}
	return nil
}

// syncSkillsFrom refreshes bundled skills with the new binary, so the skills
// it embeds are the ones installed, and only where a harness has skills.
func syncSkillsFrom(home string) func(context.Context, string) error {
	return func(ctx context.Context, bin string) error {
		present := false
		for _, d := range []string{".claude/skills", ".codex/skills", ".agents/skills"} {
			if info, err := os.Stat(filepath.Join(home, d)); err == nil && info.IsDir() {
				present = true
			}
		}
		if !present {
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		out, err := exec.CommandContext(ctx, bin, "skills", "sync").CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
}

// hostServices are the services kit installs on this OS, in restart order.
func hostServices(home string) []update.Service {
	switch hostOS {
	case "darwin":
		return []update.Service{launchdService{home: home}, serveLaunchdService{home: home}, secretsLaunchdService{home: home}}
	case "linux":
		return []update.Service{systemdService{home: home}, serveSystemdService{home: home}, secretsSystemdService{home: home}}
	case "windows":
		return windowsUpdateServices(home)
	}
	return nil
}

// launchdService is hevd's LaunchAgent, when hev up installed it.
type launchdService struct{ home string }

func (s launchdService) Name() string { return "hevd (launchd " + launchdLabel() + ")" }
func (s launchdService) Present() bool {
	_, err := os.Stat(daemonJob("", s.home, "").plistPath(s.home))
	return err == nil
}
func (s launchdService) Restart(ctx context.Context) error {
	job := daemonJob("", s.home, "")
	return kickstartLaunchd(ctx, job.target(), job.plistPath(s.home))
}

// kickstartLaunchd restarts a loaded launchd job and confirms it is running.
// launchd will not start a KeepAlive job again sooner than its
// ThrottleInterval after its last start, so a new build whose first start
// fails (an old process still holding a port, say) is down for the whole
// interval before its second try: the wait covers that interval, read from
// the job's plist, with a margin.
func kickstartLaunchd(ctx context.Context, target, plistPath string) error {
	if out, err := exec.CommandContext(ctx, "launchctl", "kickstart", "-k", target).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl kickstart: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return confirmRunning(ctx, launchdRestartWait(launchdThrottle(plistPath)), func() (string, bool) {
		out, err := exec.CommandContext(ctx, "launchctl", "print", target).Output()
		if err != nil {
			return "", false
		}
		for _, l := range strings.Split(string(out), "\n") {
			if f := strings.Fields(l); len(f) == 3 && f[0] == "pid" && f[1] == "=" {
				return f[2], strings.Contains(string(out), "state = running")
			}
		}
		return "", false
	})
}

// systemdService is the hevd user unit, when hev up installed it.
type systemdService struct{ home string }

func (s systemdService) Name() string { return "hevd (systemd --user " + daemonUnit + ")" }
func (s systemdService) Present() bool {
	if _, err := os.Stat(systemdPath(s.home)); err != nil {
		return false
	}
	return hostOS == "linux" && systemdOwnership(s.home) == nil
}
func (s systemdService) Restart(ctx context.Context) error {
	// The unit is installed, so a session that cannot reach the user manager
	// (an SSH session without XDG_RUNTIME_DIR) must not skip it silently.
	if !linuxService.Available() {
		return fmt.Errorf("the systemd user manager is not reachable from this session; enable lingering (loginctl enable-linger) or run hev update in a login session")
	}
	return restartSystemdUnit(ctx, daemonUnit)
}

// restartSystemdUnit restarts a user unit and confirms its process stays up.
func restartSystemdUnit(ctx context.Context, unit string) error {
	if err := systemdRun("restart", unit); err != nil {
		return err
	}
	return confirmRunning(ctx, defaultRestartWait, func() (string, bool) {
		out, _ := linuxService.Run("show", "--property=MainPID,ActiveState", unit)
		pid, active := "", false
		for _, l := range strings.Split(string(out), "\n") {
			k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
			switch k {
			case "MainPID":
				pid = v
			case "ActiveState":
				active = v == "active"
			}
		}
		return pid, active && pid != "" && pid != "0"
	})
}

// A host with no hevd can run kit's secrets cache on its own, as
// `hev daemon --secrets-only` under the job staged in staged/host-secrets
// (see Secrets in the docs). That job runs ~/.local/bin/hev, which an update
// switches, so it is restarted with hevd: otherwise the cache would keep
// serving from the build the host just left. A job the user installed but
// stopped is left stopped. The restart costs no secret request: the cache is
// memory-only and refills on demand, and the cooldown files under
// ~/.hev/secrets/ are read again at start.
const (
	secretsOnlyUnit  = "hev-secrets.service"
	secretsOnlyLabel = "com.hev.secrets"
)

type secretsSystemdService struct{ home string }

func (secretsSystemdService) Name() string {
	return "secrets cache (systemd --user " + secretsOnlyUnit + ")"
}
func (s secretsSystemdService) unitPath() string {
	return filepath.Join(filepath.Dir(systemdPath(s.home)), secretsOnlyUnit)
}
func (s secretsSystemdService) Present() bool {
	if hostOS != "linux" {
		return false
	}
	if _, err := os.Stat(s.unitPath()); err != nil {
		return false
	}
	// An unreachable user manager is reported by Restart, as for hevd.
	if !linuxService.Available() {
		return true
	}
	out, _ := linuxService.Run("is-active", secretsOnlyUnit)
	return strings.TrimSpace(string(out)) == "active"
}
func (s secretsSystemdService) Restart(ctx context.Context) error {
	if !linuxService.Available() {
		return fmt.Errorf("the systemd user manager is not reachable from this session; enable lingering (loginctl enable-linger) or run hev update in a login session")
	}
	return restartSystemdUnit(ctx, secretsOnlyUnit)
}

type secretsLaunchdService struct{ home string }

func (secretsLaunchdService) Name() string      { return "secrets cache (launchd " + secretsOnlyLabel + ")" }
func (s secretsLaunchdService) job() launchdJob { return launchdJob{Label: secretsOnlyLabel} }
func (s secretsLaunchdService) Present() bool {
	if _, err := os.Stat(s.job().plistPath(s.home)); err != nil {
		return false
	}
	return hostOS == "darwin" && s.job().loaded()
}
func (s secretsLaunchdService) Restart(ctx context.Context) error {
	return kickstartLaunchd(ctx, s.job().target(), s.job().plistPath(s.home))
}

// defaultRestartWait is how long a restarted service has to come up.
const defaultRestartWait = 20 * time.Second

// launchdDefaultThrottle is launchd's ThrottleInterval when a plist sets none.
const launchdDefaultThrottle = 10 * time.Second

// launchdThrottleMargin is the time past one throttle interval a restarted
// job gets to start again and pass confirmRunning's stability check.
const launchdThrottleMargin = 15 * time.Second

var plistThrottle = regexp.MustCompile(`<key>\s*ThrottleInterval\s*</key>\s*<integer>\s*(\d+)\s*</integer>`)

// launchdThrottle reads a job's ThrottleInterval from its plist: launchd's
// default when the plist sets none or cannot be read. A binary plist is
// converted with plutil first.
func launchdThrottle(plistPath string) time.Duration {
	raw, err := os.ReadFile(plistPath)
	if err != nil {
		return launchdDefaultThrottle
	}
	if bytes.HasPrefix(raw, []byte("bplist")) {
		if raw, err = exec.Command("plutil", "-convert", "xml1", "-o", "-", plistPath).Output(); err != nil {
			return launchdDefaultThrottle
		}
	}
	return parseLaunchdThrottle(raw)
}

func parseLaunchdThrottle(plist []byte) time.Duration {
	m := plistThrottle.FindSubmatch(plist)
	if m == nil {
		return launchdDefaultThrottle
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil || n < 0 || n > 24*3600 {
		return launchdDefaultThrottle
	}
	return time.Duration(n) * time.Second
}

// launchdRestartWait is how long a restarted launchd job has to come up: one
// throttle interval plus a margin, and never less than the default wait.
func launchdRestartWait(throttle time.Duration) time.Duration {
	return max(defaultRestartWait, throttle+launchdThrottleMargin)
}

// confirmRunning waits up to wait for a service to report a running process
// and then for that same process to still be running a few seconds later: a
// binary that exits at start is restarted by the manager under a new pid.
func confirmRunning(ctx context.Context, wait time.Duration, probe func() (pid string, running bool)) error {
	deadline := time.Now().Add(wait)
	for {
		pid, ok := probe()
		if ok {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Second):
			}
			again, still := probe()
			if still && again == pid {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not running %s after restart", wait.Round(time.Second))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// daemonAutoUpdate runs after each daemon cycle: it confirms a self-update
// the daemon is now running cleanly on, then, when the host's config turns
// automatic updates on, checks on its schedule and updates by the same path
// as `hev update`. True re-executes the daemon onto the new build.
func daemonAutoUpdate(ctx context.Context, logger *slog.Logger) bool {
	u, err := newHostUpdater("daemon", io.Discard)
	if err != nil {
		logger.Warn("update: config", "err", err)
		return false
	}
	if err := u.Confirm(); err != nil {
		logger.Warn("update: confirm", "err", err)
	}
	res := u.Auto(ctx)
	if res.Deferred != "" {
		if res.Err != nil {
			logger.Warn("update: deferred; could not record it", "err", res.Err)
		}
		logger.Info("update: scheduled check deferred", "channel", u.Config.Channel, "reason", res.Deferred, "max_defer", u.Config.MaxDeferral().String())
		return false
	}
	if !res.Ran {
		return false
	}
	if res.Forced != "" {
		logger.Warn("update: max deferral reached; updating anyway", "detail", res.Forced)
	}
	if res.Err != nil {
		logger.Warn("update: scheduled check failed", "channel", u.Config.Channel, "err", res.Err, "steps", res.Report.Steps)
		return false
	}
	logger.Info("update: scheduled check", "channel", u.Config.Channel, "before", res.Report.Before, "after", res.Report.After, "message", res.Report.Message, "steps", res.Report.Steps)
	return res.Restart
}

// daemonUpdateStart rolls back a self-update the daemon has repeatedly failed
// to start on.
func daemonUpdateStart(ctx context.Context, logger *slog.Logger) bool {
	u, err := newHostUpdater("daemon", io.Discard)
	if err != nil {
		return false
	}
	rolled, err := u.StartCheck(ctx)
	if err != nil {
		logger.Warn("update: start check", "err", err)
	}
	if rolled {
		logger.Warn("update: rolled back a build the daemon could not start on")
	}
	return rolled
}
