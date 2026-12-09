package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuleRecipeBounds(t *testing.T) {
	for _, data := range []string{"", `size="small"`, "size=\"large\"\nidle_timeout=\"30m\"\nnetwork=\"none\"\nwarm_cmd=\"go test -c ./...\""} {
		r, e := Parse([]byte(data))
		if e != nil {
			t.Fatalf("valid recipe: %v", e)
		}
		cpu, ram := r.Resources()
		if cpu > 8 || ram > 16384 {
			t.Fatal("resource ceiling")
		}
	}
	for _, data := range []string{`size="huge"`, `size=""`, `idle_timeout="-1s"`, `idle_timeout="0s"`, `idle_timeout="30m1s"`, `idle_timeout="invalid"`, `network="host"`, `token="secret"`, `size=42`, `[extra]`} {
		if _, e := Parse([]byte(data)); e == nil {
			t.Errorf("accepted invalid recipe %s", data)
		}
	}
	for _, repo := range []string{"owner/repo", "owner-name/repo.name"} {
		if _, e := RepoKey(repo); e != nil {
			t.Fatal(e)
		}
	}
	for _, repo := range []string{"../repo", "owner/..", "/absolute", "owner/a/b", "owner\\repo", "owner/repo\n", "repo", "owner/"} {
		if _, e := RepoKey(repo); e == nil {
			t.Errorf("accepted unsafe repo %q", repo)
		}
	}
	a, _ := RepoKey("owner-name/repo")
	b, _ := RepoKey("owner/name-repo")
	if a == b {
		t.Fatal("distinct repositories share a snapshot slot")
	}
	r, e := LoadRecipe(t.TempDir())
	if e != nil || r != Defaults() {
		t.Fatal("missing recipe must use defaults")
	}
}
func TestRuleAtomicPublishAndFallback(t *testing.T) {
	s := Store{t.TempDir()}
	m := Manifest{Profile: "default", Size: "standard"}
	capture := func(p string) error { return os.WriteFile(filepath.Join(p, "state"), []byte("complete"), 0600) }
	base, e := s.Publish(m, capture)
	if e != nil {
		t.Fatal(e)
	}
	p, e := s.Resolve("owner/repo", "main", "default")
	if e != nil || p != base {
		t.Fatal("missing warm must use base", e)
	}
	m.Repo = "owner/repo"
	m.Base = "main"
	first, e := s.Publish(m, capture)
	if e != nil {
		t.Fatal(e)
	}
	_, e = s.Publish(m, func(p string) error {
		resolved, e := s.Resolve(m.Repo, m.Base, m.Profile)
		if e != nil || resolved != first {
			t.Fatal("partial capture visible")
		}
		return errors.New("capture failed")
	})
	if e == nil {
		t.Fatal("failed capture accepted")
	}
	if p, e = s.Resolve(m.Repo, m.Base, m.Profile); e != nil || p != first {
		t.Fatal("failed capture replaced current")
	}
	second, e := s.Publish(m, capture)
	if e != nil {
		t.Fatal(e)
	}
	if p, e = s.Resolve(m.Repo, m.Base, m.Profile); e != nil || p != second || second == first {
		t.Fatal("successful capture not published")
	}
	slot, _ := s.slot(m.Repo, m.Base, m.Profile)
	os.Remove(filepath.Join(slot, "current"))
	os.Symlink("../../outside", filepath.Join(slot, "current"))
	if _, e = s.Resolve(m.Repo, m.Base, m.Profile); e == nil {
		t.Fatal("unsafe warm pointer silently fell back")
	}
}
func TestRuleSecretAndPathRedaction(t *testing.T) {
	secret := "opaque-secret-123"
	raw := "OPENAI_API_KEY=sk-abcdefghijklmnopqrst /home/operator/.ssh/id_ed25519 ghp_abcdefghijklmnopqrst C:\\Users\\adam\\secret " + secret
	clean := Redact(raw, secret)
	for _, bad := range []string{"sk-abcdefghijklmnopqrst", "ghp_abcdefghijklmnopqrst", "/home/operator", "C:\\Users", secret} {
		if strings.Contains(clean, bad) {
			t.Errorf("leaked %q: %s", bad, clean)
		}
	}
	if got := Redact("bounded-task complete"); got != "bounded-task complete" {
		t.Fatal("ordinary output changed")
	}
	var b bytes.Buffer
	o := Output{Writer: &b, Values: []string{secret}}
	o.Write([]byte("safe " + secret[:5]))
	o.Write([]byte(secret[5:] + "\n"))
	o.Flush()
	if strings.Contains(b.String(), secret) || !strings.Contains(b.String(), "safe") {
		t.Fatal("chunk split redaction failed")
	}
	s := Store{t.TempDir()}
	_, e := s.Publish(Manifest{Profile: "default", Size: "standard"}, func(p string) error { return nil })
	if e != nil {
		t.Fatal(e)
	}
	inv, e := s.List()
	if e != nil {
		t.Fatal(e)
	}
	encoded, _ := json.Marshal(inv)
	if strings.Contains(string(encoded), s.Dir) || strings.Contains(string(encoded), "/home/") {
		t.Fatal("inventory leaked storage path")
	}
}
