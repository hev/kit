//go:build !windows

package peers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/internal/peers/compat"
	"github.com/hev/kit/internal/testenv"
)

func ownerPeerKey(t *testing.T) string {
	t.Helper()
	t.Setenv("HEV_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	key, err := hevdnet.IssueOwnerKey("", "caller")
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// Owner routes must require both credentials on every request, including
// after rotation or revocation. Invalid data must be refused without echoing
// caller input, target stderr, credentials or local paths.
func TestOwnerPeerAuthorizationAndBounds(t *testing.T) {
	owner := ownerPeerKey(t)
	exe := filepath.Join(t.TempDir(), "hev")
	marker := filepath.Join(t.TempDir(), "argv")
	const private = "private-screen-inbox-chat"
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\n' \"$@\" > %q\ncase \"$3\" in\n  oversized) head -c 1048577 /dev/zero;;\n  fail) printf '%s /private/local/path' >&2; exit 1;;\n  *) printf '{\"found\":true,\"state\":\"idle\"}';;\nesac\n", marker, private)
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	old := hevExecutable
	hevExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { hevExecutable = old })
	handler := New().Handler(testListener)
	grant := "hevg_" + strings.Repeat("a", 43)
	call := func(path, token, key, grant, body string, status int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set(hevdnet.OwnerHeader, key)
		r.Header.Set("X-Hev-Grant", grant)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: status %d, want %d", path, w.Code, status)
		}
		if status >= 400 {
			for _, value := range []string{private, "/private/local/path", testListener, owner, grant} {
				if value != "" && strings.Contains(w.Body.String(), value) {
					t.Fatal("private data appeared in a refusal")
				}
			}
		}
	}
	valid := map[string]string{
		hevdnet.PeerReadPath:  `{"target":"desk","lines":9999}`,
		hevdnet.PeerStatePath: `{"target":"desk"}`,
		hevdnet.PeerInboxPath: `{"target":"desk","peek":true}`,
		hevdnet.PeerChatPath:  `{"label":"box","history":"abc123"}`,
	}
	for path, body := range valid {
		call(path, testListener, "", "", body, 401)
		call(path, testListener, "", grant, body, 401)
		call(path, "", owner, "", body, 401)
		call(path, "", "", grant, body, 401)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("authentication refusal ran the local command")
	}
	for path, body := range valid {
		call(path, testListener, owner, "", strings.TrimSuffix(body, "}")+`,"unknown":"`+private+`"}`, 400)
		call(path, testListener, owner, "", body+` {}`, 400)
		call(path, testListener, owner, "", body+strings.Repeat(" ", hevdnet.MaxWire), 400)
		call(path, testListener, owner, "", body, 200)
		if path == hevdnet.PeerReadPath {
			got, err := os.ReadFile(marker)
			if err != nil || !strings.HasSuffix(string(got), "\n-n\n500\n") {
				t.Fatalf("read line limit argv %q, %v", got, err)
			}
		}
	}
	call(hevdnet.PeerReadPath, testListener, owner, "", `{"target":"elsewhere/desk"}`, 400)
	call(hevdnet.PeerReadPath, testListener, owner, "", `{"target":"--help"}`, 400)
	call(hevdnet.PeerReadPath, testListener, owner, "", `{"target":"oversized"}`, 502)
	call(hevdnet.PeerReadPath, testListener, owner, "", `{"target":"fail"}`, 502)
	call(hevdnet.PeerInboxPath, testListener, owner, "", `{"target":"desk","limit":65}`, 400)
	call(hevdnet.PeerChatPath, testListener, owner, "", `{"label":"box","history":"../abc"}`, 400)
	next, err := hevdnet.RotateOwnerKey("", "caller")
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range valid {
		call(path, testListener, owner, "", body, 401)
		call(path, testListener, next, "", body, 200)
	}
	if err := hevdnet.RevokeOwnerKey("", "caller"); err != nil {
		t.Fatal(err)
	}
	for path, body := range valid {
		call(path, testListener, next, "", body, 401)
	}
}

func ownerPeerCLI(t *testing.T, env []string, args ...string) (string, string, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, append([]string{compat.NativeCommand}, args...)...)
	cmd.WaitDelay = time.Second
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		t.Fatalf("peers %s exceeded its test deadline", args[0])
	}
	return string(out), stderr.String(), err
}

// Real loopback handler and local tmux operations must work with SSH disabled.
// The same commands keep their SSH route when the endpoint is removed.
func TestOwnerPeerCLIEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is required")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMUX_TMPDIR", testenv.SocketDir(t))
	t.Setenv("PEERS_SELF", "actual-target")
	t.Setenv("PEERS_HOSTS", "box")
	t.Setenv("HEV_PEERS_STATE", t.TempDir())
	t.Setenv("PEERS_TEST_CLI", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("HEV_DISPATCH_CONFIG", filepath.Join(t.TempDir(), "dispatch.toml"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	owner := ownerPeerKey(t)

	tmux := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "tmux", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	waitAgent := func(name, screen string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		target := "=" + name + ":"
		pid := tmux("display-message", "-p", "-t", target, "#{pane_pid}")
		for ctx.Err() == nil {
			out, _ := exec.CommandContext(ctx, "ps", "-o", "args=", "-p", pid).Output()
			if strings.HasPrefix(strings.TrimSpace(string(out)), "claude ") &&
				strings.Contains(tmux("capture-pane", "-p", "-t", target), screen) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("test agent %s did not start", name)
	}
	// These sessions belong to a test-only server on TMUX_TMPDIR.
	tmux("-f", "/dev/null", "new-session", "-d", "-s", "worker", "bash -c 'printf \"earlier pane line\\nowner pane marker\\n\"; exec -a claude sleep 120'")
	t.Cleanup(func() { tmux("kill-session", "-t", "=worker:") })
	tmux("new-session", "-d", "-s", "sender", "bash -c 'exec -a claude sleep 120'")
	t.Cleanup(func() { tmux("kill-session", "-t", "=sender:") })
	waitAgent("worker", "owner pane marker")
	waitAgent("sender", "")
	tmux("set-option", "-t", "=worker:", "@peers-inbox", "on")
	client := []string{"HOME=" + t.TempDir(), "HEV_PEERS_STATE=" + t.TempDir(), "PEERS_SELF=caller", "PEERS_FROM=sender"}
	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-called")
	shim := fmt.Sprintf("#!/bin/sh\nprintf '%%s\n' \"$*\" >> %q\ncase \"$*\" in *'_chat') printf '[]';; *) printf 'legacy SSH\n';; esac\n", marker)
	ssh := filepath.Join(bin, "ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\n: > \""+marker+"\"\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	srv := httptest.NewServer(New().Handler(testListener))
	defer srv.Close()
	if _, err := hevdnet.SetHost("", "box", hevdnet.Endpoint{URL: srv.URL, Token: testListener, Owner: owner}); err != nil {
		t.Fatal(err)
	}
	ok := func(want string, args ...string) string {
		t.Helper()
		out, stderr, err := ownerPeerCLI(t, client, args...)
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("peers %v: %v\n%s\n%s", args, err, out, stderr)
		}
		return out
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("SSH was invoked before hevd checks")
	}
	if out := ok("owner pane marker", "read", "box/worker", "-n", "1"); strings.Contains(out, "earlier pane line") {
		t.Fatal("read returned more than the requested line count")
	}
	ok("box/worker:", "wait", "box/worker", "--timeout", "2")
	tmux("new-session", "-d", "-s", "working", "bash -c 'printf \"Esc to interrupt\\n\"; exec -a claude sleep 120'")
	t.Cleanup(func() { tmux("kill-session", "-t", "=working:") })
	waitAgent("working", "Esc to interrupt")
	start := time.Now()
	out, _, err := ownerPeerCLI(t, client, "wait", "box/working", "--timeout", "2")
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 2 || !strings.Contains(out, "still working after 2s") || time.Since(start) > 6*time.Second {
		t.Fatalf("working wait did not honor its deadline: %q, %v", out, err)
	}
	out = ok("held unread in inbox", "chat", "new", "box/worker", "-m", "first owner chat")
	id := regexp.MustCompile(`chat #([0-9a-f]{6})`).FindStringSubmatch(out)[1]
	ok("first owner chat", "inbox", "--session", "box/worker", "--peek")
	ok("1\n", "inbox", "--session", "box/worker", "--count")
	ok("first owner chat", "inbox", "--session", "box/worker", "--pending", "--limit", "1")
	ok("first owner chat", "chat", "show", id)
	ok("first owner chat", "chat", "ls")
	ok("held unread in inbox", "chat", "say", id, "second owner chat")
	ok("held unread in inbox", "chat", "add", id, "box/worker", "-m", "added again")
	ok("left #"+id, "chat", "leave", id)
	ok("left the chat", "inbox", "--session", "box/worker", "--all")

	// Failures, including untrusted response text and a nonresponding wait
	// poll, must stay on hevd and report only bounded, sanitized diagnostics.
	failed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == hevdnet.PeerStatePath {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return
		}
		http.Error(w, "private pane and inbox "+owner, 502)
	}))
	defer failed.Close()
	if _, err := hevdnet.SetHost("", "box", hevdnet.Endpoint{URL: failed.URL}); err != nil {
		t.Fatal(err)
	}
	ops := [][]string{{"read", "box/worker"}, {"wait", "box/worker", "--timeout", "1"}, {"inbox", "--session", "box/worker", "--peek"}, {"chat", "say", id, "failed owner chat"}}
	for _, args := range ops {
		start := time.Now()
		_, stderr, err := ownerPeerCLI(t, client, args...)
		if err == nil || !strings.Contains(stderr, "peers "+args[0]) || strings.Contains(stderr, owner) || strings.Contains(stderr, "private pane") || time.Since(start) > 5*time.Second {
			t.Fatalf("failure routing for %s: %v, duration %v", args[0], err, time.Since(start))
		}
	}
	if _, err := hevdnet.UpdateHost("", "box", hevdnet.Endpoint{Transport: "hevd"}, true); err != nil {
		t.Fatal(err)
	}
	for _, args := range ops {
		_, stderr, err := ownerPeerCLI(t, client, args...)
		if err == nil || !strings.Contains(stderr, "requires a hevd owner key") {
			t.Fatalf("explicit hevd for %s: %v, %s", args[0], err, stderr)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("an owner route invoked SSH")
	}

	if err := os.WriteFile(ssh, []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	if err := hevdnet.RemoveHost("", "box"); err != nil {
		t.Fatal(err)
	}
	if _, err := hevdnet.SetHost("", "box", hevdnet.Endpoint{URL: failed.URL, Token: testListener}); err != nil {
		t.Fatal(err)
	}
	dispatchCfg := os.Getenv("HEV_DISPATCH_CONFIG")
	if err := os.WriteFile(dispatchCfg, []byte("[hosts.node]\nssh = \"box\"\ntransport = \"hevd\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := ownerPeerCLI(t, client, ops[0]...); err == nil || !strings.Contains(stderr, "requires a hevd owner key") {
		t.Fatalf("matching dispatch host did not require an owner key: %v", err)
	}
	if err := os.Remove(dispatchCfg); err != nil {
		t.Fatal(err)
	}
	ok("legacy SSH", ops[0]...)
	if err := hevdnet.RemoveHost("", "box"); err != nil {
		t.Fatal(err)
	}
	for _, args := range ops[:3] {
		ok("legacy SSH", args...)
	}
	ok("#"+id, ops[3]...)
	sshCalls, err := os.ReadFile(marker)
	if err != nil || len(strings.Split(strings.TrimSpace(string(sshCalls)), "\n")) != 5 {
		t.Fatalf("expected four legacy SSH calls and one automatic fallback: %v", err)
	}
}
