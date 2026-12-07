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

// sameAsOwnerSSH is what the unrestricted `hev dispatch rpc` (the owner's
// SSH key) does with a request (cmd/hev/dispatch.go), in process.
func sameAsOwnerSSH(_ context.Context, q dispatch.Request) dispatch.Response {
	r, err := dispatch.Handle(q)
	if err != nil {
		r.Error = err.Error()
	}
	return r
}

// Rule (owner, end to end): through the real handler, the real hashed owner
// key file and a real client, an owner key reaches the owner's own runs
// (which no grant can) over hevd with no ssh call; a grant is still refused
// on the owner's run and on an orchestrator; a revoked owner key is refused
// on its next use and the client does not fall back to ssh.
func TestOwnerEndToEnd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HEV_CONFIG", filepath.Join(home, ".hev", "config.toml"))
	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-called")
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\n: > '"+marker+"'\nexit 255\n"), 0700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	sshRan := func() bool { _, err := os.Stat(marker); return err == nil }

	store := nodes.Default()
	os.MkdirAll(store.Dir, 0700)
	b, _ := json.Marshal(nodes.Access{ID: "alice1", Name: "alice"})
	os.WriteFile(filepath.Join(store.Dir, "access-alice1.json"), b, 0600)
	grant, _, err := store.MintHEVD("alice")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := hevdnet.IssueOwnerKey("", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(hevdnet.OwnerKeysPath(""))
	if strings.Contains(string(raw), owner) || !strings.Contains(string(raw), hevdnet.OwnerTokenHash(owner)) {
		t.Fatal("owner key stored in clear or not at all")
	}
	if st, _ := os.Stat(hevdnet.OwnerKeysPath("")); st.Mode().Perm() != 0o600 {
		t.Fatalf("owner key file mode %v", st.Mode().Perm())
	}
	dir := filepath.Join(dispatch.Root(), "owners-run")
	os.MkdirAll(dir, 0700)
	dispatch.WriteJSON(filepath.Join(dir, "result.json"), dispatch.Result{})
	dispatch.WriteJSON(filepath.Join(dir, "meta.json"), dispatch.Meta{Order: dispatch.Order{Name: "owners-run"}, Sender: "local:hev", RequestedBy: "local:hev"})

	oldG, oldO := dispatchGrantRunner, dispatchOwnerRunner
	dispatchGrantRunner, dispatchOwnerRunner = sameAsForcedCommand, sameAsOwnerSSH
	t.Cleanup(func() { dispatchGrantRunner, dispatchOwnerRunner = oldG, oldO })
	srv := httptest.NewServer(New().Handler(testListener))
	t.Cleanup(srv.Close)

	// Refused: a grant-only endpoint on the owner's run and an orchestrator.
	if _, err := hevdnet.SetHost("", "buildbox", hevdnet.Endpoint{URL: srv.URL, Token: testListener, Grant: grant}); err != nil {
		t.Fatal(err)
	}
	h := dispatch.Host{SSH: "buildbox", Transport: dispatch.TransportHEVD}
	for _, q := range []dispatch.Request{{Action: "say", Name: "owners-run", Note: "x"}, {Action: "close", Name: "owners-run", Note: "x"}} {
		if _, err := dispatch.RPC(context.Background(), h, q); err == nil || !(strings.Contains(err.Error(), "permission denied") || strings.Contains(err.Error(), "invalid run name")) {
			t.Fatalf("grant %s %s: %v", q.Action, q.Name, err)
		}
	}
	// Refused before any network call: an owner-only action, or any action
	// on an orchestrator, with no owner key.
	for _, q := range []dispatch.Request{{Action: "rework", Name: "owners-run", Note: "x"}, {Action: "stop", Name: "o-fleet"}, {Action: "say", Name: "o-fleet", Note: "x"}} {
		if _, err := dispatch.RPC(context.Background(), h, q); err == nil || !strings.Contains(err.Error(), "owner key") {
			t.Fatalf("%s %s without an owner key: %v", q.Action, q.Name, err)
		}
	}

	// Kept: the owner key on the owner's run.
	if _, err := hevdnet.SetHost("", "buildbox", hevdnet.Endpoint{Owner: owner}); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatch.RPC(context.Background(), h, dispatch.Request{Action: "close", Name: "owners-run", Note: "closed by the owner"}); err != nil {
		t.Fatal("owner close:", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "result.json")); !strings.Contains(string(b), "closed by the owner") {
		t.Fatalf("owner close not recorded: %s", b)
	}
	// Revoked: refused on next use, with no ssh.
	if err := hevdnet.RevokeOwnerKey("", "laptop"); err != nil {
		t.Fatal(err)
	}
	h.Transport = dispatch.TransportAuto
	_, err = dispatch.RPC(context.Background(), h, dispatch.Request{Action: "say", Name: "owners-run", Note: "after revoke"})
	if err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), owner) {
		t.Fatal("revoked owner key:", err)
	}
	if sshRan() {
		t.Fatal("ssh ran for a hevd owner host")
	}
}

// Rule: hevd runs owner requests as the fixed unrestricted argv `hev
// [--workspace=NAME] dispatch rpc` with no caller identity inherited from
// hevd's environment (HEV_ORCHESTRATOR, HEV_REQUESTED_BY, PEERS_FROM, TMUX,
// SSH_ORIGINAL_COMMAND). No shell.
func TestOwnerRunnerIsTheOwnerCommand(t *testing.T) {
	dir := t.TempDir()
	argvFile, envFile := filepath.Join(dir, "argv"), filepath.Join(dir, "env")
	exe := filepath.Join(dir, "hev")
	os.WriteFile(exe, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+argvFile+"'\nenv > '"+envFile+"'\ncat >/dev/null\nprintf '{\"message\":\"ok\"}'\n"), 0700)
	old := hevExecutable
	hevExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { hevExecutable = old })
	for k, v := range map[string]string{"HEV_ORCHESTRATOR": "fleet", "HEV_REQUESTED_BY": "local:hev", "PEERS_FROM": "x/y", "TMUX": "/tmp/s,1,0", "TMUX_PANE": "%1", "SSH_ORIGINAL_COMMAND": "rm -rf /"} {
		t.Setenv(k, v)
	}
	r := runDispatchRPC(context.Background(), dispatch.Request{Action: "start", Name: "run-a", Meta: dispatch.Meta{WorkspaceName: "acme"}})
	if r.Message != "ok" {
		t.Fatal(r)
	}
	argv, _ := os.ReadFile(argvFile)
	if string(argv) != "--workspace=acme\ndispatch\nrpc\n" {
		t.Fatalf("argv %q", argv)
	}
	env, _ := os.ReadFile(envFile)
	for _, line := range strings.Split(string(env), "\n") {
		for _, k := range []string{"HEV_ORCHESTRATOR=", "HEV_REQUESTED_BY=", "PEERS_FROM=", "TMUX=", "TMUX_PANE=", "SSH_ORIGINAL_COMMAND="} {
			if strings.HasPrefix(line, k) {
				t.Fatalf("leaked %q", line)
			}
		}
	}
	if r := runDispatchRPC(context.Background(), dispatch.Request{Action: "stop", Name: "run-a", WorkspaceName: "a;b"}); r.Error == "" {
		t.Fatal("unsafe workspace ran")
	}
}
