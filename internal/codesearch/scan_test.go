package codesearch

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func repo(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for _, a := range [][]string{{"init", "-b", "main"}, {"config", "user.name", "Synthetic"}, {"config", "user.email", "synthetic@example.invalid"}} {
		runGit(t, d, a...)
	}
	return d
}
func runGit(t *testing.T, d string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10e9)
	defer cancel()
	if e := exec.CommandContext(ctx, "git", append([]string{"-C", d}, args...)...).Run(); e != nil {
		t.Fatal(e)
	}
}
func put(t *testing.T, d, p, s string) {
	t.Helper()
	if e := os.WriteFile(filepath.Join(d, p), []byte(s), 0600); e != nil {
		t.Fatal(e)
	}
}
func TestSnapshotKeepsEligibleEditsAndRefusesIneligibleBytes(t *testing.T) {
	d := repo(t)
	put(t, d, "code.go", "package fixture\n")
	put(t, d, "deleted.go", "old\n")
	put(t, d, ".gitignore", "ignored.go\n")
	runGit(t, d, "add", ".")
	runGit(t, d, "commit", "-m", "synthetic")
	put(t, d, "code.go", "package fixture // dirty\n")
	os.Remove(filepath.Join(d, "deleted.go"))
	put(t, d, "new.go", "explicit\n")
	put(t, d, "other.go", "not eligible\n")
	put(t, d, "ignored.go", "ignored\n")
	put(t, d, ".env", "SECRET=fixture\n")
	put(t, d, "binary.go", "a\x00b")
	files, e := Scan(context.Background(), d, []string{"new.go", "ignored.go", ".env", "binary.go"})
	if e != nil {
		t.Fatal(e)
	}
	got := map[string]string{}
	for _, f := range files {
		got[f.Path] = f.Content
		if f.SHA256 != digest([]byte(f.Content)) {
			t.Fatal("hash mismatch")
		}
	}
	if got["code.go"] != "package fixture // dirty\n" || got["new.go"] != "explicit\n" {
		t.Fatalf("eligible bytes absent: %v", got)
	}
	for _, p := range []string{"deleted.go", "other.go", "ignored.go", ".env", "binary.go"} {
		if _, ok := got[p]; ok {
			t.Errorf("ineligible path retained: %s", p)
		}
	}
	_, c, e := Discover(context.Background(), d)
	if e != nil || !c.Dirty || c.Branch != "main" || c.Detached {
		t.Fatalf("context: %+v %v", c, e)
	}
}
func TestSafePathRequiresRelativeCleanNonSecretPaths(t *testing.T) {
	for _, p := range []string{"../outside", "/absolute", "a/../b", ".env", "a/secrets/x", "x.key", "a\\b"} {
		if safePath(p) {
			t.Errorf("accepted %s", p)
		}
	}
	for _, p := range []string{"src/main.go", "README.md"} {
		if !safePath(p) {
			t.Errorf("refused %s", p)
		}
	}
}

func TestSnapshotRefusesSecretContentAndLinksButKeepsSameContentPaths(t *testing.T) {
	d := repo(t)
	put(t, d, "one.go", "same\n")
	put(t, d, "two.go", "same\n")
	put(t, d, "credential.txt", "token = \"ghp_abcdefghijklmnopqrstuvwxyz1234567890\"\n")
	put(t, d, "large.go", string(make([]byte, MaxFileBytes+1)))
	if e := os.Symlink("one.go", filepath.Join(d, "link.go")); e != nil {
		t.Fatal(e)
	}
	runGit(t, d, "add", ".")
	runGit(t, d, "commit", "-m", "synthetic")
	files, e := Scan(context.Background(), d, nil)
	if e != nil {
		t.Fatal(e)
	}
	if len(files) != 2 || files[0].SHA256 != files[1].SHA256 {
		t.Fatalf("must preserve two eligible refs, exclude secret/large/link: %v", len(files))
	}
	os.Remove(filepath.Join(d, "one.go"))
	files, e = Scan(context.Background(), d, nil)
	if e != nil || len(files) != 1 || files[0].Path != "two.go" {
		t.Fatal("deletion must retain identical surviving path")
	}
}
