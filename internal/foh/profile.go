package foh

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// GatewayPromptProfile is the gateway-owned system profile for hev core.
//
// Hosted hev core is served with a profile the gateway compiles in and applies
// server side. On that path the client sends only this identifier and a
// bounded, typed WorkspaceContext; it never sends its own role=system message,
// so the gateway is the single source of identity and behavior. The local
// PromptComposer/BasePrompt is used only for aliases outside hev core.
const GatewayPromptProfile = "kit-default-v1"

// promptProfileHeader is the gateway's acknowledgement that it applied the
// requested profile. A gateway that ignores prompt_profile would otherwise
// serve hev core with no system profile at all.
const promptProfileHeader = "X-Hev-Prompt-Profile"

// Bounds on WorkspaceContext. They match the gateway contract.
const (
	maxContextLabel    = 64
	maxContextURL      = 256
	maxContextActivity = 8
	maxActivityItem    = 256
	maxWorkspaceCtx    = 4 << 10
)

// usesGatewayProfile reports whether model is served with the gateway-owned
// profile: every hev core alias (hev-core, hev-core-summarize,
// hev-core-mantle/outer/inner and versioned ids) and auto, which routes among
// the hev core tiers. Scoped selectors are judged by their alias.
func usesGatewayProfile(model string) bool {
	alias := modelAlias(model)
	return alias == autoModel || isCoreAlias(alias)
}

// WorkspaceContext is the structured, non-secret context sent beside the
// gateway profile. It is not a system prompt: every field is a short label,
// a public URL or a timestamp, and Sanitized drops anything that looks like
// a secret or a local path.
type WorkspaceContext struct {
	Host       string   `json:"host,omitempty"`
	Workspace  string   `json:"workspace,omitempty"`
	KitVersion string   `json:"kit_version,omitempty"`
	Model      string   `json:"model,omitempty"`
	Project    string   `json:"project,omitempty"`
	DocsURL    string   `json:"docs_url,omitempty"`
	LLMsTxtURL string   `json:"llms_txt_url,omitempty"`
	Time       string   `json:"time,omitempty"`
	Activity   []string `json:"activity,omitempty"`

	// Cwd is local only. Direct (non-core) sessions keep showing it to the
	// model in the user message as before; it never goes in workspace_context.
	Cwd string `json:"-"`
}

// Text renders the context the way non-core sessions have always carried it
// in the newest user message.
func (w WorkspaceContext) Text() string {
	var b strings.Builder
	for _, kv := range [][2]string{
		{"host", w.Host}, {"cwd", w.Cwd}, {"workspace", w.Workspace}, {"model", w.Model},
		{"kit", w.KitVersion}, {"docs", w.DocsURL}, {"llms_txt", w.LLMsTxtURL}, {"time", w.Time},
	} {
		if kv[1] != "" {
			fmt.Fprintf(&b, "%s: %s\n", kv[0], kv[1])
		}
	}
	for _, line := range w.Activity {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}

// localPath matches an absolute or home-relative path at a word start.
// URLs are not matched: their slashes follow "scheme:".
var localPath = regexp.MustCompile(`(^|[\s=(\[,"'])(~[/\\]|/[^\s/]|[A-Za-z]:[\\/]|\\\\)`)

func cleanContextText(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
	}), " ")
}

// safeContextText returns s cleaned, or "" when it is too long, carries a
// secret-looking value or an absolute local path. Values are omitted, never
// truncated, so half a secret cannot leak.
func safeContextText(s string, limit int, secrets []string) string {
	s = cleanContextText(s)
	if s == "" || len(s) > limit || Scrub(s, secrets...) != s || localPath.MatchString(s) {
		return ""
	}
	return s
}

func safeContextURL(raw string, secrets []string) string {
	s := safeContextText(raw, maxContextURL, secrets)
	u, err := url.Parse(s)
	if s == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return s
}

// Sanitized returns the copy that may leave the machine: bounded labels,
// http(s) URLs without credentials or queries, an RFC 3339 time, the project
// directory's base name instead of its path, and at most maxContextActivity
// activity lines. The marshaled object never exceeds maxWorkspaceCtx bytes.
func (w WorkspaceContext) Sanitized(secrets ...string) WorkspaceContext {
	out := WorkspaceContext{
		Host:       safeContextText(w.Host, maxContextLabel, secrets),
		Workspace:  safeContextText(w.Workspace, maxContextLabel, secrets),
		KitVersion: safeContextText(w.KitVersion, maxContextLabel, secrets),
		DocsURL:    safeContextURL(w.DocsURL, secrets),
		LLMsTxtURL: safeContextURL(w.LLMsTxtURL, secrets),
	}
	if model := modelAlias(w.Model); validChatModel(model) || model == summaryModel {
		out.Model = model
	}
	project := w.Project
	if project == "" && w.Cwd != "" {
		project = filepath.Base(filepath.Clean(w.Cwd))
	}
	if project != "." && project != string(filepath.Separator) && !strings.ContainsAny(project, `/\`) {
		out.Project = safeContextText(project, maxContextLabel, secrets)
	}
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(w.Time)); err == nil {
		out.Time = t.UTC().Format(time.RFC3339)
	}
	for _, line := range w.Activity {
		if len(out.Activity) == maxContextActivity {
			break
		}
		if line = safeContextText(line, maxActivityItem, secrets); line != "" {
			out.Activity = append(out.Activity, line)
		}
	}
	for len(out.Activity) > 0 && out.size() > maxWorkspaceCtx {
		out.Activity = out.Activity[:len(out.Activity)-1]
	}
	if len(out.Activity) == 0 {
		out.Activity = nil
	}
	return out
}

func (w WorkspaceContext) size() int {
	b, _ := json.Marshal(w)
	return len(b)
}

// IsZero reports whether no field would be sent.
func (w WorkspaceContext) IsZero() bool {
	return w.Host == "" && w.Workspace == "" && w.KitVersion == "" && w.Model == "" && w.Project == "" &&
		w.DocsURL == "" && w.LLMsTxtURL == "" && w.Time == "" && len(w.Activity) == 0
}

// Upstream identity that must never reach the UI, session records or errors
// even if a gateway leaks it: provider ARNs, provider endpoint hosts and
// upstream model ids. The client consumes only public gateway aliases.
var upstreamIdentity = regexp.MustCompile(`(?i)\barn:aws[a-z-]*:[^\s"',;)]+|\b[a-z0-9.-]+\.amazonaws\.com\b|\b(?:[a-z]{2}\.)?amazon\.[a-z0-9.:-]+|\bergo(?:[-.][a-z0-9.:-]+)?\b`)

// scrubUpstream removes upstream model and provider identity from text the
// gateway returns, such as error messages.
func scrubUpstream(s string) string {
	return upstreamIdentity.ReplaceAllString(s, "[upstream]")
}
