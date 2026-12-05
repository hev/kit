package hevdnet

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const tok = "listener-token-0123456789abcdefghijkl"
const grant = "hevg_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

// Rule: `hev peers hosts set` writes a 0600 per-host file that Lookup
// reads; fields can be set separately; a host defined inline and in a file,
// a malformed field and an unsafe name are refused; listing never shows a
// secret.
func TestHostFilesSetLookupList(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.toml")
	t.Setenv("HEV_CONFIG", cfg)
	if _, err := SetHost("", "oven", Endpoint{URL: "http://oven:7790"}); err == nil {
		t.Fatal("endpoint without token accepted")
	}
	if _, err := SetHost("", "oven", Endpoint{URL: "http://oven:7790", Token: tok}); err != nil {
		t.Fatal(err)
	}
	if _, err := SetHost("", "oven", Endpoint{Grant: grant}); err != nil {
		t.Fatal(err)
	}
	ep, ok, err := Lookup("oven")
	if err != nil || !ok || ep.URL != "http://oven:7790" || ep.Token != tok || ep.Grant != grant {
		t.Fatal(ep, ok, err)
	}
	if runtime.GOOS != "windows" {
		st, _ := os.Stat(filepath.Join(HostsDir(""), "oven.toml"))
		if st.Mode().Perm() != 0o600 {
			t.Fatal(st.Mode())
		}
	}
	for _, bad := range []struct {
		name string
		ep   Endpoint
	}{{"../x", Endpoint{URL: "http://x", Token: tok}}, {"a b", Endpoint{URL: "http://x", Token: tok}}, {"oven", Endpoint{Grant: "hevg_short"}}, {"oven", Endpoint{URL: "http://u:p@x"}}, {"oven", Endpoint{Token: "short"}}} {
		if _, err := SetHost("", bad.name, bad.ep); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	hosts, err := ListHosts("")
	if err != nil || len(hosts) != 1 || !hosts[0].Grant || hosts[0].Source != "file" {
		t.Fatal(hosts, err)
	}
	if s := strings.Join([]string{hosts[0].Name, hosts[0].URL, hosts[0].Error}, " "); strings.Contains(s, tok) || strings.Contains(s, grant) {
		t.Fatal("listing leaks a secret")
	}
	// Inline and file for one host: refused, never a choice.
	os.WriteFile(cfg, []byte("[peers.hosts.oven]\nurl = \"http://other:1\"\ntoken = \""+tok+"\"\n"), 0600)
	if _, _, err := Lookup("oven"); err == nil || strings.Contains(err.Error(), tok) {
		t.Fatal("duplicate endpoint accepted", err)
	}
	if _, err := SetHost("", "oven", Endpoint{URL: "http://x"}); err == nil {
		t.Fatal("set over an inline endpoint")
	}
	os.WriteFile(cfg, nil, 0600)
	if err := RemoveHost("", "oven"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := Lookup("oven"); ok || err != nil {
		t.Fatal(ok, err)
	}
}

// Rule: an unreadable, unknown-keyed or world-readable host file is a
// configuration error that names no secret.
func TestHostFilesInvalidRefuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits")
	}
	dir := t.TempDir()
	t.Setenv("HEV_CONFIG", filepath.Join(dir, "config.toml"))
	hd := HostsDir("")
	os.MkdirAll(hd, 0700)
	for name, c := range map[string]struct {
		body string
		mode os.FileMode
	}{
		"open":    {"url = \"http://x\"\ntoken = \"" + tok + "\"\n", 0o644},
		"unknown": {"url = \"http://x\"\ntoken = \"" + tok + "\"\nextra = 1\n", 0o600},
		"broken":  {"url = \"http://x\ntoken = \"" + tok + "\"\n", 0o600},
	} {
		p := filepath.Join(hd, name+".toml")
		os.WriteFile(p, []byte(c.body), c.mode)
		os.Chmod(p, c.mode)
		_, _, err := Lookup(name)
		if err == nil || strings.Contains(err.Error(), tok) {
			t.Fatal(name, err)
		}
		os.Remove(p)
	}
}

// Rule: idempotency keys are 128 random bits in one fixed shape.
func TestIdempotencyKeys(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		k := NewIdempotencyKey()
		if !ValidIdempotencyKey(k) || seen[k] {
			t.Fatal(k)
		}
		seen[k] = true
	}
	for _, bad := range []string{"", "ik_", "ik_0123", "ik_" + strings.Repeat("A", 32), "ik_" + strings.Repeat("0", 33), "x" + NewIdempotencyKey()} {
		if ValidIdempotencyKey(bad) {
			t.Fatal(bad)
		}
	}
}
