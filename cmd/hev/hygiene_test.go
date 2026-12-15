package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/hygiene"
)

func TestHygieneCLIRunAndStatus(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfgPath := filepath.Join(home, ".hev", "config.toml")
	t.Setenv("HEV_CONFIG", cfgPath)
	t.Setenv("HEV_ORDERS_DIR", filepath.Join(home, "orders"))
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	t.Setenv("TMP", tmpDir)
	t.Setenv("TEMP", tmpDir)

	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgText := "[hygiene]\nenabled = false\nevery = \"6h\"\nmin_free_gb = 0\ncompact_after = \"24h\"\nprune_tmp_after = \"24h\"\nthin_apfs_snapshots = false\n"
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	exec := func(args ...string) string {
		t.Helper()
		cmd := newHygieneCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("hev hygiene %v failed: %v\n%s", args, err, out.String())
		}
		return out.String()
	}

	// 1. Dry-run JSON succeeds and creates zero state files.
	dryOut := exec("run", "--dry-run", "--json")
	var dryRep hygiene.Report
	if err := json.Unmarshal([]byte(dryOut), &dryRep); err != nil {
		t.Fatalf("decode dry-run json: %v\n%s", err, dryOut)
	}
	if !dryRep.DryRun {
		t.Fatal("expected dry_run=true")
	}
	if _, err := os.Stat(hygiene.StatePath(home)); !os.IsNotExist(err) {
		t.Fatalf("dry-run created state file: %v", err)
	}

	// 2. Real run JSON writes state.json.
	runOut := exec("run", "--json")
	var realRep hygiene.Report
	if err := json.Unmarshal([]byte(runOut), &realRep); err != nil {
		t.Fatalf("decode run json: %v\n%s", err, runOut)
	}
	if realRep.DryRun {
		t.Fatal("expected dry_run=false")
	}
	if _, err := os.Stat(hygiene.StatePath(home)); err != nil {
		t.Fatalf("expected state.json after real run: %v", err)
	}

	// 3. Status JSON reports the recorded run.
	statusOut := exec("status", "--json")
	var status hygiene.StatusReport
	if err := json.Unmarshal([]byte(statusOut), &status); err != nil {
		t.Fatalf("decode status json: %v\n%s", err, statusOut)
	}
	if status.State.LastRun == nil {
		t.Fatal("expected status.state.last_run to be populated")
	}

	// 4. Human-readable output smoke check.
	textStatus := exec("status")
	if !strings.Contains(textStatus, "Enabled: false") || !strings.Contains(textStatus, "Last run:") {
		t.Fatalf("unexpected text status:\n%s", textStatus)
	}
}

func setupHygieneCLIHome(t *testing.T, cfgText string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfgPath := filepath.Join(home, ".hev", "config.toml")
	t.Setenv("HEV_CONFIG", cfgPath)
	t.Setenv("HEV_ORDERS_DIR", filepath.Join(home, "orders"))
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	t.Setenv("TMP", tmpDir)
	t.Setenv("TEMP", tmpDir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func runHygieneCLI(args ...string) (string, error) {
	cmd := newHygieneCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func stubHygieneExec(t *testing.T, fn func(ctx context.Context, name string, args ...string) ([]byte, error)) {
	t.Helper()
	saved := hygieneRunner
	hygieneRunner.SystemExec = fn
	hygieneRunner.SystemStatusPath = filepath.Join(t.TempDir(), "system-status.json")
	hygieneRunner.HelperRunTimeout = 5 * time.Second
	hygieneRunner.HelperStatusTimeout = 5 * time.Second
	t.Cleanup(func() { hygieneRunner = saved })
}

// Rule: `run --system --dry-run` only queries docker; no prune runs.
func TestHygieneCLISystemDryRun(t *testing.T) {
	setupHygieneCLIHome(t, "[hygiene]\nmin_free_gb = 0\nprune_running_prefixes = [\"labtest-\"]\nprune_running_after = \"2h\"\n")
	var calls []string
	stubHygieneExec(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		switch {
		case name == "docker" && args[0] == "version":
			return []byte("1.47\n"), nil
		case name == "docker" && strings.Join(args, " ") == "system df -v":
			return []byte("Local Volumes space usage:\nVOLUME NAME LINKS SIZE\n"), nil
		case name == "docker" && args[0] == "system":
			return []byte(`{"Type":"Local Volumes","TotalCount":"9","Active":"1","Size":"2TB","Reclaimable":"1.5TB (75%)"}` + "\n"), nil
		case name == "docker" && args[0] == "ps":
			return []byte(strings.Repeat("a", 64) + "\tlabtest-old\t2020-01-01 12:00:00 +0000 UTC\n"), nil
		}
		return nil, errors.New("unexpected")
	})
	out, err := runHygieneCLI("run", "--system", "--dry-run", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var rep hygiene.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	if !rep.System || !rep.DryRun || rep.Docker == nil || rep.Docker.Usage[0].ReclaimableBytes != 1_500_000_000_000 {
		t.Fatalf("unexpected report: %s", out)
	}
	for _, c := range calls {
		if strings.Contains(c, " prune ") || strings.HasPrefix(c, "docker rm ") {
			t.Fatalf("dry-run executed %q", c)
		}
	}
	text, err := runHygieneCLI("run", "--system", "--dry-run")
	if err != nil || !strings.Contains(text, "planned: docker network prune -f") ||
		!strings.Contains(text, "planned: docker rm -f (labtest-old)") || strings.Contains(text, "dispatch runs") {
		t.Fatalf("text output (%v):\n%s", err, text)
	}
	calls = nil
	status, err := runHygieneCLI("status", "--system")
	if err != nil || !strings.Contains(status, "Local Volumes") {
		t.Fatalf("status --system (%v):\n%s", err, status)
	}
	if len(calls) != 3 {
		t.Fatalf("status must only query usage and version: %v", calls)
	}
}

// Rule: a refused `sudo -n` leaves unprivileged run/status successful with a
// redacted warning.
func TestHygieneCLIDelegationDegrades(t *testing.T) {
	home := setupHygieneCLIHome(t, "[hygiene]\nmin_free_gb = 0\nthin_apfs_snapshots = false\nsystem_helper = \"/usr/local/sbin/hev-hygiene-system\"\n")
	var calls [][]string
	stubHygieneExec(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		return []byte("sudo: a password is required " + home), &exec.ExitError{}
	})
	for _, args := range [][]string{{"run", "--dry-run"}, {"status"}, {"status", "--json"}} {
		out, err := runHygieneCLI(args...)
		if err != nil {
			t.Fatalf("%v failed: %v\n%s", args, err, out)
		}
		if !strings.Contains(out, "sudo -n was refused") || strings.Contains(out, home) || strings.Contains(out, "password is required") {
			t.Fatalf("%v output not degraded/redacted:\n%s", args, out)
		}
	}
	if len(calls) != 3 || calls[0][0] != "sudo" || calls[0][1] != "-n" || calls[0][2] != "/usr/local/sbin/hev-hygiene-system" {
		t.Fatalf("unexpected calls: %v", calls)
	}
}

// Rule: system-units prints the four templates for a valid --user and refuses
// anything else without printing templates.
func TestHygieneCLISystemUnits(t *testing.T) {
	out, err := runHygieneCLI("system-units", "--user", "cluster-chief")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"# ==> /usr/local/sbin/hev-hygiene-system (root:root 0755) <==",
		"# ==> /etc/sudoers.d/hev-hygiene-system (root:root 0440) <==",
		"# ==> /etc/systemd/system/hev-hygiene-system.service (root:root 0644) <==",
		"# ==> /etc/systemd/system/hev-hygiene-system.timer (root:root 0644) <==",
		"cluster-chief ALL=(root) NOPASSWD: /usr/local/sbin/hev-hygiene-system run --json",
		"ExecStart=/usr/local/bin/hev hygiene run --system",
		"StateDirectory=hev",
		"/root/.hev/config.toml",
		"docker_df_timeout",
		"prune_volume_prefixes",
		"registry_gc_containers",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	def, err := runHygieneCLI("system-units")
	if err != nil || !strings.Contains(def, "\nhev ALL=(root) NOPASSWD:") {
		t.Fatalf("default user (%v):\n%s", err, def)
	}
	for _, bad := range []string{"", "bad user", "hev;id", "$(id)", "Root", "-x"} {
		out, err := runHygieneCLI("system-units", "--user", bad)
		if err == nil || strings.Contains(out, "NOPASSWD") {
			t.Fatalf("--user %q accepted:\n%s", bad, out)
		}
	}
}

func TestHygieneCLITraceFlags(t *testing.T) {
	home := setupHygieneCLIHome(t, "[hygiene]\nmin_free_gb = 0\nprune_traces = false\n")
	saved := hygieneRunner
	t.Cleanup(func() { hygieneRunner = saved })
	hygieneRunner.Home = home
	hygieneRunner.TempDir = t.TempDir()
	hygieneRunner.DispatchDir = home
	hygieneRunner.DiskFree = func(string) (uint64, error) { return 100 << 30, nil }
	now := time.Now().UTC()
	hygieneRunner.Now = func() time.Time { return now }
	p := filepath.Join(home, ".codex/sessions/2020/01/01/rollout.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("trace\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-10 * 24 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(home, ".hev/index-state.json")
	proof, _ := json.Marshal(map[string]any{"units": map[string]string{p: fmt.Sprintf("%d-%d", info.Size(), info.ModTime().UnixNano())}})
	if err := os.WriteFile(statePath, proof, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"run", "--dry-run", "--json"}, {"run", "--prune-traces", "--dry-run", "--json"}, {"run", "--prune-traces", "--prune-traces-after", "7d", "--dry-run", "--json"}} {
		out, err := runHygieneCLI(args...)
		if err != nil {
			t.Fatal(err, out)
		}
		var rep hygiene.Report
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatal(err, out)
		}
		want := 0
		if len(args) > 5 {
			want = 1
		}
		if rep.Traces.Pruned != want {
			t.Fatalf("%v: %+v", args, rep.Traces)
		}
		if strings.Contains(out, home) {
			t.Fatal("home leaked", out)
		}
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal("dry-run removed trace", err)
	}
	if _, err := os.Stat(hygiene.StatePath(home)); !os.IsNotExist(err) {
		t.Fatal("dry-run wrote state", err)
	}
	after, _ := os.ReadFile(statePath)
	if !bytes.Equal(proof, after) {
		t.Fatal("index state changed")
	}
	for _, value := range []string{"23h", "secret-value", "0d"} {
		out, err := runHygieneCLI("run", "--prune-traces-after", value, "--dry-run")
		if err == nil || strings.Contains(out, value) || strings.Contains(out, home) {
			t.Fatalf("bad age rejection: %s %v", out, err)
		}
	}
	human, err := runHygieneCLI("run", "--prune-traces", "--prune-traces-after", "7d", "--dry-run")
	if err != nil || !strings.Contains(human, "Trace pruning: enabled=true after=7d pruned=1") {
		t.Fatal(human, err)
	}
	status, err := runHygieneCLI("status")
	if err != nil || !strings.Contains(status, "Prune traces: false  After: 336h") || !strings.Contains(status, "Last trace cleanup:") {
		t.Fatal(status, err)
	}
}
