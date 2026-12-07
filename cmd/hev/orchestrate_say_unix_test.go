//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
)

const (
	sayListener = "secret-token-0123456789abcdefghijklmnop"
	sayOwner    = "hevo_OOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOO"
	sayGrant    = "hevg_GGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGGG"
)

type saySeen struct {
	Body       map[string]any
	Owner, Key string
}

// sayFixture is a remote orchestrator host buildbox behind a fake hevd that
// accepts only the listener token plus the current owner key (*valid) and
// refuses a grant on an orchestrator, and a fake ssh that records its use.
// endpoint is the [peers.hosts.buildbox] body; transport the dispatch.toml
// setting.
func sayFixture(t *testing.T, transport string) (run func(endpoint string, args ...string) (string, error), seen *[]saySeen, valid *string, sshRan func() bool) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HEV_WORKSPACE", "")
	t.Setenv("HEV_ORCHESTRATOR", "")
	cfgPath := filepath.Join(home, "config.toml")
	t.Setenv("HEV_CONFIG", cfgPath)
	disp := filepath.Join(home, "dispatch.toml")
	body := "[hosts.buildbox]\nssh = 'buildbox'\ncap = 2\n"
	if transport != "" {
		body += "transport = '" + transport + "'\n"
	}
	if err := os.WriteFile(disp, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_DISPATCH_CONFIG", disp)

	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-called")
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\n: > '"+marker+"'\ncat >/dev/null\nprintf '{\"steer_id\":\"via-ssh\"}\\n'\n"), 0700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	sshRan = func() bool { _, err := os.Stat(marker); return err == nil }

	seen = &[]saySeen{}
	valid = new(string)
	*valid = sayOwner
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		*seen = append(*seen, saySeen{Body: b, Owner: r.Header.Get(dispatch.HEVDOwnerHeader), Key: r.Header.Get(dispatch.HEVDIdempotencyHeader)})
		switch {
		case r.Header.Get("Authorization") != "Bearer "+sayListener:
			w.WriteHeader(http.StatusUnauthorized)
		case r.Header.Get(dispatch.HEVDGrantHeader) != "":
			w.WriteHeader(http.StatusForbidden)
		case r.Header.Get(dispatch.HEVDOwnerHeader) == "":
			w.WriteHeader(http.StatusForbidden)
		case r.Header.Get(dispatch.HEVDOwnerHeader) != *valid:
			w.WriteHeader(http.StatusUnauthorized)
		default:
			_ = json.NewEncoder(w).Encode(dispatch.Response{SteerID: "s-remote"})
			return
		}
		_, _ = w.Write([]byte(`{"error":"refused"}`))
	}))
	t.Cleanup(srv.Close)

	run = func(endpoint string, args ...string) (string, error) {
		if err := os.WriteFile(cfgPath, []byte("[peers.hosts.buildbox]\nurl = \""+srv.URL+"\"\ntoken = \""+sayListener+"\"\n"+endpoint), 0600); err != nil {
			t.Fatal(err)
		}
		c := newOrchestrateCommand()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs(append([]string{"say"}, args...))
		err := c.Execute()
		return out.String(), err
	}
	return run, seen, valid, sshRan
}

func noSecrets(t *testing.T, s string) {
	t.Helper()
	for _, secret := range []string{sayOwner, "OOOOOOOO", sayGrant, "GGGGGGGG", sayListener} {
		if strings.Contains(s, secret) {
			t.Fatalf("credential leaked: %s", s)
		}
	}
}

// Rule (remote say, kept): with an owner key on buildbox's endpoint,
// `hev orchestrate say NAME MSG --host buildbox` queues the note on the
// remote orchestrator over hevd with the owner key, a fresh idempotency key
// and no ssh, under auto and under transport = "hevd".
func TestOrchestrateSayRemoteOverHEVD(t *testing.T) {
	for _, transport := range []string{"", "hevd"} {
		run, seen, _, sshRan := sayFixture(t, transport)
		out, err := run("owner = \""+sayOwner+"\"\n", "fleet", "check", "the", "train", "--host", "buildbox")
		if err != nil {
			t.Fatal(transport, err, out)
		}
		if !strings.Contains(out, "s-remote note queued for o-fleet on buildbox") {
			t.Fatalf("output %q", out)
		}
		if len(*seen) != 1 {
			t.Fatalf("hevd saw %d", len(*seen))
		}
		s := (*seen)[0]
		if s.Body["action"] != "say" || s.Body["name"] != "o-fleet" || s.Body["note"] != "check the train" || s.Owner != sayOwner || !hevdnet.ValidIdempotencyKey(s.Key) {
			t.Fatalf("request %+v", s)
		}
		if sshRan() {
			t.Fatal("ssh ran with an owner key configured")
		}
		noSecrets(t, out)
	}
}

// Rule (remote say, refused): a listener-only or grant-only endpoint never
// carries an orchestrator say over hevd: transport = "hevd" refuses it
// before any network call, naming the owner-key setup, and runs no ssh.
// Auto keeps the pre-owner-key behaviour: such a host uses ssh. A rotated or
// revoked owner key is refused by hevd and never falls back to ssh. No
// error carries a credential.
func TestOrchestrateSayRemoteRefusals(t *testing.T) {
	for _, endpoint := range []string{"", "grant = \"" + sayGrant + "\"\n"} {
		run, seen, _, sshRan := sayFixture(t, "hevd")
		out, err := run(endpoint, "fleet", "hi", "--host", "buildbox")
		if err == nil || !strings.Contains(err.Error(), "owner-key issue") || strings.Contains(err.Error(), "invalid run name") {
			t.Fatalf("hevd transport, endpoint %q: %v", endpoint, err)
		}
		if len(*seen) != 0 || sshRan() {
			t.Fatalf("refused say reached hevd (%d) or ssh (%v)", len(*seen), sshRan())
		}
		noSecrets(t, out+err.Error())

		run, seen, _, sshRan = sayFixture(t, "")
		out, err = run(endpoint, "fleet", "hi", "--host", "buildbox")
		if err != nil || !strings.Contains(out, "via-ssh note queued") || !sshRan() || len(*seen) != 0 {
			t.Fatalf("auto, endpoint %q: %v %q ssh=%v hevd=%d", endpoint, err, out, sshRan(), len(*seen))
		}
	}
	for _, transport := range []string{"", "hevd"} {
		run, seen, valid, sshRan := sayFixture(t, transport)
		*valid = "hevo_RRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRR" // rotated or revoked on the target
		out, err := run("owner = \""+sayOwner+"\"\n", "fleet", "hi", "--host", "buildbox")
		if err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("revoked owner key, transport %q: %v", transport, err)
		}
		if len(*seen) != 1 || sshRan() {
			t.Fatalf("revoked: hevd saw %d, ssh=%v", len(*seen), sshRan())
		}
		noSecrets(t, out+err.Error())
	}
}

// Rule (no silent fallback): when hevd with an owner key is down after the
// connection opened, the say is outcome unknown and ssh never runs.
func TestOrchestrateSayRemoteOutcomeUnknownNoSSH(t *testing.T) {
	_, _, _, sshRan := sayFixture(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	cfg := os.Getenv("HEV_CONFIG")
	if err := os.WriteFile(cfg, []byte("[peers.hosts.buildbox]\nurl = \""+srv.URL+"\"\ntoken = \""+sayListener+"\"\nowner = \""+sayOwner+"\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c := newOrchestrateCommand()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs([]string{"say", "fleet", "hi", "--host", "buildbox"})
	err := c.Execute()
	if err == nil || !dispatch.IsOutcomeUnknown(err) || !strings.Contains(err.Error(), "outcome unknown") {
		t.Fatalf("5xx: %v", err)
	}
	if sshRan() {
		t.Fatal("ssh ran after a hevd failure")
	}
	noSecrets(t, out.String()+err.Error())
}
