// Package slacktest is a fake Slack Web API for tests of hev slack and
// workspace-routed notices.
package slacktest

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
)

// Call is one request the fake answered.
type Call struct {
	Method string
	// Auth is the bearer token sent, kept so tests can check which token a
	// call used.
	Auth string
	Form url.Values
	// File is the multipart upload's bytes, when there was one.
	File []byte
}

// Fake answers Slack's App Manifest, auth, conversations and chat methods.
type Fake struct {
	*httptest.Server

	mu sync.Mutex
	// ConfigToken is the App Configuration access token apps.manifest.*
	// accept; Refresh maps a refresh token to the access token it rotates to.
	ConfigToken string
	Refresh     map[string]string
	// Expired, when set, makes apps.manifest.* answer token_expired for that
	// access token.
	Expired string
	// BotToken is the bot token auth.test, conversations.* and
	// chat.postMessage accept; BotUser is its user.
	BotToken string
	BotUser  string
	// Channels maps a channel ID to whether the bot is a member. A missing
	// ID answers channel_not_found.
	Channels map[string]bool
	// Apps is each app's live manifest.
	Apps map[string]json.RawMessage
	// PermissionsUpdated is returned by apps.manifest.update.
	PermissionsUpdated bool
	// IconError, when set, makes apps.icon.set fail with that code.
	IconError string
	// EchoAuth, when set, makes every error echo the Authorization header
	// and any refresh_token sent, in error, errors[].message and
	// errors[].pointer, to prove callers redact what the server sends back.
	EchoAuth bool
	Calls    []Call
	next     int
}

// New starts a fake. Close it when done.
func New() *Fake {
	f := &Fake{Refresh: map[string]string{}, Channels: map[string]bool{}, Apps: map[string]json.RawMessage{}, BotUser: "hev"}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// Methods lists the methods called, in order.
func (f *Fake) Methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.Calls {
		out = append(out, c.Method)
	}
	return out
}

// Last returns the last call of method.
func (f *Fake) Last(method string) (Call, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.Calls) - 1; i >= 0; i-- {
		if f.Calls[i].Method == method {
			return f.Calls[i], true
		}
	}
	return Call{}, false
}

// Reset forgets recorded calls.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = nil
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/")
	call := Call{Method: method, Auth: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")}
	ct, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch ct {
	case "multipart/form-data":
		mr := multipart.NewReader(r.Body, params["boundary"])
		call.Form = url.Values{}
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(io.LimitReader(p, 16<<20))
			if p.FileName() != "" {
				call.File = b
			} else {
				call.Form.Add(p.FormName(), string(b))
			}
		}
	case "application/json":
		var body map[string]any
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
		call.Form = url.Values{}
		for k, v := range body {
			call.Form.Set(k, fmt.Sprint(v))
		}
	default:
		_ = r.ParseForm()
		call.Form = r.PostForm
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, call)
	fail := func(code string) {
		out := map[string]any{"ok": false, "error": code}
		if f.EchoAuth {
			echo := r.Header.Get("Authorization") + " " + call.Form.Get("refresh_token")
			out["error"] = code + " for " + echo
			out["errors"] = []map[string]string{{"message": "rejected credential " + echo, "pointer": "/" + echo}}
		}
		_ = json.NewEncoder(w).Encode(out)
	}
	ok := func(extra map[string]any) {
		out := map[string]any{"ok": true}
		for k, v := range extra {
			out[k] = v
		}
		_ = json.NewEncoder(w).Encode(out)
	}
	if strings.HasPrefix(method, "apps.") {
		switch {
		case call.Auth == "":
			fail("not_authed")
			return
		case f.Expired != "" && call.Auth == f.Expired:
			fail("token_expired")
			return
		case call.Auth != f.ConfigToken:
			fail("invalid_auth")
			return
		}
	}
	bot := func() bool {
		if call.Auth != f.BotToken || f.BotToken == "" {
			fail("invalid_auth")
			return false
		}
		return true
	}
	switch method {
	case "tooling.tokens.rotate":
		access, found := f.Refresh[call.Form.Get("refresh_token")]
		if !found {
			fail("invalid_refresh_token")
			return
		}
		ok(map[string]any{"token": access, "refresh_token": "xoxe-1-next-" + access, "exp": 43200})
	case "apps.manifest.validate":
		var m map[string]any
		if json.Unmarshal([]byte(call.Form.Get("manifest")), &m) != nil {
			fail("invalid_manifest")
			return
		}
		if id := call.Form.Get("app_id"); id != "" && f.Apps[id] == nil {
			fail("app_not_found")
			return
		}
		ok(nil)
	case "apps.manifest.create":
		f.next++
		id := fmt.Sprintf("A0FAKE%03d", f.next)
		f.Apps[id] = json.RawMessage(call.Form.Get("manifest"))
		ok(map[string]any{"app_id": id, "credentials": map[string]string{"client_secret": "never-shown-secret", "signing_secret": "never-shown-signing"}, "oauth_authorize_url": "https://slack.com/oauth/v2/authorize?client_id=x"})
	case "apps.manifest.update":
		id := call.Form.Get("app_id")
		if f.Apps[id] == nil {
			fail("app_not_found")
			return
		}
		f.Apps[id] = json.RawMessage(call.Form.Get("manifest"))
		ok(map[string]any{"app_id": id, "permissions_updated": f.PermissionsUpdated})
	case "apps.manifest.export":
		id := call.Form.Get("app_id")
		m := f.Apps[id]
		if m == nil {
			fail("app_not_found")
			return
		}
		// Slack's export carries fields kit does not declare.
		var live map[string]any
		_ = json.Unmarshal(m, &live)
		live["_metadata"] = map[string]any{"major_version": 1, "minor_version": 1}
		ok(map[string]any{"manifest": live})
	case "apps.icon.set":
		if f.IconError != "" {
			fail(f.IconError)
			return
		}
		if call.File == nil && call.Form.Get("url") == "" {
			fail("invalid_arguments")
			return
		}
		ok(nil)
	case "auth.test":
		if bot() {
			ok(map[string]any{"user": f.BotUser, "user_id": "U0BOT", "team": "hevmind", "bot_id": "B0BOT"})
		}
	case "conversations.info":
		if !bot() {
			return
		}
		id := call.Form.Get("channel")
		member, found := f.Channels[id]
		if !found {
			fail("channel_not_found")
			return
		}
		ok(map[string]any{"channel": map[string]any{"id": id, "name": strings.ToLower(id), "is_member": member}})
	case "conversations.members":
		if !bot() {
			return
		}
		var members []string
		if f.Channels[call.Form.Get("channel")] {
			members = []string{"U0BOT"}
		}
		ok(map[string]any{"members": members, "response_metadata": map[string]string{"next_cursor": ""}})
	case "chat.postMessage":
		if !bot() {
			return
		}
		ch := call.Form.Get("channel")
		if _, found := f.Channels[ch]; !found {
			fail("channel_not_found")
			return
		}
		ok(map[string]any{"channel": ch, "ts": fmt.Sprintf("1700000000.%06d", len(f.Calls))})
	default:
		fail("unknown_method")
	}
}
