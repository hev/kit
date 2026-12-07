package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
)

// Rule: `hev peers owner-key` writes a new key only to a pipe or a new 0600
// file, keeps only its hash, and never prints a key or hash in any other
// output, listing or error; rotate and revoke take effect at once. The
// caller's `hev peers hosts set --owner-file -` stores it without echoing
// it, `check` proves it over hevd, and `--clear-owner` drops it.
func TestPeersOwnerKeyNeverPrintsSecrets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("HEV_CONFIG", filepath.Join(dir, ".hev", "config.toml"))
	exec := func(owner bool, stdin string, args ...string) (string, string, error) {
		c := newPeersHostsCommand()
		if owner {
			c = newPeersOwnerKeyCommand()
		}
		var out, errout bytes.Buffer
		c.SetArgs(args)
		c.SetIn(strings.NewReader(stdin))
		c.SetOut(&out)
		c.SetErr(&errout)
		err := c.Execute()
		if err != nil {
			errout.WriteString(err.Error())
		}
		return out.String(), errout.String(), err
	}
	// Refused: no destination; an existing file is never overwritten.
	if _, _, err := exec(true, "", "issue", "laptop"); err == nil {
		t.Fatal("issue without --out")
	}
	existing := filepath.Join(dir, "exists")
	os.WriteFile(existing, []byte("keep"), 0600)
	if _, e, err := exec(true, "", "issue", "laptop", "--out", existing); err == nil || strings.Contains(e, dir) {
		t.Fatal("overwrote a file or named its path:", e)
	}
	if b, _ := os.ReadFile(existing); string(b) != "keep" {
		t.Fatal("existing file changed")
	}
	if keys, _ := hevdnet.ListOwnerKeys(""); len(keys) != 0 {
		t.Fatal("a refused destination minted a key")
	}
	// Kept: issue to a pipe (stdout here is a buffer) and to a new file.
	out, e, err := exec(true, "", "issue", "laptop", "--out", "-")
	key := strings.TrimSpace(out)
	if err != nil || !hevdnet.ValidOwnerToken(key) || strings.Contains(e, key) {
		t.Fatal(out != "", e, err)
	}
	keyFile := filepath.Join(dir, "mini.key")
	if _, e, err := exec(true, "", "issue", "mini", "--out", keyFile); err != nil || strings.Contains(e, "hevo_") {
		t.Fatal(e, err)
	}
	if st, err := os.Stat(keyFile); err != nil || (st.Mode().Perm()&0o077 != 0) {
		t.Fatal("key file mode", err)
	}
	miniKey := strings.TrimSpace(func() string { b, _ := os.ReadFile(keyFile); return string(b) }())
	secrets := []string{key, miniKey, hevdnet.OwnerTokenHash(key), hevdnet.OwnerTokenHash(miniKey)}
	leaks := func(where string, s ...string) {
		for _, v := range s {
			for _, secret := range secrets {
				if strings.Contains(v, secret) {
					t.Fatalf("%s printed a key or hash: %s", where, v)
				}
			}
		}
	}
	for _, args := range [][]string{{"ls"}, {"ls", "--json"}, {"issue", "laptop", "--out", "-"}, {"rotate", "nobody", "--out", "-"}, {"revoke", "nobody"}} {
		o, e, _ := exec(true, "", args...)
		leaks(strings.Join(args, " "), o, e)
	}
	if o, _, _ := exec(true, "", "ls"); !strings.Contains(o, "laptop") || !strings.Contains(o, "mini") {
		t.Fatal(o)
	}
	// Reachable as `hev peers owner-key`.
	{
		c := newPeersCommand(true)
		var o bytes.Buffer
		c.SetArgs([]string{"owner-key", "ls"})
		c.SetOut(&o)
		c.SetErr(&o)
		if err := c.Execute(); err != nil || !strings.Contains(o.String(), "laptop") {
			t.Fatal("hev peers owner-key ls:", o.String(), err)
		}
	}

	// The caller side, against a hevd stand-in that authenticates the owner
	// key with this host's real key file (the handler is tested in peers).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer listener-token-0123456789abcdefghijkl" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if o := r.Header.Get(dispatch.HEVDOwnerHeader); o != "" {
			if _, err := hevdnet.AuthenticateOwner("", o); err != nil {
				http.Error(w, `{"error":"owner key unknown or revoked"}`, http.StatusUnauthorized)
				return
			}
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	tokFile := filepath.Join(dir, "tok")
	os.WriteFile(tokFile, []byte("listener-token-0123456789abcdefghijkl\n"), 0600)
	steps := [][]string{
		{"", "set", "oven", "--url", srv.URL, "--token-file", tokFile},
		{key + "\n", "set", "oven", "--owner-file", "-"},
		{"", "ls"},
		{"", "ls", "--json"},
		{"", "check", "oven"},
		{"not a key\n", "set", "oven", "--owner-file", "-"},
		{"", "set", "oven", "--owner-file", "-", "--grant-file", "-"},
	}
	for _, s := range steps {
		o, e, _ := exec(false, s[0], s[1:]...)
		leaks(strings.Join(s[1:], " "), o, e)
	}
	if o, _, err := exec(false, "", "ls"); err != nil || !strings.Contains(o, "owner") {
		t.Fatal(o, err)
	}
	if o, _, err := exec(false, "", "check", "oven"); err != nil || !strings.Contains(o, "owner ok") {
		t.Fatal("check with a valid owner key:", o, err)
	}
	// Rotate: the caller's stored key fails check at once.
	if _, _, err := exec(true, "", "rotate", "laptop", "--out", "-"); err != nil {
		t.Fatal(err)
	}
	if o, e, err := exec(false, "", "check", "oven"); err == nil || !strings.Contains(o, "owner FAIL") {
		t.Fatal("check after rotate:", o, e)
	}
	if _, _, err := exec(true, "", "revoke", "mini"); err != nil {
		t.Fatal(err)
	}
	if k, _ := hevdnet.ListOwnerKeys(""); len(k) != 1 || k[0].Label != "laptop" {
		t.Fatal(k)
	}
	if _, _, err := exec(false, "", "set", "oven", "--clear-owner"); err != nil {
		t.Fatal(err)
	}
	if o, _, _ := exec(false, "", "check", "oven"); !strings.Contains(o, "owner none") {
		t.Fatal("cleared owner still checked:", o)
	}
}
