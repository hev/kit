package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/slack/slacktest"
	"github.com/hev/kit/internal/workspace"
)

// Token fixtures are assembled so push protection does not take them for
// real tokens.
var (
	accessToken  = strings.Join([]string{"xoxe.xoxp", "1", "Mi0yLTEyMzQ1Njc4OTAxMi0xMjM0NTY3ODkwMTI"}, "-")
	refreshToken = strings.Join([]string{"xoxe", "1", "My0xLTEyMzQ1Njc4OTAxMi0xMjM0NTY3ODkwMTI"}, "-")
	botToken     = strings.Join([]string{"xoxb", "123456789012", "123456789012", "abcdefghijklmnopqrstuvwx"}, "-")
)

func writePNG(t *testing.T, path string, side int, shade uint8) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, side, side))
	img.Set(0, 0, color.RGBA{shade, 0, 0, 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}

type harness struct {
	fake *slacktest.Fake
	m    *Manager
	path string
	dir  string
}

func newHarness(t *testing.T, slackTable string) *harness {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	body := `
[notify.slack]
channel = "U0123"
token = "secret://slack-bot-token"

[slack.orgs.hevmind]
domain = "hevmind.slack.com"
config_token = "secret://slack-config-hevmind"

[workspaces.hev]
dir = "~/workspace"
color = "#123ABC"
` + slackTable
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	f := slacktest.New()
	t.Cleanup(f.Close)
	f.ConfigToken = accessToken
	f.BotToken = botToken
	secrets := map[string]string{
		"secret://slack-config-hevmind": accessToken,
		"secret://slack-bot-hev":        botToken,
		"secret://slack-refresh":        refreshToken,
	}
	m := &Manager{
		Client:     &Client{Base: f.URL, HTTP: &http.Client{Timeout: 5 * time.Second}},
		ConfigPath: path,
		StateDir:   filepath.Join(dir, "state"),
		Resolve: func(_ context.Context, ref, _ string) (string, error) {
			if v, ok := secrets[ref]; ok {
				return v, nil
			}
			return "", errors.New("read " + ref + ": not found")
		},
	}
	return &harness{fake: f, m: m, path: path, dir: dir}
}

func (h *harness) cfg(t *testing.T) workspace.Config {
	t.Helper()
	cfg, err := workspace.Read(h.path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// Rule: the manifest is a pure function of the table; scopes derive from
// capabilities, and bot name and color default from the workspace.
func TestCompileDeterministic(t *testing.T) {
	w := workspace.Workspace{Project: workspace.Project{Color: "#B6A0FF"}, Slack: &workspace.Slack{Capabilities: []string{"notify", "notify"}}}
	a, err := Compile("hev", w)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Compile("hev", w)
	if !bytes.Equal(a.JSON(), b.JSON()) {
		t.Fatal("not deterministic")
	}
	want := `{
  "display_information": {
    "name": "hev",
    "background_color": "#B6A0FF"
  },
  "features": {
    "bot_user": {
      "display_name": "hev",
      "always_online": false
    }
  },
  "oauth_config": {
    "scopes": {
      "bot": [
        "channels:read",
        "chat:write",
        "files:write",
        "groups:read"
      ]
    }
  },
  "settings": {
    "org_deploy_enabled": false,
    "socket_mode_enabled": false,
    "token_rotation_enabled": false
  }
}
`
	if string(a.JSON()) != want {
		t.Fatalf("manifest:\n%s", a.JSON())
	}
	w.Slack = &workspace.Slack{BotName: "kit", Description: "d", BackgroundColor: "#000000"}
	c, _ := Compile("hev", w)
	if c.DisplayInformation.Name != "kit" || c.Features.BotUser.DisplayName != "kit" || c.DisplayInformation.BackgroundColor != "#000000" || c.DisplayInformation.Description != "d" || len(c.OAuthConfig.Scopes.Bot) != 0 {
		t.Fatalf("explicit fields: %+v", c)
	}
	// An unset workspace color falls back to the default color.
	d, _ := Compile("hev", workspace.Workspace{Slack: &workspace.Slack{}})
	if d.DisplayInformation.BackgroundColor != workspace.Color("") {
		t.Fatalf("default color %q", d.DisplayInformation.BackgroundColor)
	}
	if _, err := Compile("hev", workspace.Workspace{}); err == nil {
		t.Fatal("compiled without a slack table")
	}
}

const table = `
[workspaces.hev.slack]
org = "hevmind"
token = "secret://slack-bot-hev"
capabilities = ["notify"]
icon = "ICON"

[workspaces.hev.slack.channels.ops]
id = "C0OPS"
capabilities = ["notify"]

[workspaces.hev.slack.channels.shared]
id = "C0SHARED"
capabilities = []
`

// Rule: apply creates once, then only changes what drifted; the icon is
// uploaded only when its bytes change.
func TestApplyLifecycle(t *testing.T) {
	dir := t.TempDir()
	icon := filepath.Join(dir, "hev.png")
	writePNG(t, icon, 512, 1)
	h := newHarness(t, strings.Replace(table, "ICON", filepath.ToSlash(icon), 1))
	h.fake.Channels["C0OPS"] = true
	ctx := context.Background()

	// Dry run against an app that does not exist: validate only.
	res, err := h.m.Apply(ctx, h.cfg(t), "hev", true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != ActionWouldCreate || slices.Contains(h.fake.Methods(), "apps.manifest.create") || res.Icon.Status != "would-set" {
		t.Fatalf("dry run: %+v %v", res, h.fake.Methods())
	}
	h.fake.Reset()

	// First apply.
	res, err = h.m.Apply(ctx, h.cfg(t), "hev", false)
	if err != nil {
		t.Fatal(err)
	}
	methods := h.fake.Methods()
	if !reflect.DeepEqual(methods[:3], []string{"apps.manifest.validate", "apps.manifest.create", "apps.icon.set"}) {
		t.Fatalf("first apply calls %v", methods)
	}
	if res.Action != ActionCreated || res.AppID != "A0FAKE001" || res.InstallURL != "https://api.slack.com/apps/A0FAKE001/install-on-team" {
		t.Fatalf("first apply %+v", res)
	}
	up, _ := h.fake.Last("apps.icon.set")
	if up.File == nil || up.Form.Get("app_id") != "A0FAKE001" || up.Auth != accessToken {
		t.Fatalf("icon upload %+v", up.Form)
	}
	cfg := h.cfg(t)
	if cfg.Workspaces["hev"].Slack.AppID != "A0FAKE001" {
		t.Fatal("app_id not written back")
	}
	raw, _ := os.ReadFile(h.path)
	if !strings.Contains(string(raw), "[notify.slack]") && !strings.Contains(string(raw), "[notify]") {
		t.Fatalf("notify table clobbered:\n%s", raw)
	}
	if cfg.Slack.Orgs["hevmind"].ConfigToken == "" || cfg.Workspaces["hev"].Slack.Channels["shared"].ID != "C0SHARED" {
		t.Fatal("other tables clobbered")
	}
	// Health: ops is a member, shared is not visible.
	if res.Health.Token != "resolved" || res.Health.Bot != "hev" {
		t.Fatalf("health %+v", res.Health)
	}
	byRole := map[string]ChannelHealth{}
	for _, c := range res.Health.Channels {
		byRole[c.Role] = c
	}
	if m := byRole["ops"].Member; m == nil || !*m || byRole["ops"].Action != "" {
		t.Fatalf("ops %+v", byRole["ops"])
	}
	if m := byRole["shared"].Member; m == nil || *m || !strings.Contains(byRole["shared"].Action, "/invite @hev") {
		t.Fatalf("shared %+v", byRole["shared"])
	}
	h.fake.Reset()

	// Second apply with nothing changed: no update, no icon upload.
	res, err = h.m.Apply(ctx, h.cfg(t), "hev", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.fake.Methods(); slices.Contains(got, "apps.manifest.update") || slices.Contains(got, "apps.manifest.create") || slices.Contains(got, "apps.icon.set") {
		t.Fatalf("second apply mutated: %v", got)
	}
	if res.Action != ActionUnchanged || res.Icon.Status != "unchanged" || len(res.Changes) != 0 {
		t.Fatalf("second apply %+v", res)
	}
	h.fake.Reset()

	// Changed config and icon: update and upload again.
	writePNG(t, icon, 512, 2)
	if err := workspace.Update(h.path, func(m map[string]workspace.Workspace) error {
		w := m["hev"]
		s := *w.Slack
		s.Description = "hev workspace bot"
		w.Slack = &s
		m["hev"] = w
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.fake.PermissionsUpdated = true
	res, err = h.m.Apply(ctx, h.cfg(t), "hev", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.fake.Methods(); !slices.Contains(got, "apps.manifest.update") || !slices.Contains(got, "apps.icon.set") {
		t.Fatalf("changed apply calls %v", got)
	}
	if res.Action != ActionUpdated || res.ReinstallURL == "" || len(res.Changes) != 1 || res.Changes[0].Path != "display_information.description" {
		t.Fatalf("changed apply %+v", res)
	}
	h.fake.Reset()

	// An https:// icon is sent as the url parameter.
	if err := workspace.Update(h.path, func(m map[string]workspace.Workspace) error {
		w := m["hev"]
		s := *w.Slack
		s.Icon = "https://example.com/hev.png"
		w.Slack = &s
		m["hev"] = w
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = h.m.Apply(ctx, h.cfg(t), "hev", false); err != nil {
		t.Fatal(err)
	}
	up, ok := h.fake.Last("apps.icon.set")
	if !ok || up.File != nil || up.Form.Get("url") != "https://example.com/hev.png" {
		t.Fatalf("url icon %+v", up)
	}

	// Diff sees no drift after apply.
	d, err := h.m.DiffLive(ctx, h.cfg(t), "hev")
	if err != nil || d.Action != ActionInSync {
		t.Fatalf("diff %+v %v", d, err)
	}
}

// Rule: a failed icon upload is reported with the settings page and does
// not fail the manifest sync.
func TestIconFailureDoesNotFailApply(t *testing.T) {
	h := newHarness(t, strings.Replace(table, "ICON", "https://example.com/i.png", 1))
	h.fake.IconError = "not_allowed"
	res, err := h.m.Apply(context.Background(), h.cfg(t), "hev", false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != ActionCreated || res.Icon.Status != "failed" || res.Icon.FixURL != "https://api.slack.com/apps/"+res.AppID+"/general" {
		t.Fatalf("%+v", res.Icon)
	}
	// It is retried on the next apply.
	h.fake.IconError = ""
	h.fake.Reset()
	res, _ = h.m.Apply(context.Background(), h.cfg(t), "hev", false)
	if res.Icon.Status != "set" {
		t.Fatalf("retry %+v", res.Icon)
	}
}

// Rule: icons must be readable PNG/JPG of at least 512x512; refused before
// any API call, without the local path.
func TestIconRule(t *testing.T) {
	dir := t.TempDir()
	small := filepath.Join(dir, "small.png")
	writePNG(t, small, 64, 1)
	text := filepath.Join(dir, "notes.png")
	_ = os.WriteFile(text, []byte("not an image"), 0600)
	for _, bad := range []string{small, text, filepath.Join(dir, "missing.png")} {
		if _, _, err := LoadIcon(bad); err == nil || strings.Contains(err.Error(), dir) {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	good := filepath.Join(dir, "good.png")
	writePNG(t, good, 600, 1)
	if ic, sum, err := LoadIcon(good); err != nil || ic.Name != "icon.png" || len(sum) != 64 {
		t.Fatalf("good icon: %v", err)
	}
	h := newHarness(t, strings.Replace(table, "ICON", filepath.ToSlash(small), 1))
	if _, err := h.m.Apply(context.Background(), h.cfg(t), "hev", false); err == nil || len(h.fake.Methods()) != 0 {
		t.Fatalf("small icon applied: %v %v", err, h.fake.Methods())
	}
}

// Rule: a refresh token is rotated in memory, and an expired access token
// is rotated once when a refresh_token is configured.
func TestConfigTokenRotation(t *testing.T) {
	t.Run("config_token is a refresh token", func(t *testing.T) {
		h := newHarness(t, strings.Replace(table, "icon = \"ICON\"\n", "", 1))
		raw, _ := os.ReadFile(h.path)
		_ = os.WriteFile(h.path, []byte(strings.Replace(string(raw), "secret://slack-config-hevmind", "secret://slack-refresh", 1)), 0600)
		h.fake.Refresh[refreshToken] = accessToken
		res, err := h.m.Apply(context.Background(), h.cfg(t), "hev", false)
		if err != nil {
			t.Fatal(err)
		}
		if h.fake.Methods()[0] != "tooling.tokens.rotate" || len(res.Notes) == 0 {
			t.Fatalf("%v %+v", h.fake.Methods(), res)
		}
		out, _ := json.Marshal(res)
		if strings.Contains(string(out), "xoxe") {
			t.Fatalf("token in result: %s", out)
		}
	})
	t.Run("expired access token with refresh_token", func(t *testing.T) {
		h := newHarness(t, strings.Replace(table, "icon = \"ICON\"\n", "", 1))
		raw, _ := os.ReadFile(h.path)
		_ = os.WriteFile(h.path, []byte(strings.Replace(string(raw), "config_token = \"secret://slack-config-hevmind\"", "config_token = \"secret://slack-config-hevmind\"\nrefresh_token = \"secret://slack-refresh\"", 1)), 0600)
		fresh := accessToken + "-fresh"
		h.fake.Expired = accessToken
		h.fake.ConfigToken = fresh
		h.fake.Refresh[refreshToken] = fresh
		if _, err := h.m.Apply(context.Background(), h.cfg(t), "hev", false); err != nil {
			t.Fatal(err)
		}
		if got := h.fake.Methods(); got[0] != "apps.manifest.validate" || got[1] != "tooling.tokens.rotate" || got[2] != "apps.manifest.validate" {
			t.Fatalf("calls %v", got)
		}
	})
}

// Rule: no token value or Authorization header reaches an error, even when
// Slack echoes it back.
func TestRedaction(t *testing.T) {
	h := newHarness(t, strings.Replace(table, "icon = \"ICON\"\n", "", 1))
	h.fake.EchoAuth = true
	h.fake.ConfigToken = "something-else"
	_, err := h.m.Apply(context.Background(), h.cfg(t), "hev", false)
	if err == nil {
		t.Fatal("bad token accepted")
	}
	if strings.Contains(err.Error(), accessToken) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("error: %v", err)
	}
	h.fake.BotToken = "other"
	hl := h.m.Health(context.Background(), h.cfg(t).Workspaces["hev"].Slack)
	out, _ := json.Marshal(hl)
	if hl.Token != "rejected" || strings.Contains(string(out), botToken) {
		t.Fatalf("health: %s", out)
	}
	// A transport error names no token either.
	h.m.Client.Base = "http://127.0.0.1:1"
	_, err = h.m.Apply(context.Background(), h.cfg(t), "hev", false)
	if err == nil || strings.Contains(err.Error(), accessToken) {
		t.Fatalf("transport: %v", err)
	}
}

// Realistic-length fixtures: a 13-digit-ID bot token and the 140+ character
// App Configuration access and refresh tokens Slack issues. Assembled so push
// protection does not take them for real tokens.
var (
	longBotToken     = strings.Join([]string{"xoxb", "1234567890123", "1234567890123", "AbCdEfGhIjKlMnOpQrStUvWx"}, "-")
	longAccessToken  = strings.Join([]string{"xoxe.xoxp", "1", strings.Repeat("Mi0yLTEyMzQ1Njc4OTAxMi0", 6) + "zZ9"}, "-")
	longRefreshToken = strings.Join([]string{"xoxe", "1", strings.Repeat("My0xLTEyMzQ1Njc4OTAxMi0", 6) + "yY8"}, "-")
)

// assertNoSecret fails when text holds any secret, any 12-character window
// of one (a truncated prefix or tail), a Slack token shape or a Bearer header.
func assertNoSecret(t *testing.T, where, text string, secrets ...string) {
	t.Helper()
	low := strings.ToLower(text)
	if strings.Contains(low, "bearer") || strings.Contains(low, "xox") {
		t.Fatalf("%s carries a credential shape:\n%s", where, text)
	}
	for _, s := range secrets {
		for i := 0; i+12 <= len(s); i++ {
			if strings.Contains(text, s[i:i+12]) {
				t.Fatalf("%s carries part of a secret (%q):\n%s", where, s[i:i+12], text)
			}
		}
	}
}

// Rule: with realistic tokens long enough to be cut by truncation, no
// error carries a token, a truncated piece of one or a Bearer header, even
// when Slack echoes them in error, errors[].message and errors[].pointer.
// Kept: the error code a caller acts on still reads first.
func TestRedactionLongTokens(t *testing.T) {
	if len(longBotToken) < 57 || len(longAccessToken) < 140 || len(longRefreshToken) < 140 {
		t.Fatalf("fixtures too short: %d %d %d", len(longBotToken), len(longAccessToken), len(longRefreshToken))
	}
	all := []string{longBotToken, longAccessToken, longRefreshToken}
	f := slacktest.New()
	defer f.Close()
	f.EchoAuth = true
	f.ConfigToken, f.BotToken = "expected-config", "expected-bot"
	c := &Client{Base: f.URL, HTTP: &http.Client{Timeout: 5 * time.Second}}
	ctx := context.Background()
	m, _ := Compile("hev", workspace.Workspace{Slack: &workspace.Slack{Capabilities: []string{"notify"}}})

	errs := map[string]error{}
	errs["validate"] = c.Validate(ctx, longAccessToken, "", m)
	_, errs["create"] = c.Create(ctx, longAccessToken, m)
	_, errs["update"] = c.Update(ctx, longAccessToken, "A0X", m)
	_, errs["export"] = c.Export(ctx, longAccessToken, "A0X")
	_, errs["auth.test"] = c.AuthTest(ctx, longBotToken)
	_, errs["conversations.info"] = c.ConversationInfo(ctx, longBotToken, "C0X")
	_, _, errs["rotate"] = c.Rotate(ctx, longRefreshToken)
	for name, err := range errs {
		if err == nil {
			t.Fatalf("%s: bad token accepted", name)
		}
		assertNoSecret(t, name, err.Error(), all...)
		var ae *APIError
		if !errors.As(err, &ae) || strings.Contains(ae.Code, " ") || !strings.Contains(err.Error(), "[redacted]") {
			t.Fatalf("%s: echo not scrubbed in place: %v", name, err)
		}
	}
	if !strings.HasPrefix(errs["validate"].Error(), "slack: apps.manifest.validate: invalid_auth") ||
		!strings.HasPrefix(errs["rotate"].Error(), "slack: tooling.tokens.rotate: invalid_refresh_token") {
		t.Fatalf("codes lost: %v / %v", errs["validate"], errs["rotate"])
	}
	var ae *APIError
	if errors.As(errs["validate"], &ae); len(ae.Details) == 0 {
		t.Fatalf("details dropped: %v", errs["validate"])
	}

	// Through the manager: apply, rotation and health with long tokens.
	h := newHarness(t, strings.Replace(table, "icon = \"ICON\"\n", "", 1))
	raw, _ := os.ReadFile(h.path)
	_ = os.WriteFile(h.path, []byte(strings.Replace(string(raw), "config_token = \"secret://slack-config-hevmind\"", "config_token = \"secret://slack-config-hevmind\"\nrefresh_token = \"secret://slack-refresh\"", 1)), 0600)
	vals := map[string]string{"secret://slack-config-hevmind": longAccessToken, "secret://slack-bot-hev": longBotToken, "secret://slack-refresh": longRefreshToken}
	h.m.Resolve = func(_ context.Context, ref, _ string) (string, error) { return vals[ref], nil }
	h.fake.EchoAuth = true
	h.fake.ConfigToken, h.fake.BotToken = "expected-config", "expected-bot"
	_, err := h.m.Apply(ctx, h.cfg(t), "hev", false)
	if err == nil {
		t.Fatal("apply accepted a bad token")
	}
	assertNoSecret(t, "apply", err.Error(), all...)
	if got := h.fake.Methods(); !slices.Contains(got, "tooling.tokens.rotate") {
		t.Fatalf("rotation not exercised: %v", got)
	}
	hl := h.m.Health(ctx, h.cfg(t).Workspaces["hev"].Slack)
	out, _ := json.Marshal(hl)
	if hl.Token != "rejected" {
		t.Fatalf("health: %s", out)
	}
	assertNoSecret(t, "health", string(out), all...)
}

// Rule: Redact scrubs Bearer headers and Slack token shapes it was not told
// about, as well as named values. Kept: text with no credential is returned
// unchanged, including words like "bearer" alone and "xox" without a token.
func TestRedactScrubsShapes(t *testing.T) {
	refused := []string{
		"invalid_auth for Bearer short-tok",
		"invalid_auth for authorization: bearer abc.def",
		"echo " + longBotToken[:40],
		"echo " + longAccessToken[:30],
		"echo " + longRefreshToken[:20],
		"echo xoxp-1-2-3",
	}
	for _, msg := range refused {
		got := Redact(errors.New(msg)).Error()
		if strings.Contains(strings.ToLower(got), "bearer") || strings.Contains(got, "xox") || !strings.Contains(got, "[redacted]") {
			t.Fatalf("%q -> %q", msg, got)
		}
	}
	if got := Redact(errors.New("named sec-value-123"), "sec-value-123").Error(); got != "named [redacted]" {
		t.Fatalf("named secret: %q", got)
	}
	kept := errors.New("slack: apps.manifest.validate: invalid_manifest (/display_information/name: too long)")
	if Redact(kept) != kept {
		t.Fatal("clean error rewritten")
	}
}

// Rule: responses are size-bounded.
func TestResponseLimit(t *testing.T) {
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"pad":"` + strings.Repeat("a", responseLimit+10) + `"}`))
	}))
	defer big.Close()
	c := &Client{Base: big.URL}
	if _, err := c.AuthTest(context.Background(), "t"); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Fatalf("unbounded: %v", err)
	}
}

func TestDiffIgnoresUndeclaredAndZero(t *testing.T) {
	m, _ := Compile("hev", workspace.Workspace{Slack: &workspace.Slack{Capabilities: []string{"notify"}}})
	live := `{"display_information":{"name":"hev","background_color":"#b6a0ff"},"features":{"bot_user":{"display_name":"hev"}},"oauth_config":{"scopes":{"bot":["groups:read","files:write","chat:write","channels:read"]},"redirect_urls":["x"]},"settings":{"interactivity":{"is_enabled":false}},"_metadata":{}}`
	changes, err := Diff(m, json.RawMessage(live))
	if err != nil || len(changes) != 0 {
		t.Fatalf("%v %+v", err, changes)
	}
	changes, _ = Diff(m, json.RawMessage(`{"display_information":{"name":"other"},"oauth_config":{"scopes":{"bot":["chat:write"]}}}`))
	if len(changes) != 4 {
		t.Fatalf("%+v", changes)
	}
}
