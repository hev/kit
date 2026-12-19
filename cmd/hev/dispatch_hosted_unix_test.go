//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hev/kit/internal/dispatch"
)

func TestDispatchHostedReadsAndDirectFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HEV_HOME", home)
	t.Setenv("HEV_WORKSPACE", "")
	t.Setenv("HEV_KIT_MIRROR_ORDERS", "")
	t.Setenv("HEV_ORDERS_DIR", filepath.Join(home, "orders"))
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	config, binding, calls := filepath.Join(home, "dispatch.toml"), filepath.Join(home, "config.toml"), filepath.Join(home, "ssh-calls")
	t.Setenv("HEV_CONFIG", binding)
	t.Setenv("PATH", home+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_DISPATCH_SSH_CALLS", calls)
	t.Setenv("TEST_DISPATCH_SSH_FAIL", "1")
	write := func(path, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(config, "[hosts.desk]\nlocal = true\n[hosts.remote]\nssh = 'unreachable'\n", 0600)
	write(filepath.Join(home, "ssh"), `#!/bin/sh
echo ssh >> "$TEST_DISPATCH_SSH_CALLS"
if [ "$TEST_DISPATCH_SSH_FAIL" = 1 ]; then exit 1; fi
request="$(cat)"
case "$request" in
  *'"action":"show"'*) echo '{"files":{"status.md":"direct status"}}' ;;
  *) echo '{"rows":[{"name":"direct-run","host":"remote","repo":"other","state":"running","start":"2026-01-01T00:00:00Z"},{"name":"mirror-run","host":"remote","repo":"kit","state":"running","start":"2026-01-01T00:00:00Z"}]}' ;;
esac
`, 0700)
	localDir := filepath.Join(dispatch.Root(), "local-run")
	if err := os.MkdirAll(localDir, 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(localDir, "meta.json"), `{"name":"local-run","host":"desk","repo":"other","start":"2026-01-01T00:00:00Z"}`, 0600)
	const key = "hev_0123456789abcdefghijklmnopqrstuv"
	const legacyKey = "hk_0123456789abcdefghijklmnopqrstuv"
	const layerKey = "hvl_0123456789abcdefghijklmnopqrstuv"
	const start = "2026-01-01T00:00:00Z"
	var status, requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if code := status.Load(); code != 0 {
			w.WriteHeader(int(code))
			fmt.Fprint(w, key+" "+layerKey+" "+legacyKey)
			return
		}
		switch r.URL.Path {
		case "/v1/orders":
			if r.URL.Query().Get("cursor") == "second" {
				fmt.Fprintf(w, `{"data":[{"name":"finished-run","host":"remote","repo":"kit","state":"done","start":%q}],"next_cursor":null}`, start)
				return
			}
			fmt.Fprintf(w, `{"data":[{"name":"mirror-run","host":"remote","repo":"kit","state":"blocked","start":%q,"error":%q,"decision":"waiting for input","mirrored":true},{"name":"foreign-run","host":"elsewhere","repo":"kit","state":"running","start":%q}],"next_cursor":"second"}`, start, key+" "+layerKey+" "+legacyKey, start)
		case "/v1/orders/detail-run":
			fmt.Fprintf(w, `{"name":"detail-run","host":"remote","repo":"kit","state":"running","start":%q,"status":"hosted status","result":{"error":%q}}`, start, key)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	write(binding, fmt.Sprintf("[kit]\napi = %q\nkey = %q\n", server.URL, key), 0600)

	run := func(args ...string) (string, string) {
		t.Helper()
		cmd := newDispatchCommand()
		var out, warnings bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&warnings)
		cmd.SetArgs(append([]string{"--config", config}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		for _, token := range []string{key, layerKey, legacyKey} {
			if strings.Contains(out.String()+warnings.String(), token) {
				t.Fatal("credential appeared in CLI output")
			}
		}
		return out.String(), warnings.String()
	}
	out, warnings := run("ls", "--json")
	var inv map[string]dispatch.Response
	if err := json.Unmarshal([]byte(out), &inv); err != nil {
		t.Fatal(err)
	}
	if len(inv) != 2 || len(inv["desk"].Rows) != 1 || inv["desk"].Rows[0].Name != "local-run" || len(inv["remote"].Rows) != 2 ||
		inv["remote"].Rows[0].Name != "mirror-run" || inv["remote"].Rows[0].Start.IsZero() || !strings.Contains(inv["remote"].Rows[0].Error, "[redacted]") || warnings != "" {
		t.Fatalf("unexpected hosted inventory: %s, warnings: %s", out, warnings)
	}
	out, _ = run("ls", "--host", "remote", "--repo", "kit")
	if !strings.Contains(out, "mirror-run") || strings.Contains(out, "finished-run") || strings.Contains(out, "local-run") {
		t.Fatal(out)
	}
	out, _ = run("ls", "--all", "--repo", "kit")
	if !strings.Contains(out, "finished-run") || strings.Contains(out, "local-run") {
		t.Fatal(out)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("hosted list attempted SSH")
	}
	out, warnings = run("show", "remote/mirror-run")
	if !strings.Contains(out, "metadata snapshot") || !strings.Contains(out, "waiting for input") || !strings.Contains(warnings, "showing hosted order") {
		t.Fatalf("%s\n%s", out, warnings)
	}
	out, warnings = run("show", "detail-run", "--json")
	var detail dispatch.Response
	if err := json.Unmarshal([]byte(out), &detail); err != nil || !detail.Active || detail.Files["status.md"] != "hosted status" || !strings.Contains(warnings, "showing hosted order") {
		t.Fatalf("%v: %s\n%s", err, out, warnings)
	}

	t.Setenv("TEST_DISPATCH_SSH_FAIL", "")
	before := requests.Load()
	out, warnings = run("show", "remote/mirror-run")
	if !strings.Contains(out, "direct status") || strings.Contains(out, "metadata snapshot") || warnings != "" || requests.Load() != before {
		t.Fatalf("reachable mirrored run did not retain direct show files: %s\n%s", out, warnings)
	}
	out, warnings = run("ls", "--live", "--host", "remote")
	if !strings.Contains(out, "direct-run") || warnings != "" || requests.Load() != before {
		t.Fatalf("live list did not bypass hosted: %s\n%s", out, warnings)
	}
	out, warnings = run("show", "remote/direct-run", "--live")
	if !strings.Contains(out, "direct status") || warnings != "" || requests.Load() != before {
		t.Fatalf("live show did not bypass hosted: %s\n%s", out, warnings)
	}
	for _, code := range []int{http.StatusNotFound, http.StatusServiceUnavailable} {
		status.Store(int32(code))
		out, warnings = run("ls", "--host", "remote")
		if !strings.Contains(out, "direct-run") || !strings.Contains(warnings, fmt.Sprintf("hosted orders unavailable (http %d)", code)) || strings.Contains(warnings, "127.0.0.1") {
			t.Fatalf("HTTP %d did not fall back: %s\n%s", code, out, warnings)
		}
	}
	write(binding, "", 0600)
	before = requests.Load()
	out, warnings = run("ls", "--host", "remote")
	if !strings.Contains(out, "direct-run") || warnings != "" || requests.Load() != before {
		t.Fatalf("OSS did not use direct inventory: %s\n%s", out, warnings)
	}
	if data, err := os.ReadFile(calls); err != nil || strings.Count(string(data), "ssh\n") != 10 {
		t.Fatalf("unexpected direct calls: %q (%v)", data, err)
	}
}
