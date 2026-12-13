package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/codesearch"
	"github.com/hev/kit/internal/layer"
)

func TestCodeClientRespectsWorkspaceOwnershipOnBothPaths(t *testing.T) {
	private := t.TempDir()
	t.Chdir(private)
	t.Setenv("HEV_WORKSPACE", "")
	t.Setenv("HEVD_HOST", "allowed")
	t.Setenv("SYNTHETIC_CODE_KEY", "scoped-key")
	cfg, _ := isolate(t, fmt.Sprintf(`
[workspaces.private]
dir = %q
hosts = ["allowed"]
endpoint = "https://scoped.invalid"
api_key_ref = "env://SYNTHETIC_CODE_KEY"
`, private))
	primary := Target{Layer: layer.New("https://primary.invalid", "primary-key", "traces", "")}
	policy := codesearch.Config{WorkspaceID: "private", HostID: "opaque", Worktrees: []codesearch.Worktree{{Root: private}}}
	for _, daemon := range []*Target{nil, &primary} {
		client, err := CodeClient(cfg, policy, "", daemon)
		if err != nil || client.Key != "scoped-key" || client.Endpoint != "https://scoped.invalid" {
			t.Fatal("the scoped identity must work without a primary credential")
		}
		policy.WorkspaceID = "other"
		if _, err := CodeClient(cfg, policy, "", daemon); err != codesearch.ErrUnavailable {
			t.Fatal("a private checkout used the primary archive")
		}
		policy.WorkspaceID = "private"
		cfg.Host = "outside"
		if _, err := CodeClient(cfg, policy, "", daemon); err != codesearch.ErrUnavailable {
			t.Fatal("caller-supplied host ID overrode host policy")
		}
		cfg.Host = "allowed"
	}
	if _, err := CodeClient(cfg, policy, "hev", nil); err != codesearch.ErrUnavailable {
		t.Fatal("an explicit workspace switched caller identity")
	}
	t.Setenv("HEVLAYER_API_KEY", "primary-key")
	t.Setenv("SYNTHETIC_CODE_KEY", "")
	for _, daemon := range []*Target{nil, &primary} {
		if _, err := CodeClient(cfg, policy, "", daemon); err != codesearch.ErrUnavailable {
			t.Fatal("missing scoped key fell back to ambient credentials")
		}
	}
}

func TestCodeCheckoutCannotEncloseAnotherWorkspace(t *testing.T) {
	root := t.TempDir()
	private, public := filepath.Join(root, "private"), filepath.Join(root, "public")
	for _, dir := range []string{private, public} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(public)
	t.Setenv("HEV_WORKSPACE", "")
	cfg, _ := isolate(t, fmt.Sprintf(`
[workspaces.hev]
dir = %q
[workspaces.private]
dir = %q
archived = true
`, root, private))
	t.Setenv("HEVLAYER_API_KEY", "primary-key")
	primary := Target{Layer: layer.New("https://primary.invalid", "primary-key", "traces", "")}
	policy := codesearch.Config{WorkspaceID: "demo", HostID: "host", Worktrees: []codesearch.Worktree{{Root: root}}}
	for _, daemon := range []*Target{nil, &primary} {
		policy.Worktrees[0].Root = root
		if _, err := CodeClient(cfg, policy, "hev", daemon); err != codesearch.ErrUnavailable {
			t.Fatal("an enclosing checkout could expose another workspace's files")
		}
		policy.Worktrees[0].Root = public
		if _, err := CodeClient(cfg, policy, "hev", daemon); err != nil {
			t.Fatal("a separate checkout in the same parent should remain eligible")
		}
	}
}

func TestCodePublicationReloadsOptInAndHidesConfiguration(t *testing.T) {
	cfg, _ := isolate(t, "")
	var output bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&output, nil))
	home := os.Getenv("HOME")
	run := func(policy string) {
		t.Helper()
		if err := os.WriteFile(cfg.ConfigPath, []byte(policy), 0600); err != nil {
			t.Fatal(err)
		}
		runCodePublication(context.Background(), cfg, Target{}, home, logger)
	}
	run("[code]\nenabled=false\n")
	if output.Len() != 0 {
		t.Fatal("disabled code publication attempted transport")
	}
	run("[code]\nenabled=true\nno_uplaod=true\nworkspace_id='private-canary'\n")
	run("[code]\nenabled=true\nworkspace_id='private-canary'\nhost_id='host'\n")
	if !strings.Contains(output.String(), "configuration invalid") || !strings.Contains(output.String(), "unavailable") ||
		strings.Contains(output.String(), "private-canary") || strings.Contains(output.String(), home) {
		t.Fatal("policy reload did not fail closed with a redacted diagnostic")
	}
	if _, err := os.Stat(filepath.Join(home, ".hev", "code")); !os.IsNotExist(err) {
		t.Fatal("a disabled or unavailable destination acquired publisher state")
	}
}
