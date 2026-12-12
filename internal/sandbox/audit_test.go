package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func auditFixture(t *testing.T) (string, func(...string)) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		if b, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("fixture git: %v: %s", e, b)
		}
	}
	git("init", "-b", "main")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.invalid")
	os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("ordinary source\n"), 0600)
	git("add", ".")
	git("commit", "-m", "clean")
	return dir, git
}
func TestRuleWarmHistoryContainsNoCredentials(t *testing.T) {
	dir, git := auditFixture(t)
	if e := auditRepo(context.Background(), dir, "main"); e != nil {
		t.Fatal("clean source refused", e)
	}
	secret := "sk-abcdefghijklmnopqrstuv"
	os.WriteFile(filepath.Join(dir, "removed.txt"), []byte(secret), 0600)
	git("add", ".")
	git("commit", "-m", "add fixture")
	git("rm", "removed.txt")
	git("commit", "-m", "remove fixture")
	e := auditRepo(context.Background(), dir, "main")
	if e == nil {
		t.Fatal("removed credential entered warm snapshot")
	}
	if strings.Contains(e.Error(), secret) || strings.Contains(e.Error(), dir) {
		t.Fatal("audit error leaked credential or host path")
	}
}
func TestRuleWarmPrivatePathsAreRefused(t *testing.T) {
	for _, bad := range []string{".ssh/key", "project/.env", ".aws/credentials", ".hev/config.toml", ".codex/auth.json"} {
		if !privateRepoPath(bad) {
			t.Fatal("private path accepted", bad)
		}
	}
	for _, good := range []string{".hev/sandbox.toml", "src/main.go", "README.md"} {
		if privateRepoPath(good) {
			t.Fatal("source path refused", good)
		}
	}
	dir, git := auditFixture(t)
	os.WriteFile(filepath.Join(dir, ".env"), []byte("ordinary fixture"), 0600)
	git("add", ".")
	git("commit", "-m", "private path")
	if auditRepo(context.Background(), dir, "main") == nil {
		t.Fatal("private configuration entered snapshot")
	}
}

func TestRuleQuotedCredentialsAreRefused(t *testing.T) {
	for _, text := range []string{`{"api_key":"opaque-runtime-value"}`, `password = "a-real-password"`, `Authorization: Bearer opaque-runtime-token`} {
		if !quotedCredential.MatchString(text) && !bearerCredential.MatchString(text) {
			t.Fatal("quoted or bearer credential accepted")
		}
	}
	if quotedCredential.MatchString(`size = "standard"`) || bearerCredential.MatchString("ordinary source") {
		t.Fatal("ordinary source refused")
	}
}
