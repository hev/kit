package dispatch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/workspace"
)

func TestBilateralWorkspaceHostScopeAndAdmission(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_ORDERS_DIR", filepath.Join(home, "orders"))
	configPath := filepath.Join(home, "config.toml")
	t.Setenv("HEV_CONFIG", configPath)

	// [workspaces.hev] has empty hosts; [workspaces.bcc] claims win-oven.
	if err := os.WriteFile(configPath, []byte(`
[workspaces.hev]
dir = "~/workspace"

[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
hosts = ["win-oven"]
`), 0600); err != nil {
		t.Fatal(err)
	}

	wsCfg, err := workspace.Read(configPath)
	if err != nil {
		t.Fatal(err)
	}
	hevSel, err := wsCfg.Select("hev", "flag")
	if err != nil {
		t.Fatal(err)
	}
	bccSel, err := wsCfg.Select("bcc", "flag")
	if err != nil {
		t.Fatal(err)
	}

	baseHosts := func() Config {
		return Config{
			DefaultHost: "win-oven",
			Hosts: map[string]Host{
				"oven":     {SSH: "oven"},
				"mini":     {SSH: "mini"},
				"tower":    {SSH: "tower"},
				"win-oven": {SSH: "win-oven"},
			},
		}
	}

	// Rule (hev side): empty hosts excludes win-oven and clears DefaultHost when claimed by bcc.
	t.Setenv("PEERS_SELF", "macbook")
	hevDispatch := baseHosts()
	hevDispatch.ScopeWorkspace(hevSel)
	if _, leaked := hevDispatch.Hosts["win-oven"]; leaked || hevDispatch.DefaultHost != "" {
		t.Fatalf("hev dispatch config leaked bcc host win-oven: hosts=%v default=%q", hevDispatch.Hosts, hevDispatch.DefaultHost)
	}
	for _, kept := range []string{"oven", "mini", "tower"} {
		if _, ok := hevDispatch.Hosts[kept]; !ok {
			t.Fatalf("hev dispatch config dropped %s", kept)
		}
	}

	// Rule (bcc side): allows only win-oven and strips oven/mini/tower.
	bccDispatch := baseHosts()
	bccDispatch.ScopeWorkspace(bccSel)
	if len(bccDispatch.Hosts) != 1 || bccDispatch.Hosts["win-oven"].SSH != "win-oven" || bccDispatch.DefaultHost != "win-oven" {
		t.Fatalf("bcc dispatch config mismatch: hosts=%v default=%q", bccDispatch.Hosts, bccDispatch.DefaultHost)
	}

	// Rule (admission both sides): win-oven refuses hev (explicit or default empty workspace)
	// and admits bcc; oven refuses bcc and admits hev.
	orderText := "---\nname: tenant-check\nhost: win-oven\nrepo: app\nbase: main\nharness: codex\nmodel: gpt-5\n---\nTask\n"
	for _, tc := range []struct {
		name      string
		self      string
		workspace string
		wantAllow bool
	}{
		{"hev explicit on win-oven refused", "win-oven", "hev", false},
		{"hev implicit empty on win-oven refused", "win-oven", "", false},
		{"bcc on win-oven admitted", "win-oven", "bcc", true},
		{"bcc on oven refused", "oven", "bcc", false},
		{"hev explicit on oven admitted", "oven", "hev", true},
		{"hev implicit empty on oven admitted", "oven", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PEERS_SELF", tc.self)
			_, err := Handle(Request{
				Action:        "start",
				AdmissionOnly: true,
				Name:          "tenant-check",
				WorkspaceName: tc.workspace,
				Order:         orderText,
				Meta:          Meta{WorkspaceName: tc.workspace, Order: Order{Name: "tenant-check"}},
			})
			if tc.wantAllow && err != nil {
				t.Fatalf("expected admission on %s for workspace %q, got %v", tc.self, tc.workspace, err)
			}
			if !tc.wantAllow && (err == nil || !strings.Contains(err.Error(), "workspace boundary")) {
				t.Fatalf("expected workspace boundary refusal on %s for workspace %q, got %v", tc.self, tc.workspace, err)
			}
		})
	}
}
