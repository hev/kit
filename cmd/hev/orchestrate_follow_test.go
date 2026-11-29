package main

import (
	"bytes"
	"context"
	"fmt"
	"github.com/spf13/cobra"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/followthrough"
	"github.com/hev/kit/skills"
)

func TestFollowOrderSnapshotAndAuthority(t *testing.T) {
	p := followthrough.Plan{Name: "follow-test", Reply: "desk/foh", Authority: "review", Runs: []followthrough.Run{{Host: "worker", Name: "task", Repo: "sample"}}}
	o, text, err := followOrder(dispatch.Order{Name: p.Name, Host: "worker", Repo: "sample", Reply: p.Reply, Every: "10m", MaxLifetime: "24h"}, p)
	if err != nil {
		t.Fatal(err)
	}
	if o.Every != "10m" || o.Until != "all followed runs merged or abandoned" || o.Reply != p.Reply {
		t.Fatalf("%+v", o)
	}
	got, err := followPlan(text)
	if err != nil || len(got.Runs) != 1 || got.Runs[0].Name != "task" || got.Authority != "review" {
		t.Fatalf("%+v %v", got, err)
	}
	for _, want := range []string{"Authority: review", "NEVER call merge", "independent", "high reasoning effort", "amend", "kit "} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s", want)
		}
	}
	b, err := skills.FS.ReadFile("hev-orchestrate-follow/SKILL.md")
	if err != nil || len(b) == 0 {
		t.Fatal(err)
	}
	p.Authority = "admin"
	if _, _, err = followOrder(o, p); err == nil {
		t.Fatal("invalid authority accepted")
	}
	o.Every = "0s"
	p.Authority = "review"
	if _, _, err = followOrder(o, p); err == nil {
		t.Fatal("invalid duration")
	}
}

// Both spellings must keep doing everything: the new orchestrator verb and the
// hidden, deprecated hev expedite alias that scripts on hosts still call.
func TestFollowDispatchStatusStop(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  func() *cobra.Command
		pre  []string
		warn bool
	}{
		{"orchestrate follow", newOrchestrateCommand, []string{"follow"}, false},
		{"expedite alias", newExpediteAliasCommand, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) { testFollowDispatchStatusStop(t, tc.cmd, tc.pre, tc.warn) })
	}
}

func testFollowDispatchStatusStop(t *testing.T, build func() *cobra.Command, pre []string, warn bool) {
	oldInv, oldRPC, oldStart, oldOwn, oldNow := followInventory, followRPC, followStart, followOwnAddress, followNow
	t.Cleanup(func() {
		followInventory, followRPC, followStart, followOwnAddress, followNow = oldInv, oldRPC, oldStart, oldOwn, oldNow
	})
	config := filepath.Join(t.TempDir(), "dispatch.toml")
	if err := os.WriteFile(config, []byte("default_host = 'worker'\n[hosts.worker]\nlocal = true\ncap = 4\n"), 0600); err != nil {
		t.Fatal(err)
	}
	followOwnAddress = func(context.Context) (string, error) { return "desk/foh", nil }
	clock := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	followNow = func() time.Time { return clock }
	rows := []dispatch.Row{{Meta: dispatch.Meta{Order: dispatch.Order{Name: "task", Repo: "sample", Reply: "desk/foh"}}, State: "done"}, {Meta: dispatch.Meta{Order: dispatch.Order{Name: "unrelated", Repo: "sample", Reply: "desk/else"}}, State: "done"}}
	followInventory = func(dispatch.Config, string) map[string]dispatch.Response {
		return map[string]dispatch.Response{"worker": {Rows: rows}}
	}
	var order string
	followStart = func(_ *cobra.Command, _ dispatch.Config, _ dispatch.Host, o dispatch.Order, text, path string) error {
		if o.Every != "10m" || o.MaxLifetime != "24h" {
			t.Fatalf("not repeating: %+v", o)
		}
		order = text
		rows = append(rows, dispatch.Row{Meta: dispatch.Meta{Order: o}, State: "running", Schedule: dispatch.Schedule{Rounds: 2, Last: clock, Next: clock.Add(10 * time.Minute)}})
		return nil
	}
	var actions []string
	followRPC = func(_ context.Context, _ dispatch.Host, q dispatch.Request) (dispatch.Response, error) {
		actions = append(actions, q.Action)
		return dispatch.Response{Files: map[string]string{"order.md": order}}, nil
	}
	run := func(args ...string) (string, error) {
		c := build()
		var b, stderr bytes.Buffer
		c.SetOut(&b)
		c.SetErr(&stderr)
		c.SetArgs(append(append(append([]string{}, pre...), args...), "--config", config))
		err := c.Execute()
		const deprecation = "hev expedite is deprecated; use hev orchestrate follow\n"
		if warn != (stderr.String() == deprecation) && err == nil {
			t.Fatalf("stderr %q", stderr.String())
		}
		return b.String(), err
	}
	if _, err := run(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(order, "name: \"follow-20260101-120000\"") || !strings.Contains(order, "<!-- hev-follow-plan\n") {
		t.Fatal("new launches write new names:", order)
	}
	if strings.Contains(order, `"name": "unrelated"`) {
		t.Fatal("snapshot leaked another session")
	}
	s, err := run("status")
	if err != nil || !strings.Contains(s, "rounds=2") || !strings.Contains(s, "follows worker/task") {
		t.Fatal(s, err)
	}
	if _, err = run("stop"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(actions, ",") != "show,show,stop" {
		t.Fatal(actions)
	}
}

func TestFollowPresetParity(t *testing.T) {
	p := followthrough.Plan{Name: "follow-test", Reply: "desk/owner", Authority: "review", Runs: []followthrough.Run{{Host: "worker", Name: "task", Repo: "sample"}}}
	o, text, e := followOrder(dispatch.Order{Name: p.Name, Host: "worker", Repo: "sample", Reply: p.Reply, Every: "7m", MaxLifetime: "2h"}, p)
	if e != nil {
		t.Fatal(e)
	}
	s := followPreset(o, text)
	if e = s.Validate(); e != nil {
		t.Fatal(e)
	}
	if s.Mode != "once" || strings.Join(s.Manages.Runs.Names, ",") != "task" || s.Reply != p.Reply || strings.Join(s.Authority, ",") != "say,rework,notify,validate" || s.Idle != "skip" || s.Every != "7m" || s.MaxLifetime != "2h" {
		t.Fatal(s)
	}
	snapshot, e := followPlan(s.Brief)
	if e != nil || snapshot.Authority != p.Authority || len(snapshot.Runs) != 1 || snapshot.Runs[0].Name != "task" {
		t.Fatal(snapshot, e)
	}
	pMerge := followthrough.Plan{Name: "follow-merge", Reply: "desk/owner", Authority: "merge-on-green", Runs: []followthrough.Run{{Host: "worker", Name: "task", Repo: "sample"}}}
	om, tm, e := followOrder(dispatch.Order{Name: pMerge.Name, Host: "worker", Repo: "sample", Reply: pMerge.Reply, Every: "7m", MaxLifetime: "2h"}, pMerge)
	if e != nil {
		t.Fatal(e)
	}
	sm := followPreset(om, tm)
	if e = sm.Validate(); e != nil {
		t.Fatal(e)
	}
	if strings.Join(sm.Authority, ",") != "say,rework,notify,validate,merge" {
		t.Fatalf("expected merge authority for merge-on-green, got %v", sm.Authority)
	}
}

func TestOrchestrateApplyRoutesRemoteHost(t *testing.T) {
	oldRPC := orchestrateApplyRPC
	t.Cleanup(func() { orchestrateApplyRPC = oldRPC })
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "dispatch.toml")
	if err := os.WriteFile(cfgPath, []byte("[hosts.oven]\nssh = 'oven'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_DISPATCH_CONFIG", cfgPath)
	t.Setenv("PEERS_SELF", "macbook")
	specPath := filepath.Join(dir, "spec.md")
	spec := "---\nkind: orchestrator\nname: remote-test\ngoal: Verify remote apply\nhost: oven\nmode: once\nmanages:\n  runs: {names: [task-1]}\n---\nCheck task-1.\n"
	if err := os.WriteFile(specPath, []byte(spec), 0600); err != nil {
		t.Fatal(err)
	}
	var gotHost dispatch.Host
	var gotReq dispatch.Request
	orchestrateApplyRPC = func(_ context.Context, h dispatch.Host, q dispatch.Request) (dispatch.Response, error) {
		gotHost, gotReq = h, q
		return dispatch.Response{}, nil
	}
	c := newOrchestrateCommand()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetArgs([]string{"apply", "-f", specPath})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	if gotHost.SSH != "oven" || gotReq.Action != "orchestrator-apply" || gotReq.Name != "remote-test" {
		t.Fatalf("expected remote orchestrator-apply to oven, got host=%+v req=%+v", gotHost, gotReq)
	}
	if !strings.Contains(out.String(), "applied remote-test on oven") {
		t.Fatalf("unexpected output: %s", out.String())
	}
}

func TestFollowCrossHostAdmission(t *testing.T) {
	old := followRPC
	t.Cleanup(func() { followRPC = old })
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprint(refuse), func(t *testing.T) {
			p := followthrough.Plan{Name: "follow-cross", Reply: "desk/owner", Authority: "review", Runs: []followthrough.Run{{Host: "owner", Name: "local", Repo: "sample"}, {Host: "remote", Name: "remote", Repo: "sample"}}}
			o, text, e := followOrder(dispatch.Order{Name: p.Name, Host: "owner", Repo: "sample", Reply: p.Reply, Every: "10m", MaxLifetime: "1h"}, p)
			if e != nil {
				t.Fatal(e)
			}
			var calls []string
			followRPC = func(_ context.Context, h dispatch.Host, q dispatch.Request) (dispatch.Response, error) {
				calls = append(calls, h.SSH+":"+q.Action)
				if h.SSH == "remote" {
					if q.ScopeOwner == nil || !q.AdmissionOnly {
						t.Fatal("would launch remote supervisor", q)
					}
					if refuse {
						return dispatch.Response{}, fmt.Errorf("unreachable")
					}
					return dispatch.Response{ScopeRegistered: true}, nil
				}
				return dispatch.Response{}, nil
			}
			cfg := dispatch.Config{Hosts: map[string]dispatch.Host{"remote": {SSH: "remote"}}}
			c := &cobra.Command{}
			c.SetOut(io.Discard)
			e = startFollowOrchestrator(c, cfg, dispatch.Host{SSH: "owner"}, o, text, "")
			if refuse {
				if e == nil || !strings.Contains(e.Error(), "remote") || len(calls) != 1 {
					t.Fatal(e, calls)
				}
			} else if e != nil || strings.Join(calls, ",") != "remote:orchestrator-apply,owner:orchestrator-apply" {
				t.Fatal(e, calls)
			}
		})
	}
}

func TestFollowStatusUndeliveredNotices(t *testing.T) {
	oldInv, oldRPC := followInventory, followRPC
	t.Cleanup(func() { followInventory, followRPC = oldInv, oldRPC })
	p := followthrough.Plan{Name: "follow-status", Reply: "desk/owner", Authority: "review", Runs: []followthrough.Run{{Host: "worker", Name: "task", Repo: "sample"}}}
	o, text, e := followOrder(dispatch.Order{Name: p.Name, Host: "worker", Repo: "sample", Reply: p.Reply, Every: "10m", MaxLifetime: "1h"}, p)
	if e != nil {
		t.Fatal(e)
	}
	cfg := filepath.Join(t.TempDir(), "config.toml")
	if e = os.WriteFile(cfg, []byte("[hosts.worker]\nlocal=true\ncap=4\n"), 0600); e != nil {
		t.Fatal(e)
	}
	followInventory = func(dispatch.Config, string) map[string]dispatch.Response {
		return map[string]dispatch.Response{"worker": {Rows: []dispatch.Row{{Meta: dispatch.Meta{Order: o}, State: "stalled", Schedule: dispatch.Schedule{Reason: "[needs you] resolve checks"}}}}}
	}
	followRPC = func(context.Context, dispatch.Host, dispatch.Request) (dispatch.Response, error) {
		return dispatch.Response{Files: map[string]string{"order.md": text, "spec.md": "---\nkind: orchestrator\nname: follow-status\ngoal: Review\nharness: claude\nmodel: claude-fable-5-2\nmanages:\n  runs: {names: [task]}\n---\nReview"}, Notices: []dispatch.OrchestratorNotice{{Message: "review ready", Error: "pull required"}}}, nil
	}
	c := newFollowCommand()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetArgs([]string{"--config", cfg, "status", p.Name})
	if e = c.Execute(); e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{"stalled", "harness=claude model=claude-fable-5-2", "[needs you] resolve checks", "undelivered=1 newest=review ready error=pull required"} {
		if !strings.Contains(out.String(), want) {
			t.Fatal(out.String())
		}
	}
}

func TestFollowHarnessModelPrecedence(t *testing.T) {
	var cfg dispatch.Config
	h, m := followModel(cfg, "", "")
	if h != "agy" || m != "gemini-4-neon-medium" {
		t.Fatal(h, m)
	}
	cfg.Orchestrate.Follow.Harness = "codex"
	cfg.Orchestrate.Follow.Model = "configured"
	h, m = followModel(cfg, "", "")
	if h != "codex" || m != "configured" {
		t.Fatal(h, m)
	}
	h, m = followModel(cfg, "claude", "flag")
	if h != "claude" || m != "flag" {
		t.Fatal(h, m)
	}
	h, m = followModel(cfg, "", "flag")
	if h != "codex" || m != "flag" {
		t.Fatal(h, m)
	}
	s := followPreset(dispatch.Order{Harness: h, Model: m}, "")
	if s.Harness != h || s.Model != m {
		t.Fatal(s)
	}
}

func TestFollowStopContinuesAcrossOwnersRows(t *testing.T) {
	oldInv, oldRPC, oldOwn := followInventory, followRPC, followOwnAddress
	t.Cleanup(func() { followInventory, followRPC, followOwnAddress = oldInv, oldRPC, oldOwn })
	config := filepath.Join(t.TempDir(), "dispatch.toml")
	if e := os.WriteFile(config, []byte("default_host = 'worker'\n[hosts.worker]\nlocal = true\n[hosts.verifier]\nlocal = true\n[validation]\nhost = 'verifier'\n"), 0600); e != nil {
		t.Fatal(e)
	}
	followOwnAddress = func(context.Context) (string, error) { return "desk/owner", nil }
	for _, state := range []string{"running", "stopped", "complete", "handed-off"} {
		t.Run(state, func(t *testing.T) {
			rows := []dispatch.Row{}
			for _, name := range []string{"old", "new"} {
				r := dispatch.Row{Meta: dispatch.Meta{Order: dispatch.Order{Name: name, Reply: "desk/owner", Until: "all followed runs merged or abandoned"}}, State: "running"}
				if name == "old" {
					r.State = state
				}
				rows = append(rows, r)
			}
			followInventory = func(dispatch.Config, string) map[string]dispatch.Response {
				return map[string]dispatch.Response{"worker": {Rows: rows}}
			}
			var stops, removals []string
			followRPC = func(_ context.Context, _ dispatch.Host, q dispatch.Request) (dispatch.Response, error) {
				p := followthrough.Plan{Name: q.Name, Reply: "desk/owner", Authority: "review", Runs: []followthrough.Run{{Host: "worker", Name: "task", Repo: "kit"}}}
				_, text, e := followOrder(dispatch.Order{Name: q.Name, Repo: "kit", Every: "10m", MaxLifetime: "24h"}, p)
				if e != nil {
					t.Fatal(e)
				}
				if q.Action == "stop" {
					stops = append(stops, q.Name)
				}
				if q.Action == "orchestrator-scope-remove" {
					removals = append(removals, q.Name)
					if q.Name == "old" {
						return dispatch.Response{}, fmt.Errorf("old host refuses cleanup")
					}
				}
				return dispatch.Response{Files: map[string]string{"order.md": text}}, nil
			}
			c := newFollowCommand()
			c.SetOut(io.Discard)
			c.SetErr(io.Discard)
			c.SetArgs([]string{"--config", config, "stop"})
			e := c.Execute()
			if state == "running" {
				if e == nil || !strings.Contains(e.Error(), "old host refuses cleanup") || strings.Join(stops, ",") != "old,new" || strings.Join(removals, ",") != "old,new" {
					t.Fatal(e, stops, removals)
				}
			} else if e != nil || strings.Join(stops, ",") != "new" || strings.Join(removals, ",") != "new" {
				t.Fatal(e, stops, removals)
			}
		})
	}
}

func TestExpediteAliasIsHidden(t *testing.T) {
	var alias *cobra.Command
	for _, c := range rootCmd.Commands() {
		if c.Name() == "expedite" {
			alias = c
		}
	}
	if alias == nil || !alias.Hidden {
		t.Fatal("hev expedite must stay registered and hidden", alias)
	}
	for _, n := range []string{"status", "stop", "round"} {
		if sub, _, e := alias.Find([]string{n}); e != nil || sub == alias {
			t.Fatalf("alias missing %s", n)
		}
	}
	follow, _, e := newOrchestrateCommand().Find([]string{"follow"})
	if e != nil || follow.Name() != "follow" {
		t.Fatal(e)
	}
	for _, f := range []string{"config", "host"} {
		if follow.PersistentFlags().Lookup(f) == nil || alias.PersistentFlags().Lookup(f) == nil {
			t.Fatal("flag drift", f)
		}
	}
	for _, f := range []string{"harness", "model", "authority", "every", "max-lifetime", "repo"} {
		if follow.Flags().Lookup(f) == nil || alias.Flags().Lookup(f) == nil {
			t.Fatal("flag drift", f)
		}
	}
}

// State written by the v0.7 build (testdata/follow-v0.7, generated from that
// release): expedite-* names, the hev-expedite-plan marker and an [expedite]
// config table. The new build must read all of it.
func TestFollowReadsV07ExpediterState(t *testing.T) {
	order, err := os.ReadFile("testdata/follow-v0.7/order.md")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := os.ReadFile("testdata/follow-v0.7/spec.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(order), "<!-- hev-expedite-plan\n") {
		t.Fatal("fixture is not legacy state")
	}
	p, err := followPlan(string(order))
	if err != nil || p.Name != "expedite-20261117-180405" || len(p.Runs) != 1 || p.Runs[0].Name != "kit-task" {
		t.Fatal(p, err)
	}
	if !dispatch.IsFollowName(p.Name) {
		t.Fatal("legacy name not recognized")
	}
	o, err := dispatch.Parse(string(order))
	if err != nil || o.Until != "all followed runs merged or abandoned" || o.Every != "10m" {
		t.Fatal(o, err)
	}
	cfg, err := dispatch.Load("testdata/follow-v0.7/dispatch.toml")
	if err != nil {
		t.Fatal(err)
	}
	if h, m := followModel(cfg, "", ""); h != "codex" || m != "gpt-legacy" {
		t.Fatal("legacy [expedite] defaults ignored", h, m)
	}
	cfg.Orchestrate.Follow.Model = "new-model"
	if h, m := followModel(cfg, "", ""); h != "codex" || m != "new-model" {
		t.Fatal("[orchestrate.follow] must win per field", h, m)
	}

	oldInv, oldRPC, oldOwn := followInventory, followRPC, followOwnAddress
	t.Cleanup(func() { followInventory, followRPC, followOwnAddress = oldInv, oldRPC, oldOwn })
	followOwnAddress = func(context.Context) (string, error) { return "macbook/shell", nil }
	row := dispatch.Row{Meta: dispatch.Meta{Order: o}, State: "running", Schedule: dispatch.Schedule{Rounds: 4}}
	followInventory = func(dispatch.Config, string) map[string]dispatch.Response {
		return map[string]dispatch.Response{"oven": {Rows: []dispatch.Row{row}}}
	}
	var actions []string
	followRPC = func(_ context.Context, _ dispatch.Host, q dispatch.Request) (dispatch.Response, error) {
		actions = append(actions, q.Action+":"+q.Name)
		return dispatch.Response{Files: map[string]string{"order.md": string(order), "spec.md": string(spec)}}, nil
	}
	for _, args := range [][]string{{"follow", "status"}, {"follow", "status", "expedite-20261117-180405"}, {"follow", "stop"}} {
		c := newOrchestrateCommand()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs(append(args, "--config", "testdata/follow-v0.7/dispatch.toml"))
		if err = c.Execute(); err != nil {
			t.Fatal(args, err)
		}
		if !strings.Contains(out.String(), "oven/expedite-20261117-180405 running harness=claude model=claude-fable-5-2 rounds=4") || !strings.Contains(out.String(), "follows oven/kit-task") {
			t.Fatal(args, out.String())
		}
	}
	if want := "show:expedite-20261117-180405,show:expedite-20261117-180405,show:expedite-20261117-180405,stop:expedite-20261117-180405"; strings.Join(actions, ",") != want {
		t.Fatal(actions)
	}
}

const followScopeSSHError = "ssh: exit status 255: ssh: connect to host 100.107.229.73 port 22: Operation timed out"

type followScopeFixture struct {
	t       *testing.T
	config  string
	offline map[string]bool
	rows    map[string][]dispatch.Row
	queried []string
	started *followthrough.Plan
	stopped []string
}

// newFollowScopeFixture configures oven (default_host) and win-oven, both
// remote, with one open run per host for this session.
func newFollowScopeFixture(t *testing.T, offline ...string) *followScopeFixture {
	t.Helper()
	oldInv, oldRPC, oldStart, oldOwn, oldNow := followInventory, followRPC, followStart, followOwnAddress, followNow
	t.Cleanup(func() {
		followInventory, followRPC, followStart, followOwnAddress, followNow = oldInv, oldRPC, oldStart, oldOwn, oldNow
	})
	t.Setenv("HOME", t.TempDir())
	f := &followScopeFixture{t: t, offline: map[string]bool{}, rows: map[string][]dispatch.Row{}}
	for _, h := range offline {
		f.offline[h] = true
	}
	f.config = filepath.Join(t.TempDir(), "dispatch.toml")
	if err := os.WriteFile(f.config, []byte("default_host = 'oven'\n[hosts.oven]\nssh = 'oven'\n[hosts.win-oven]\nssh = 'win-oven'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	open := func(name string) dispatch.Row {
		return dispatch.Row{Meta: dispatch.Meta{Order: dispatch.Order{Name: name, Repo: "kit", Reply: "desk/foh"}}, State: "done"}
	}
	f.rows["oven"] = []dispatch.Row{open("task")}
	f.rows["win-oven"] = []dispatch.Row{open("task")}
	followOwnAddress = func(context.Context) (string, error) { return "desk/foh", nil }
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	followNow = func() time.Time { return clock }
	followInventory = func(cfg dispatch.Config, host string) map[string]dispatch.Response {
		out := map[string]dispatch.Response{}
		for hn := range cfg.Hosts {
			if host != "" && host != hn {
				continue
			}
			f.queried = append(f.queried, hn)
			if f.offline[hn] {
				out[hn] = dispatch.Response{Error: followScopeSSHError}
				continue
			}
			out[hn] = dispatch.Response{Rows: append([]dispatch.Row{}, f.rows[hn]...), Reachable: true}
		}
		return out
	}
	followStart = func(_ *cobra.Command, _ dispatch.Config, _ dispatch.Host, o dispatch.Order, text, _ string) error {
		p, err := followPlan(text)
		if err != nil {
			t.Fatal(err)
		}
		f.started = &p
		return nil
	}
	followRPC = func(_ context.Context, h dispatch.Host, q dispatch.Request) (dispatch.Response, error) {
		switch q.Action {
		case "show":
			p := followthrough.Plan{Name: q.Name, Reply: "desk/foh", Authority: "review", Runs: []followthrough.Run{{Host: h.SSH, Name: "task", Repo: "kit"}}}
			_, text, err := followOrder(dispatch.Order{Name: q.Name, Host: h.SSH, Repo: "kit", Reply: "desk/foh", Every: "10m", MaxLifetime: "24h"}, p)
			if err != nil {
				t.Fatal(err)
			}
			return dispatch.Response{Files: map[string]string{"order.md": text}}, nil
		case "stop":
			f.stopped = append(f.stopped, h.SSH+"/"+q.Name)
		}
		return dispatch.Response{}, nil
	}
	return f
}

// addOrchestrator puts a running follow-through orchestrator on host.
func (f *followScopeFixture) addOrchestrator(host, name string) {
	f.rows[host] = append(f.rows[host], dispatch.Row{Meta: dispatch.Meta{Order: dispatch.Order{Name: name, Reply: "desk/foh", Until: followthrough.FollowUntil}}, State: "running"})
}

func (f *followScopeFixture) run(args ...string) (stdout, stderr string, err error) {
	f.t.Helper()
	f.queried, f.started = nil, nil
	c := newOrchestrateCommand()
	var out, errb bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&errb)
	c.SetArgs(append(append([]string{"follow"}, args...), "--config", f.config))
	err = c.Execute()
	return out.String(), errb.String(), err
}

func (f *followScopeFixture) queriedHosts() string {
	q := append([]string{}, f.queried...)
	sort.Strings(q)
	return strings.Join(q, ",")
}

func (f *followScopeFixture) followed() string {
	if f.started == nil {
		return ""
	}
	var ids []string
	for _, r := range f.started.Runs {
		ids = append(ids, r.Host+"/"+r.Name)
	}
	return strings.Join(ids, ",")
}

func noLeak(t *testing.T, s string) {
	t.Helper()
	for _, leak := range []string{"100.107", "Operation timed out", "ssh:", os.Getenv("HOME")} {
		if strings.Contains(s, leak) {
			t.Fatalf("output leaks %q: %s", leak, s)
		}
	}
}

// Rule: --host HOST queries only HOST. An unrelated offline host never
// blocks the launch; HOST itself offline fails closed.
func TestFollowHostScopesInventory(t *testing.T) {
	f := newFollowScopeFixture(t, "win-oven")
	_, stderr, err := f.run("--host", "oven", "--authority", "merge-on-green")
	if err != nil || f.queriedHosts() != "oven" || f.followed() != "oven/task" || f.started.Authority != "merge-on-green" {
		t.Fatalf("--host oven must succeed on oven alone: err=%v queried=%s followed=%s", err, f.queriedHosts(), f.followed())
	}
	if strings.Contains(stderr, "win-oven") {
		t.Fatalf("an unqueried host must not be mentioned: %s", stderr)
	}

	f = newFollowScopeFixture(t, "oven")
	_, _, err = f.run("--host", "oven")
	if err == nil || !strings.Contains(err.Error(), "oven") || f.started != nil {
		t.Fatalf("--host oven with oven offline must fail closed: %v", err)
	}
	noLeak(t, err.Error())

	// The duplicate-orchestrator check still covers the selected host.
	f = newFollowScopeFixture(t, "win-oven")
	f.addOrchestrator("oven", "follow-old")
	if _, _, err = f.run("--host", "oven"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate orchestrator on the selected host must be refused: %v", err)
	}
}

// Rule: --run [HOST/]NAME follows exactly the named runs and requires only
// their hosts and the orchestrator host.
func TestFollowRunTargets(t *testing.T) {
	f := newFollowScopeFixture(t, "win-oven")
	if _, _, err := f.run("--host", "oven", "--run", "oven/task"); err != nil || f.queriedHosts() != "oven" || f.followed() != "oven/task" {
		t.Fatalf("--run oven/task must query only oven: err=%v queried=%s", err, f.queriedHosts())
	}
	// Unqualified names default to the selected (default) host.
	if _, _, err := f.run("--run", "task"); err != nil || f.queriedHosts() != "oven" || f.followed() != "oven/task" {
		t.Fatalf("--run task must default to default_host: err=%v queried=%s", err, f.queriedHosts())
	}

	_, _, err := f.run("--host", "oven", "--run", "win-oven/task")
	if err == nil || !strings.Contains(err.Error(), "win-oven") || f.started != nil || f.queriedHosts() != "oven,win-oven" {
		t.Fatalf("--run on an offline host must fail closed: %v queried=%s", err, f.queriedHosts())
	}
	noLeak(t, err.Error())

	for ref, want := range map[string]string{"oven/missing": "not found", "nowhere/task": "not configured", "oven/": "[HOST/]NAME"} {
		if _, _, err = f.run("--run", ref); err == nil || !strings.Contains(err.Error(), want) || f.started != nil {
			t.Fatalf("--run %s: want %q, got %v", ref, want, err)
		}
	}
	f.rows["oven"][0].State = "merged"
	if _, _, err = f.run("--run", "oven/task"); err == nil || !strings.Contains(err.Error(), "already merged") {
		t.Fatalf("a settled run must be refused: %v", err)
	}

	// Cross-host targets with both hosts reachable are kept, in order.
	f = newFollowScopeFixture(t)
	if _, _, err = f.run("--run", "win-oven/task", "--run", "oven/task"); err != nil || f.followed() != "win-oven/task,oven/task" || f.queriedHosts() != "oven,win-oven" {
		t.Fatalf("cross-host targets: err=%v followed=%s queried=%s", err, f.followed(), f.queriedHosts())
	}
}

// Rule: broad discovery asks every host but requires only the orchestrator
// host. An unrelated offline host is a warning; default_host offline fails.
func TestFollowDiscoverySkipsUnrelatedHosts(t *testing.T) {
	f := newFollowScopeFixture(t, "win-oven")
	_, stderr, err := f.run()
	if err != nil || f.followed() != "oven/task" || f.queriedHosts() != "oven,win-oven" {
		t.Fatalf("discovery must continue past win-oven: err=%v followed=%s", err, f.followed())
	}
	if !strings.Contains(stderr, "warning: skipping unreachable host win-oven") {
		t.Fatalf("missing warning: %q", stderr)
	}
	noLeak(t, stderr)

	f = newFollowScopeFixture(t)
	if _, stderr, err = f.run(); err != nil || f.followed() != "oven/task,win-oven/task" || stderr != "" {
		t.Fatalf("reachable discovery follows every host: err=%v followed=%s stderr=%q", err, f.followed(), stderr)
	}

	f = newFollowScopeFixture(t, "oven")
	_, _, err = f.run()
	if err == nil || !strings.Contains(err.Error(), "oven") || f.started != nil {
		t.Fatalf("default_host offline must fail closed: %v", err)
	}
	noLeak(t, err.Error())

	// No reachable open runs fails even though the offline host was skipped.
	f = newFollowScopeFixture(t, "win-oven")
	f.rows["oven"] = nil
	if _, _, err = f.run(); err == nil || !strings.Contains(err.Error(), "no open runs") {
		t.Fatalf("no reachable runs must fail: %v", err)
	}
}

// Rule: status and stop without --host warn on unreachable hosts and still
// act on reachable ones; --host naming an offline host fails closed, as does
// discovery where every host failed.
func TestFollowStatusStopSkipUnreachableHosts(t *testing.T) {
	for _, action := range []string{"status", "stop"} {
		f := newFollowScopeFixture(t, "win-oven")
		f.addOrchestrator("oven", "follow-1")
		stdout, stderr, err := f.run(action)
		if err != nil || !strings.Contains(stdout, "oven/follow-1 running") || !strings.Contains(stderr, "warning: skipping unreachable host win-oven") {
			t.Fatalf("%s: err=%v stdout=%q stderr=%q", action, err, stdout, stderr)
		}
		noLeak(t, stderr)
		if action == "stop" && strings.Join(f.stopped, ",") != "oven/follow-1" {
			t.Fatalf("stop must reach the reachable orchestrator: %v", f.stopped)
		}

		_, _, err = f.run(action, "--host", "win-oven")
		if err == nil || !strings.Contains(err.Error(), "win-oven") {
			t.Fatalf("%s --host win-oven offline must fail closed: %v", action, err)
		}
		noLeak(t, err.Error())

		if _, _, err = f.run(action, "--host", "oven"); err != nil {
			t.Fatalf("%s --host oven: %v", action, err)
		}

		f = newFollowScopeFixture(t, "oven", "win-oven")
		if _, _, err = f.run(action); err == nil || !strings.Contains(err.Error(), "every host was unreachable") {
			t.Fatalf("%s with every host offline must fail: %v", action, err)
		}
	}
}
