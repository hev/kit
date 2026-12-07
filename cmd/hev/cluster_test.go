package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/cluster"
	"github.com/hev/kit/internal/testenv"
	"github.com/spf13/cobra"
)

func clusterWait(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		if check() {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("deadline: %s", what)
		case <-tick.C:
		}
	}
}
func TestClusterCLIThreeMembers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix endpoint fixture; pipe compile checked separately")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	key := []byte("0123456789abcdef0123456789abcdef")
	if len(key) != 32 {
		t.Fatal("bad fixture")
	}
	dir := testenv.SocketDir(t)
	endpoint := filepath.Join(dir, "cluster", "agent.sock")
	t.Setenv(cluster.EndpointEnv, endpoint)
	cfg := &cluster.Config{Bind: "127.0.0.1:0", Name: "alpha", KeyRef: "secret://fixture"}
	loader := func(context.Context, string) ([]byte, time.Time, error) { return key, time.Time{}, nil }
	a := cluster.NewService(ctx, cfg, loader, cluster.LocalFacts("alpha", true, 2), nil)
	defer a.Close()
	clusterWait(t, "alpha running", func() bool { return a.Status().Running })
	seeds := []string{a.Status().Bound}
	b := cluster.NewService(ctx, &cluster.Config{Bind: "127.0.0.1:0", Name: "bravo", KeyRef: "secret://fixture", Seeds: seeds}, loader, cluster.LocalFacts("bravo", true, 3), nil)
	defer b.Close()
	c := cluster.NewService(ctx, &cluster.Config{Bind: "127.0.0.1:0", Name: "charlie", KeyRef: "secret://fixture", Seeds: seeds}, loader, cluster.LocalFacts("charlie", false, 0), nil)
	defer c.Close()
	clusterWait(t, "all three alive", func() bool {
		return a.Status().Counts["alive"] == 3 && b.Status().Counts["alive"] == 3 && c.Status().Counts["alive"] == 3 && a.Status().CountersReady && b.Status().CountersReady && c.Status().CountersReady
	})
	now := time.Now().UTC().Truncate(time.Second)
	for i, svc := range []*cluster.Service{a, b, c} {
		facts, e := svc.Counters()
		if e != nil {
			t.Fatal(e)
		}
		if e = facts.SetOwn("requests", cluster.MinuteWindow(now), uint64(i+1)); e != nil {
			t.Fatal(e)
		}
		if e = facts.SetMax("1password", now.Add(time.Duration(i+1)*time.Hour)); e != nil {
			t.Fatal(e)
		}
		if e = facts.SetMeter("1password", cluster.Meter{Label: "account", Limit: 1000, Used: uint64(i + 1), Remaining: 997, Taken: now}); e != nil {
			t.Fatal(e)
		}
	}
	clusterWait(t, "status facts converged", func() bool {
		for _, svc := range []*cluster.Service{a, b, c} {
			facts, e := svc.Counters()
			if e != nil || facts.RollingSum("requests", time.Hour) != 6 || facts.Meter("1password").Node != "charlie" || !facts.Max("1password").Equal(now.Add(3*time.Hour)) {
				return false
			}
		}
		return true
	})
	at := time.Now().UTC().Truncate(time.Second)
	n := func(v int) *int { return &v }
	if e := a.SetActivity(cluster.Activity{AgentsWorking: n(2), AgentsIdle: n(1), HeadlessRuns: n(3), Orchestrators: n(2), At: at}); e != nil {
		t.Fatal(e)
	}
	// bravo stands in for a Windows node: no agent counts.
	if e := b.SetActivity(cluster.Activity{HeadlessRuns: n(0), Orchestrators: n(0), At: at}); e != nil {
		t.Fatal(e)
	}
	// charlie stands in for an older build: it never publishes activity.
	clusterWait(t, "bravo activity reached alpha", func() bool {
		for _, m := range a.Members() {
			if m.Name == "bravo" && m.Activity != nil {
				return true
			}
		}
		return false
	})
	// Owner summaries: alpha and bravo publish, charlie (an older build)
	// does not.
	if e := a.SetOwners(cluster.NewOwnerSummary([]cluster.OwnerCount{{Owner: "macbook/foh-kit-15", Runs: 2, Orchestrators: 1}}, at)); e != nil {
		t.Fatal(e)
	}
	if e := b.SetOwners(cluster.NewOwnerSummary([]cluster.OwnerCount{{Owner: "macbook/foh-kit-15", Runs: 1}, {Owner: "mini/foh-x", Orchestrators: 1}}, at)); e != nil {
		t.Fatal(e)
	}
	clusterWait(t, "bravo owners reached alpha", func() bool {
		for _, m := range a.Members() {
			if m.Name == "bravo" && len(m.Owners) == 2 {
				return true
			}
		}
		return false
	})
	stop, e := cluster.Serve(ctx, a)
	if e != nil {
		t.Fatal(e)
	}
	defer stop()
	config := filepath.Join(dir, "config.toml")
	if e = os.WriteFile(config, []byte(`[cluster]
bind = "127.0.0.1:0"
key_ref = "secret://fixture"
`), 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("HEV_CONFIG", config)
	t.Setenv("PEERS_SELF", "alpha")
	run := func(args ...string) string {
		t.Helper()
		cmd := newClusterCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if e := cmd.Execute(); e != nil {
			t.Fatalf("%v: %v (%s)", args, e, out.String())
		}
		if strings.Contains(out.String(), string(key)) {
			t.Fatal("CLI leaked key")
		}
		return out.String()
	}
	// Readers ask local hevd only: an ssh that would hang (every remote
	// host unreachable) is never run, and ls --json answers well under the
	// 200ms the status bar allows.
	trap := filepath.Join(dir, "bin")
	if e = os.MkdirAll(trap, 0700); e != nil {
		t.Fatal(e)
	}
	sshCalled := filepath.Join(dir, "ssh-called")
	if e = os.WriteFile(filepath.Join(trap, "ssh"), []byte("#!/bin/sh\ntouch "+sshCalled+"\nsleep 30\n"), 0700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("PATH", trap+string(os.PathListSeparator)+os.Getenv("PATH"))
	run("ls", "--json") // warm the process (first cobra and socket setup)
	var slowest time.Duration
	var ownersJSON string
	for range 5 {
		began := time.Now()
		ownersJSON = run("ls", "--json")
		slowest = max(slowest, time.Since(began))
	}
	t.Logf("hev cluster ls --json with ssh unreachable: slowest of 5 runs %s", slowest)
	if slowest >= 200*time.Millisecond {
		t.Fatalf("cluster ls --json took %s", slowest)
	}
	if _, e := os.Stat(sshCalled); e == nil {
		t.Fatal("cluster ls ran ssh")
	}
	// The same through a whole hev process, as the picker runs it.
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	procHome := filepath.Join(dir, "home")
	if e = os.MkdirAll(procHome, 0700); e != nil {
		t.Fatal(e)
	}
	// One warm-up run (first exec pages the binary in), then five timed.
	var took []time.Duration
	for i := range 6 {
		proc := exec.Command(exe, "cluster", "ls", "--json")
		proc.Env = append(os.Environ(), "HEV_TEST_AS_HEV=1", "HOME="+procHome, "USERPROFILE="+procHome)
		began := time.Now()
		out, err := proc.Output()
		d := time.Since(began)
		if err != nil {
			t.Fatalf("hev cluster ls --json process: %v (%s)", err, out)
		}
		if !strings.Contains(string(out), `"owners":[{"owner":"macbook/foh-kit-15"`) {
			t.Fatalf("process output %s", out)
		}
		if i > 0 {
			took = append(took, d)
		}
	}
	slices.Sort(took)
	t.Logf("hev cluster ls --json as a process with ssh unreachable: %v (median %s)", took, took[len(took)/2])
	// Under -race process start alone takes over a second (hev version
	// too), so only the in-process bound above applies there.
	if !raceBuild && took[len(took)/2] >= 200*time.Millisecond {
		t.Fatalf("hev cluster ls --json process median %s", took[len(took)/2])
	}
	var withOwners []cluster.Member
	if e = json.Unmarshal([]byte(ownersJSON), &withOwners); e != nil {
		t.Fatal(e)
	}
	for _, m := range withOwners {
		raw, _ := json.Marshal(m)
		switch m.Name {
		case "alpha":
			if len(m.Owners) != 1 || m.Owners[0] != (cluster.OwnerCount{Owner: "macbook/foh-kit-15", Runs: 2, Orchestrators: 1}) || m.OwnersStale == nil || *m.OwnersStale || !m.OwnersAt.Equal(at) {
				t.Fatalf("alpha owners %s", raw)
			}
		case "bravo":
			t.Logf("bravo in hev cluster ls --json: %s", raw)
			if len(m.Owners) != 2 || m.Owners[0].Owner != "macbook/foh-kit-15" {
				t.Fatalf("bravo owners %s", raw)
			}
		case "charlie":
			if m.Owners != nil || strings.Contains(string(raw), "owners") {
				t.Fatalf("charlie cannot tell, yet carries owners: %s", raw)
			}
		}
	}
	// Activity JSON is unchanged beside the new keys.
	if !strings.Contains(ownersJSON, `"activity":{"agents_working":2,"agents_idle":1,"headless_runs":3,"orchestrators":2,"at":"`+at.Format(time.RFC3339)+`"}`) {
		t.Fatalf("activity JSON changed: %s", ownersJSON)
	}
	owners := run("owners")
	t.Logf("real CLI owners:\n%s", owners)
	if !strings.Contains(owners, "OWNER") || !regexp.MustCompile(`macbook/foh-kit-15\s+3\s+1\s+alpha,bravo`).MatchString(owners) || !regexp.MustCompile(`mini/foh-x\s+0\s+1\s+bravo`).MatchString(owners) {
		t.Fatalf("human owners:\n%s", owners)
	}
	var totals []clusterOwnerTotal
	if e = json.Unmarshal([]byte(run("owners", "--json")), &totals); e != nil || len(totals) != 2 || totals[0].Owner != "macbook/foh-kit-15" || totals[0].Runs != 3 || totals[0].Orchestrators != 1 {
		t.Fatalf("owners JSON %+v %v", totals, e)
	}
	ls := run("ls")
	status := run("status")
	t.Logf("real CLI ls:\n%s\nreal CLI status:\n%s", ls, status)
	if !strings.Contains(ls, "charlie") {
		t.Fatal("ls missing member")
	}
	var members []cluster.Member
	lsJSON := run("ls", "--json")
	if json.Unmarshal([]byte(lsJSON), &members) != nil || len(members) != 3 {
		t.Fatal("bad JSON ls")
	}
	selves := 0
	for _, m := range members {
		if m.Self {
			selves++
			if m.Name != "alpha" {
				t.Fatalf("self is %s", m.Name)
			}
		}
		switch m.Name {
		case "alpha":
			if m.Activity == nil || m.Activity.Short() != "2w/1i 3r 2o" || !m.Activity.At.Equal(at) {
				t.Fatalf("alpha activity %+v", m.Activity)
			}
		case "bravo":
			if m.Activity == nil || m.Activity.AgentsWorking != nil || m.Activity.Short() != "0r 0o" {
				t.Fatalf("bravo activity %+v", m.Activity)
			}
		case "charlie":
			if m.Activity != nil {
				t.Fatalf("charlie activity %+v", m.Activity)
			}
		}
	}
	if selves != 1 || strings.Count(lsJSON, `"self":true`) != 1 {
		t.Fatalf("self marked %d times: %s", selves, lsJSON)
	}
	if !strings.Contains(ls, "ACTIVITY") || !strings.Contains(ls, "alpha*") || !strings.Contains(ls, "2w/1i 3r 2o") {
		t.Fatalf("human ls:\n%s", ls)
	}
	var unscopedSt cluster.Status
	if json.Unmarshal([]byte(run("status", "--json")), &unscopedSt) != nil || !unscopedSt.KeyLoaded || unscopedSt.Counts["alive"] != 3 || unscopedSt.Self != "alpha" {
		t.Fatalf("bad unscoped JSON status: %+v", unscopedSt)
	}
	scoped, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = scoped.WriteString("\n[workspaces.hev]\nhosts = ['alpha', 'charlie']\n[workspaces.bcc]\nhosts = ['bravo']\n")
	if closeErr := scoped.Close(); err != nil || closeErr != nil {
		t.Fatalf("append workspace fixture: %v %v", err, closeErr)
	}
	for name, names := range map[string][]string{"hev": {"alpha", "charlie"}, "bcc": {"bravo"}} {
		t.Setenv("HEV_WORKSPACE", name)
		var scopedMembers []cluster.Member
		if err := json.Unmarshal([]byte(run("ls", "--json")), &scopedMembers); err != nil {
			t.Fatal(err)
		}
		if len(scopedMembers) != len(names) {
			t.Fatalf("%s members: %v", name, scopedMembers)
		}
		for _, m := range scopedMembers {
			if !slices.Contains(names, m.Name) {
				t.Fatalf("%s leaked %s", name, m.Name)
			}
		}
		var scopedSt cluster.Status
		if err := json.Unmarshal([]byte(run("status", "--json")), &scopedSt); err != nil {
			t.Fatal(err)
		}
		if scopedSt.Counts["alive"] != len(names) {
			t.Fatalf("%s status alive=%d want=%d (%+v)", name, scopedSt.Counts["alive"], len(names), scopedSt)
		}
	}
	t.Setenv("HEV_WORKSPACE", "")
	var st cluster.Status
	if json.Unmarshal([]byte(run("status", "--json")), &st) != nil || !st.KeyLoaded || st.Counts["alive"] != 2 || st.Self != "alpha" {
		t.Fatalf("bad workspace-filtered JSON status: %+v", st)
	}
	if !strings.Contains(status, "Self: alpha") {
		t.Fatalf("human status:\n%s", status)
	}
	run("leave")
	clusterWait(t, "left visible", func() bool { return b.Status().Counts["left"] == 1 })
	run("join", b.Status().Bound)
	clusterWait(t, "CLI join restored", func() bool { return b.Status().Counts["alive"] == 3 })
}
func TestClusterCLIDisabledHint(t *testing.T) {
	p := filepath.Join(t.TempDir(), "missing.toml")
	t.Setenv("HEV_CONFIG", p)
	t.Setenv(cluster.EndpointEnv, "invalid-must-not-contact")
	for _, args := range [][]string{{"status"}, {"status", "--json"}, {"join", "192.0.2.1:7946"}, {"leave"}} {
		cmd := newClusterCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if e := cmd.Execute(); e == nil {
			t.Fatal("disabled success")
		}
		if strings.TrimSpace(out.String()) != clusterHint {
			t.Fatalf("unexpected disabled output %q", out.String())
		}
	}
}

func TestClusterSSHSurface(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_CONFIG", filepath.Join(home, "missing.toml"))
	t.Setenv(cluster.EndpointEnv, "invalid-must-not-contact")

	run := func(args ...string) string {
		t.Helper()
		root := &cobra.Command{Use: "hev"}
		root.AddCommand(newClusterCommand(), newNodesCommand())
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out.String())
		}
		return out.String()
	}

	if help := run("--help"); !strings.Contains(help, "cluster ") || strings.Contains(help, "  nodes ") {
		t.Fatalf("root help: %s", help)
	}
	help := run("cluster", "--help")
	for _, name := range []string{"invite", "join", "accept", "pending", "ls", "status", "leave"} {
		if !strings.Contains(help, "\n  "+name+" ") {
			t.Fatalf("cluster help missing %s:\n%s", name, help)
		}
	}
	if strings.Contains(help, "\n  enroll ") {
		t.Fatalf("cluster help exposed forced command: %s", help)
	}
	want := run("nodes", "ls", "--json")
	if !strings.Contains(want, `"invites":[]`) {
		t.Fatalf("legacy SSH listing: %s", want)
	}
	if got := run("cluster", "ls", "--json"); got != want {
		t.Fatalf("default SSH listing: got %s, want %s", got, want)
	}
	config := filepath.Join(home, "config.toml")
	if err := os.WriteFile(config, []byte(`[cluster]
bind = "127.0.0.1:0"
key_ref = "secret://fixture"
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_CONFIG", config)
	if got := run("cluster", "ls", "--ssh", "--json"); got != want {
		t.Fatalf("explicit SSH listing: got %s, want %s", got, want)
	}
}

func TestClusterSSHWorkspaceInventory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config := filepath.Join(home, "config.toml")
	t.Setenv("HEV_CONFIG", config)
	t.Setenv(cluster.EndpointEnv, "invalid-must-not-contact")
	if err := os.WriteFile(config, []byte("[workspaces.hev]\nhosts = ['oven']\n[workspaces.bcc]\nhosts = ['win-oven']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "hev", "nodes")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"oven", "win-oven"} {
		if err := os.WriteFile(filepath.Join(dir, "joined-"+host), []byte(`{"name":"`+host+`"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for name, host := range map[string]string{"hev": "oven", "bcc": "win-oven"} {
		t.Setenv("HEV_WORKSPACE", name)
		for _, args := range [][]string{{"ls", "--json"}, {"ls", "--ssh", "--json"}} {
			var out bytes.Buffer
			cmd := newClusterCommand()
			cmd.SetOut(&out)
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			var result struct {
				Joined []struct{ Name string }
			}
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if len(result.Joined) != 1 || result.Joined[0].Name != host {
				t.Fatalf("%s %v: expected only %s, got %s", name, args, host, out.String())
			}
		}
	}
}

func TestClusterFOHStatusScopingBilateralIsolationAndWorkspaceRing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix endpoint fixture; pipe compile checked separately")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	key := []byte("0123456789abcdef0123456789abcdef")
	bccKey := []byte("fedcba9876543210fedcba9876543210")

	dir := testenv.SocketDir(t)
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	endpoint := filepath.Join(dir, "cluster", "foh.sock")
	t.Setenv(cluster.EndpointEnv, endpoint)

	loader := func(_ context.Context, ref string) ([]byte, time.Time, error) {
		if ref == "secret://bcc-cluster" {
			return bccKey, time.Time{}, nil
		}
		return key, time.Time{}, nil
	}

	// Shared ring with macbook (FOH), oven (hev BOH), and win-oven (bcc BOH).
	// Using 3 live WAN nodes keeps peer fanout <= GossipNodes (2 peers, 4 transmits =
	// 2 guaranteed rounds to every peer) while TestFilterStatusFiveNodesBothSides
	// covers the full 5-node (macbook/mini/oven/tower/win-oven) table deterministically.
	macbook := cluster.NewService(ctx, &cluster.Config{Bind: "127.0.0.1:0", Name: "macbook", KeyRef: "secret://hev-cluster"}, loader, cluster.LocalFacts("macbook", false, 0), nil)
	defer macbook.Close()
	clusterWait(t, "macbook running", func() bool { return macbook.Status().Running })
	seeds := []string{macbook.Status().Bound}

	oven := cluster.NewService(ctx, &cluster.Config{Bind: "127.0.0.1:0", Name: "oven", KeyRef: "secret://hev-cluster", Seeds: seeds}, loader, cluster.LocalFacts("oven", true, 8), nil)
	defer oven.Close()
	winOven := cluster.NewService(ctx, &cluster.Config{Bind: "127.0.0.1:0", Name: "win-oven", KeyRef: "secret://hev-cluster", Seeds: seeds}, loader, cluster.LocalFacts("win-oven", true, 2), nil)
	defer winOven.Close()

	all := []*cluster.Service{macbook, oven, winOven}
	clusterWait(t, "all three alive", func() bool {
		for _, svc := range all {
			if svc.Status().Counts["alive"] != 3 || !svc.Status().CountersReady {
				return false
			}
		}
		return true
	})

	now := time.Now().UTC().Truncate(time.Second)
	window := cluster.MinuteWindow(now)
	// Publish hev-only secrets-op usage, 1password meter, and register on oven.
	ovenCounters, err := oven.Counters()
	if err != nil {
		t.Fatal(err)
	}
	if err := ovenCounters.SetOwn("secrets-op", window, 60); err != nil {
		t.Fatal(err)
	}
	if err := ovenCounters.SetUsage(cluster.UsagePolicy{At: now, Daily: map[string]int{"op": 500}}); err != nil {
		t.Fatal(err)
	}
	if err := ovenCounters.SetMeter("1password", cluster.Meter{Label: "account", Limit: 5000, Used: 777, Remaining: 4223, Taken: now}); err != nil {
		t.Fatal(err)
	}
	if err := ovenCounters.SetMax("1password", now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	// Publish bcc-only secrets-azkv usage on win-oven.
	winCounters, err := winOven.Counters()
	if err != nil {
		t.Fatal(err)
	}
	if err := winCounters.SetOwn("secrets-azkv", window, 13); err != nil {
		t.Fatal(err)
	}
	if err := winCounters.SetUsage(cluster.UsagePolicy{At: now, Daily: map[string]int{"azkv": 200}}); err != nil {
		t.Fatal(err)
	}

	clusterWait(t, "counters converged on macbook", func() bool {
		c, err := macbook.Counters()
		return err == nil && c.RollingSum("secrets-op", time.Hour) == 60 && c.RollingSum("secrets-azkv", time.Hour) == 13 && c.Meter("1password").Node == "oven"
	})

	stopFOH, err := cluster.Serve(ctx, macbook)
	if err != nil {
		t.Fatal(err)
	}
	defer stopFOH()

	// Configure [workspaces.hev] with EMPTY hosts and [workspaces.bcc] claiming win-oven.
	config := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(config, []byte(`
[cluster]
bind = "127.0.0.1:0"
key_ref = "secret://hev-cluster"

[workspaces.hev]
dir = "~/workspace"

[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
hosts = ["win-oven"]
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_CONFIG", config)
	t.Setenv("PEERS_SELF", "macbook")

	execCLI := func(ws string, args ...string) (string, error) {
		t.Helper()
		t.Setenv("HEV_WORKSPACE", ws)
		workspaceFlag = ""
		cmd := newClusterCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}

	// 1. FOH `hev -w bcc cluster status` MUST succeed and report ONLY win-oven,
	// leaking zero data from macbook, mini, oven, or tower.
	bccStatusJSON, err := execCLI("bcc", "status", "--json")
	if err != nil {
		t.Fatalf("FOH bcc cluster status failed: %v (%s)", err, bccStatusJSON)
	}
	for _, forbidden := range []string{`"macbook"`, `"mini"`, `"oven"`, `"tower"`, "secrets-op", "1password", "777", "4223", macbook.Status().Bound} {
		if strings.Contains(bccStatusJSON, forbidden) {
			t.Fatalf("bcc cluster status leaked %q:\n%s", forbidden, bccStatusJSON)
		}
	}
	var bccSt cluster.Status
	if err := json.Unmarshal([]byte(bccStatusJSON), &bccSt); err != nil {
		t.Fatal(err)
	}
	if bccSt.Self != "" || bccSt.Bound != "" || bccSt.Counts["alive"] != 1 || bccSt.Rolling["secrets-azkv"]["hour"]["win-oven"] != 13 {
		t.Fatalf("unexpected bcc status: %+v", bccSt)
	}
	bccHuman, err := execCLI("bcc", "status")
	if err != nil || !strings.Contains(bccHuman, "Workspace: bcc (filtered)") || strings.Contains(bccHuman, "Self: macbook") || strings.Contains(bccHuman, "secrets-op") {
		t.Fatalf("unexpected bcc human status: %v\n%s", err, bccHuman)
	}

	// 2. Bilateral: `hev -w hev cluster ls` and `hev -w hev cluster status` (with empty hev.hosts)
	// MUST exclude win-oven and its secrets-azkv counter while keeping macbook/oven.
	hevLSJSON, err := execCLI("hev", "ls", "--json")
	if err != nil {
		t.Fatalf("hev cluster ls failed: %v", err)
	}
	if strings.Contains(hevLSJSON, "win-oven") {
		t.Fatalf("hev with empty hosts leaked win-oven in cluster ls:\n%s", hevLSJSON)
	}
	for _, kept := range []string{"macbook", "oven"} {
		if !strings.Contains(hevLSJSON, `"`+kept+`"`) {
			t.Fatalf("hev cluster ls missed %s:\n%s", kept, hevLSJSON)
		}
	}
	hevStatusJSON, err := execCLI("hev", "status", "--json")
	if err != nil {
		t.Fatalf("hev cluster status failed: %v", err)
	}
	if strings.Contains(hevStatusJSON, "win-oven") || strings.Contains(hevStatusJSON, "secrets-azkv") {
		t.Fatalf("hev cluster status leaked win-oven data:\n%s", hevStatusJSON)
	}
	var hevSt cluster.Status
	if err := json.Unmarshal([]byte(hevStatusJSON), &hevSt); err != nil || hevSt.Counts["alive"] != 2 || hevSt.Self != "macbook" {
		t.Fatalf("unexpected hev status: %+v, %v", hevSt, err)
	}

	// 3. Mutating commands (`cluster join` / `cluster leave`) MUST remain blocked across workspace boundaries!
	for _, args := range [][]string{{"join", oven.Status().Bound}, {"leave"}} {
		if out, err := execCLI("bcc", args...); err == nil || !strings.Contains(err.Error(), "workspace boundary") {
			t.Fatalf("FOH bcc %v should have been blocked by workspace boundary: err=%v out=%s", args, err, out)
		}
	}
	t.Setenv("PEERS_SELF", "win-oven")
	for _, args := range [][]string{{"join", oven.Status().Bound}, {"leave"}} {
		if out, err := execCLI("hev", args...); err == nil || !strings.Contains(err.Error(), "workspace boundary") {
			t.Fatalf("hev %v on win-oven should have been blocked by workspace boundary: err=%v out=%s", args, err, out)
		}
	}

	// 4. Dedicated per-workspace SWIM ring ([workspaces.bcc.cluster]):
	// On FOH macbook, `-w bcc cluster status` reports isolated remote workspace cluster
	// and `-w bcc cluster ls` returns [] without leaking macbook's ring.
	if err := os.WriteFile(config, []byte(`
[cluster]
bind = "127.0.0.1:0"
key_ref = "secret://hev-cluster"

[workspaces.hev]
dir = "~/workspace"

[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
hosts = ["win-oven"]

[workspaces.bcc.cluster]
bind = "127.0.0.1:0"
key_op_ref = "secret://bcc-cluster"
network = "bcc-vnet"
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEERS_SELF", "macbook")
	isoFOHStatus, err := execCLI("bcc", "status", "--json")
	if err != nil {
		t.Fatalf("FOH isolated bcc status failed: %v", err)
	}
	var isoSt cluster.Status
	if err := json.Unmarshal([]byte(isoFOHStatus), &isoSt); err != nil {
		t.Fatal(err)
	}
	if isoSt.Workspace != "bcc" || isoSt.Scope != "isolated" || isoSt.Network != "bcc-vnet" || !isoSt.Enabled || isoSt.Running || len(isoSt.Counts) != 0 {
		t.Fatalf("unexpected FOH isolated status: %+v", isoSt)
	}
	isoFOHLS, err := execCLI("bcc", "ls", "--json")
	if err != nil || strings.TrimSpace(isoFOHLS) != "[]" {
		t.Fatalf("expected empty FOH member list for isolated remote ring, got %q, %v", isoFOHLS, err)
	}

	// On dedicated BOH host win-oven running bcc's isolated SWIM ring (joined by future bcc-vm-1):
	t.Setenv("PEERS_SELF", "win-oven")
	bohCfg, err := cluster.LoadConfig("")
	if err != nil || bohCfg == nil || bohCfg.Workspace != "bcc" {
		t.Fatalf("LoadConfig on win-oven: %+v, %v", bohCfg, err)
	}
	bohCfg.Name = "win-oven"
	bccSeed := cluster.NewService(ctx, bohCfg, loader, cluster.LocalFacts("win-oven", true, 2), nil)
	defer bccSeed.Close()
	clusterWait(t, "bccSeed running", func() bool { return bccSeed.Status().Running })
	bccVM := cluster.NewService(ctx, &cluster.Config{Bind: "127.0.0.1:0", Name: "bcc-vm-1", KeyRef: "secret://bcc-cluster", Workspace: "bcc", Network: "bcc-vnet", Seeds: []string{bccSeed.Status().Bound}}, loader, cluster.LocalFacts("bcc-vm-1", true, 4), nil)
	defer bccVM.Close()
	clusterWait(t, "bcc ring converged", func() bool { return bccSeed.Status().Counts["alive"] == 2 })

	bohEndpoint := filepath.Join(dir, "cluster", "boh.sock")
	t.Setenv(cluster.EndpointEnv, bohEndpoint)
	stopBOH, err := cluster.Serve(ctx, bccSeed)
	if err != nil {
		t.Fatal(err)
	}
	defer stopBOH()

	bohStatusJSON, err := execCLI("bcc", "status", "--json")
	if err != nil {
		t.Fatalf("BOH bcc status failed: %v", err)
	}
	if err := json.Unmarshal([]byte(bohStatusJSON), &isoSt); err != nil || !isoSt.Running || isoSt.Workspace != "bcc" || isoSt.Scope != "isolated" || isoSt.Network != "bcc-vnet" || isoSt.Counts["alive"] != 2 {
		t.Fatalf("unexpected BOH isolated status: %+v, %v", isoSt, err)
	}
	bohLSJSON, err := execCLI("bcc", "ls", "--json")
	if err != nil || !strings.Contains(bohLSJSON, `"win-oven"`) || !strings.Contains(bohLSJSON, `"bcc-vm-1"`) {
		t.Fatalf("expected win-oven and bcc-vm-1 on bcc isolated ring, got %s, %v", bohLSJSON, err)
	}
	// Running -w hev on win-oven must NOT leak bcc's isolated SWIM ring!
	hevOnWinOvenLS, err := execCLI("hev", "ls", "--json")
	if err != nil || strings.TrimSpace(hevOnWinOvenLS) != "[]" {
		t.Fatalf("hev on win-oven leaked bcc isolated ring: %s, %v", hevOnWinOvenLS, err)
	}
}
