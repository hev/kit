package compat

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hev/kit/internal/hevpaths"
	"github.com/hev/kit/internal/workspace"
)

func TestSessionWorkspaceOwnership(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	client := filepath.Join(home, "client")
	s := Scope{Enabled: true, Workspaces: map[string]workspace.Workspace{
		"hev":    {Project: workspace.Project{Dir: home}},
		"client": {Project: workspace.Project{Dir: client}},
		"former": {Archived: true},
	}}
	for _, name := range []string{"job", "o-job"} {
		dir := filepath.Join(hevpaths.Dir(hevpaths.Orders), name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"workspace":"client"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ session, tag, cwd, want string }{
		{"client", "client", home, "client"},
		{"client-2", "client", home, "client"},
		{"custom", "client", home, "client"},
		{"foh-client", "hev", client, "hev"},
		{"client-3", "", home, "hev"},
		{"client", "", home, "hev"},
		{"other", "", client, "client"},
		{"foh-client-2", "", home, "client"},
		{"d-job", "hev", home, "client"},
		{"o-job", "unknown", home, "client"},
		{"foh-client", " client", client, ""},
		{"custom", "client\n", client, ""},
		{"custom", "../client", client, ""},
		{"custom", "unknown", home, ""},
		{"custom", "former", home, ""},
	} {
		for _, selected := range []string{"hev", "client", "former", "unknown"} {
			s.Workspace.Name = selected
			row := &Row{Session: tc.session, SessionWorkspace: tc.tag, Cwd: tc.cwd}
			if got := s.AllowsPane("host", row); got != (tc.want == selected) {
				t.Errorf("%q tag %q in %s: got %t, want owner %q", tc.session, tc.tag, selected, got, tc.want)
			}
		}
	}
	s.Enabled = false
	s.Workspace.Name = "hev"
	delete(s.Workspaces, "client")
	if s.AllowsPane("host", &Row{SessionWorkspace: "client", Cwd: home}) {
		t.Fatal("removed client fell through to default workspace")
	}
}
