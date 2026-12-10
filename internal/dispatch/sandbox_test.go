package dispatch

import (
	"context"
	"encoding/json"
	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/sandbox"
	"github.com/hev/kit/internal/weave"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRuleSandboxTargetRouting(t *testing.T) {
	for _, host := range []Host{{Driver: "sandbox"}, {Mode: "sandbox"}} {
		m := Meta{}
		m.Host = "kit-cloud"
		resolveLaunch(&m, Config{Hosts: map[string]Host{"kit-cloud": host}})
		if !m.Sandbox {
			t.Fatal("sandbox target not selected")
		}
	}
	m := Meta{Sandbox: true}
	m.Host = "local"
	resolveLaunch(&m, Config{Hosts: map[string]Host{"local": {Local: true}}})
	if m.Sandbox {
		t.Fatal("sender sandbox setting not overwritten by target")
	}
}
func TestRuleSandboxRuntimeEnvironment(t *testing.T) {
	env := sandboxEnvironment([]string{"OPENAI_API_KEY=scoped", "HOME=/home/operator", "SSH_AUTH_SOCK=/tmp/agent", "AWS_SECRET_ACCESS_KEY=ambient", "HEV_CONFIG=/home/operator/.hev/config.toml"})
	if env["OPENAI_API_KEY"] != "scoped" || len(env) != 1 {
		t.Fatal("runtime credential boundary", env)
	}
	r := Response{SandboxesRunning: 1, SandboxSummary: []sandbox.Active{{ID: "sbx-a1b2", Name: "sbx-a1b2", State: "running"}}}
	b, _ := json.Marshal(r)
	if !strings.Contains(string(b), `"sandboxes_running":1`) || strings.Contains(string(b), "scoped") {
		t.Fatal(string(b))
	}
}

func TestRuleSandboxDriverConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dispatch.toml")
	for _, field := range []string{`driver="sandbox"`, `mode="sandbox"`} {
		os.WriteFile(path, []byte("cap=1\n[hosts.kit-cloud]\nlocal=true\n"+field+"\n"), 0600)
		if _, err := Load(path); err != nil {
			t.Fatal("valid driver rejected", err)
		}
	}
	for _, field := range []string{`driver="sanbox"`, `mode="host"`} {
		os.WriteFile(path, []byte("cap=1\n[hosts.kit-cloud]\nlocal=true\n"+field+"\n"), 0600)
		if _, err := Load(path); err == nil {
			t.Fatal("unknown driver silently selected host execution")
		}
	}
	m := Meta{SandboxRequested: true}
	resolveLaunch(&m, Config{})
	if !m.Sandbox {
		t.Fatal("client sandbox request silently fell back to host")
	}
}

// Rule: only the selected workspace's hev_ binding is injected, and every
// public output path redacts it. Ambient credentials remain excluded.
func TestRuleSandboxKitBinding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("HEV_CONFIG", path)
	t.Setenv("HEV_API_KEY", "ambient")
	key := "hev_abcdefghijklmnopqrstuvwxyz1234567890"
	for _, tc := range []struct{ body, want string }{
		{"[workspaces.client.kit]\napi='https://kit.example/api'\nkey='" + key + "'\n", key},
		{"[workspaces.client]\n", ""},
		{"[workspaces.client.kit]\napi='https://kit.example/api'\nkey='other-key'\n", ""},
	} {
		if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		config, got, err := sandboxKitConfig("client")
		if err != nil || got != tc.want {
			t.Fatalf("binding: %q %v", got, err)
		}
		if tc.want == "" {
			if config != "" {
				t.Fatal("wrote absent key")
			}
			continue
		}
		var decoded struct{ Kit struct{ API, Key string } }
		if _, err := toml.Decode(config, &decoded); err != nil || decoded.Kit.Key != key || decoded.Kit.API != "https://kit.example/api" {
			t.Fatal("runtime config mismatch", err)
		}
		var log strings.Builder
		out := &sandbox.Output{Writer: &log, Values: []string{got}}
		out.Write([]byte(key[:8]))
		out.Write([]byte(key[8:] + "\n"))
		out.Flush()
		if strings.Contains(log.String(), key) {
			t.Fatal("stream leaked key")
		}
		for _, value := range []any{Result{Error: sandbox.Redact("failed "+key, got)}, sandboxReceipt{ID: "sbx-abcd"}} {
			b, err := json.Marshal(value)
			if err != nil || strings.Contains(string(b), key) {
				t.Fatal("receipt leaked key", err)
			}
		}
	}
	env := sandboxEnvironment([]string{"HEV_API_KEY=ambient", "HEV_API_URL=https://ambient", "CODEX_HOME=/private", "CLAUDE_CONFIG_DIR=/private", "GOOGLE_APPLICATION_CREDENTIALS=/private"})
	if len(env) != 0 {
		t.Fatal("ambient credentials admitted")
	}
}

// Rule: completed admission failures preserve a sanitized explanation, with a
// stable fallback only when no explanation was recorded.
func TestRuleSandboxAdmissionReceipt(t *testing.T) {
	for _, message := range []string{"", "sandbox: unsupported validator", "denied hev_abcdefghijklmnopqrstuvwxyz1234567890 /home/operator/private"} {
		dir := t.TempDir()
		if err := WriteJSON(filepath.Join(dir, "result.json"), Result{End: time.Now(), Error: message}); err != nil {
			t.Fatal(err)
		}
		_, err := awaitSandboxReceipt(dir)
		want := sandbox.Redact(message)
		if message == "" {
			want = "sandbox: worker ended before activation"
		}
		if err == nil || err.Error() != want {
			t.Fatalf("receipt: %v want %s", err, want)
		}
	}
}

// Rule: context metadata is admitted; each unsupported capability is refused.
func TestRuleSandboxContextAdmission(t *testing.T) {
	if err := sandboxAdmission(Meta{ContextBundle: &ContextRecord{}, ContextDigest: "digest"}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []Meta{{Parent: "validator"}, {Order: Order{Every: "1h"}}, {ShelfSkills: []RunSkill{{}}}, {Namespace: "private"}, {HarnessWrapper: []string{"wrapper"}}} {
		if err := sandboxAdmission(m); err == nil || !strings.Contains(err.Error(), "not supported") {
			t.Fatalf("unsupported feature admitted: %+v", m)
		}
	}
}

// Rule: guest checkout receives narrowed bytes and removes excluded
// instructions without creating a committable diff; stale sources are refused.
func TestRuleSandboxContextInstructions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guest shell is Linux")
	}
	dir := t.TempDir()
	wt := filepath.Join(dir, "wt")
	if err := os.Mkdir(wt, 0700); err != nil {
		t.Fatal(err)
	}
	original := "# Rules\n\n## Keep\nkept\n\n## Drop\nsecret instruction\n"
	os.WriteFile(filepath.Join(wt, "AGENTS.md"), []byte(original), 0600)
	os.WriteFile(filepath.Join(wt, "CLAUDE.md"), []byte("excluded"), 0600)
	run := func(args ...string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.Dir = wt
		if b, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("%s: %v %s", args, e, b)
		}
	}
	run("git", "init", "-q")
	run("git", "add", ".")
	run("git", "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-qm", "fixture")
	b, err := weave.Build(wt, weave.Recipe{Version: 1, Task: "task", Sources: []weave.Source{{Path: "AGENTS.md", Target: "AGENTS.md", Keep: []string{"## Keep"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = weave.Publish(filepath.Join(dir, "bundle"), b); err != nil {
		t.Fatal(err)
	}
	files, err := planInstructions(wt, weave.Recipe{Version: 1, Sources: []weave.Source{{Path: "AGENTS.md", Target: "AGENTS.md", Keep: []string{"## Keep"}}}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range files {
		if files[i].Form == FormNarrowed {
			files[i].SHA256 = b.Files[0].SHA256
		}
	}
	m := Meta{ContextRecipeSHA256: "pinned", ContextDigest: b.Digest, ContextBundle: &ContextRecord{Bundle: "bundle", Context: "bundle/context.md", Digest: b.Digest, Instructions: files}}
	input, err := contextInput(dir, m)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(input)
	input.Close()
	if string(data) != b.Context || strings.Contains(string(data), "secret instruction") {
		t.Fatal("stdin context mismatch")
	}
	setup, err := sandboxInstructions(dir, m)
	if err != nil {
		t.Fatal(err)
	}
	run("sh", "-c", setup)
	got, _ := os.ReadFile(filepath.Join(wt, "AGENTS.md"))
	if strings.Contains(string(got), "secret instruction") || !strings.Contains(string(got), "kept") {
		t.Fatal("narrowing missing")
	}
	if _, err := os.Stat(filepath.Join(wt, "CLAUDE.md")); !os.IsNotExist(err) {
		t.Fatal("excluded instruction retained")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "diff", "--exit-code")
	cmd.Dir = wt
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("instruction diff: %v %s", err, out)
	}
	cmd = exec.CommandContext(ctx, "sh", "-c", setup)
	cmd.Dir = wt
	if err := cmd.Run(); err == nil {
		t.Fatal("stale source accepted")
	}
}

// Rule: runtime binding is written privately after restore; the setup template
// contains no key and absent bindings leave the activation config unchanged.
func TestRuleSandboxKitRuntimeConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guest shell is Linux")
	}
	for _, key := range []string{"", "hev_abcdefghijklmnopqrstuvwxyz1234567890"} {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		initial := "[cluster]\nname='sbx-test'\n"
		if err := os.WriteFile(path, []byte(initial), 0644); err != nil {
			t.Fatal(err)
		}
		config := ""
		if key != "" {
			config = "\n[kit]\napi='https://kit.example/api'\nkey='" + key + "'\n"
		}
		setup := strings.ReplaceAll(sandboxKitSetup, "/run/home/.hev/config.toml", shellQuoteSandbox(path))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, "sh", "-c", setup+"test \"$1\" = kept", "sandbox", config, "kept")
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			t.Fatalf("runtime setup: %v %s", err, out)
		}
		got, _ := os.ReadFile(path)
		if string(got) != initial+config {
			t.Fatal("runtime config mismatch")
		}
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0600 {
			t.Fatal("runtime binding is not private")
		}
		if key != "" && strings.Contains(sandboxKitSetup, key) {
			t.Fatal("key baked into setup")
		}
	}
}
