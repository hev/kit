package codesearch

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

func TestGatewayExclusionsApplyToMetadataAndContents(t *testing.T) {
	for suffix := 'A'; suffix <= 'Z'; suffix++ {
		prefix := "xOx" + string(suffix) + "-"
		if !sensitive(prefix) || validID(prefix) || safePath("docs/"+prefix+".md") || validBranch("topic/"+prefix) {
			t.Fatal("an abbreviated mixed-case token prefix was accepted")
		}
	}
	for _, prefix := range []string{"OPS_", "WhSec_", "TPUF_", "HK_", "SK-", "HEV_", "HVL_"} {
		length := 16
		if prefix == "HEV_" || prefix == "HVL_" {
			length = 24
		}
		token := prefix + strings.Repeat("a", length)
		if !sensitive(token) || validID(token) || validRepo("owner/"+token) ||
			validBranch("feature/"+token) || safePath("docs/"+token+".md") {
			t.Fatal("a credential-like value was eligible in metadata or content")
		}
	}
	for _, text := range []string{
		"op://Synthetic/Demo/field", "read OP://Synthetic/Demo/field", "EYJtest.data.sig",
		"-----BEGIN CERTIFICATE-----", "-----BEGIN EC PRIVATE KEY-----",
		"https://reader:synthetic@example.invalid", "Bearer\t@value", "passwd\u00a0= 'synthetic'",
	} {
		if !sensitive(text) {
			t.Fatal("gateway-ineligible content was accepted")
		}
	}
	if validRepo("ops_" + strings.Repeat("a", 15) + "/repo") {
		t.Fatal("the repository separator hid a credential")
	}
	for _, ok := range []string{"setup_guide", "hev_dispatch", "operations", "sk-example", "xox-example", "agent-a"} {
		if sensitive(ok) || !validID(ok) || !validRepo("owner/"+ok) || !validBranch("feature/"+ok) || !safePath(ok+".md") {
			t.Fatal("ordinary identifiers became ineligible")
		}
	}
}

func TestCandidateDistinguishesExclusionFromIncompleteRead(t *testing.T) {
	root := t.TempDir()
	put(t, root, "file", "initial")
	dir, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	info, err := dir.Lstat("file")
	if err != nil {
		t.Fatal(err)
	}
	item := candidate{path: "file", info: info}
	if b, eligible, err := readCandidate(dir, item); err != nil || !eligible || string(b) != "initial" {
		t.Fatal("a stable regular file was omitted")
	}
	if err := os.Link(filepath.Join(root, "file"), filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if b, eligible, err := readCandidate(dir, item); err != nil || eligible || b != nil {
		t.Fatal("a confirmed hard link was included or blocked its peers")
	}
	if err := os.Remove(filepath.Join(root, "file")); err != nil {
		t.Fatal(err)
	}
	for _, replacement := range []bool{false, true} {
		if replacement {
			put(t, root, "file", "changed")
		}
		if b, eligible, err := readCandidate(dir, item); err != ErrScan || eligible || b != nil {
			t.Fatal("a missing or replaced file became a deletion")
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

func TestLayerIneligiblePathsAndBytesNeverPoisonEligiblePeers(t *testing.T) {
	d := repo(t)
	put(t, d, "keep.txt", "exact bytes\r\n")
	put(t, d, ".gitignore", "forced.txt\n")
	put(t, d, "forced.txt", "force-added but ignored\n")
	put(t, d, "large.txt", strings.Repeat("a", MaxFileBytes+1))
	put(t, d, "control.bin", "hello\x01world")
	put(t, d, "invalid.bin", "\xff\xfe")
	put(t, d, "ordinary.txt", "token = \"synthetic-demo\"\n")
	put(t, d, "reference.md", "Read op://Synthetic/Demo/field when needed.\n")
	put(t, d, "example.md", "OP://Synthetic/Demo/field\n")
	put(t, d, "short.md", "xOxZ-\n")
	put(t, d, "opaque.txt", "sk-"+strings.Repeat("v", 20))
	put(t, d, "gh.txt", "gho_test")
	outside := t.TempDir()
	put(t, outside, "plain.txt", "outside\n")
	if err := os.Link(filepath.Join(outside, "plain.txt"), filepath.Join(d, "hard.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(d, "parent"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, d, "parent/plain.txt", "inside\n")
	runGit(t, d, "add", "-f", ".")
	runGit(t, d, "commit", "-m", "synthetic")
	if err := os.Rename(filepath.Join(d, "parent"), filepath.Join(d, "renamed")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(d, "parent")); err != nil {
		t.Fatal(err)
	}
	items, err := Scan(context.Background(), d, []string{"../plain.txt", "renamed/*"})
	if err != nil || len(items) != 2 || items[0].Path != ".gitignore" || items[1].Path != "keep.txt" || items[1].Content != "exact bytes\r\n" {
		t.Fatal("a forbidden path escaped or an eligible file was lost")
	}
	for _, path := range []string{".ssh/test", ".AWS/config", "id_ed25519", ".netrc", ".npmrc", "x/ID_RSA", "x/Target/index", "a/vendor/b", "node_modules/app", "foo/.ENVrc", "my-credentials.txt", "a/secret.json", "x:y", "bad\nname", "a//b", "file.PEM", "x.KEY", ".", strings.Repeat("x", 1025)} {
		if safePath(path) {
			t.Fatal("gateway-ineligible path was admitted")
		}
	}
}

func TestLinkedCheckoutsShareRepoIdentityOnlyAndPreserveDetachedState(t *testing.T) {
	ctx := context.Background()
	d := committedRepo(t)
	b := filepath.Join(t.TempDir(), "b")
	runGit(t, d, "worktree", "add", "--detach", b)
	_, aID, err := Discover(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	_, bID, err := Discover(ctx, b)
	if err != nil || aID.RepoID != bID.RepoID || aID.WorktreeID == bID.WorktreeID ||
		aID.BaseSHA != bID.BaseSHA || !bID.Detached || bID.Branch != "" {
		t.Fatal("linked worktree identity or detached metadata drifted")
	}
	runGit(t, b, "update-index", "--assume-unchanged", "code.go")
	put(t, b, "code.go", "uncommitted\n")
	files, err := Scan(ctx, b, nil)
	if err != nil || len(files) != 1 || !files[0].Dirty || files[0].Content != "uncommitted\n" {
		t.Fatal("working bytes must shadow stale index metadata")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if files, err := Scan(cancelled, b, nil); err == nil || files != nil {
		t.Fatal("a cancelled inventory must not describe a deletion")
	}
}
