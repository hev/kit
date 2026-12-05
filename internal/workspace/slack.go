package workspace

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Slack is [workspaces.<name>.slack]: the one Slack app (bot) a workspace
// owns and the named channels it may use. Token is a secret reference to the
// bot token, never its value. It is nil when the table is absent; the
// workspace's notices then use the host's [notify.slack].
type Slack struct {
	// Org names [slack.orgs.<org>], whose App Configuration token manages
	// the app (hev slack apply).
	Org string `toml:"org,omitempty" json:"org,omitempty"`
	// AppID is empty before the first apply, which writes it back.
	AppID           string `toml:"app_id,omitempty" json:"app_id,omitempty"`
	BotName         string `toml:"bot_name,omitempty" json:"bot_name,omitempty"`
	Description     string `toml:"description,omitempty" json:"description,omitempty"`
	BackgroundColor string `toml:"background_color,omitempty" json:"background_color,omitempty"`
	// Icon is a local PNG or JPG (at least 512x512) or an https:// URL.
	Icon string `toml:"icon,omitempty" json:"icon,omitempty"`
	// Token is the bot token's secret reference (secret://, op://, azkv://).
	Token string `toml:"token,omitempty" json:"-"`
	// Capabilities is the workspace's ceiling: every channel's capabilities
	// are a subset, and the app's bot scopes derive from it.
	Capabilities []string                `toml:"capabilities,omitempty" json:"capabilities,omitempty"`
	Channels     map[string]SlackChannel `toml:"channels,omitempty" json:"channels,omitempty"`
}

// SlackChannel is [workspaces.<name>.slack.channels.<role>].
type SlackChannel struct {
	ID           string   `toml:"id" json:"id"`
	Capabilities []string `toml:"capabilities,omitempty" json:"capabilities,omitempty"`
	// Kinds are the attention notice kinds a notify channel takes; empty
	// means needs-you.
	Kinds []string `toml:"kinds,omitempty" json:"kinds,omitempty"`
	// Tag, when set, is prepended to every message.
	Tag string `toml:"tag,omitempty" json:"tag,omitempty"`
}

// SlackOrgs is the top-level [slack] table.
type SlackOrgs struct {
	Orgs map[string]SlackOrg `toml:"orgs,omitempty"`
}

// SlackOrg is [slack.orgs.<org>]. ConfigToken is the App Configuration
// access token (xoxe.xoxp-...) or a refresh token (xoxe-...); RefreshToken,
// when set, is used to rotate a fresh access token when ConfigToken is
// missing or expired. Both are secret references.
type SlackOrg struct {
	Domain       string `toml:"domain,omitempty"`
	ConfigToken  string `toml:"config_token,omitempty"`
	RefreshToken string `toml:"refresh_token,omitempty"`
}

// Slack capabilities. Only notify exists in this pass; the allowlist makes a
// typo fail loudly instead of silently granting nothing.
const CapabilityNotify = "notify"

// SlackCapabilities is every known capability.
var SlackCapabilities = []string{CapabilityNotify}

// SlackNoticeKinds are the attention notice kinds a channel may take. It
// mirrors attention.Kinds (attention imports this package); a test there
// keeps them equal.
var SlackNoticeKinds = []string{"needs-you", "ready", "done"}

// DefaultSlackKinds is a notify channel's kinds when none are set.
var DefaultSlackKinds = []string{"needs-you"}

var slackIDPattern = regexp.MustCompile(`^[A-Z][A-Z0-9]{1,31}$`)

// IsSecretRef reports whether ref is a secret reference rather than a value.
func IsSecretRef(ref string) bool {
	for _, p := range []string{"secret://", "op://", "azkv://"} {
		if strings.HasPrefix(ref, p) && len(ref) > len(p) {
			return true
		}
	}
	return false
}

// Has reports whether the capability list holds c.
func HasCapability(caps []string, c string) bool { return slices.Contains(caps, c) }

// ChannelKinds is the channel's notice kinds, defaulted.
func (c SlackChannel) ChannelKinds() []string {
	if len(c.Kinds) == 0 {
		return DefaultSlackKinds
	}
	return c.Kinds
}

// Wants reports whether a notify channel takes notices of kind.
func (c SlackChannel) Wants(kind string) bool {
	return HasCapability(c.Capabilities, CapabilityNotify) && slices.Contains(c.ChannelKinds(), kind)
}

// NotifyChannels lists the roles of channels with the notify capability,
// sorted. A workspace with none uses the host's [notify.slack].
func (s *Slack) NotifyChannels() []string {
	if s == nil {
		return nil
	}
	var roles []string
	for role, c := range s.Channels {
		if HasCapability(c.Capabilities, CapabilityNotify) {
			roles = append(roles, role)
		}
	}
	sort.Strings(roles)
	return roles
}

// validateSlack checks every workspace's Slack table and the org table.
// No message ever carries a token field's value: it may be a pasted token.
func validateSlack(entries map[string]Workspace, orgs SlackOrgs) error {
	for name, org := range orgs.Orgs {
		if !ValidName(name) {
			return fmt.Errorf("invalid slack org name %q", name)
		}
		for field, ref := range map[string]string{"config_token": org.ConfigToken, "refresh_token": org.RefreshToken} {
			if ref != "" && !IsSecretRef(strings.TrimSpace(ref)) {
				return fmt.Errorf("[slack.orgs.%s] %s must be a secret reference (secret://NAME, op://... or azkv://...), not a token value", name, field)
			}
		}
	}
	apps := make(map[string]string)
	tokens := make(map[string]string)
	channels := make(map[string]string)
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s := entries[name].Slack
		if s == nil {
			continue
		}
		where := fmt.Sprintf("[workspaces.%s.slack]", name)
		if s.Token != "" && !IsSecretRef(strings.TrimSpace(s.Token)) {
			return fmt.Errorf("%s token must be a secret reference (secret://NAME, op://... or azkv://...), not a token value", where)
		}
		if s.Org != "" {
			if !ValidName(s.Org) {
				return fmt.Errorf("%s org must be a [slack.orgs.<org>] name", where)
			}
			if _, ok := orgs.Orgs[s.Org]; !ok {
				return fmt.Errorf("%s org %q has no [slack.orgs.%s] table", where, s.Org, s.Org)
			}
		}
		if s.AppID != "" && !slackIDPattern.MatchString(s.AppID) {
			return fmt.Errorf("%s app_id must be a Slack app ID such as A0123ABCD", where)
		}
		if s.BackgroundColor != "" && !colorPattern.MatchString(s.BackgroundColor) {
			return fmt.Errorf("%s background_color must be #RRGGBB", where)
		}
		if s.Icon != "" {
			icon := strings.TrimSpace(s.Icon)
			if icon == "" {
				return fmt.Errorf("%s icon must be an https:// URL or a local PNG or JPG path", where)
			}
			if scheme, _, ok := strings.Cut(icon, "://"); ok && scheme != "https" {
				return fmt.Errorf("%s icon must be an https:// URL or a local PNG or JPG path", where)
			}
		}
		for _, c := range s.Capabilities {
			if !slices.Contains(SlackCapabilities, c) {
				return fmt.Errorf("%s unknown capability %q (known: %s)", where, c, strings.Join(SlackCapabilities, ", "))
			}
		}
		if owner, ok := apps[s.AppID]; ok && s.AppID != "" {
			return fmt.Errorf("workspace boundary: %q and %q share a Slack app_id", owner, name)
		}
		if s.AppID != "" {
			apps[s.AppID] = name
		}
		if ref := strings.TrimSpace(s.Token); ref != "" {
			if owner, ok := tokens[ref]; ok {
				return fmt.Errorf("workspace boundary: %q and %q share a Slack token reference", owner, name)
			}
			tokens[ref] = name
		}
		roles := make([]string, 0, len(s.Channels))
		for role := range s.Channels {
			roles = append(roles, role)
		}
		sort.Strings(roles)
		for _, role := range roles {
			c := s.Channels[role]
			at := fmt.Sprintf("[workspaces.%s.slack.channels.%s]", name, role)
			if !ValidName(role) {
				return fmt.Errorf("%s invalid channel name %q", where, role)
			}
			if !slackIDPattern.MatchString(c.ID) {
				return fmt.Errorf("%s id must be a Slack conversation ID such as C0123ABCD", at)
			}
			if owner, ok := channels[c.ID]; ok {
				if owner == name {
					return fmt.Errorf("%s channel %s is declared twice", where, c.ID)
				}
				return fmt.Errorf("workspace boundary: %q and %q share Slack channel %s", owner, name, c.ID)
			}
			channels[c.ID] = name
			for _, cap := range c.Capabilities {
				if !slices.Contains(SlackCapabilities, cap) {
					return fmt.Errorf("%s unknown capability %q (known: %s)", at, cap, strings.Join(SlackCapabilities, ", "))
				}
				if !slices.Contains(s.Capabilities, cap) {
					return fmt.Errorf("%s capability %q is not in the workspace's capabilities", at, cap)
				}
			}
			for _, k := range c.Kinds {
				if !slices.Contains(SlackNoticeKinds, k) {
					return fmt.Errorf("%s unknown kind %q (%s)", at, k, strings.Join(SlackNoticeKinds, ", "))
				}
			}
			if HasCapability(c.Capabilities, CapabilityNotify) && strings.TrimSpace(s.Token) == "" {
				return fmt.Errorf("%s notify needs the workspace's bot token reference", at)
			}
		}
	}
	return nil
}
