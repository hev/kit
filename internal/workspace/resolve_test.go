package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolutionPrecedenceAndBoundaries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_WORKSPACE", "")
	parent := filepath.Join(home, "workspace")
	client := filepath.Join(parent, "clients", "bristlecone")
	if err := os.MkdirAll(client, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ActiveWorkspace: "bcc", Workspaces: map[string]Workspace{
		"hev": {Project: Project{Dir: "~/workspace"}, Hosts: []string{"tower", "oven", "mini"}},
		"bcc": {Project: Project{Dir: "~/workspace/clients/bristlecone"}, Hosts: []string{"win-oven"}},
		"old": {Archived: true, Project: Project{Dir: client}},
	}}
	for _, tc := range []struct{ name, flag, env, cwd, want, source string }{
		{"nested", "", "", filepath.Join(client, "foo"), "bcc", "pwd"},
		{"component boundary", "", "", client + "-other", "hev", "pwd"},
		{"env wins", "", "hev", client, "hev", "env"},
		{"flag wins", "bcc", "hev", parent, "bcc", "flag"},
		{"explicit unknown", "missing", "hev", client, "", ""},
		{"env unknown", "", "missing", client, "", ""},
		{"archive excluded", "old", "", client, "", ""},
		{"active fallback", "", "", home, "bcc", "active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HEV_WORKSPACE", tc.env)
			got, err := cfg.Resolve(tc.flag, tc.cwd)
			if tc.want == "" {
				if err == nil || got.Name != "" {
					t.Fatalf("invalid selection resolved %+v", got)
				}
			} else if err != nil || got.Name != tc.want || got.Source != tc.source {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
	if link := filepath.Join(home, "link"); os.Symlink(client, link) == nil {
		w, err := cfg.Resolve("", link)
		if err != nil || w.Name != "bcc" || w.Source != "pwd" {
			t.Fatalf("symlink resolved %+v, %v", w, err)
		}
	}
	for _, name := range []string{"bcc", "hev"} {
		w, err := cfg.Select(name, "flag")
		if err != nil || w.AllowsHost("win-oven") != (name == "bcc") || w.AllowsHost("oven") != (name == "hev") {
			t.Fatalf("workspace %s: %+v, %v", name, w, err)
		}
	}
}

func TestWorkspaceUsePreservesOtherSettingsAndRefusesUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("unrelated = 'keep'\n[workspaces.bcc]\ndir = '~/client'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Use(path, "bcc"); err != nil {
		t.Fatal(err)
	}
	if err := Use(path, "missing"); err == nil {
		t.Fatal("accepted unknown workspace")
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), `unrelated = "keep"`) || !strings.Contains(string(raw), `active_workspace = "bcc"`) {
		t.Fatalf("config did not preserve settings: %s, %v", raw, err)
	}
}

func TestWorkspaceStorageTargetsCannotOverlap(t *testing.T) {
	cfg := Config{Workspaces: map[string]Workspace{"bcc": {Layer: Layer{TracesNamespace: "client-traces"}}}}
	if err := cfg.CheckNamespace("hev", "client-traces-sessions"); err == nil {
		t.Fatal("accepted another workspace's derived namespace")
	}
	if err := cfg.CheckNamespace("hev", "hev-traces"); err != nil {
		t.Fatal(err)
	}
	cfg.Workspaces["bcc"] = Workspace{Layer: Layer{BoardNamespace: "factory-board"}}
	if err := validateStorage(cfg.Workspaces); err == nil {
		t.Fatal("accepted the legacy board namespace in a client workspace")
	}
}

func TestBilateralHostIsolationRule(t *testing.T) {
	cfg := Config{Workspaces: map[string]Workspace{
		"hev":      {Project: Project{Dir: "~/workspace"}}, // empty Hosts
		"bcc":      {Project: Project{Dir: "~/workspace/clients/bristlecone"}, Hosts: []string{"win-oven"}},
		"archived": {Archived: true, Project: Project{Dir: "~/workspace/clients/retired"}, Hosts: []string{"oven"}},
	}}
	hev, err := cfg.Select("hev", "flag")
	if err != nil {
		t.Fatal(err)
	}
	bcc, err := cfg.Select("bcc", "flag")
	if err != nil {
		t.Fatal(err)
	}
	// Rule (hev side, empty hosts): excludes hosts exclusively claimed by active
	// non-default workspaces ("win-oven"), keeps unclaimed hosts and hosts only
	// listed on archived workspaces ("oven", "mini", "tower").
	for _, kept := range []string{"oven", "mini", "tower", "Oven.local"} {
		if !hev.AllowsHost(kept) || !cfg.AllowsHost(hev, kept) {
			t.Fatalf("hev with empty hosts refused unclaimed host %q", kept)
		}
		if bcc.AllowsHost(kept) || cfg.AllowsHost(bcc, kept) {
			t.Fatalf("bcc accepted foreign host %q", kept)
		}
	}
	for _, refused := range []string{"win-oven", "WIN-OVEN.local"} {
		if hev.AllowsHost(refused) || cfg.AllowsHost(hev, refused) {
			t.Fatalf("hev with empty hosts leaked bcc-claimed host %q", refused)
		}
		if err := hev.RequireHost(refused); err == nil {
			t.Fatalf("hev RequireHost accepted bcc-claimed host %q", refused)
		}
		if !bcc.AllowsHost(refused) || !cfg.AllowsHost(bcc, refused) {
			t.Fatalf("bcc refused its own claimed host %q", refused)
		}
	}

	// Rule (explicit sharing): when two active workspaces both explicitly list a
	// host, both allow that shared host while still refusing each other's
	// unshared hosts.
	shared := Config{Workspaces: map[string]Workspace{
		"hev": {Project: Project{Dir: "~/workspace"}, Hosts: []string{"oven", "shared-box"}},
		"bcc": {Project: Project{Dir: "~/workspace/clients/bristlecone"}, Hosts: []string{"win-oven", "shared-box"}},
	}}
	hevShared, err := shared.Select("hev", "flag")
	if err != nil {
		t.Fatal(err)
	}
	bccShared, err := shared.Select("bcc", "flag")
	if err != nil {
		t.Fatal(err)
	}
	if !hevShared.AllowsHost("shared-box") || !bccShared.AllowsHost("shared-box") {
		t.Fatal("explicitly shared host was refused")
	}
	if hevShared.AllowsHost("win-oven") || bccShared.AllowsHost("oven") {
		t.Fatal("explicit sharing leaked unshared hosts")
	}
}

func TestWorkspaceClusterValidationAndRedaction(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	const (
		sharedRef  = "op://private-vault/cluster-item/private-key-field"
		bccRef     = "op://bcc-vault/bcc-cluster/key"
		rawKey     = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
		secretPath = "/private/local/secret-config-dir"
	)
	cfgDir := filepath.Join(home, "secret-config-dir")
	if err := os.MkdirAll(cfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfgDir, "config.toml")

	// Valid distinct per-workspace SWIM cluster configs load cleanly.
	validTOML := `
[cluster]
bind = "10.0.0.1:7946"
key_ref = "op://hev-vault/hev-cluster/key"

[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
hosts = ["win-oven"]

[workspaces.bcc.cluster]
seeds = ["10.50.0.10:7946"]
key_op_ref = "` + bccRef + `"
network = "bcc-vnet"
`
	if err := os.WriteFile(path, []byte(validTOML), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Read(path)
	if err != nil {
		t.Fatalf("expected valid per-workspace cluster config to load: %v", err)
	}
	got := loaded.Workspaces["bcc"].Cluster
	if got.EffectiveKeyRef() != bccRef || got.Network != "bcc-vnet" || len(got.Seeds) != 1 || got.Seeds[0] != "10.50.0.10:7946" {
		t.Fatalf("unexpected loaded cluster config: %+v", got)
	}

	// Rejections must refuse shared key_op_ref across workspaces (and against
	// top-level [cluster]) and never leak secret values, references, or paths.
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "shared key_op_ref between two workspaces",
			body: `
[workspaces.hev.cluster]
key_op_ref = "` + sharedRef + `"
[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
[workspaces.bcc.cluster]
key_op_ref = "` + sharedRef + `"
`,
			want: "share a cluster key reference",
		},
		{
			name: "shared key between top-level cluster and client workspace",
			body: `
[cluster]
bind = "10.0.0.1:7946"
key_ref = "` + sharedRef + `"
[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
[workspaces.bcc.cluster]
key_op_ref = "` + sharedRef + `"
`,
			want: "share a cluster key reference",
		},
		{
			name: "raw key material instead of secret URI",
			body: `
[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
[workspaces.bcc.cluster]
key_op_ref = "` + rawKey + `"
`,
			want: "secret URI scheme",
		},
		{
			name: "missing key_op_ref when seeds configured",
			body: `
[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
[workspaces.bcc.cluster]
seeds = ["10.50.0.10:7946"]
`,
			want: "key_op_ref is required",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Read(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
			for _, forbidden := range []string{sharedRef, bccRef, rawKey, path, cfgDir, secretPath, "private-vault"} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("error %q leaked sensitive material %q", err.Error(), forbidden)
				}
			}
		})
	}
}
