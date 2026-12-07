package slack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // icon formats
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hev/kit/internal/attention"
	"github.com/hev/kit/internal/workspace"
)

// minIconSide is Slack's smallest app icon.
const minIconSide = 512

// Manager applies workspaces' Slack tables.
type Manager struct {
	Client     *Client
	ConfigPath string
	// StateDir keeps one <workspace>.json per workspace: the app and the
	// sha256 of the icon last applied, so an unchanged icon is not uploaded
	// again. It never holds a token.
	StateDir string
	// Resolve reads a secret reference; label names it in the read log.
	Resolve func(ctx context.Context, ref, label string) (string, error)
}

// DefaultManager uses slack.com (or HEV_SLACK_API_URL), the host's config
// and hev secrets.
func DefaultManager() *Manager {
	return &Manager{
		Client:     NewClient(),
		ConfigPath: workspace.ConfigPath(),
		StateDir:   filepath.Join(workspace.HostHome(), ".hev", "state", "slack"),
		Resolve: func(ctx context.Context, ref, label string) (string, error) {
			return attention.ResolveSecret(ctx, ref, label, "hev slack")
		},
	}
}

// Result is one workspace's apply, diff or status.
type Result struct {
	Workspace    string      `json:"workspace"`
	Org          string      `json:"org,omitempty"`
	AppID        string      `json:"app_id,omitempty"`
	Action       string      `json:"action,omitempty"`
	DryRun       bool        `json:"dry_run,omitempty"`
	Capabilities []string    `json:"capabilities"`
	Changes      []Change    `json:"changes,omitempty"`
	InstallURL   string      `json:"install_url,omitempty"`
	ReinstallURL string      `json:"reinstall_url,omitempty"`
	Icon         *IconResult `json:"icon,omitempty"`
	Health       *Health     `json:"health,omitempty"`
	Notes        []string    `json:"notes,omitempty"`
}

// Actions.
const (
	ActionCreated     = "created"
	ActionUpdated     = "updated"
	ActionUnchanged   = "unchanged"
	ActionWouldCreate = "would-create"
	ActionWouldUpdate = "would-update"
	ActionNotCreated  = "not-created"
	ActionInSync      = "in-sync"
	ActionDrift       = "drift"
)

// IconResult says what happened to the icon.
type IconResult struct {
	// Source is the https:// URL or the local file's base name.
	Source string `json:"source"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	// FixURL is where to set the icon by hand when apps.icon.set fails.
	FixURL string `json:"fix_url,omitempty"`
}

// Health is the bot token and channel membership.
type Health struct {
	// Token is unset, resolved, unresolved or rejected; never its value.
	Token     string          `json:"token"`
	Error     string          `json:"error,omitempty"`
	Bot       string          `json:"bot,omitempty"`
	BotUserID string          `json:"bot_user_id,omitempty"`
	Channels  []ChannelHealth `json:"channels"`
}

// ChannelHealth is one configured channel.
type ChannelHealth struct {
	Role         string   `json:"role"`
	ID           string   `json:"id"`
	Name         string   `json:"name,omitempty"`
	Capabilities []string `json:"capabilities"`
	Kinds        []string `json:"kinds,omitempty"`
	Member       *bool    `json:"member,omitempty"`
	Action       string   `json:"action,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// InstallURL is where a new or re-scoped app is installed.
func InstallURL(appID string) string {
	return "https://api.slack.com/apps/" + appID + "/install-on-team"
}

// GeneralURL is the app's settings page, where its icon can be set by hand.
func GeneralURL(appID string) string { return "https://api.slack.com/apps/" + appID + "/general" }

func selected(cfg workspace.Config, name string) (*workspace.Slack, workspace.SlackOrg, error) {
	w, ok := cfg.Workspaces[name]
	if !ok {
		return nil, workspace.SlackOrg{}, fmt.Errorf("unknown workspace %q", name)
	}
	if w.Slack == nil {
		return nil, workspace.SlackOrg{}, fmt.Errorf("workspace %q has no [workspaces.%s.slack] table", name, name)
	}
	if w.Slack.Org == "" {
		return w.Slack, workspace.SlackOrg{}, fmt.Errorf("[workspaces.%s.slack] needs org = \"<org>\" naming a [slack.orgs.<org>] table", name)
	}
	org, ok := cfg.Slack.Orgs[w.Slack.Org]
	if !ok {
		return w.Slack, org, fmt.Errorf("[workspaces.%s.slack] org %q has no [slack.orgs.%s] table", name, w.Slack.Org, w.Slack.Org)
	}
	return w.Slack, org, nil
}

// configToken is an org's App Configuration access token, held in memory
// for one command. A refresh token (xoxe-...) is exchanged through
// tooling.tokens.rotate; an access token Slack calls expired is rotated once
// when the org also has a refresh_token.
type configToken struct {
	m       *Manager
	name    string
	org     workspace.SlackOrg
	access  string
	rotated bool
	secrets []string
}

func (t *configToken) get(ctx context.Context) (string, error) {
	if t.access != "" {
		return t.access, nil
	}
	if t.org.ConfigToken == "" {
		if t.org.RefreshToken != "" {
			return t.rotate(ctx)
		}
		return "", fmt.Errorf("[slack.orgs.%s] needs config_token (an App Configuration token's secret reference)", t.name)
	}
	v, err := t.m.Resolve(ctx, t.org.ConfigToken, "SLACK_CONFIG_TOKEN")
	if err != nil {
		return "", fmt.Errorf("[slack.orgs.%s] config_token: %w", t.name, err)
	}
	t.secrets = append(t.secrets, v)
	if isRefreshToken(v) {
		return t.exchange(ctx, v)
	}
	t.access = v
	return v, nil
}

// isRefreshToken tells a refresh token (xoxe-1-...) from an access token
// (xoxe.xoxp-1-...).
func isRefreshToken(v string) bool { return strings.HasPrefix(v, "xoxe-") }

func (t *configToken) canRotate() bool { return !t.rotated && t.org.RefreshToken != "" }

func (t *configToken) rotate(ctx context.Context) (string, error) {
	v, err := t.m.Resolve(ctx, t.org.RefreshToken, "SLACK_CONFIG_REFRESH_TOKEN")
	if err != nil {
		return "", fmt.Errorf("[slack.orgs.%s] refresh_token: %w", t.name, err)
	}
	t.secrets = append(t.secrets, v)
	return t.exchange(ctx, v)
}

func (t *configToken) exchange(ctx context.Context, refresh string) (string, error) {
	t.rotated = true
	access, next, err := t.m.Client.Rotate(ctx, refresh)
	if err != nil {
		return "", Redact(fmt.Errorf("[slack.orgs.%s] rotate the App Configuration token: %w", t.name, err), t.secrets...)
	}
	t.secrets = append(t.secrets, access, next)
	t.access = access
	return access, nil
}

// with runs fn with the access token, rotating once when Slack calls it
// expired. Every error is redacted of each token value seen.
func (t *configToken) with(ctx context.Context, fn func(string) error) error {
	tok, err := t.get(ctx)
	if err == nil {
		err = fn(tok)
		if IsCode(err, "token_expired", "invalid_auth", "not_authed") && t.canRotate() {
			t.access = ""
			if tok, err = t.rotate(ctx); err == nil {
				err = fn(tok)
			}
		}
	}
	return Redact(err, t.secrets...)
}

func (m *Manager) tokenFor(cfg workspace.Config, s *workspace.Slack, org workspace.SlackOrg) *configToken {
	return &configToken{m: m, name: s.Org, org: org}
}

func baseResult(name string, s *workspace.Slack) Result {
	caps := append([]string{}, s.Capabilities...)
	sort.Strings(caps)
	return Result{Workspace: name, Org: s.Org, AppID: s.AppID, Capabilities: caps}
}

// Apply makes the workspace's app match its table: validate, then create
// (writing app_id back to config.toml) or update when the live manifest
// drifted, then the icon when it changed, then the bot token and channel
// membership check. dryRun validates and reports without changing anything.
func (m *Manager) Apply(ctx context.Context, cfg workspace.Config, name string, dryRun bool) (Result, error) {
	s, org, err := selected(cfg, name)
	if err != nil {
		return Result{Workspace: name}, err
	}
	res := baseResult(name, s)
	res.DryRun = dryRun
	manifest, err := Compile(name, cfg.Workspaces[name])
	if err != nil {
		return res, err
	}
	var icon *Icon
	var iconSum string
	if s.Icon != "" {
		ic, sum, err := LoadIcon(s.Icon)
		if err != nil {
			return res, err
		}
		icon, iconSum = &ic, sum
	}
	tok := m.tokenFor(cfg, s, org)
	if err := tok.with(ctx, func(t string) error { return m.Client.Validate(ctx, t, s.AppID, manifest) }); err != nil {
		return res, err
	}
	if s.AppID == "" {
		if dryRun {
			res.Action = ActionWouldCreate
		} else {
			var id string
			if err := tok.with(ctx, func(t string) error {
				var err error
				id, err = m.Client.Create(ctx, t, manifest)
				return err
			}); err != nil {
				return res, err
			}
			res.AppID, res.Action, res.InstallURL = id, ActionCreated, InstallURL(id)
			if err := m.writeAppID(name, id); err != nil {
				return res, fmt.Errorf("created Slack app %s but could not write it to config.toml; set app_id = %q under [workspaces.%s.slack]", id, id, name)
			}
		}
	} else {
		var live json.RawMessage
		if err := tok.with(ctx, func(t string) error {
			var err error
			live, err = m.Client.Export(ctx, t, s.AppID)
			return err
		}); err != nil {
			return res, err
		}
		if res.Changes, err = Diff(manifest, live); err != nil {
			return res, err
		}
		switch {
		case len(res.Changes) == 0:
			res.Action = ActionUnchanged
		case dryRun:
			res.Action = ActionWouldUpdate
		default:
			var perms bool
			if err := tok.with(ctx, func(t string) error {
				var err error
				perms, err = m.Client.Update(ctx, t, s.AppID, manifest)
				return err
			}); err != nil {
				return res, err
			}
			res.Action = ActionUpdated
			if perms {
				res.ReinstallURL = InstallURL(s.AppID)
			}
		}
	}
	if icon != nil {
		res.Icon = m.applyIcon(ctx, tok, name, res.AppID, s.Icon, *icon, iconSum, dryRun)
	}
	if tok.rotated {
		res.Notes = append(res.Notes, "rotated the App Configuration token in memory; Slack issues a new refresh token on each rotation and hev does not store it, so keep refresh_token current in your vault")
	}
	res.Health = m.Health(ctx, s)
	return res, nil
}

func (m *Manager) writeAppID(name, id string) error {
	return workspace.Update(m.ConfigPath, func(ws map[string]workspace.Workspace) error {
		w, ok := ws[name]
		if !ok || w.Slack == nil {
			return errors.New("workspace slack table is gone")
		}
		s := *w.Slack
		s.AppID = id
		w.Slack = &s
		ws[name] = w
		return nil
	})
}

type state struct {
	AppID      string `json:"app_id"`
	IconSHA256 string `json:"icon_sha256,omitempty"`
}

func (m *Manager) statePath(name string) string { return filepath.Join(m.StateDir, name+".json") }

func (m *Manager) readState(name string) state {
	var st state
	if b, err := os.ReadFile(m.statePath(name)); err == nil && len(b) < 1<<16 {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func (m *Manager) writeState(name string, st state) error {
	if err := os.MkdirAll(m.StateDir, 0700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(st, "", "  ")
	tmp, err := os.CreateTemp(m.StateDir, "."+name+"-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(b, '\n'))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), m.statePath(name))
}

func iconSource(spec string) string {
	if strings.HasPrefix(spec, "https://") {
		return spec
	}
	return filepath.Base(workspace.Expand(spec))
}

func (m *Manager) applyIcon(ctx context.Context, tok *configToken, name, appID, spec string, icon Icon, sum string, dryRun bool) *IconResult {
	r := &IconResult{Source: iconSource(spec)}
	st := m.readState(name)
	switch {
	case appID != "" && st.AppID == appID && st.IconSHA256 == sum:
		r.Status = "unchanged"
		return r
	case dryRun:
		r.Status = "would-set"
		return r
	}
	err := tok.with(ctx, func(t string) error { return m.Client.SetIcon(ctx, t, appID, icon) })
	if err != nil {
		r.Status, r.Error, r.FixURL = "failed", err.Error(), GeneralURL(appID)
		return r
	}
	r.Status = "set"
	if err := m.writeState(name, state{AppID: appID, IconSHA256: sum}); err != nil {
		r.Error = "icon set, but its record was not saved; the next apply uploads it again"
	}
	return r
}

// LoadIcon reads an icon spec: an https:// URL, or a local PNG or JPG at
// least 512x512. sum identifies the icon for change detection. Errors name
// only the file's base name.
func LoadIcon(spec string) (Icon, string, error) {
	spec = strings.TrimSpace(spec)
	if strings.HasPrefix(spec, "https://") {
		h := sha256.Sum256([]byte("url\x00" + spec))
		return Icon{URL: spec}, hex.EncodeToString(h[:]), nil
	}
	path := workspace.Expand(spec)
	base := filepath.Base(path)
	f, err := os.Open(path)
	if err != nil {
		return Icon{}, "", fmt.Errorf("icon %s is not readable", base)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, iconLimit+1))
	if err != nil {
		return Icon{}, "", fmt.Errorf("icon %s is not readable", base)
	}
	if len(data) > iconLimit {
		return Icon{}, "", fmt.Errorf("icon %s is larger than %d bytes", base, iconLimit)
	}
	conf, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "png" && format != "jpeg") {
		return Icon{}, "", fmt.Errorf("icon %s must be a PNG or JPG", base)
	}
	if conf.Width < minIconSide || conf.Height < minIconSide {
		return Icon{}, "", fmt.Errorf("icon %s is %dx%d; Slack needs at least %dx%d", base, conf.Width, conf.Height, minIconSide, minIconSide)
	}
	name := "icon.png"
	if format == "jpeg" {
		name = "icon.jpg"
	}
	h := sha256.Sum256(data)
	return Icon{Name: name, Data: data}, hex.EncodeToString(h[:]), nil
}

// DiffLive exports the live manifest and compares it with the desired one.
func (m *Manager) DiffLive(ctx context.Context, cfg workspace.Config, name string) (Result, error) {
	s, org, err := selected(cfg, name)
	if err != nil {
		return Result{Workspace: name}, err
	}
	res := baseResult(name, s)
	manifest, err := Compile(name, cfg.Workspaces[name])
	if err != nil {
		return res, err
	}
	if s.AppID == "" {
		res.Action = ActionNotCreated
		return res, nil
	}
	tok := m.tokenFor(cfg, s, org)
	var live json.RawMessage
	if err := tok.with(ctx, func(t string) error {
		var err error
		live, err = m.Client.Export(ctx, t, s.AppID)
		return err
	}); err != nil {
		return res, err
	}
	if res.Changes, err = Diff(manifest, live); err != nil {
		return res, err
	}
	res.Action = ActionInSync
	if len(res.Changes) > 0 {
		res.Action = ActionDrift
	}
	return res, nil
}

// Status is the workspace's Slack table and, when its bot token resolves,
// the bot's identity and channel membership. It needs no org token.
func (m *Manager) Status(ctx context.Context, cfg workspace.Config, name string) (Result, error) {
	w, ok := cfg.Workspaces[name]
	if !ok {
		return Result{Workspace: name}, fmt.Errorf("unknown workspace %q", name)
	}
	if w.Slack == nil {
		return Result{Workspace: name}, fmt.Errorf("workspace %q has no [workspaces.%s.slack] table", name, name)
	}
	res := baseResult(name, w.Slack)
	res.Health = m.Health(ctx, w.Slack)
	return res, nil
}

// Health checks the bot token (auth.test) and each channel's membership.
// The token's value never appears in it.
func (m *Manager) Health(ctx context.Context, s *workspace.Slack) *Health {
	h := &Health{Token: "unset", Channels: []ChannelHealth{}}
	roles := make([]string, 0, len(s.Channels))
	for role := range s.Channels {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	for _, role := range roles {
		c := s.Channels[role]
		ch := ChannelHealth{Role: role, ID: c.ID, Capabilities: append([]string{}, c.Capabilities...)}
		if workspace.HasCapability(c.Capabilities, workspace.CapabilityNotify) {
			ch.Kinds = c.ChannelKinds()
		}
		h.Channels = append(h.Channels, ch)
	}
	if s.Token == "" {
		return h
	}
	tok, err := m.Resolve(ctx, s.Token, "SLACK_BOT_TOKEN")
	if err != nil {
		h.Token, h.Error = "unresolved", oneLine(scrub(err.Error()), 240)
		return h
	}
	bot, err := m.Client.AuthTest(ctx, tok)
	if err != nil {
		h.Token, h.Error = "rejected", Redact(err, tok).Error()
		return h
	}
	h.Token, h.Bot, h.BotUserID = "resolved", bot.User, bot.UserID
	mention := "@" + bot.User
	if bot.User == "" {
		mention = "the bot"
	}
	for i := range h.Channels {
		ch := &h.Channels[i]
		info, err := m.Client.ConversationInfo(ctx, tok, ch.ID)
		if err != nil {
			if IsCode(err, "channel_not_found") {
				f := false
				ch.Member = &f
				ch.Action = "/invite " + mention + " in " + ch.ID + " (a private channel is invisible until the bot is invited)"
				continue
			}
			ch.Error = Redact(err, tok).Error()
			continue
		}
		ch.Name = info.Name
		member := info.IsMember
		if member == nil && bot.UserID != "" {
			in, err := m.Client.IsMember(ctx, tok, ch.ID, bot.UserID)
			if err != nil {
				ch.Error = Redact(err, tok).Error()
				continue
			}
			member = &in
		}
		ch.Member = member
		if member != nil && !*member {
			where := ch.ID
			if info.Name != "" {
				where = "#" + info.Name
			}
			ch.Action = "/invite " + mention + " in " + where
		}
	}
	return h
}
