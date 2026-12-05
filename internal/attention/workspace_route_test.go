package attention

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/hev/kit/internal/slack/slacktest"
	"github.com/hev/kit/internal/workspace"
)

func TestWorkspaceKindsMatchNoticeKinds(t *testing.T) {
	if !reflect.DeepEqual(workspace.SlackNoticeKinds, Kinds) {
		t.Fatalf("workspace slack kinds %v drifted from notice kinds %v", workspace.SlackNoticeKinds, Kinds)
	}
}

type tokenLog struct {
	mu   sync.Mutex
	refs []string
}

func (l *tokenLog) resolve(_ context.Context, ref string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refs = append(l.refs, ref)
	return "value-of-" + ref, nil
}

func routedEmitter(t *testing.T) (*Emitter, *fakePoster, *tokenLog) {
	t.Helper()
	p := &fakePoster{}
	tl := &tokenLog{}
	e := &Emitter{
		Root:   t.TempDir(),
		Config: Config{Slack: &Slack{Channel: "U0LEGACY", Token: "secret://legacy-bot", Kinds: []string{KindNeedsYou, KindReady, KindDone}}},
		Workspaces: map[string]workspace.Workspace{
			"hev": {Slack: &workspace.Slack{
				Token:        "secret://slack-bot-hev",
				Capabilities: []string{"notify"},
				Channels: map[string]workspace.SlackChannel{
					"ops":    {ID: "C0OPS", Capabilities: []string{"notify"}, Kinds: []string{"needs-you", "ready", "done"}, Tag: "[hev]"},
					"alerts": {ID: "C0ALERTS", Capabilities: []string{"notify"}},
					"shared": {ID: "C0SHARED"},
				},
			}},
			"bcc": {Slack: &workspace.Slack{
				Token:    "secret://slack-bot-bcc",
				Channels: map[string]workspace.SlackChannel{"shared": {ID: "C0BCC"}},
			}},
			"plain": {},
		},
		Workspace: "plain",
		Post:      p,
		Token:     tl.resolve,
		Hooks:     func(context.Context, string, []byte) {},
	}
	return e, p, tl
}

func channels(p *fakePoster) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, m := range p.posts {
		out = append(out, m.Channel)
	}
	sort.Strings(out)
	return out
}

// Rule: a workspace with notify channels gets its notices on exactly those
// of its channels whose kinds include the notice's, with its own bot token;
// a channel without notify never gets one.
func TestWorkspaceRoutingRule(t *testing.T) {
	t.Run("kept: needs-you to every notify channel", func(t *testing.T) {
		e, p, tl := routedEmitter(t)
		if err := e.Emit(context.Background(), sample(KindNeedsYou, "a").In("hev"), ""); err != nil {
			t.Fatal(err)
		}
		if got := channels(p); !reflect.DeepEqual(got, []string{"C0ALERTS", "C0OPS"}) {
			t.Fatalf("posted to %v", got)
		}
		for _, ref := range tl.refs {
			if ref != "secret://slack-bot-hev" {
				t.Fatalf("used token %s", ref)
			}
		}
		for _, m := range p.posts {
			if m.Token != "value-of-secret://slack-bot-hev" {
				t.Fatalf("post token %q", m.Token)
			}
			if m.Channel == "C0OPS" && !strings.HasPrefix(m.Text, "[hev] [needs you]") {
				t.Fatalf("tag missing: %q", m.Text)
			}
		}
		s := e.Summarize()
		if s.Delivered != 2 {
			t.Fatalf("summary %+v", s)
		}
	})
	t.Run("kept: kinds filter per channel", func(t *testing.T) {
		e, p, _ := routedEmitter(t)
		_ = e.Emit(context.Background(), sample(KindReady, "b").In("hev"), "")
		if got := channels(p); !reflect.DeepEqual(got, []string{"C0OPS"}) {
			t.Fatalf("ready posted to %v", got)
		}
	})
	t.Run("refused: a channel without notify never receives", func(t *testing.T) {
		e, p, _ := routedEmitter(t)
		for i, k := range Kinds {
			_ = e.Emit(context.Background(), sample(k, "c"+string(rune('0'+i))).In("hev"), "")
		}
		for _, ch := range channels(p) {
			if ch == "C0SHARED" || ch == "U0LEGACY" {
				t.Fatalf("posted to %s: %v", ch, channels(p))
			}
		}
	})
	t.Run("refused: a kind no channel takes is skipped, not sent to [notify.slack]", func(t *testing.T) {
		e, p, _ := routedEmitter(t)
		e.Workspaces["hev"].Slack.Channels["ops"] = workspace.SlackChannel{ID: "C0OPS", Capabilities: []string{"notify"}}
		n := sample(KindDone, "d").In("hev")
		_ = e.Emit(context.Background(), n, "")
		if len(channels(p)) != 0 {
			t.Fatalf("posted %v", channels(p))
		}
		var rec Record
		_ = readJSON(e.recordPath(n.ID), &rec)
		if rec.Slack != nil || !strings.Contains(rec.SlackSkip, "workspace hev") {
			t.Fatalf("record %+v", rec)
		}
	})
	t.Run("fallback: no slack table uses [notify.slack]", func(t *testing.T) {
		e, p, tl := routedEmitter(t)
		_ = e.Emit(context.Background(), sample(KindNeedsYou, "e").In("plain"), "")
		// A notice naming no workspace takes the emitter's.
		_ = e.Emit(context.Background(), sample(KindNeedsYou, "f"), "")
		// A workspace this host does not know falls back too.
		_ = e.Emit(context.Background(), sample(KindNeedsYou, "g").In("elsewhere"), "")
		// The run's thread started in the legacy DM; replies follow it.
		if len(p.posts) != 3 || p.posts[0].Channel != "U0LEGACY" || p.posts[1].ThreadTS == "" || p.posts[2].ThreadTS == "" {
			t.Fatalf("posted %+v", p.posts)
		}
		for _, ref := range tl.refs {
			if ref != "secret://legacy-bot" {
				t.Fatalf("used %s", ref)
			}
		}
	})
	t.Run("fallback: a slack table without notify channels uses [notify.slack]", func(t *testing.T) {
		e, p, _ := routedEmitter(t)
		_ = e.Emit(context.Background(), sample(KindNeedsYou, "h").In("bcc"), "")
		if got := channels(p); !reflect.DeepEqual(got, []string{"U0LEGACY"}) {
			t.Fatalf("posted to %v", got)
		}
	})
	t.Run("refused: a channel whose notify was revoked after queueing", func(t *testing.T) {
		e, p, _ := routedEmitter(t)
		n := sample(KindNeedsYou, "i").In("hev")
		if err := e.Queue(context.Background(), n, ""); err != nil {
			t.Fatal(err)
		}
		e.Workspaces["hev"].Slack.Channels["alerts"] = workspace.SlackChannel{ID: "C0ALERTS"}
		e.Flush(context.Background())
		if got := channels(p); !reflect.DeepEqual(got, []string{"C0OPS"}) {
			t.Fatalf("posted to %v", got)
		}
	})
}

// Each workspace channel keeps its own thread for a run.
func TestWorkspaceRoutesThreadPerChannel(t *testing.T) {
	e, p, _ := routedEmitter(t)
	state := t.TempDir()
	_ = e.Emit(context.Background(), sample(KindNeedsYou, "1").In("hev"), state)
	_ = e.Emit(context.Background(), sample(KindNeedsYou, "2").In("hev"), state)
	if len(p.posts) != 4 {
		t.Fatalf("posts %d", len(p.posts))
	}
	threaded := 0
	for _, m := range p.posts[2:] {
		if m.ThreadTS != "" {
			threaded++
		}
	}
	if threaded != 2 {
		t.Fatalf("replies not threaded: %+v", p.posts)
	}
	for _, f := range []string{"slack-thread.hev.ops.json", "slack-thread.hev.alerts.json"} {
		if _, err := os.Stat(filepath.Join(state, f)); err != nil {
			t.Fatal(err)
		}
	}
	if st := ReadStatus(state); len(st) != 2 || st[0].Slack != StatusDelivered {
		t.Fatalf("status %+v", st)
	}
}

// End to end through the Web API: the workspace's bot token goes to its
// channels; [notify.slack]'s token goes to the fallback.
func TestWorkspaceRoutingOverHTTP(t *testing.T) {
	f := slacktest.New()
	defer f.Close()
	t.Setenv(SlackAPIEnv, f.URL)
	f.BotToken = "value-of-secret://slack-bot-hev"
	f.Channels["C0OPS"], f.Channels["C0ALERTS"] = true, true
	e, _, _ := routedEmitter(t)
	e.Post = nil
	if err := e.Emit(context.Background(), sample(KindNeedsYou, "x").In("hev"), ""); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range f.Calls {
		if c.Method == "chat.postMessage" {
			if c.Auth != f.BotToken {
				t.Fatalf("auth %q", c.Auth)
			}
			got = append(got, c.Form.Get("channel"))
		}
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, []string{"C0ALERTS", "C0OPS"}) {
		t.Fatalf("posted %v", got)
	}
}

// The emitter reads workspaces from config.toml and resolves its own.
func TestLoadWorkspaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	body := `
[notify.slack]
channel = "U0LEGACY"
token = "secret://legacy"

[workspaces.hev]
dir = "~/workspace"

[workspaces.hev.slack]
token = "secret://slack-bot-hev"
capabilities = ["notify"]

[workspaces.hev.slack.channels.ops]
id = "C0OPS"
capabilities = ["notify"]
`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_WORKSPACE", "hev")
	e := &Emitter{}
	e.loadWorkspaces(path)
	if e.WorkspaceErr != nil || e.Workspace != "hev" || !e.hasRoutes() {
		t.Fatalf("%+v", e)
	}
	if d := e.Describe(); !strings.Contains(d, "workspace hev ops (needs-you)") {
		t.Fatalf("describe %q", d)
	}
	// An invalid workspace config is reported, and routes nothing.
	_ = os.WriteFile(path, []byte(body+"\n[workspaces.bcc]\ndir = \"~/b\"\n[workspaces.bcc.slack]\ntoken = \"secret://slack-bot-hev\"\n"), 0600)
	e = &Emitter{}
	e.loadWorkspaces(path)
	if e.WorkspaceErr == nil || e.hasRoutes() || !strings.Contains(e.Describe(), "workspace slack:") {
		t.Fatalf("%+v %q", e, e.Describe())
	}
}
