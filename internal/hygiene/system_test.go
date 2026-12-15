package hygiene

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
)

// Rule: system_helper must be a clean absolute path with no "..", whitespace
// or shell metacharacters; prune_docker_after must be a positive duration.
func TestSystemConfigValidationBothSides(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.PruneDockerAfterDuration() != 24*time.Hour || cfg.PruneUnlabeledNamedVolumes || cfg.SystemHelper != "" {
		t.Fatalf("unexpected system defaults: %+v", cfg)
	}

	kept := []string{
		"/usr/local/sbin/hev-hygiene-system",
		"/opt/hev/bin/hev_hygiene.system",
		"/usr/sbin/hev+helper",
	}
	for _, p := range kept {
		c := Config{SystemHelper: p, PruneDockerAfter: "12h", PruneUnlabeledNamedVolumes: true}
		if err := c.Validate(); err != nil {
			t.Errorf("system_helper %q refused: %v", p, err)
		}
	}
	refused := []string{
		"usr/local/sbin/hev-hygiene-system",
		"./hev-hygiene-system",
		"hev-hygiene-system",
		"~/bin/helper",
		"/usr/local/../bin/sh",
		"/usr/local/sbin/..",
		"/usr/./sbin/helper",
		"/usr//sbin/helper",
		"/usr/sbin/helper/",
		"/",
		"/usr/local/sbin/hev hygiene",
		"/usr/local/sbin/helper\t",
		"/usr/local/sbin/helper\n",
		"/usr/local/sbin/helper;rm",
		"/usr/local/sbin/helper|sh",
		"/usr/local/sbin/helper&",
		"/usr/local/sbin/$(id)",
		"/usr/local/sbin/`id`",
		"/usr/local/sbin/'x'",
		"/usr/local/sbin/\"x\"",
		"/usr/local/sbin/x>y",
		"/usr/local/sbin/x*",
		`C:\hev\helper.exe`,
	}
	for _, p := range refused {
		c := Config{SystemHelper: p}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "system_helper") {
			t.Errorf("system_helper %q accepted (err=%v)", p, err)
		}
	}

	for _, d := range []string{"1h", "24h", "90m", "168h"} {
		c := Config{PruneDockerAfter: d}
		if err := c.Validate(); err != nil {
			t.Errorf("prune_docker_after %q refused: %v", d, err)
		}
	}
	for _, d := range []string{"0s", "0", "-1h", "abc", "24 h", "1d"} {
		c := Config{PruneDockerAfter: d}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "prune_docker_after") {
			t.Errorf("prune_docker_after %q accepted (err=%v)", d, err)
		}
	}

	// The TOML fields load and unknown keys are still refused.
	dir := t.TempDir()
	p := filepath.Join(dir, "config.toml")
	text := "[hygiene]\nsystem_helper = \"/usr/local/sbin/hev-hygiene-system\"\nprune_docker_after = \"48h\"\nprune_unlabeled_named_volumes = true\n"
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.SystemHelper != "/usr/local/sbin/hev-hygiene-system" || loaded.PruneDockerAfterDuration() != 48*time.Hour || !loaded.PruneUnlabeledNamedVolumes {
		t.Fatalf("unexpected loaded config: %+v", loaded)
	}
	if err := os.WriteFile(p, []byte("[hygiene]\nsystem_helper = \"bin/helper\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("Load accepted relative system_helper")
	}
}

const fakeDF = `{"Active":"3","Reclaimable":"1.2GB (20%)","Size":"6GB","TotalCount":"10","Type":"Images"}
{"Active":"1","Reclaimable":"512kB (50%)","Size":"1MB","TotalCount":"4","Type":"Containers"}
{"Active":"2","Reclaimable":"1.54TB (99%)","Size":"1.55TB","TotalCount":"900","Type":"Local Volumes"}
{"Active":"0","Reclaimable":"20GB","Size":"20GB","TotalCount":"50","Type":"Build Cache"}
`

type fakeDocker struct {
	mu          sync.Mutex
	calls       [][]string
	api         string
	versionErr  error
	noDeadline  bool
	reclaimed   string
	failCommand string
	running     string
	listErr     error
}

func (f *fakeDocker) exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := ctx.Deadline(); !ok {
		f.noDeadline = true
	}
	f.calls = append(f.calls, append([]string{name}, args...))
	if name != "docker" {
		return nil, errors.New("unexpected command " + name)
	}
	switch {
	case len(args) > 0 && args[0] == "version":
		if f.versionErr != nil {
			return nil, f.versionErr
		}
		return []byte(f.api + "\n"), nil
	case slices.Equal(args, []string{"system", "df", "-v"}):
		return []byte("Local Volumes space usage:\nVOLUME NAME LINKS SIZE\n"), nil
	case len(args) > 1 && args[0] == "system" && args[1] == "df":
		return []byte(fakeDF), nil
	case slices.Equal(args, []string{"ps", "--filter", "status=running", "--no-trunc", "--format", dockerRunningFormat}):
		return []byte(f.running), f.listErr
	case len(args) > 1 && args[0] == "rm" && args[1] == "-f":
		return nil, nil
	case slices.Equal(args, []string{"network", "prune", "-f"}):
		return nil, nil
	case len(args) > 1 && args[1] == "prune":
		if strings.Join(args, " ") == f.failCommand {
			return nil, &exec.ExitError{}
		}
		return []byte("Deleted: x\nTotal reclaimed space: " + f.reclaimed + "\n"), nil
	}
	return nil, errors.New("unexpected docker args")
}

func (f *fakeDocker) prunes() []string {
	var out []string
	for _, c := range f.calls {
		if len(c) > 2 && c[2] == "prune" {
			out = append(out, strings.Join(c, " "))
		}
	}
	return out
}

func systemRunner(t *testing.T, f *fakeDocker) Runner {
	return Runner{
		Home:             t.TempDir(),
		DockerRoot:       "/var/lib/docker",
		SystemStatusPath: filepath.Join(t.TempDir(), "system-status.json"),
		DiskFree:         func(string) (uint64, error) { return 100 * BytesPerGiB, nil },
		SystemExec:       f.exec,
		ExecCommand: func(context.Context, string, ...string) ([]byte, error) {
			t.Fatal("system pass must not use ExecCommand")
			return nil, nil
		},
	}
}

// Rule: --system --dry-run runs only read-only docker queries and plans the
// prune commands without executing any of them.
func TestRunSystemDryRunExecutesNoPrune(t *testing.T) {
	f := &fakeDocker{api: "1.47", reclaimed: "1GB"}
	r := systemRunner(t, f)
	cfg := DefaultConfig()
	cfg.PruneUnlabeledNamedVolumes = true
	rep, err := r.RunSystem(context.Background(), cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.prunes()) != 0 {
		t.Fatalf("dry-run executed prunes: %v", f.prunes())
	}
	wantCalls := [][]string{
		{"docker", "version", "--format", "{{.Server.APIVersion}}"},
		{"docker", "system", "df", "--format", "{{json .}}"},
		{"docker", "system", "df", "-v"},
	}
	if !slices.EqualFunc(f.calls, wantCalls, slices.Equal[[]string]) {
		t.Fatalf("dry-run calls = %v, want %v", f.calls, wantCalls)
	}
	if !rep.DryRun || !rep.System || rep.Docker == nil || rep.BytesFreed != 0 {
		t.Fatalf("unexpected dry-run report: %+v", rep)
	}
	if len(rep.Docker.Usage) != 4 || rep.Docker.Usage[2].Type != "Local Volumes" ||
		rep.Docker.Usage[2].ReclaimableBytes != 1_540_000_000_000 || rep.Docker.Usage[2].TotalCount != 900 {
		t.Fatalf("unexpected usage: %+v", rep.Docker.Usage)
	}
	if len(rep.Docker.Actions) != 6 {
		t.Fatalf("want 6 planned actions, got %+v", rep.Docker.Actions)
	}
	for _, a := range rep.Docker.Actions {
		if a.Action != "planned" {
			t.Fatalf("dry-run action not planned: %+v", a)
		}
	}
	if rep.Docker.Actions[1].Command != "docker network prune -f" {
		t.Fatalf("network prune missing from dry-run plan: %+v", rep.Docker.Actions)
	}
	if f.noDeadline {
		t.Fatal("docker query ran without a deadline")
	}
	if _, err := os.Stat(filepath.Join(r.Home, ".hev")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created hygiene state: %v", err)
	}
}

// Rule: the default system pass prunes volumes with `-f` only (anonymous
// volumes); the opt-in all-volume prune always carries the hev.persistent
// filter; every prune has a deadline.
func TestRunSystemPrunePlanProtectsNamedVolumes(t *testing.T) {
	f := &fakeDocker{api: "1.47", reclaimed: "1.5GB"}
	r := systemRunner(t, f)
	rep, err := r.RunSystem(context.Background(), DefaultConfig(), false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"docker container prune -f --filter until=24h",
		"docker network prune -f",
		"docker volume prune -f --filter label!=hev.persistent=true",
		"docker builder prune -af --filter until=24h",
		"docker image prune -af --filter until=24h",
	}
	if got := f.prunes(); !slices.Equal(got, want) {
		t.Fatalf("default prunes = %q, want %q", got, want)
	}
	if f.noDeadline {
		t.Fatal("docker prune ran without a deadline")
	}
	if rep.BytesFreed != 4*1_500_000_000 || rep.Docker.BytesFreed != rep.BytesFreed {
		t.Fatalf("bytes freed = %d", rep.BytesFreed)
	}

	f2 := &fakeDocker{api: "1.47", reclaimed: "0B"}
	r2 := systemRunner(t, f2)
	cfg := DefaultConfig()
	cfg.PruneUnlabeledNamedVolumes = true
	cfg.PruneDockerAfter = "72h"
	if _, err := r2.RunSystem(context.Background(), cfg, false); err != nil {
		t.Fatal(err)
	}
	want = []string{
		"docker container prune -f --filter until=72h",
		"docker network prune -f",
		"docker volume prune -f --filter label!=hev.persistent=true",
		"docker volume prune -af --filter label!=hev.persistent=true",
		"docker builder prune -af --filter until=72h",
		"docker image prune -af --filter until=72h",
	}
	if got := f2.prunes(); !slices.Equal(got, want) {
		t.Fatalf("opt-in prunes = %q, want %q", got, want)
	}
}

// Rule: daemons older than API 1.42 prune named volumes on `volume prune -f`,
// so the system pass skips every volume prune there and keeps the rest.
func TestRunSystemSkipsVolumePruneOnOldDocker(t *testing.T) {
	f := &fakeDocker{api: "1.41", reclaimed: "0B"}
	r := systemRunner(t, f)
	cfg := DefaultConfig()
	cfg.PruneUnlabeledNamedVolumes = true
	rep, err := r.RunSystem(context.Background(), cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range f.prunes() {
		if strings.Contains(p, "volume") {
			t.Fatalf("old docker ran volume prune: %s", p)
		}
	}
	if len(f.prunes()) != 4 {
		t.Fatalf("old docker should still prune containers, networks, cache and images: %v", f.prunes())
	}
	skipped := 0
	for _, a := range rep.Docker.Actions {
		if a.Action == "skipped" {
			skipped++
		}
	}
	if skipped != 2 {
		t.Fatalf("want 2 skipped volume prunes, got %+v", rep.Docker.Actions)
	}
}

// Rule: a volume prune is refused unless it carries
// --filter label!=hev.persistent=true; only the supported prune subcommands pass.
func TestCheckDockerPruneBothSides(t *testing.T) {
	for _, args := range DockerPrunePlan(Config{PruneUnlabeledNamedVolumes: true, PruneDockerAfter: "24h"}) {
		if err := CheckDockerPrune(args); err != nil {
			t.Errorf("plan command %v refused: %v", args, err)
		}
	}
	keep := [][]string{
		{"volume", "prune", "-f", "--filter", "label!=hev.persistent=true"},
		{"volume", "prune", "-a", "-f", "--filter", "label!=hev.persistent=true"},
		{"volume", "prune", "--all", "--force", "--filter=label!=hev.persistent=true"},
	}
	for _, args := range keep {
		if err := CheckDockerPrune(args); err != nil {
			t.Errorf("%v refused: %v", args, err)
		}
	}
	refuse := [][]string{
		{"volume", "prune", "-f"},
		{"volume", "prune", "--force"},
		{"volume", "prune", "-af"},
		{"volume", "prune", "-fa"},
		{"volume", "prune", "-a", "-f"},
		{"volume", "prune", "-f", "--all"},
		{"volume", "prune", "--all=true", "-f"},
		{"volume", "prune", "-af", "--filter", "label!=other=true"},
		{"volume", "prune", "-af", "--filter", "label=hev.persistent=true"},
		{"volume", "prune", "-af", "--filter"},
		{"system", "prune", "-af"},
		{"network", "rm", "bridge"},
		{"volume", "rm", "data"},
		{"volume"},
	}
	for _, args := range refuse {
		if err := CheckDockerPrune(args); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	// Default plan never asks for all volumes.
	for _, args := range DockerPrunePlan(DefaultConfig()) {
		if args[0] == "volume" && (slices.Contains(args, "-af") || slices.Contains(args, "-a") || slices.Contains(args, "--all")) {
			t.Fatalf("default plan prunes all volumes: %v", args)
		}
	}
}

// Rule: missing docker or an unreachable daemon is a structured skip, never a
// pass failure, and nothing is pruned.
func TestRunSystemSkipsWithoutDocker(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&exec.Error{Name: "docker", Err: exec.ErrNotFound}, "not installed"},
		{&exec.ExitError{}, "unreachable"},
	}
	for _, tc := range cases {
		f := &fakeDocker{versionErr: tc.err}
		r := systemRunner(t, f)
		rep, err := r.RunSystem(context.Background(), DefaultConfig(), false)
		if err != nil {
			t.Fatalf("RunSystem failed: %v", err)
		}
		if rep.Docker == nil || !strings.Contains(rep.Docker.SkippedReason, tc.want) || len(f.prunes()) != 0 || len(f.calls) != 1 {
			t.Fatalf("unexpected skip report %+v calls=%v", rep.Docker, f.calls)
		}
		st, err := r.SystemStatus(context.Background(), DefaultConfig())
		if err != nil || st.Docker == nil || !strings.Contains(st.Docker.SkippedReason, tc.want) {
			t.Fatalf("status skip: %+v %v", st.Docker, err)
		}
	}

	// Failure of one prune is recorded and the rest still run.
	f := &fakeDocker{api: "1.47", reclaimed: "1GB", failCommand: "builder prune -af --filter until=24h"}
	r := systemRunner(t, f)
	rep, err := r.RunSystem(context.Background(), DefaultConfig(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.prunes()) != 5 || len(rep.Errors) != 1 || !strings.Contains(rep.Errors[0], "builder prune") {
		t.Fatalf("unexpected failure handling: prunes=%v errors=%v", f.prunes(), rep.Errors)
	}
}

func TestParseDockerSystemDF(t *testing.T) {
	if _, err := ParseDockerSystemDF([]byte("not json\n")); err == nil {
		t.Fatal("accepted junk")
	}
	if _, err := ParseDockerSystemDF(nil); err == nil {
		t.Fatal("accepted empty output")
	}
	var many strings.Builder
	for range 100 {
		many.WriteString(`{"Type":"Images","TotalCount":1,"Active":0,"Size":"1kB","Reclaimable":"1kB"}` + "\n")
	}
	rows, err := ParseDockerSystemDF([]byte(many.String()))
	if err != nil || len(rows) != maxDockerUsageRows || rows[0].TotalCount != 1 || rows[0].SizeBytes != 1000 {
		t.Fatalf("rows not capped or parsed: %d %v", len(rows), err)
	}
	for in, want := range map[string]uint64{"0B": 0, "512kB": 512_000, "1.5GiB": 3 << 29, "2TB (90%)": 2e12, "bogus": 0} {
		if got := parseDockerSize(in); got != want {
			t.Errorf("parseDockerSize(%q) = %d, want %d", in, got, want)
		}
	}
}

type fakeSudo struct {
	calls   [][]string
	out     []byte
	err     error
	block   bool
	deadOK  bool
	dfCalls int
}

func (f *fakeSudo) exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	_, f.deadOK = ctx.Deadline()
	f.calls = append(f.calls, append([]string{name}, args...))
	if name != "sudo" {
		f.dfCalls++
		return nil, errors.New("unprivileged pass must not call docker directly")
	}
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.out, f.err
}

func helperRunner(t *testing.T, f *fakeSudo) Runner {
	home := t.TempDir()
	return Runner{
		Home: home,
		// Delegation tests must never compact the operator's real dispatch tree.
		CompactRuns:      func(dispatch.CompactOptions) (dispatch.CompactReport, error) { return dispatch.CompactReport{}, nil },
		TempDir:          t.TempDir(),
		DispatchDir:      home,
		OS:               "linux",
		DiskFree:         func(string) (uint64, error) { return 100 * BytesPerGiB, nil },
		SystemExec:       f.exec,
		SystemStatusPath: filepath.Join(home, "system-status.json"),
	}
}

func helperConfig() Config {
	cfg := DefaultConfig()
	cfg.SystemHelper = "/usr/local/sbin/hev-hygiene-system"
	zero := 0
	cfg.MinFreeGB = &zero
	return cfg
}

// Rule: with system_helper set, an unprivileged run/status calls exactly
// `sudo -n <helper> <verb> [--dry-run] --json` with a deadline and merges the
// helper's Docker report and bytes freed.
func TestDelegatedRunAndStatusUseFixedArgv(t *testing.T) {
	helperRep := Report{
		System:     true,
		BytesFreed: 5_000_000_000,
		Docker: &DockerReport{
			APIVersion: "1.47",
			Usage:      []DockerUsage{{Type: "Local Volumes", ReclaimableBytes: 7}},
			Actions:    []DockerAction{{Command: "docker volume prune -f", Action: "ran", ReclaimedBytes: 5_000_000_000}},
			BytesFreed: 5_000_000_000,
		},
		Errors: []string{"docker: builder prune timed out"},
	}
	b, _ := json.Marshal(helperRep)
	f := &fakeSudo{out: b}
	r := helperRunner(t, f)
	rep, err := r.Run(context.Background(), helperConfig(), false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"sudo", "-n", "/usr/local/sbin/hev-hygiene-system", "run", "--json"}
	if len(f.calls) != 1 || !slices.Equal(f.calls[0], want) || !f.deadOK {
		t.Fatalf("calls = %v deadline=%t, want %v", f.calls, f.deadOK, want)
	}
	if rep.Docker == nil || !rep.Docker.Delegated || rep.Docker.Usage[0].ReclaimableBytes != 7 || rep.BytesFreed < 5_000_000_000 {
		t.Fatalf("docker not merged: %+v bytes=%d", rep.Docker, rep.BytesFreed)
	}
	if !slices.Contains(rep.Errors, "system: docker: builder prune timed out") {
		t.Fatalf("helper errors not merged: %v", rep.Errors)
	}

	// Dry-run passes --dry-run and does not count helper bytes.
	helperRep.DryRun = true
	b, _ = json.Marshal(helperRep)
	f = &fakeSudo{out: b}
	r = helperRunner(t, f)
	dry, err := r.Run(context.Background(), helperConfig(), true)
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"sudo", "-n", "/usr/local/sbin/hev-hygiene-system", "run", "--dry-run", "--json"}
	if len(f.calls) != 1 || !slices.Equal(f.calls[0], want) || dry.BytesFreed != 0 || dry.Docker == nil {
		t.Fatalf("dry-run calls = %v bytes=%d", f.calls, dry.BytesFreed)
	}

	st := StatusReport{System: true, Docker: &DockerReport{APIVersion: "1.47", Usage: []DockerUsage{{Type: "Images", SizeBytes: 9}}}}
	b, _ = json.Marshal(st)
	f = &fakeSudo{out: b}
	r = helperRunner(t, f)
	got, err := r.StatusContext(context.Background(), helperConfig())
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"sudo", "-n", "/usr/local/sbin/hev-hygiene-system", "status", "--json"}
	if len(f.calls) != 1 || !slices.Equal(f.calls[0], want) || !f.deadOK {
		t.Fatalf("status calls = %v, want %v", f.calls, want)
	}
	if got.Docker == nil || !got.Docker.Delegated || got.Docker.Usage[0].SizeBytes != 9 {
		t.Fatalf("status docker not merged: %+v", got.Docker)
	}

	// Without system_helper there is no sudo call at all.
	f = &fakeSudo{}
	r = helperRunner(t, f)
	cfg := helperConfig()
	cfg.SystemHelper = ""
	if rep, err := r.Run(context.Background(), cfg, true); err != nil || rep.Docker != nil || len(f.calls) != 0 {
		t.Fatalf("run without helper delegated: calls=%v docker=%+v err=%v", f.calls, rep.Docker, err)
	}
}

// Rule: a failing `sudo -n` never fails the unprivileged pass, and the
// warning carries no command output, local paths or secrets.
func TestDelegationFailureDegradesWithRedactedWarning(t *testing.T) {
	leak := []byte("sudo: a password is required for /home/alice/.local/bin/hev token=s3cr3t\n")
	cases := []struct {
		name string
		f    *fakeSudo
		want string
	}{
		{"password-required", &fakeSudo{out: leak, err: &exec.ExitError{}}, "sudo -n was refused"},
		{"sudo-missing", &fakeSudo{err: &exec.Error{Name: "sudo", Err: exec.ErrNotFound}}, "sudo is not installed"},
		{"garbage-output", &fakeSudo{out: leak}, "unreadable output"},
		{"no-system-report", &fakeSudo{out: []byte(`{"dry_run":false}`)}, "no system report"},
		{"timeout", &fakeSudo{block: true}, "timed out"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := helperRunner(t, tc.f)
			r.HelperRunTimeout = 50 * time.Millisecond
			r.HelperStatusTimeout = 50 * time.Millisecond
			rep, err := r.Run(context.Background(), helperConfig(), false)
			if err != nil {
				t.Fatalf("delegation failure failed the pass: %v", err)
			}
			st, err := r.StatusContext(context.Background(), helperConfig())
			if err != nil {
				t.Fatalf("delegation failure failed status: %v", err)
			}
			if rep.Docker == nil || !strings.Contains(rep.Docker.Error, tc.want) || st.Docker == nil || !strings.Contains(st.Docker.Error, tc.want) {
				t.Fatalf("want %q, got run=%+v status=%+v", tc.want, rep.Docker, st.Docker)
			}
			b, _ := json.Marshal(struct {
				R Report
				S StatusReport
			}{rep, st})
			for _, bad := range []string{"/home/alice", ".local", "s3cr3t", "password is required", r.Home} {
				if strings.Contains(string(b), bad) {
					t.Fatalf("output leaks %q: %s", bad, b)
				}
			}
			if s, err := readState(r.Home); err != nil || strings.Contains(s.LastError, "alice") || !strings.Contains(s.LastError, tc.want) {
				t.Fatalf("state last_error = %q (%v)", s.LastError, err)
			}
		})
	}
}

// Rule: system-units accepts only plain login names and its templates run the
// root-owned /usr/local/bin/hev, never a binary under a home directory.
func TestSystemUnitsBothSides(t *testing.T) {
	for _, u := range []string{"hev", "cluster-chief", "_svc", "a1_b-2"} {
		if _, err := SystemUnits(u); err != nil {
			t.Errorf("user %q refused: %v", u, err)
		}
	}
	for _, u := range []string{"", "Hev", "1hev", "-hev", "hev chief", "hev;id", "hev$x", "hev\n", "ALL", "%admin", "hev,root", strings.Repeat("a", 33)} {
		if _, err := SystemUnits(u); err == nil {
			t.Errorf("user %q accepted", u)
		}
	}
	files, err := SystemUnits("cluster-chief")
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{}
	for _, f := range files {
		paths[f.Path] = f.Content
		for _, line := range strings.Split(f.Content, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if strings.Contains(line, ".local") || strings.Contains(line, "~") || strings.Contains(line, "$HOME") {
				t.Errorf("%s runs a home binary: %q", f.Path, line)
			}
		}
	}
	wrapper := paths[SystemHelperPath]
	sudoers := paths["/etc/sudoers.d/hev-hygiene-system"]
	service := paths["/etc/systemd/system/hev-hygiene-system.service"]
	timer := paths["/etc/systemd/system/hev-hygiene-system.timer"]
	if !strings.Contains(wrapper, "HEV=/usr/local/bin/hev\n") || !strings.Contains(wrapper, "~/.local/bin/hev") || strings.Count(wrapper, "exec \"$HEV\" hygiene") != 3 {
		t.Fatalf("wrapper template:\n%s", wrapper)
	}
	wantRule := "cluster-chief ALL=(root) NOPASSWD: /usr/local/sbin/hev-hygiene-system run --json, /usr/local/sbin/hev-hygiene-system run --dry-run --json, /usr/local/sbin/hev-hygiene-system status --json\n"
	if !strings.Contains(sudoers, wantRule) || strings.Contains(sudoers, "{{USER}}") || strings.Contains(sudoers, "NOPASSWD: ALL") {
		t.Fatalf("sudoers template:\n%s", sudoers)
	}
	if !strings.Contains(service, "ExecStart=/usr/local/bin/hev hygiene run --system\n") || !strings.Contains(service, "Type=oneshot") {
		t.Fatalf("service template:\n%s", service)
	}
	if !strings.Contains(timer, "OnCalendar=*-*-* 00/4:00:00") || !strings.Contains(timer, "WantedBy=timers.target") {
		t.Fatalf("timer template:\n%s", timer)
	}
}

// Rule: the wrapper execs hev only for `run --json`, `run --dry-run --json`
// and `status --json`, always adding --system; everything else exits 64.
func TestSystemHelperWrapperArgvBothSides(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell wrapper")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	fakeHev := filepath.Join(dir, "hev")
	if err := os.WriteFile(fakeHev, []byte("#!/bin/sh\necho \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	files, _ := SystemUnits("hev")
	wrapper := files[0].Content
	// Point the wrapper at the fake binary and drop the root-ownership check,
	// which a test cannot satisfy; the argv rules are what is under test.
	start := strings.Index(wrapper, "if [ -z \"$(find")
	end := strings.Index(wrapper, "fi\n") + len("fi\n")
	if start < 0 || end <= start {
		t.Fatal("ownership check not found in wrapper")
	}
	wrapper = wrapper[:start] + wrapper[end:]
	wrapper = strings.Replace(wrapper, "HEV=/usr/local/bin/hev", "HEV="+fakeHev, 1)
	script := filepath.Join(dir, "wrapper")
	if err := os.WriteFile(script, []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, int) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, sh, append([]string{script}, args...)...)
		out, err := cmd.Output()
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out)), code
	}
	kept := map[string][]string{
		"hygiene run --system --json":           {"run", "--json"},
		"hygiene run --system --dry-run --json": {"run", "--dry-run", "--json"},
		"hygiene status --system --json":        {"status", "--json"},
	}
	for want, args := range kept {
		if out, code := run(args...); code != 0 || out != want {
			t.Errorf("wrapper %v = %q (%d), want %q", args, out, code, want)
		}
	}
	refused := [][]string{
		{},
		{"run"},
		{"status"},
		{"run", "--dry-run"},
		{"run", "--json", "--extra"},
		{"run", "--json", ""},
		{"run:--json"},
		{"run", "--json:"},
		{"status", "--json", "--dry-run"},
		{"prune", "--json"},
		{"run;id", "--json"},
		{"--json", "run"},
		{"status", "--json", "; id"},
	}
	for _, args := range refused {
		if out, code := run(args...); code != 64 || out != "" {
			t.Errorf("wrapper accepted %q: out=%q code=%d", args, out, code)
		}
	}
}

// Rule: the sudoers template parses with the host's visudo (when present).
func TestSystemUnitsSudoersParses(t *testing.T) {
	visudo, err := exec.LookPath("visudo")
	if err != nil {
		if _, statErr := os.Stat("/usr/sbin/visudo"); statErr != nil {
			t.Skip("visudo not installed")
		}
		visudo = "/usr/sbin/visudo"
	}
	files, err := SystemUnits("cluster-chief")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "hev-hygiene-system")
	if err := os.WriteFile(p, []byte(files[1].Content), 0o440); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, visudo, "-cf", p).CombinedOutput()
	if strings.Contains(string(out), "syntax error") || strings.Contains(string(out), "unknown setting") {
		t.Fatalf("sudoers template rejected by visudo: %s", out)
	}
	if err != nil {
		t.Skipf("visudo could not check the file here: %v", err)
	}
}

// Rule: reaping must be explicitly scoped by literal Docker prefixes ending in
// a hyphen and must have a positive age threshold.
func TestValidateRunningPruneBothSides(t *testing.T) {
	for _, age := range []string{"", "30m", "6h"} {
		cfg := Config{PruneRunningPrefixes: []string{"labtest-", "ci.test_1-"}, PruneRunningAfter: age}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("positive or default age %q refused: %v", age, err)
		}
		if age == "" && cfg.PruneRunningAfter != "6h" {
			t.Fatalf("default age = %q, want 6h", cfg.PruneRunningAfter)
		}
	}
	for _, prefix := range []string{"", "-", "labtest", "labtest-*", "lab?test-", "lab[ab]-", "lab;test-", "lab$(test)-", " labtest-", "labtest-\n", "lab test-", "lab/test-"} {
		cfg := Config{PruneRunningPrefixes: []string{"labtest-", prefix}}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "prune_running_prefixes") {
			t.Errorf("invalid prefix %q was not refused: %v", prefix, err)
		}
	}
	for _, age := range []string{"0s", "-1h", "tomorrow"} {
		cfg := Config{PruneRunningPrefixes: []string{"labtest-"}, PruneRunningAfter: age}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "prune_running_after") {
			t.Errorf("invalid age %q was not refused: %v", age, err)
		}
	}
}

// Rule: only an allowlisted primary name strictly older than the threshold
// qualifies. Dry-run reports those same names and executes only queries.
func TestRunSystemReapsOnlyStaleAllowlistedRunningContainers(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	id := func(ch string) string { return strings.Repeat(ch, 64) }
	row := func(ch, name string, age time.Duration, zone *time.Location) string {
		return id(ch) + "\t" + name + "\t" + now.Add(-age).In(zone).String() + "\n"
	}
	list := row("a", "labtest-old", 3*time.Hour, time.UTC) +
		row("b", "labtest-young", time.Hour, time.UTC) +
		row("c", "labtest-boundary", 2*time.Hour, time.UTC) +
		row("d", "labtest", 3*time.Hour, time.UTC) +
		row("e", "production,labtest-parent/alias", 3*time.Hour, time.UTC) +
		row("f", "labtest-parent/alias,ci-old", 3*time.Hour, time.FixedZone("+0530", 19800))
	cfg := Config{PruneRunningPrefixes: []string{"labtest-", "ci-"}, PruneRunningAfter: "2h"}
	for _, tc := range []struct {
		name string
		dry  bool
	}{{"run", false}, {"dry-run", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDocker{api: "1.47", running: list}
			r := systemRunner(t, f)
			r.Now = func() time.Time { return now }
			rep, err := r.RunSystem(context.Background(), cfg, tc.dry)
			if err != nil || len(rep.Errors) != 0 {
				t.Fatalf("run: %v %v", err, rep.Errors)
			}
			if f.noDeadline {
				t.Fatal("Docker ran without a deadline")
			}
			var mutations []string
			for _, call := range f.calls {
				if call[1] != "version" && call[1] != "system" && call[1] != "ps" {
					mutations = append(mutations, strings.Join(call, " "))
				}
			}
			var want []string
			action := "planned"
			if !tc.dry {
				action = "ran"
				want = []string{
					"docker container prune -f --filter until=24h",
					"docker rm -f " + id("a") + " " + id("f"),
					"docker network prune -f",
					"docker volume prune -f --filter label!=hev.persistent=true",
					"docker builder prune -af --filter until=24h",
					"docker image prune -af --filter until=24h",
				}
			}
			if !slices.Equal(mutations, want) {
				t.Fatalf("mutations = %q, want %q", mutations, want)
			}
			if len(rep.Docker.Actions) < 3 {
				t.Fatalf("missing cleanup actions: %+v", rep.Docker.Actions)
			}
			reap, network := rep.Docker.Actions[1], rep.Docker.Actions[2]
			if reap.Command != "docker rm -f" || reap.Action != action ||
				!slices.Equal(reap.ContainerNames, []string{"labtest-old", "ci-old"}) ||
				network.Command != "docker network prune -f" || network.Action != action {
				t.Fatalf("unexpected Docker plan: %+v", rep.Docker.Actions)
			}
		})
	}
}

// Rule: a broken listing fails closed for forced removal and still allows
// network pruning. Warnings do not expose command output or error details.
func TestRunSystemNetworkPrunesWhenRunningListFails(t *testing.T) {
	for _, f := range []*fakeDocker{
		{api: "1.47", listErr: errors.New("private /local/path")},
		{api: "1.47", running: "private /local/path"},
	} {
		r := systemRunner(t, f)
		rep, err := r.RunSystem(context.Background(), Config{PruneRunningPrefixes: []string{"labtest-"}}, false)
		if err != nil || len(rep.Errors) != 1 || !strings.Contains(rep.Errors[0], "docker ps") ||
			strings.Contains(rep.Errors[0], "/local/path") {
			t.Fatalf("unexpected listing failure: %v %v", err, rep.Errors)
		}
		if !slices.Contains(f.prunes(), "docker network prune -f") || slices.ContainsFunc(f.calls, func(call []string) bool {
			return call[1] == "rm"
		}) {
			t.Fatalf("unexpected Docker calls: %v", f.calls)
		}
	}
}
