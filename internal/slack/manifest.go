// Package slack manages a workspace's Slack app declaratively: it compiles
// [workspaces.<name>.slack] into a Slack App Manifest and applies it through
// Slack's App Manifest API (hev slack apply).
package slack

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/hev/kit/internal/workspace"
)

// Manifest is the subset of a Slack App Manifest kit declares. Field order is
// fixed, so its JSON is deterministic.
type Manifest struct {
	DisplayInformation DisplayInformation `json:"display_information"`
	Features           Features           `json:"features"`
	OAuthConfig        OAuthConfig        `json:"oauth_config"`
	Settings           Settings           `json:"settings"`
}

type DisplayInformation struct {
	Name            string `json:"name"`
	Description     string `json:"description,omitempty"`
	BackgroundColor string `json:"background_color,omitempty"`
}

type Features struct {
	BotUser BotUser `json:"bot_user"`
}

type BotUser struct {
	DisplayName  string `json:"display_name"`
	AlwaysOnline bool   `json:"always_online"`
}

type OAuthConfig struct {
	Scopes Scopes `json:"scopes"`
}

type Scopes struct {
	Bot []string `json:"bot"`
}

type Settings struct {
	OrgDeployEnabled     bool `json:"org_deploy_enabled"`
	SocketModeEnabled    bool `json:"socket_mode_enabled"`
	TokenRotationEnabled bool `json:"token_rotation_enabled"`
}

// capabilityScopes are the bot scopes each capability needs.
var capabilityScopes = map[string][]string{
	workspace.CapabilityNotify: {"channels:read", "chat:write", "files:write", "groups:read"},
}

// Slack's manifest limits.
const (
	nameLimit        = 35
	descriptionLimit = 140
	displayLimit     = 80
)

// Scopes derives the bot scopes from capabilities: sorted, without
// duplicates.
func ScopesFor(caps []string) []string {
	var out []string
	for _, c := range caps {
		for _, s := range capabilityScopes[c] {
			if !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	if out == nil {
		out = []string{}
	}
	return out
}

// Compile builds the workspace's manifest. bot_name defaults to the
// workspace name and background_color to the workspace's color.
func Compile(name string, w workspace.Workspace) (Manifest, error) {
	s := w.Slack
	if s == nil {
		return Manifest{}, fmt.Errorf("workspace %q has no [workspaces.%s.slack] table", name, name)
	}
	bot := strings.TrimSpace(s.BotName)
	if bot == "" {
		bot = name
	}
	if len([]rune(bot)) > nameLimit {
		return Manifest{}, fmt.Errorf("workspace %q bot_name is longer than %d characters", name, nameLimit)
	}
	desc := strings.TrimSpace(s.Description)
	if len([]rune(desc)) > descriptionLimit {
		return Manifest{}, fmt.Errorf("workspace %q description is longer than %d characters", name, descriptionLimit)
	}
	color := s.BackgroundColor
	if color == "" {
		color = workspace.Color(w.Color)
	}
	display := bot
	if len([]rune(display)) > displayLimit {
		display = string([]rune(display)[:displayLimit])
	}
	return Manifest{
		DisplayInformation: DisplayInformation{Name: bot, Description: desc, BackgroundColor: color},
		Features:           Features{BotUser: BotUser{DisplayName: display}},
		OAuthConfig:        OAuthConfig{Scopes: Scopes{Bot: ScopesFor(s.Capabilities)}},
		Settings:           Settings{},
	}, nil
}

// JSON is the manifest as indented, deterministic JSON.
func (m Manifest) JSON() []byte {
	b, _ := json.MarshalIndent(m, "", "  ")
	return append(b, '\n')
}

// Change is one manifest field that differs from the live app.
type Change struct {
	Path    string `json:"path"`
	Live    any    `json:"live"`
	Desired any    `json:"desired"`
}

// Diff compares the desired manifest with a live export. Only fields kit
// declares are compared; a missing live field equals its zero value, and
// scope lists compare as sets.
func Diff(desired Manifest, live json.RawMessage) ([]Change, error) {
	var want map[string]any
	if err := json.Unmarshal(desired.JSON(), &want); err != nil {
		return nil, err
	}
	var have map[string]any
	if err := json.Unmarshal(live, &have); err != nil {
		return nil, fmt.Errorf("slack: exported manifest is not JSON")
	}
	var out []Change
	diffInto(&out, "", want, have)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func diffInto(out *[]Change, path string, want, have any) {
	switch w := want.(type) {
	case map[string]any:
		h, _ := have.(map[string]any)
		keys := make([]string, 0, len(w))
		for k := range w {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			var hv any
			if h != nil {
				hv = h[k]
			}
			p := k
			if path != "" {
				p = path + "." + k
			}
			diffInto(out, p, w[k], hv)
		}
	case []any:
		if !sameSet(w, have) {
			*out = append(*out, Change{Path: path, Live: orEmpty(have), Desired: w})
		}
	default:
		if have == nil && isZero(want) {
			return
		}
		if fmt.Sprint(want) != fmt.Sprint(have) || (have == nil) != (want == nil) {
			if s, ok := want.(string); ok && strings.EqualFold(s, fmt.Sprint(have)) && strings.HasPrefix(s, "#") {
				return
			}
			*out = append(*out, Change{Path: path, Live: have, Desired: want})
		}
	}
}

func orEmpty(v any) any {
	if v == nil {
		return []any{}
	}
	return v
}

func isZero(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case string:
		return x == ""
	case float64:
		return x == 0
	}
	return false
}

func sameSet(want []any, have any) bool {
	h, _ := have.([]any)
	set := func(xs []any) []string {
		var s []string
		for _, x := range xs {
			v := fmt.Sprint(x)
			if !slices.Contains(s, v) {
				s = append(s, v)
			}
		}
		sort.Strings(s)
		return s
	}
	return slices.Equal(set(want), set(h))
}
