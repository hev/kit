package dispatch

import (
	"encoding/json"
	"github.com/hev/kit/internal/sandbox"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
