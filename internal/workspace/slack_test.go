package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// rawToken is assembled so push protection does not mistake the fixture for
// a token.
func rawToken(prefix string) string {
	return strings.Join([]string{prefix, "123456789012", "123456789012", "abcdefghijklmnopqrstuvwx"}, "-")
}

func slackFixture() (map[string]Workspace, SlackOrgs) {
	orgs := SlackOrgs{Orgs: map[string]SlackOrg{"hevmind": {Domain: "hevmind.slack.com", ConfigToken: "secret://slack-config-hevmind"}}}
	return map[string]Workspace{
		"hev": {Project: Project{Dir: "~/workspace"}, Slack: &Slack{
			Org: "hevmind", AppID: "A0HEV", Token: "secret://slack-bot-hev", Capabilities: []string{"notify"},
			Channels: map[string]SlackChannel{
				"ops":    {ID: "C0OPS", Capabilities: []string{"notify"}, Kinds: []string{"needs-you", "ready", "done"}},
				"shared": {ID: "C0SHARED"},
			},
		}},
		"bcc": {Project: Project{Dir: "~/workspace/clients/bcc"}, Slack: &Slack{
			Org: "hevmind", AppID: "A0BCC", Token: "op://kit/slack-bot-bcc/credential", Capabilities: []string{"notify"},
			Channels: map[string]SlackChannel{"ops": {ID: "C0BCCOPS", Capabilities: []string{"notify"}}},
		}},
		"plain": {Project: Project{Dir: "~/workspace/plain"}},
	}, orgs
}

// Rule: each workspace owns its Slack app, bot token and channels, declares
// only known capabilities and kinds, and names tokens by reference only.
func TestSlackBoundaryRule(t *testing.T) {
	t.Run("kept", func(t *testing.T) {
		entries, orgs := slackFixture()
		if err := validateSlack(entries, orgs); err != nil {
			t.Fatalf("distinct workspaces with ops and shared channels refused: %v", err)
		}
	})
	type mutate func(map[string]Workspace, *SlackOrgs)
	withSlack := func(name string, f func(*Slack)) mutate {
		return func(e map[string]Workspace, _ *SlackOrgs) {
			w := e[name]
			s := *w.Slack
			s.Channels = map[string]SlackChannel{}
			for k, v := range w.Slack.Channels {
				s.Channels[k] = v
			}
			f(&s)
			w.Slack = &s
			e[name] = w
		}
	}
	secretLike := []string{rawToken("xoxb"), rawToken("xoxe"), rawToken("xoxp"), "xoxe.xoxp-1-" + strings.Repeat("a", 40)}
	refused := map[string]mutate{
		"shared app_id":         withSlack("bcc", func(s *Slack) { s.AppID = "A0HEV" }),
		"shared token ref":      withSlack("bcc", func(s *Slack) { s.Token = "secret://slack-bot-hev" }),
		"shared channel id":     withSlack("bcc", func(s *Slack) { s.Channels["elsewhere"] = SlackChannel{ID: "C0SHARED"} }),
		"same channel id twice": withSlack("hev", func(s *Slack) { s.Channels["again"] = SlackChannel{ID: "C0OPS"} }),
		"channel cap over ceiling": withSlack("hev", func(s *Slack) {
			s.Capabilities = nil
			s.Channels["ops"] = SlackChannel{ID: "C0OPS"}
			s.Channels["shared"] = SlackChannel{ID: "C0SHARED", Capabilities: []string{"notify"}}
		}),
		"unknown workspace capability": withSlack("hev", func(s *Slack) { s.Capabilities = []string{"notify", "notfy"} }),
		"unknown channel capability":   withSlack("hev", func(s *Slack) { s.Channels["ops"] = SlackChannel{ID: "C0OPS", Capabilities: []string{"intake"}} }),
		"unknown kind": withSlack("hev", func(s *Slack) {
			s.Channels["ops"] = SlackChannel{ID: "C0OPS", Capabilities: []string{"notify"}, Kinds: []string{"needs-you", "urgent"}}
		}),
		"notify without token": withSlack("hev", func(s *Slack) { s.Token = "" }),
		"bad color":            withSlack("hev", func(s *Slack) { s.BackgroundColor = "B6A0FF" }),
		"http icon":            withSlack("hev", func(s *Slack) { s.Icon = "http://example.com/hev.png" }),
		"blank icon":           withSlack("hev", func(s *Slack) { s.Icon = "   " }),
		"missing org":          withSlack("hev", func(s *Slack) { s.Org = "elsewhere" }),
		"bad channel id":       withSlack("hev", func(s *Slack) { s.Channels["ops"] = SlackChannel{ID: "#ops", Capabilities: []string{"notify"}} }),
	}
	for i, tok := range secretLike {
		tok := tok
		refused["raw bot token "+string(rune('a'+i))] = withSlack("hev", func(s *Slack) { s.Token = tok })
		refused["raw config token "+string(rune('a'+i))] = func(_ map[string]Workspace, o *SlackOrgs) {
			o.Orgs = map[string]SlackOrg{"hevmind": {ConfigToken: tok}}
		}
		refused["raw refresh token "+string(rune('a'+i))] = func(_ map[string]Workspace, o *SlackOrgs) {
			o.Orgs = map[string]SlackOrg{"hevmind": {ConfigToken: "secret://ok", RefreshToken: tok}}
		}
	}
	for name, f := range refused {
		t.Run("refused/"+name, func(t *testing.T) {
			entries, orgs := slackFixture()
			f(entries, &orgs)
			err := validateSlack(entries, orgs)
			if err == nil {
				t.Fatal("accepted")
			}
			for _, tok := range secretLike {
				if strings.Contains(err.Error(), tok) || strings.Contains(err.Error(), tok[:12]) {
					t.Fatalf("error echoes the token: %v", err)
				}
			}
		})
	}
}

// Rule: Update keeps the Slack tables and every unrelated top-level table.
func TestUpdatePreservesSlackAndNotify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	body := `
[notify.slack]
channel = "U0123"
token = "secret://slack-bot-token"

[slack.orgs.hevmind]
domain = "hevmind.slack.com"
config_token = "secret://slack-config-hevmind"

[workspaces.hev]
dir = "~/workspace"

[workspaces.hev.slack]
org = "hevmind"
token = "secret://slack-bot-hev"
capabilities = ["notify"]

[workspaces.hev.slack.channels.ops]
id = "C0CPDDUTM39"
capabilities = ["notify"]
kinds = ["needs-you", "ready", "done"]

[workspaces.hev.slack.channels.shared]
id = "C0456"
capabilities = []
`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Update(path, func(m map[string]Workspace) error {
		w := m["hev"]
		w.Slack.AppID = "A0NEW"
		m["hev"] = w
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if _, err := toml.DecodeFile(path, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["notify"] == nil || doc["slack"] == nil {
		t.Fatalf("top-level tables dropped: %v", doc)
	}
	cfg, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Workspaces["hev"].Slack
	if s == nil || s.AppID != "A0NEW" || s.Token != "secret://slack-bot-hev" || s.Channels["ops"].ID != "C0CPDDUTM39" || len(s.Channels["ops"].Kinds) != 3 || s.Channels["shared"].ID != "C0456" {
		t.Fatalf("slack block not preserved: %+v", s)
	}
	if cfg.Slack.Orgs["hevmind"].ConfigToken != "secret://slack-config-hevmind" {
		t.Fatalf("orgs lost: %+v", cfg.Slack)
	}
	// An update that would break the boundary is refused and leaves the file.
	before, _ := os.ReadFile(path)
	err = Update(path, func(m map[string]Workspace) error {
		m["bcc"] = Workspace{Project: Project{Dir: "~/bcc"}, Slack: &Slack{AppID: "A0NEW"}}
		return nil
	})
	if err == nil {
		t.Fatal("shared app_id accepted on update")
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("refused update changed the file")
	}
}

func TestReadRefusesRawTokenWithoutEcho(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	tok := rawToken("xoxb")
	if err := os.WriteFile(path, []byte("[workspaces.hev]\ndir = \"~/w\"\n[workspaces.hev.slack]\ntoken = \""+tok+"\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := Read(path)
	if err == nil || strings.Contains(err.Error(), tok) || strings.Contains(err.Error(), "123456789012") {
		t.Fatalf("raw token: %v", err)
	}
}
