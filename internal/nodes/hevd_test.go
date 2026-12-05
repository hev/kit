package nodes

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Rule: a grant's hevd credential authenticates as exactly that grant, is
// stored only as a hash, is replaced by a new one, and ends with the grant.
func TestHEVDCredential(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	for _, a := range []Access{{ID: "a1", Name: "alice", Allow: []string{"repos"}}, {ID: "b1", Name: "bob"}} {
		b, _ := json.Marshal(a)
		os.WriteFile(filepath.Join(s.Dir, "access-"+a.ID+".json"), b, 0600)
	}
	if _, _, err := s.MintHEVD("nobody"); err == nil {
		t.Fatal("minted for an unknown grant")
	}
	tok, _, err := s.MintHEVD("alice")
	if err != nil || !ValidHEVDToken(tok) {
		t.Fatal(tok != "", err)
	}
	a, err := s.GrantHEVD(tok)
	if err != nil || a.Name != "alice" || a.ID != "a1" || !a.Allows("repos") {
		t.Fatal(a, err)
	}
	raw, _ := os.ReadFile(filepath.Join(s.Dir, "access-a1.json"))
	if strings.Contains(string(raw), tok) {
		t.Fatal("credential stored in clear")
	}
	for _, bad := range []string{"", tok + "x", strings.Replace(tok, "hevg_", "hevx_", 1), "hevg_" + strings.Repeat("A", 43)} {
		if _, err := s.GrantHEVD(bad); err == nil {
			t.Fatalf("%q authenticated", bad)
		}
	}
	// Rotation retires the old credential.
	tok2, _, _ := s.MintHEVD("alice")
	if _, err := s.GrantHEVD(tok); err == nil {
		t.Fatal("rotated credential still works")
	}
	if a, err := s.GrantHEVD(tok2); err != nil || a.Name != "alice" {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(s.Dir, "access-a1.json"))
	if _, err := s.GrantHEVD(tok2); err == nil {
		t.Fatal("revoked grant's credential still works")
	}
}
