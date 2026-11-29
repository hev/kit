package main

import (
	"bufio"
	"bytes"
	"fmt"
	"html"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hev/kit/internal/attention"
	"github.com/hev/kit/internal/daemon"
	"github.com/hev/kit/internal/filearchive"
	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/license"
	"github.com/hev/kit/internal/peers"
	"github.com/hev/kit/internal/platformops"
	"github.com/hev/kit/internal/redact"
	"github.com/hev/kit/internal/secrets"
	"github.com/hev/kit/internal/storagemode"
	"github.com/spf13/cobra"
)

var dCmd = &cobra.Command{
	Use:   "d",
	Short: "Start the daemon or show status if already running",
	RunE: func(cmd *cobra.Command, args []string) error {
		// Check for the local indexing process.
		if len(findDaemonPIDs()) > 0 {
			fmt.Println("Daemon is running.")
			return daemonStatusCmd.RunE(cmd, args)
		}

		// On Windows an installed task is started as it is, never replaced:
		// its action may be an operator's own launcher.
		if runtime.GOOS == "windows" {
			started, err := windowsStartExisting()
			if err != nil || started {
				if started {
					fmt.Println("Daemon: started")
				}
				return err
			}
		}

		// Not running — start it.
		fmt.Println("Starting daemon...")
		return nativeDaemonRun(cmd.Context())
	},
}

var sCmd = &cobra.Command{
	Use:     "s",
	Aliases: []string{"status"},
	Short:   "Daemon status and ~/.hev disk usage",
	RunE: func(cmd *cobra.Command, args []string) error {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		// Core status and storage first; the skills summary follows.
		if err := daemonStatusCmd.RunE(cmd, args); err != nil {
			return err
		}
		verbose, _ := cmd.Flags().GetBool("verbose")
		var skillOut bytes.Buffer
		states, err := syncSkills(home, machineSkillAudience(home, &skillOut), false, false, nil)
		if err != nil {
			return err
		}
		io.WriteString(out, skillOut.String())
		writeSkillsSummary(out, states, verbose)
		return nil
	},
}

func init() { sCmd.Flags().BoolP("verbose", "v", false, "List every bundled skill") }

// writeSkillsSummary prints one line when every bundled skill is current or
// none is installed, and per-skill detail for a partly broken install or
// when verbose.
func writeSkillsSummary(out io.Writer, states []skillState, verbose bool) {
	current, missing := 0, 0
	for _, st := range states {
		switch st.State {
		case "current":
			current++
		case "missing":
			missing++
		}
	}
	total := len(states)
	switch {
	case total == 0:
		return
	case missing == total && !verbose:
		fmt.Fprintf(out, "skills: 0/%d installed (run hev up or hev skills sync)\n", total)
	case current == total && !verbose:
		fmt.Fprintf(out, "skills: %d/%d current\n", current, total)
	default:
		fmt.Fprintf(out, "skills: %d/%d current\n", current, total)
		for _, st := range states {
			if verbose || st.State != "current" {
				fmt.Fprintf(out, "  %s/%s: %s\n", st.Harness, st.Name, st.State)
			}
		}
	}
}

var daemonCmd = &cobra.Command{
	Use:   "daemon",
	Short: "Run Capture, the trace archival daemon",
	Long:  "Continuously index local agent transcripts into the archive: files on this machine with no Layer API key, or the configured Layer namespace with one.",
	RunE: func(cmd *cobra.Command, args []string) error {
		secretsOnly, _ := cmd.Flags().GetBool("secrets-only")
		if secretsOnly {
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			cache := secrets.New()
			close, err := secrets.Serve(ctx, cache)
			if err != nil {
				return err
			}
			defer close()
			defer daemon.StartCluster(ctx, cache, slog.Default())()
			<-ctx.Done()
			return nil
		}
		only, _ := cmd.Flags().GetBool("peers-only")
		if only {
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			cfg, err := peers.LoadNetworkConfig("")
			if err != nil {
				return err
			}
			if cfg.Listen == "" {
				return fmt.Errorf("peers.listen is required")
			}
			closePeers, err := peers.StartListener(ctx, cfg)
			if err != nil {
				return err
			}
			defer closePeers()
			defer daemon.StartCluster(ctx, secrets.New(), slog.Default())()
			<-ctx.Done()
			return nil
		}
		return nativeDaemonRun(cmd.Context())
	},
}

var daemonInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Install the daemon as a user service",
	RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS == "windows" {
			return windowsService("install")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		destBin, _, err := installSelf(home)
		if err != nil {
			return err
		}

		// Ensure ~/.hev exists for logs.
		if err := os.MkdirAll(filepath.Join(home, ".hev"), 0o755); err != nil {
			return err
		}
		configPath, err := daemon.WriteDefaultConfig(false)
		if err != nil {
			return fmt.Errorf("write default config: %w", err)
		}
		fmt.Printf("Config: %s\n", configPath)

		configPath, err = filepath.Abs(configPath)
		if err != nil {
			return fmt.Errorf("resolve config path: %w", err)
		}
		job := daemonJob(destBin, home, configPath)
		if _, err := job.ensure(home, true); err != nil {
			return err
		}
		fmt.Printf("Wrote %s\n", job.plistPath(home))
		fmt.Println("Daemon installed and started.")
		return nil
	},
}

var daemonStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the installed Windows task, or run capture in the foreground",
	RunE: func(cmd *cobra.Command, _ []string) error {
		if runtime.GOOS == "windows" {
			return windowsService("start")
		}
		return nativeDaemonRun(cmd.Context())
	},
}

var daemonStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Check daemon health",
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(findDaemonPIDs()) > 0 {
			fmt.Println("Daemon: running")
		} else {
			fmt.Println("Daemon: stopped")
		}
		status, err := daemon.ReadStatus()
		if err == nil {
			fmt.Printf("Last run: %s\n", status.LastRun.Format(time.RFC3339))
			fmt.Printf("Units indexed: %d\n", status.UnitsIndexed)
			printRedactions(status.Redactions)
			if status.LastError == "" {
				fmt.Println("Last error: none")
			} else {
				fmt.Printf("Last error: %s\n", status.LastError)
			}
			if status.Notice != "" {
				fmt.Printf("Notice: %s\n", status.Notice)
			}
		}
		writeCaptureTargets(cmd.OutOrStdout(), status.Targets)
		writeUpdateStatus(cmd.OutOrStdout())
		if status, configured := license.Inspect(time.Now()); configured {
			fmt.Fprintf(cmd.OutOrStdout(), "license     %s\n", licenseLine(status))
		}
		printStorage()
		printDiskUsage(cmd.OutOrStdout())
		fmt.Println(attention.Default().Describe())
		printEdition()
		printInvite(cmd.OutOrStdout())

		if procs := findDaemonProcesses(); len(procs) > 0 {
			fmt.Println("Processes:")
			for _, proc := range procs {
				fmt.Printf("  %s\n", proc)
			}
		}

		if runtime.GOOS == "windows" {
			return windowsService("status")
		}
		if hostOS == "linux" {
			home, _ := os.UserHomeDir()
			if err := systemdOwnership(home); err != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "Systemd user service: %s\n", err)
			} else if hasSystemd() {
				out, err := linuxService.Run("is-active", daemonUnit)
				fmt.Fprintf(cmd.OutOrStdout(), "Systemd user service: %s\n", strings.TrimSpace(string(out)))
				if err != nil && len(out) == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "Systemd user service: unavailable")
				}
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "No systemd: run `hev d` to capture")
			}
			return nil
		}
		out, err := exec.Command("launchctl", "list", launchdLabel()).CombinedOutput()
		if err != nil {
			fmt.Println("LaunchAgent: not loaded")
			return nil
		}
		fmt.Println("LaunchAgent: loaded")
		fmt.Println(strings.TrimSpace(string(out)))
		return nil
	},
}

// printStorage says where traces go, without reading a secret: what the
// running capture daemon reports for itself, and separately what this
// shell would resolve, flagging the two when they differ.
func writeCaptureTargets(out io.Writer, targets []daemon.TargetStatus) {
	for _, target := range targets {
		fmt.Fprintf(out, "Capture target %s (%s, %s)", target.Name, target.Mode, target.Storage)
		if target.Namespace != "" {
			fmt.Fprintf(out, " namespace %s", target.Namespace)
		}
		if target.Endpoint != "" {
			fmt.Fprintf(out, " at %s", target.Endpoint)
		}
		if target.KeySource != "" {
			fmt.Fprintf(out, " (key from %s)", target.KeySource)
		}
		fmt.Fprintln(out)
		if target.LastRun.IsZero() {
			fmt.Fprintln(out, "  Last run: pending")
			continue
		}
		fmt.Fprintf(out, "  Last run: %s\n  Units indexed: %d\n", target.LastRun.Format(time.RFC3339), target.UnitsIndexed)
		lastError := target.LastError
		if lastError == "" {
			lastError = "none"
		}
		fmt.Fprintf(out, "  Last error: %s\n", lastError)
	}
}

func printStorage() {
	cfg, err := daemon.LoadConfig()
	if err != nil {
		return
	}
	st, stErr := daemon.RunningStorage()
	writeStorage(os.Stdout, cfg, st, stErr)
}

// storageView is one side of the comparison, in words.
type storageView struct {
	mode      storagemode.Mode
	namespace string
	where     string // endpoint or archive directory
}

func hostedStorageLabel(origin string) string {
	if origin == "" {
		return "hevmind.com service"
	}
	return "hevmind.com service at " + origin
}

func writeStorage(out io.Writer, cfg *daemon.Config, st daemon.DaemonState, stErr error) {
	const kitMode storagemode.Mode = "kit"
	var dv *storageView
	switch {
	case stErr != nil:
		fmt.Fprintln(out, "Storage (daemon): could not read daemon storage status")
	case !st.Running:
		fmt.Fprintln(out, "Storage (daemon): no capture daemon is running")
	case st.Record == nil:
		fmt.Fprintln(out, "Storage (daemon): not reported (the running daemon predates this build; restart it to see its mode)")
	case st.Record.KeySource == "kit" || st.Record.KitService != "":
		origin := daemon.CaptureEndpoint(st.Record.KitService)
		dv = &storageView{kitMode, st.Record.Namespace, origin}
		fmt.Fprintf(out, "Storage (daemon): %s (pid %d)\n", hostedStorageLabel(origin), st.Record.PID)
	case st.Record.Mode == storagemode.Layer:
		endpoint := daemon.CaptureEndpoint(st.Record.Endpoint)
		dv = &storageView{storagemode.Layer, st.Record.Namespace, endpoint}
		fmt.Fprintf(out, "Storage (daemon): hev layer namespace %s at %s (pid %d, key from %s)\n", st.Record.Namespace, endpoint, st.Record.PID, st.Record.KeySource)
	default:
		dv = &storageView{storagemode.Filesystem, st.Record.Namespace, st.Record.Archive}
		fmt.Fprintf(out, "Storage (daemon): files at %s (pid %d)\n", st.Record.Archive, st.Record.PID)
	}

	ns := cfg.LayerNamespace
	if ns == "" {
		ns = "hev-traces"
	}
	var sv *storageView
	var res storagemode.Resolution
	var err error
	if !cfg.Kit.SignedIn() {
		res, err = daemon.ResolveMode(cfg)
	}
	switch {
	case cfg.Kit.SignedIn():
		origin := daemon.KitServiceOrigin(cfg.Kit)
		sv = &storageView{kitMode, ns, origin}
		fmt.Fprintf(out, "Storage (this shell): %s\n", hostedStorageLabel(origin))
	case storagemode.IsNoKey(err):
		fmt.Fprintln(out, "Storage (this shell): error: this machine is set up for hev layer and this shell has no usable Layer API key")
		if dv != nil && dv.mode == storagemode.Layer {
			fmt.Fprintf(out, "  The capture daemon on this machine (pid %d) uses Layer.\n", st.Record.PID)
		}
	case err != nil:
		fmt.Fprintln(out, "Storage (this shell): could not determine storage mode")
	case res.Mode == storagemode.Filesystem:
		dir := filepath.Join(filearchive.Root(cfg.ArchiveDir), ns)
		sv = &storageView{storagemode.Filesystem, ns, dir}
		fmt.Fprintf(out, "Storage (this shell): files at %s (no hev layer key; search is grep)\n", dir)
	default:
		endpoint := cfg.LayerEndpoint
		if endpoint == "" {
			endpoint = layer.DefaultEndpoint
		}
		endpoint = daemon.CaptureEndpoint(endpoint)
		sv = &storageView{storagemode.Layer, ns, endpoint}
		fmt.Fprintf(out, "Storage (this shell): hev layer namespace %s at %s (key from %s)\n", ns, endpoint, res.Source)
	}
	if dv == nil {
		return
	}
	same := func(a, b *storageView) bool {
		return a.mode == b.mode && a.namespace == b.namespace &&
			(a.mode == kitMode && a.where == "" || strings.TrimRight(a.where, "/") == strings.TrimRight(b.where, "/"))
	}
	if sv == nil || !same(sv, dv) {
		fmt.Fprintln(out, "  ! the daemon and this shell differ: trace commands run here (and dispatched workers with this environment) do not read what the daemon writes")
	}
}

// printEdition adds the gateway's edition to the status, and a license that
// is about to lapse. Status never fails on it: an unreachable gateway is a
// line, not an error.
func printEdition() {
	// Only a shell that resolves to Layer has an edition to ask; asking
	// otherwise would open (or fail to open) the trace store for nothing.
	if cfg, err := daemon.LoadConfig(); err != nil {
		return
	} else if res, err := daemon.ResolveMode(cfg); err != nil || res.Mode != storagemode.Layer {
		return
	}
	cl, err := client("")
	if err != nil {
		return
	}
	lic, err := cl.License()
	if err != nil {
		fmt.Println("Layer edition: unknown (gateway license unavailable)")
		return
	}
	fmt.Printf("Layer edition: %s\n", redact.PublicTokens(lic.Edition()))
	if w := lic.Warning(); w != "" {
		fmt.Printf("  ! %s\n", redact.PublicTokens(w))
	}
}

var stopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the running daemon",
	Long:  stopLong,
	RunE: func(cmd *cobra.Command, args []string) error {
		return daemonStopCmd.RunE(cmd, args)
	},
}

const stopLong = `Stop the running daemon.

On Windows the hev\hevd scheduled task stays enabled, so its triggers start
the daemon again (kit's task repeats every minute); --disable also disables
the task, so nothing starts it until hev d or hev daemon start. The output
says which. On macOS stop unloads the LaunchAgent; --disable changes nothing
there.`

// stopDisable is hev stop --disable (Windows: also disable the task).
var stopDisable bool

// daemonInstallForce is hev daemon install --force (Windows: replace a task
// whose action is not kit's own launcher).
var daemonInstallForce bool

var daemonStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the running daemon",
	Long:  stopLong,
	RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS == "windows" {
			if stopDisable {
				return windowsService("disable")
			}
			return windowsService("stop")
		}
		if err := platformops.RequireTraceWrites(); err != nil {
			return err
		}
		// Unload our KeepAlive job before signalling, so launchd cannot restart it.
		if _, err := (launchdJob{Label: launchdLabel()}).bootout(); err != nil {
			return err
		}
		pids := findDaemonPIDs()
		if len(pids) == 0 {
			fmt.Println("Daemon: stopped")
			return nil
		}

		for _, pid := range pids {
			if err := platformops.SignalPID(pid, false); err != nil {
				fmt.Printf("SIGTERM pid %d: %v\n", pid, err)
			} else {
				fmt.Printf("Sent SIGTERM to pid %d\n", pid)
			}
		}
		if waitForDaemonExit(3 * time.Second) {
			fmt.Println("daemon stopped.")
			return nil
		}

		for _, pid := range pids {
			if err := platformops.SignalPID(pid, true); err != nil && !platformops.ProcessGone(err) {
				fmt.Printf("SIGKILL pid %d: %v\n", pid, err)
			} else {
				fmt.Printf("Sent SIGKILL to pid %d\n", pid)
			}
		}
		if waitForDaemonExit(2 * time.Second) {
			fmt.Println("daemon stopped.")
			return nil
		}
		return fmt.Errorf("daemon still alive after SIGKILL: pids=%v", pids)
	},
}

// waitForDaemonExit waits for local indexing processes to exit.
func waitForDaemonExit(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if len(findDaemonPIDs()) == 0 {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

var daemonUninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Remove the daemon user service",
	RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS == "windows" {
			return windowsService("uninstall")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		plistPath := launchdJob{Label: launchdLabel()}.plistPath(home)

		// Stop and unload only the index job before removing its plist.
		if err := daemonStopCmd.RunE(cmd, args); err != nil {
			return err
		}

		// Remove plist.
		if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove plist: %w", err)
		}

		fmt.Println("Daemon uninstalled.")
		return nil
	},
}

var daemonConfigPath string

func init() {
	daemonCmd.Flags().StringVar(&daemonConfigPath, "config", "", "configuration file (for scheduled capture)")
	daemonCmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		if daemonConfigPath != "" {
			return os.Setenv("HEV_CONFIG", daemonConfigPath)
		}
		return nil
	}
	stopCmd.Flags().BoolVar(&stopDisable, "disable", false, "Windows: also disable the hev\\hevd scheduled task so nothing starts the daemon again")
	daemonStopCmd.Flags().BoolVar(&stopDisable, "disable", false, "Windows: also disable the hev\\hevd scheduled task so nothing starts the daemon again")
	daemonInstallCmd.Flags().BoolVar(&daemonInstallForce, "force", false, "Windows: replace a registered hev\\hevd task even when its action is not kit's own launcher")
	daemonCmd.AddCommand(daemonInstallCmd)
	daemonCmd.AddCommand(daemonStartCmd)
	daemonCmd.AddCommand(daemonStatusCmd)
	daemonCmd.AddCommand(daemonStopCmd)
	daemonCmd.AddCommand(daemonUninstallCmd)
}

func generatePlist(binPath, homeDir, configPath string) string {
	return daemonJob(binPath, homeDir, configPath).plist()
}

func plistEscape(s string) string {
	return html.EscapeString(s)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	// Replace the inode: truncating an installed Mach-O can leave macOS's
	// code-signature cache attached to the old binary and kill new launches.
	out, err := os.CreateTemp(filepath.Dir(dst), ".hev-install-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	if err := out.Chmod(0o755); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(out.Name(), dst)
}

func findDaemonProcesses() []string {
	if runtime.GOOS == "windows" {
		var procs []string
		for _, pid := range nativeDaemonPIDs() {
			procs = append(procs, fmt.Sprintf("%d hev.exe daemon", pid))
		}
		return procs
	}
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return nil
	}

	var procs []string
	self := os.Getpid()
	scanner := bufio.NewScanner(strings.NewReader(string(out)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err == nil && pid == self {
			continue
		}
		if isDaemonProcess(line) {
			procs = append(procs, line)
		}
	}
	return procs
}

// findDaemonPIDs returns PIDs of running `hev d`/`hev daemon` processes,
// excluding the current process.
func findDaemonPIDs() []int {
	if runtime.GOOS == "windows" {
		return nativeDaemonPIDs()
	}
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return nil
	}

	var pids []int
	self := os.Getpid()
	scanner := bufio.NewScanner(strings.NewReader(string(out)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid == self {
			continue
		}
		if isDaemonProcess(line) && daemonInScope(pid) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func isDaemonProcess(line string) bool {
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return false
	}

	cmd := fields[1:]
	exe := filepath.Base(cmd[0])
	if exe != "hev" {
		return false
	}
	return (cmd[1] == "d" || cmd[1] == "daemon") && (len(cmd) == 2 || len(cmd) == 3 && cmd[2] == "--secrets-only")
}

// Counts describe replacements during the last daemon scan, including units
// whose writes failed; unchanged units are not re-read or counted again.
func printRedactions(counts map[string]int) {
	rules := make([]string, 0, len(counts))
	for rule := range counts {
		rules = append(rules, rule)
	}
	sort.Strings(rules)
	fmt.Println("Redactions (last scan):")
	if len(rules) == 0 {
		fmt.Println("  none")
	}
	for _, rule := range rules {
		fmt.Printf("  %s: %d\n", rule, counts[rule])
	}
}

func init() {
	daemonCmd.Flags().Bool("secrets-only", false, "Serve only the local memory secret cache")
	daemonCmd.Flags().Bool("peers-only", false, "Serve only the authenticated peers endpoint")
}
