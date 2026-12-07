package hevdnet

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Rule (owner key store): issue returns a well-formed key once and keeps
// only its SHA-256 in a 0600 file; the key authenticates as its label;
// rotate and revoke make the old key fail on its next check; a duplicate
// issue, an unknown rotate or revoke, a bad label, a malformed token and a
// store past the cap are refused; no error or listing carries a key or hash.
func TestOwnerKeyLifecycle(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.toml")
	tok, err := IssueOwnerKey(cfg, "laptop")
	if err != nil || !ValidOwnerToken(tok) {
		t.Fatal(tok != "", err)
	}
	p := OwnerKeysPath(cfg)
	raw, _ := os.ReadFile(p)
	if strings.Contains(string(raw), tok) || strings.Contains(string(raw), strings.TrimPrefix(tok, OwnerTokenPrefix)) || !strings.Contains(string(raw), OwnerTokenHash(tok)) {
		t.Fatal("key stored in clear or hash missing")
	}
	if st, _ := os.Stat(p); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	if k, err := AuthenticateOwner(cfg, tok); err != nil || k.Label != "laptop" {
		t.Fatal(k, err)
	}
	var errs []string
	collect := func(err error) {
		if err == nil {
			t.Fatal("refusal accepted")
		}
		errs = append(errs, err.Error())
	}
	_, err = IssueOwnerKey(cfg, "laptop")
	collect(err)
	_, err = RotateOwnerKey(cfg, "nobody")
	collect(err)
	collect(RevokeOwnerKey(cfg, "nobody"))
	for _, bad := range []string{"../x", "", "a b"} {
		_, err = IssueOwnerKey(cfg, bad)
		collect(err)
	}
	for _, bad := range []string{"", "hevo_short", "hevg_" + strings.Repeat("A", 43), "hevo_" + strings.Repeat("A", 43), tok + "x"} {
		_, err = AuthenticateOwner(cfg, bad)
		collect(err)
	}
	// Rotate: old refused, new kept.
	next, err := RotateOwnerKey(cfg, "laptop")
	if err != nil || next == tok {
		t.Fatal(err)
	}
	_, err = AuthenticateOwner(cfg, tok)
	collect(err)
	if _, err := AuthenticateOwner(cfg, next); err != nil {
		t.Fatal("rotated key refused:", err)
	}
	// Revoke: refused.
	other, _ := IssueOwnerKey(cfg, "mini")
	if err := RevokeOwnerKey(cfg, "laptop"); err != nil {
		t.Fatal(err)
	}
	_, err = AuthenticateOwner(cfg, next)
	collect(err)
	if k, err := AuthenticateOwner(cfg, other); err != nil || k.Label != "mini" {
		t.Fatal("revoking one key revoked another", err)
	}
	list, err := ListOwnerKeys(cfg)
	if err != nil || len(list) != 1 || list[0].Label != "mini" {
		t.Fatal(list, err)
	}
	// Cap.
	for i := len(list); i < MaxOwnerKeys; i++ {
		if _, err := IssueOwnerKey(cfg, "host"+string(rune('a'+i%26))+string(rune('a'+i/26))); err != nil {
			t.Fatal(i, err)
		}
	}
	_, err = IssueOwnerKey(cfg, "onemore")
	collect(err)
	raw, _ = os.ReadFile(p)
	for _, e := range errs {
		for _, secret := range []string{tok, next, other, OwnerTokenHash(tok), OwnerTokenHash(next), OwnerTokenHash(other)} {
			if strings.Contains(e, secret) {
				t.Fatal("error carries a key or hash:", e)
			}
		}
	}
}

// Rule: a key file other users can read authenticates nothing and is not
// silently rewritten.
func TestOwnerKeyFileMustBePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions")
	}
	cfg := filepath.Join(t.TempDir(), "config.toml")
	tok, err := IssueOwnerKey(cfg, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(OwnerKeysPath(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := AuthenticateOwner(cfg, tok); err == nil {
		t.Fatal("group-readable key file authenticated")
	}
	if _, err := IssueOwnerKey(cfg, "mini"); err == nil {
		t.Fatal("wrote to a group-readable key file")
	}
}

// Rule (caller side): an endpoint's owner key must be well formed; set and
// clear keep the other fields; ls reports only that an owner key exists.
func TestEndpointOwnerKey(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("HEV_CONFIG", cfg)
	owner := OwnerTokenPrefix + strings.Repeat("A", 43)
	if _, err := SetHost("", "oven", Endpoint{URL: "http://oven:7790", Token: tok, Grant: grant, Owner: "hevo_short"}); err == nil {
		t.Fatal("malformed owner key accepted")
	}
	if _, err := SetHost("", "oven", Endpoint{URL: "http://oven:7790", Token: tok, Grant: grant, Owner: owner}); err != nil {
		t.Fatal(err)
	}
	ep, ok, err := Lookup("oven")
	if err != nil || !ok || ep.Owner != owner || ep.Grant != grant {
		t.Fatal(ep, err)
	}
	hosts, err := ListHosts("")
	if err != nil || len(hosts) != 1 || !hosts[0].Owner || !hosts[0].Grant {
		t.Fatal(hosts, err)
	}
	if _, err := UpdateHost("", "oven", Endpoint{Owner: owner}, true); err == nil {
		t.Fatal("set and clear together accepted")
	}
	if _, err := UpdateHost("", "oven", Endpoint{}, true); err != nil {
		t.Fatal(err)
	}
	ep, _, _ = Lookup("oven")
	if ep.Owner != "" || ep.Grant != grant || ep.Token != tok {
		t.Fatal("clear-owner dropped other fields or kept the owner key")
	}
	raw, _ := os.ReadFile(filepath.Join(HostsDir(""), "oven.toml"))
	if strings.Contains(string(raw), "owner") {
		t.Fatal("cleared owner key still in file")
	}
}
