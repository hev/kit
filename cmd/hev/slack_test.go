package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	slackapi "github.com/hev/kit/internal/slack"
	"github.com/hev/kit/internal/slack/slacktest"
	"github.com/hev/kit/internal/workspace"
	"github.com/spf13/cobra"
)

// Fixtures are assembled so push protection does not take them for tokens.
var (
	cliAccessToken = strings.Join([]string{"xoxe.xoxp", "1", "Mi0yLTEyMzQ1Njc4OTAxMi0xMjM0NTY3ODkwMTI"}, "-")
	cliBotToken    = strings.Join([]string{"xoxb", "123456789012", "123456789012", "abcdefghijklmnopqrstuvwx"}, "-")
)

type slackCLI struct {
	t      *testing.T
	fake   *slacktest.Fake
	config string
}

func newSlackCLI(t *testing.T, iconLine string) *slackCLI {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(workspace.HostHomeEnv, "")
	t.Setenv("HEV_WORKSPACE", "")
	config := filepath.Join(home, ".hev", "config.toml")
	t.Setenv("HEV_CONFIG", config)
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	body := `active_workspace = "hev"

[notify.slack]
channel = "U0123"
token = "secret://slack-bot-token"

[slack.orgs.hevmind]
domain = "hevmind.slack.com"
config_token = "secret://slack-config-hevmind"

[workspaces.hev]
dir = "~/workspace"
color = "#336699"

[workspaces.hev.slack]
org = "hevmind"
token = "secret://slack-bot-hev"
capabilities = ["notify"]
` + iconLine + `

[workspaces.hev.slack.channels.ops]
id = "C0OPS"
capabilities = ["notify"]
kinds = ["needs-you", "ready", "done"]

[workspaces.hev.slack.channels.shared]
id = "C0SHARED"
capabilities = []

[workspaces.bcc]
dir = "~/clients/bcc"
`
	if err := os.WriteFile(config, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	f := slacktest.New()
	t.Cleanup(f.Close)
	f.ConfigToken, f.BotToken = cliAccessToken, cliBotToken
	f.Channels["C0OPS"] = true
	secrets := map[string]string{"secret://slack-config-hevmind": cliAccessToken, "secret://slack-bot-hev": cliBotToken}
	old := newSlackManager
	newSlackManager = func() *slackapi.Manager {
		return &slackapi.Manager{
			Client:     &slackapi.Client{Base: f.URL, HTTP: &http.Client{Timeout: 5 * time.Second}},
			ConfigPath: config,
			StateDir:   filepath.Join(home, ".hev", "state", "slack"),
			Resolve: func(_ context.Context, ref, _ string) (string, error) {
				if v, ok := secrets[ref]; ok {
					return v, nil
				}
				return "", errors.New("read " + ref + ": not found")
			},
		}
	}
	t.Cleanup(func() { newSlackManager = old })
	return &slackCLI{t: t, fake: f, config: config}
}

func (c *slackCLI) run(args ...string) (string, error) {
	c.t.Helper()
	old := workspaceFlag
	defer func() { workspaceFlag = old }()
	workspaceFlag = ""
	root := &cobra.Command{Use: "hev", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().StringVarP(&workspaceFlag, "workspace", "w", "", "")
	root.AddCommand(newSlackCommand())
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(append([]string{"slack"}, args...))
	err := root.Execute()
	text := out.String()
	if err != nil {
		text += err.Error()
	}
	for _, secret := range []string{cliAccessToken, cliBotToken, "Bearer", "never-shown-secret"} {
		if strings.Contains(text, secret) {
			c.t.Fatalf("hev slack %v printed a secret:\n%s", args, text)
		}
	}
	return out.String(), err
}

func TestSlackManifestCLI(t *testing.T) {
	c := newSlackCLI(t, "")
	out, err := c.run("manifest", "-w", "hev")
	if err != nil {
		t.Fatal(err)
	}
	again, _ := c.run("manifest", "-w", "hev")
	if out != again {
		t.Fatal("manifest is not deterministic")
	}
	var m slackapi.Manifest
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if !slices.Equal(m.OAuthConfig.Scopes.Bot, []string{"channels:read", "chat:write", "files:write", "groups:read"}) {
		t.Fatalf("scopes %v", m.OAuthConfig.Scopes.Bot)
	}
	if m.DisplayInformation.Name != "hev" || m.Features.BotUser.DisplayName != "hev" || m.DisplayInformation.BackgroundColor != "#336699" {
		t.Fatalf("defaults %+v", m)
	}
	if len(c.fake.Methods()) != 0 {
		t.Fatalf("manifest called Slack: %v", c.fake.Methods())
	}
	if _, err := c.run("manifest", "-w", "bcc"); err == nil {
		t.Fatal("manifest for a workspace without a slack table")
	}
}

func TestSlackApplyCLILifecycle(t *testing.T) {
	dir := t.TempDir()
	icon := filepath.Join(dir, "hev.png")
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewGray(image.Rect(0, 0, 512, 512)))
	if err := os.WriteFile(icon, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	c := newSlackCLI(t, `icon = "`+filepath.ToSlash(icon)+`"`)

	out, err := c.run("diff", "-w", "hev")
	if err != nil || !strings.Contains(out, "not created yet") {
		t.Fatalf("diff before create: %v\n%s", err, out)
	}
	out, err = c.run("apply", "-w", "hev", "--dry-run")
	if err != nil || !strings.Contains(out, "would create") || slices.Contains(c.fake.Methods(), "apps.manifest.create") {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	c.fake.Reset()

	out, err = c.run("apply", "-w", "hev")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"created Slack app A0FAKE001", "https://api.slack.com/apps/A0FAKE001/install-on-team", "icon hev.png: set", "bot @hev (U0BOT): token resolved", "channel ops C0OPS [notify needs-you,ready,done]: member", "channel shared C0SHARED [none]: not a member: /invite @hev in C0SHARED"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, dir) {
		t.Fatalf("local path printed:\n%s", out)
	}
	var doc map[string]any
	if _, err := toml.DecodeFile(c.config, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["notify"] == nil || doc["slack"] == nil || doc["active_workspace"] != "hev" {
		t.Fatalf("config tables clobbered: %v", doc)
	}
	cfg, err := workspace.Read(c.config)
	if err != nil || cfg.Workspaces["hev"].Slack.AppID != "A0FAKE001" || cfg.Workspaces["bcc"].Dir != "~/clients/bcc" {
		t.Fatalf("app_id not persisted: %v %+v", err, cfg.Workspaces["hev"].Slack)
	}
	c.fake.Reset()

	out, err = c.run("apply", "-w", "hev")
	if err != nil || !strings.Contains(out, "matches config.toml") || !strings.Contains(out, "icon hev.png: unchanged") {
		t.Fatalf("second apply: %v\n%s", err, out)
	}
	for _, m := range c.fake.Methods() {
		if m == "apps.manifest.create" || m == "apps.manifest.update" || m == "apps.icon.set" {
			t.Fatalf("second apply called %s", m)
		}
	}

	// Drift: the live app changed behind kit's back.
	c.fake.Apps["A0FAKE001"] = json.RawMessage(`{"display_information":{"name":"renamed"}}`)
	out, err = c.run("diff", "-w", "hev")
	if err != nil || !strings.Contains(out, `display_information.name: "renamed" -> "hev"`) {
		t.Fatalf("diff: %v\n%s", err, out)
	}
	out, err = c.run("apply", "--all", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var results []slackapi.Result
	if err := json.Unmarshal([]byte(out), &results); err != nil || len(results) != 1 || results[0].Action != slackapi.ActionUpdated {
		t.Fatalf("apply --all: %v\n%s", err, out)
	}

	out, err = c.run("status", "-w", "hev", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var st slackapi.Result
	if err := json.Unmarshal([]byte(out), &st); err != nil || st.Health.Token != "resolved" || st.AppID != "A0FAKE001" || len(st.Health.Channels) != 2 {
		t.Fatalf("status: %v\n%s", err, out)
	}
}

// Rule: a raw token in config.toml stops every hev slack command, and its
// value is never echoed.
func TestSlackCLIRefusesRawToken(t *testing.T) {
	c := newSlackCLI(t, "")
	raw, _ := os.ReadFile(c.config)
	_ = os.WriteFile(c.config, []byte(strings.Replace(string(raw), `token = "secret://slack-bot-hev"`, `token = "`+cliBotToken+`"`, 1)), 0600)
	for _, args := range [][]string{{"manifest", "-w", "hev"}, {"status", "-w", "hev"}, {"apply", "-w", "hev"}} {
		if _, err := c.run(args...); err == nil {
			t.Fatalf("%v accepted a raw token", args)
		}
	}
	if len(c.fake.Methods()) != 0 {
		t.Fatalf("called Slack: %v", c.fake.Methods())
	}
}

// Rule: the hev slack CLI, pointed at Slack through HEV_SLACK_API_URL and
// NewClient (not a test Base override), prints no token, piece of a token or
// Bearer header when Slack echoes realistic-length credentials back. Kept:
// the error still names the Slack code, and status still reports the
// rejected bot token.
func TestSlackCLIRedactsLongTokensViaAPIEnv(t *testing.T) {
	bot := strings.Join([]string{"xoxb", "1234567890123", "1234567890123", "AbCdEfGhIjKlMnOpQrStUvWx"}, "-")
	access := strings.Join([]string{"xoxe.xoxp", "1", strings.Repeat("Mi0yLTEyMzQ1Njc4OTAxMi0", 6) + "zZ9"}, "-")
	refresh := strings.Join([]string{"xoxe", "1", strings.Repeat("My0xLTEyMzQ1Njc4OTAxMi0", 6) + "yY8"}, "-")
	if len(bot) < 57 || len(access) < 140 || len(refresh) < 140 {
		t.Fatal("fixtures too short")
	}
	c := newSlackCLI(t, "")
	raw, _ := os.ReadFile(c.config)
	_ = os.WriteFile(c.config, []byte(strings.Replace(string(raw), `config_token = "secret://slack-config-hevmind"`, `config_token = "secret://slack-config-hevmind"`+"\n"+`refresh_token = "secret://slack-refresh"`, 1)), 0600)
	c.fake.EchoAuth = true
	c.fake.ConfigToken, c.fake.BotToken = "expected-config", "expected-bot"
	t.Setenv(slackapi.APIEnv, c.fake.URL)
	vals := map[string]string{"secret://slack-config-hevmind": access, "secret://slack-bot-hev": bot, "secret://slack-refresh": refresh}
	newSlackManager = func() *slackapi.Manager {
		m := slackapi.DefaultManager()
		m.ConfigPath = c.config
		m.Resolve = func(_ context.Context, ref, _ string) (string, error) { return vals[ref], nil }
		return m
	}
	check := func(args []string, text string) {
		t.Helper()
		low := strings.ToLower(text)
		if strings.Contains(low, "bearer") || strings.Contains(low, "xox") {
			t.Fatalf("hev slack %v printed a credential shape:\n%s", args, text)
		}
		for _, s := range []string{bot, access, refresh} {
			for i := 0; i+12 <= len(s); i++ {
				if strings.Contains(text, s[i:i+12]) {
					t.Fatalf("hev slack %v printed part of a secret:\n%s", args, text)
				}
			}
		}
	}
	args := []string{"apply", "-w", "hev"}
	out, err := c.run(args...)
	if err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("apply with bad tokens: %v\n%s", err, out)
	}
	check(args, out+err.Error())
	if got := c.fake.Methods(); len(got) == 0 || !slices.Contains(got, "tooling.tokens.rotate") {
		t.Fatalf("NewClient did not reach HEV_SLACK_API_URL with rotation: %v", got)
	}
	for _, args := range [][]string{{"status", "-w", "hev"}, {"status", "-w", "hev", "--json"}} {
		out, err := c.run(args...)
		text := out
		if err != nil {
			text += err.Error()
		}
		check(args, text)
		if !strings.Contains(out, "rejected") {
			t.Fatalf("hev slack %v: rejected token not reported:\n%s", args, out)
		}
	}
}
