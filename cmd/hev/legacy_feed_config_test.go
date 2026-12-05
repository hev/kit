package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/attention"
	"github.com/hev/kit/internal/daemon"
	"github.com/hev/kit/internal/hooks"
	"github.com/hev/kit/internal/workspace"
)

// legacyFeedTable is the host-global Slack feed config kit no longer reads.
const legacyFeedTable = `
[feed]
channel = "#legacy-feed"
token = "secret://LEGACY_FEED_TOKEN"
model = "claude-haiku-4-5"
`

// legacyFeedHome points HOME and HEV_CONFIG at a temp dir whose config.toml
// holds body, and returns the config path.
func legacyFeedHome(t *testing.T, body string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config := filepath.Join(home, ".hev", "config.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_CONFIG", config)
	return config
}

// Rule: a config.toml that still carries a legacy [feed] table loads in every
// reader without error, and the tables kit does read keep their meaning.
func TestLegacyFeedTableIsIgnoredByConfigReaders(t *testing.T) {
	config := legacyFeedHome(t, legacyFeedTable+`
[notify.slack]
channel = "U0123ABCD"
token = "secret://SLACK_BOT"
kinds = ["needs-you", "done"]

[hooks]
timeout = "3s"

[workspaces.client]
dir = "~/client"
`)

	n, err := attention.LoadConfig(config)
	if err != nil {
		t.Fatalf("attention.LoadConfig with [feed]: %v", err)
	}
	if n.Slack == nil || n.Slack.Channel != "U0123ABCD" || n.Slack.Token != "secret://SLACK_BOT" ||
		strings.Join(n.Slack.Kinds, ",") != "needs-you,done" {
		t.Fatalf("[notify.slack] not kept beside [feed]: %+v", n.Slack)
	}

	h, warn := hooks.LoadConfig(config)
	if warn != "" {
		t.Fatalf("hooks.LoadConfig warned on [feed]: %s", warn)
	}
	if !h.Enabled || h.Timeout != 3*time.Second {
		t.Fatalf("[hooks] not kept beside [feed]: %+v", h)
	}

	w, err := workspace.Read(config)
	if err != nil {
		t.Fatalf("workspace.Read with [feed]: %v", err)
	}
	if w.Workspaces["client"].Dir != "~/client" {
		t.Fatalf("[workspaces] not kept beside [feed]: %+v", w.Workspaces)
	}

	if _, err := daemon.LoadConfig(); err != nil {
		t.Fatalf("daemon.LoadConfig with [feed]: %v", err)
	}
}

// Rule: [feed] alone configures nothing: no Slack notices, hook defaults, and
// it is never mistaken for [notify.slack].
func TestLegacyFeedTableAloneConfiguresNothing(t *testing.T) {
	config := legacyFeedHome(t, legacyFeedTable)

	n, err := attention.LoadConfig(config)
	if err != nil {
		t.Fatalf("attention.LoadConfig: %v", err)
	}
	if n.Slack != nil {
		t.Fatalf("[feed] was read as [notify.slack]: %+v", n.Slack)
	}
	h, warn := hooks.LoadConfig(config)
	if warn != "" || !h.Enabled || h.Timeout != hooks.DefaultTimeout {
		t.Fatalf("hooks.LoadConfig = %+v, %q; want defaults", h, warn)
	}
	if _, err := workspace.Read(config); err != nil {
		t.Fatalf("workspace.Read: %v", err)
	}
	if _, err := daemon.LoadConfig(); err != nil {
		t.Fatalf("daemon.LoadConfig: %v", err)
	}
}

// Rule: [notify.slack] validation is unchanged by a neighbouring [feed]: a
// pasted token is still refused, and the error does not echo it.
func TestLegacyFeedTableDoesNotLoosenNotifySlack(t *testing.T) {
	const pasted = "xoxb-pasted-token-value"
	config := legacyFeedHome(t, legacyFeedTable+`
[notify.slack]
channel = "U0123ABCD"
token = "`+pasted+`"
`)
	_, err := attention.LoadConfig(config)
	if err == nil {
		t.Fatal("pasted [notify.slack] token accepted beside [feed]")
	}
	if strings.Contains(err.Error(), pasted) {
		t.Fatalf("error echoes the token: %v", err)
	}
}

// Rule: rewriting kit settings keeps the user's legacy [feed] table as it is.
func TestWorkspaceUpdateKeepsLegacyFeedTable(t *testing.T) {
	config := legacyFeedHome(t, legacyFeedTable)
	if err := workspace.Update(config, func(ws map[string]workspace.Workspace) error {
		ws["client"] = workspace.Workspace{Project: workspace.Project{Dir: "~/client"}}
		return nil
	}); err != nil {
		t.Fatalf("workspace.Update: %v", err)
	}
	b, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[feed]", `channel = "#legacy-feed"`, `token = "secret://LEGACY_FEED_TOKEN"`} {
		if !bytes.Contains(b, []byte(want)) {
			t.Fatalf("Update dropped %q from legacy config:\n%s", want, b)
		}
	}
}

// Rule: lifecycle hooks with a legacy [feed] config run without spooling
// anything for the removed Slack feed.
func TestLifecycleHooksDoNotSpoolLegacyFeed(t *testing.T) {
	config := legacyFeedHome(t, legacyFeedTable)
	home := filepath.Dir(filepath.Dir(config))
	cfg, _ := hooks.LoadConfig(config)
	hooks.RunLifecycle(context.Background(), "run.done", []byte(`{"run":"x"}`), t.TempDir(), cfg, hooks.Log{Dir: t.TempDir()})
	if _, err := os.Stat(filepath.Join(home, ".hev", "feed")); !os.IsNotExist(err) {
		t.Fatalf("~/.hev/feed exists after a lifecycle event (err=%v)", err)
	}
}

// Rule: hev starts with a legacy [feed] config, and `hev feed` is gone.
func TestHevStartsWithLegacyFeedAndHasNoFeedCommand(t *testing.T) {
	legacyFeedHome(t, legacyFeedTable)
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	defer func() { rootCmd.SetArgs(nil); rootCmd.SetOut(nil); rootCmd.SetErr(nil) }()

	rootCmd.SetArgs([]string{"version"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("hev version with legacy [feed]: %v\n%s", err, out.String())
	}
	for _, c := range rootCmd.Commands() {
		if c.Name() == "feed" {
			t.Fatal("hev feed is still registered")
		}
	}
	// Resolve and validate rather than Execute: other tests in this package
	// leave parsed flags on rootCmd, and under -count>1 Execute then takes
	// the root's own path and succeeds instead of routing.
	c, rest, err := rootCmd.Find([]string{"feed", "status"})
	if err != nil {
		t.Fatalf("resolve hev feed status: %v", err)
	}
	if c != rootCmd {
		t.Fatalf("hev feed status resolved to %q; want no subcommand", c.CommandPath())
	}
	if err := c.ValidateArgs(rest); err == nil || !strings.Contains(err.Error(), `unknown command "feed"`) {
		t.Fatalf("hev feed status args %q: %v; want unknown command", rest, err)
	}
}
