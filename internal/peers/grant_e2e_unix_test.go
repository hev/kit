//go:build !windows

package peers

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/internal/nodes"
)

// sameAsForcedCommand is what `hev dispatch rpc --node ID` does with
// SSH_ORIGINAL_COMMAND="hev dispatch rpc" (cmd/hev/dispatch.go), in process.
func sameAsForcedCommand(_ context.Context, id string, q dispatch.Request) dispatch.Response {
	a, err := nodes.Default().Grant(id, "hev dispatch rpc")
	if err != nil {
		return dispatch.Response{Error: err.Error()}
	}
	r, err := dispatch.HandleGrant(q, a.Name, a.Allow)
	if err != nil {
		r.Error = err.Error()
	}
	return r
}

// Rule (identity, end to end): through the real handler, the real nodes
// grant store and dispatch.HandleGrant, a grant may act on its own runs and
// is refused on the owner's and other teammates' runs, may not add a
// repository without the repos capability, and a revoked grant's
// credential stops working. A real client makes no ssh call.
func TestGrantEndToEndOwnershipAndRevocation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HEV_CONFIG", filepath.Join(home, ".hev", "config.toml"))
	sshRan := func() func() bool {
		bin := t.TempDir()
		marker := filepath.Join(bin, "ssh-called")
		os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\n: > '"+marker+"'\nexit 255\n"), 0700)
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		return func() bool { _, err := os.Stat(marker); return err == nil }
	}()
	store := nodes.Default()
	os.MkdirAll(store.Dir, 0700)
	for _, a := range []nodes.Access{{ID: "alice1", Name: "alice"}, {ID: "bob1", Name: "bob"}} {
		b, _ := json.Marshal(a)
		if err := os.WriteFile(filepath.Join(store.Dir, "access-"+a.ID+".json"), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cred, _, err := store.MintHEVD("alice")
	if err != nil || !nodes.ValidHEVDToken(cred) {
		t.Fatal(cred != "", err)
	}
	// The record keeps only a hash.
	raw, _ := os.ReadFile(filepath.Join(store.Dir, "access-alice1.json"))
	if strings.Contains(string(raw), cred) || !strings.Contains(string(raw), "hevd_token_sha256") {
		t.Fatal("credential stored in clear or not at all")
	}
	for name, sender := range map[string]string{"alices-run": "alice", "owners-run": "local:hev", "bobs-run": "bob"} {
		dir := filepath.Join(dispatch.Root(), name)
		os.MkdirAll(dir, 0700)
		dispatch.WriteJSON(filepath.Join(dir, "meta.json"), dispatch.Meta{Order: dispatch.Order{Name: name}, Sender: sender, RequestedBy: sender})
	}
	old := dispatchGrantRunner
	dispatchGrantRunner = sameAsForcedCommand
	t.Cleanup(func() { dispatchGrantRunner = old })
	srv := httptest.NewServer(New().Handler(testListener))
	t.Cleanup(srv.Close)
	if _, err := hevdnet.SetHost("", "buildbox", hevdnet.Endpoint{URL: srv.URL, Token: testListener, Grant: cred}); err != nil {
		t.Fatal(err)
	}
	h := dispatch.Host{SSH: "buildbox"}
	say := func(name string) error {
		_, err := dispatch.RPC(context.Background(), h, dispatch.Request{Action: "say", Name: name, Note: "hello from alice"})
		return err
	}
	// Kept: alice's own run.
	if err := say("alices-run"); err != nil {
		t.Fatal("grant refused on its own run:", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dispatch.Root(), "alices-run", "inbox.md")); !strings.Contains(string(b), "hello from alice") {
		t.Fatal("message not delivered to the grant's own run")
	}
	// Refused: the owner's and bob's runs.
	for _, name := range []string{"owners-run", "bobs-run"} {
		if err := say(name); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(dispatch.Root(), name, "inbox.md")); err == nil {
			t.Fatalf("%s received a message", name)
		}
	}
	// Refused: admission without the repos capability.
	if _, err := dispatch.RPC(context.Background(), h, dispatch.Request{Action: "admission-add", URL: "https://example.com/r.git"}); err == nil {
		t.Fatal("grant without repos capability added a repository")
	}
	if sshRan() {
		t.Fatal("ssh ran for a hevd grant host")
	}
	// Revocation (hev nodes remove drops the access record) ends the
	// credential too.
	if err := os.Remove(filepath.Join(store.Dir, "access-alice1.json")); err != nil {
		t.Fatal(err)
	}
	if err := say("alices-run"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatal("revoked grant still served:", err)
	}
	if sshRan() {
		t.Fatal("ssh ran after a refusal")
	}
}

// Rule: hevd runs grant requests as one fixed argv, `hev dispatch rpc
// --node ID`, with the SSH_ORIGINAL_COMMAND that forced command accepts and
// with no caller identity inherited from hevd's environment. No shell.
func TestGrantRunnerIsTheForcedCommand(t *testing.T) {
	dir := t.TempDir()
	argvFile, envFile := filepath.Join(dir, "argv"), filepath.Join(dir, "env")
	exe := filepath.Join(dir, "hev")
	os.WriteFile(exe, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+argvFile+"'\nenv > '"+envFile+"'\ncat >/dev/null\nprintf '{\"message\":\"ok\"}'\n"), 0700)
	old := hevExecutable
	hevExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { hevExecutable = old })
	t.Setenv("HEV_ORCHESTRATOR", "fleet")
	t.Setenv("HEV_REQUESTED_BY", "local:hev")
	t.Setenv("SSH_ORIGINAL_COMMAND", "rm -rf /")
	r := runDispatchGrant(context.Background(), "alice1", dispatch.Request{Action: "stop", Name: "run-a"})
	if r.Message != "ok" {
		t.Fatal(r)
	}
	argv, _ := os.ReadFile(argvFile)
	if string(argv) != "dispatch\nrpc\n--node\nalice1\n" {
		t.Fatalf("argv %q", argv)
	}
	env, _ := os.ReadFile(envFile)
	for _, line := range strings.Split(string(env), "\n") {
		if strings.HasPrefix(line, "HEV_ORCHESTRATOR=") || strings.HasPrefix(line, "HEV_REQUESTED_BY=") || (strings.HasPrefix(line, "SSH_ORIGINAL_COMMAND=") && line != "SSH_ORIGINAL_COMMAND=hev dispatch rpc") {
			t.Fatalf("leaked %q", line)
		}
	}
	if !strings.Contains(string(env), "SSH_ORIGINAL_COMMAND=hev dispatch rpc\n") {
		t.Fatal("forced-command check input missing")
	}
	if r := runDispatchGrant(context.Background(), "alice1; rm -rf /", dispatch.Request{}); r.Error == "" {
		t.Fatal("unsafe grant id ran")
	}
}
