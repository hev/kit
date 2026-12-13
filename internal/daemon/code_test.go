package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
[layer]
endpoint = "https://primary.invalid"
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

func TestCodePublicationPinsTheEffectivePrimary(t *testing.T) {
	const key = "synthetic-primary"
	receiver := func(count *atomic.Int32) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count.Add(1)
			var req struct {
				Generation uint64            `json:"generation"`
				Files      []codesearch.File `json:"files"`
			}
			if r.Header.Get("Authorization") != "Bearer "+key || r.URL.Path != "/v2/git/snapshots" ||
				json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Files) != 1 {
				t.Error("unexpected code request")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			fmt.Fprintf(w, `{"version":1,"generation":%d,"accepted_files":1}`, req.Generation)
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	var a, b atomic.Int32
	first, second := receiver(&a), receiver(&b)
	root := t.TempDir()
	config := func(endpoint string, enabled bool) string {
		return fmt.Sprintf(`[layer]
endpoint = %q
[code]
enabled = %t
workspace_id = "demo"
host_id = "host"
[[code.worktrees]]
root = %q
`, endpoint, enabled, root)
	}
	cfg, _ := isolate(t, config(first, false))
	t.Setenv("HEVLAYER_API_KEY", key)
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path+".tmp", []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(root, "file.go")
	write(file, "package fixture\n")
	for _, args := range [][]string{{"init", "-b", "main"}, {"add", "."}, {"commit", "-m", "fixture"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root, "-c", "user.name=Fixture",
			"-c", "user.email=fixture@example.invalid"}, args...)...)
		err := cmd.Run()
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	open := func() Target {
		target, err := openPrimary(cfg, logger)
		if err != nil || target.Layer == nil {
			t.Fatal("cannot open the synthetic primary")
		}
		t.Cleanup(target.Layer.HTTP.CloseIdleConnections)
		return target
	}
	active := open()
	cycle := func(endpoint string, wantFirst, wantSecond int32) {
		t.Helper()
		write(cfg.ConfigPath, config(endpoint, true))
		runCodePublication(context.Background(), cfg, active, os.Getenv("HOME"), logger)
		if a.Load() != wantFirst || b.Load() != wantSecond {
			t.Fatalf("unexpected destination counts %d and %d", a.Load(), b.Load())
		}
	}
	cycle(second, 0, 0) // Opt-in and a new primary in the same atomic edit.
	cycle(first, 1, 0)
	cycle(second, 1, 0)
	var err error
	cfg, err = loadConfig(true)
	if err != nil {
		t.Fatal(err)
	}
	active = open()
	cycle(second, 1, 1)
	write(file, "package updated\n")
	t.Setenv("HEVLAYER_API_KEY", "different-identity")
	cycle(second, 1, 1)
	t.Setenv("HEVLAYER_API_KEY", key)
	t.Setenv("HEVLAYER_ENDPOINT", second)
	cycle(first, 1, 2) // Environment precedence leaves the effective target unchanged.
	for _, text := range []string{key, root, first, second, "package updated"} {
		if strings.Contains(log.String(), text) {
			t.Fatal("destination refusal leaked sensitive data")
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
