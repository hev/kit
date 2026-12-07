package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/hev/kit/internal/redact"
)

// APIEnv overrides the Web API base URL (a fake server in tests). It is the
// same variable kit's notice poster reads.
const APIEnv = "HEV_SLACK_API_URL"

// Bounds on every call.
const (
	callTimeout   = 30 * time.Second
	responseLimit = 1 << 20
	// iconLimit bounds an icon upload.
	iconLimit = 8 << 20
	// memberPages bounds conversations.members paging.
	memberPages = 20
)

// Client calls Slack's Web API. Tokens go in the Authorization header or a
// form body, never a URL, and no error it returns carries one.
type Client struct {
	Base string
	HTTP *http.Client
}

// NewClient is the Web API at slack.com, or HEV_SLACK_API_URL.
func NewClient() *Client {
	base := os.Getenv(APIEnv)
	if base == "" {
		base = "https://slack.com/api"
	}
	return &Client{Base: strings.TrimRight(base, "/"), HTTP: &http.Client{Timeout: callTimeout}}
}

// APIError is an ok:false answer.
type APIError struct {
	Method string
	Code   string
	// Details are the messages apps.manifest.* attach to invalid_manifest.
	Details []string
}

func (e *APIError) Error() string {
	msg := "slack: " + e.Method + ": " + e.Code
	if len(e.Details) > 0 {
		msg += " (" + strings.Join(e.Details, "; ") + ")"
	}
	return msg
}

// IsCode reports whether err is a Slack answer with one of codes.
func IsCode(err error, codes ...string) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	for _, c := range codes {
		if ae.Code == c {
			return true
		}
	}
	return false
}

// redacted replaces every secret value in err's text. The client never puts
// a token into an error; this keeps a future one from leaking.
type redacted struct {
	msg string
	err error
}

func (r redacted) Error() string { return r.msg }
func (r redacted) Unwrap() error { return r.err }

// scrub replaces each secret value, any Bearer header and any Slack token in
// s. It runs before any truncation so a cut never keeps part of a secret.
func scrub(s string, secrets ...string) string {
	for _, v := range secrets {
		if len(v) >= 8 {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	return redact.SlackCredentials(s)
}

// Redact returns err with each secret's value, Bearer header and Slack token
// replaced.
func Redact(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	clean := scrub(msg, secrets...)
	if clean == msg {
		return err
	}
	return redacted{msg: clean, err: err}
}

type answer struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error"`
	Errors []struct {
		Message string `json:"message"`
		Pointer string `json:"pointer"`
	} `json:"errors"`
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: callTimeout}
}

// call posts a form (or a prepared body) to method and decodes the answer
// into out, which must embed answer's fields.
//
// secrets are values beyond token (a refresh token in the body) that must
// not survive in an error Slack echoes back.
func (c *Client) call(ctx context.Context, method, token, contentType string, body []byte, out any, secrets ...string) error {
	secrets = append([]string{token}, secrets...)
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+"/"+method, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("slack: %s: bad request", method)
	}
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		// A url.Error names the URL, never the header or body.
		return Redact(fmt.Errorf("slack: %s: %w", method, err), secrets...)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit+1))
	if err != nil {
		return fmt.Errorf("slack: %s: reading response failed", method)
	}
	if len(raw) > responseLimit {
		return fmt.Errorf("slack: %s: response larger than %d bytes", method, responseLimit)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return &APIError{Method: method, Code: "rate_limited"}
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("slack: %s: HTTP %d", method, resp.StatusCode)
	}
	var a answer
	if err := json.Unmarshal(raw, &a); err != nil {
		return fmt.Errorf("slack: %s: invalid response", method)
	}
	if !a.OK {
		// Scrub, then truncate: cutting first would keep a token's prefix
		// that no longer matches the value.
		// Slack's code is one word; anything after it (a proxy or fake
		// echoing the request) is a detail, so IsCode still matches.
		code, rest, _ := strings.Cut(oneLine(scrub(a.Error, secrets...), 1<<12), " ")
		e := &APIError{Method: method, Code: oneLine(code, 80)}
		if rest != "" {
			e.Details = append(e.Details, oneLine(rest, 160))
		}
		for i, d := range a.Errors {
			if i == 8 {
				break
			}
			msg := oneLine(scrub(d.Message, secrets...), 160)
			if d.Pointer != "" {
				msg = oneLine(scrub(d.Pointer, secrets...), 80) + ": " + msg
			}
			e.Details = append(e.Details, msg)
		}
		return e
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("slack: %s: invalid response", method)
		}
	}
	return nil
}

func oneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit])
	}
	return s
}

func (c *Client) form(ctx context.Context, method, token string, v url.Values, out any, secrets ...string) error {
	return c.call(ctx, method, token, "application/x-www-form-urlencoded", []byte(v.Encode()), out, secrets...)
}

// Rotate exchanges an App Configuration refresh token (xoxe-...) for a
// short-lived access token. Neither value is logged or written: the caller
// keeps them in memory for one command.
func (c *Client) Rotate(ctx context.Context, refresh string) (access, nextRefresh string, err error) {
	var out struct {
		Token        string `json:"token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := c.form(ctx, "tooling.tokens.rotate", "", url.Values{"refresh_token": {refresh}}, &out, refresh); err != nil {
		return "", "", Redact(err, refresh)
	}
	if out.Token == "" {
		return "", "", errors.New("slack: tooling.tokens.rotate: no token in response")
	}
	return out.Token, out.RefreshToken, nil
}

func manifestForm(appID string, m Manifest) url.Values {
	v := url.Values{"manifest": {string(bytes.TrimSpace(m.JSON()))}}
	if appID != "" {
		v.Set("app_id", appID)
	}
	return v
}

// Validate calls apps.manifest.validate.
func (c *Client) Validate(ctx context.Context, token, appID string, m Manifest) error {
	return c.form(ctx, "apps.manifest.validate", token, manifestForm(appID, m), nil)
}

// Create calls apps.manifest.create and returns the new app's ID. The
// credentials Slack answers with are discarded unread.
func (c *Client) Create(ctx context.Context, token string, m Manifest) (string, error) {
	var out struct {
		AppID string `json:"app_id"`
	}
	if err := c.form(ctx, "apps.manifest.create", token, manifestForm("", m), &out); err != nil {
		return "", err
	}
	if out.AppID == "" {
		return "", errors.New("slack: apps.manifest.create: no app_id in response")
	}
	return out.AppID, nil
}

// Update calls apps.manifest.update; it reports whether Slack changed the
// app's permissions (the app must then be reinstalled).
func (c *Client) Update(ctx context.Context, token, appID string, m Manifest) (bool, error) {
	var out struct {
		PermissionsUpdated bool `json:"permissions_updated"`
	}
	err := c.form(ctx, "apps.manifest.update", token, manifestForm(appID, m), &out)
	return out.PermissionsUpdated, err
}

// Export calls apps.manifest.export.
func (c *Client) Export(ctx context.Context, token, appID string) (json.RawMessage, error) {
	var out struct {
		Manifest json.RawMessage `json:"manifest"`
	}
	if err := c.form(ctx, "apps.manifest.export", token, url.Values{"app_id": {appID}}, &out); err != nil {
		return nil, err
	}
	if len(out.Manifest) == 0 {
		return nil, errors.New("slack: apps.manifest.export: no manifest in response")
	}
	return out.Manifest, nil
}

// Icon is an app icon: image bytes to upload, or an https:// URL.
type Icon struct {
	URL  string
	Name string
	Data []byte
}

// SetIcon calls apps.icon.set: a multipart file upload for a local image,
// or the url parameter for an https:// icon.
func (c *Client) SetIcon(ctx context.Context, token, appID string, icon Icon) error {
	if icon.URL != "" {
		return c.form(ctx, "apps.icon.set", token, url.Values{"app_id": {appID}, "url": {icon.URL}}, nil)
	}
	if len(icon.Data) > iconLimit {
		return fmt.Errorf("slack: apps.icon.set: icon larger than %d bytes", iconLimit)
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("app_id", appID)
	name := icon.Name
	if name == "" {
		name = "icon.png"
	}
	part, err := w.CreateFormFile("file", name)
	if err != nil {
		return err
	}
	if _, err := part.Write(icon.Data); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.call(ctx, "apps.icon.set", token, w.FormDataContentType(), body.Bytes(), nil)
}

// Bot is who a bot token belongs to.
type Bot struct {
	UserID string `json:"user_id"`
	User   string `json:"user"`
	Team   string `json:"team"`
	BotID  string `json:"bot_id"`
}

// AuthTest calls auth.test.
func (c *Client) AuthTest(ctx context.Context, token string) (Bot, error) {
	var out Bot
	err := c.form(ctx, "auth.test", token, url.Values{}, &out)
	return out, err
}

// Conversation is what conversations.info says about a channel.
type Conversation struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsPrivate bool   `json:"is_private"`
	IsMember  *bool  `json:"is_member"`
}

// ConversationInfo calls conversations.info.
func (c *Client) ConversationInfo(ctx context.Context, token, id string) (Conversation, error) {
	var out struct {
		Channel Conversation `json:"channel"`
	}
	err := c.form(ctx, "conversations.info", token, url.Values{"channel": {id}}, &out)
	return out.Channel, err
}

// IsMember pages conversations.members (bounded) for userID.
func (c *Client) IsMember(ctx context.Context, token, channel, userID string) (bool, error) {
	cursor := ""
	for page := 0; page < memberPages; page++ {
		v := url.Values{"channel": {channel}, "limit": {"200"}}
		if cursor != "" {
			v.Set("cursor", cursor)
		}
		var out struct {
			Members  []string `json:"members"`
			Metadata struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := c.form(ctx, "conversations.members", token, v, &out); err != nil {
			return false, err
		}
		for _, m := range out.Members {
			if m == userID {
				return true, nil
			}
		}
		if cursor = out.Metadata.NextCursor; cursor == "" {
			return false, nil
		}
	}
	return false, fmt.Errorf("slack: conversations.members: more than %d pages", memberPages)
}
