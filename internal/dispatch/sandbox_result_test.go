package dispatch

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func sandboxGitFixture(t *testing.T) (string, func(string, ...string) string) {
	t.Helper()
	home := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		argv := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-C", dir}
		argv = append(argv, args...)
		cmd := exec.CommandContext(ctx, "git", argv...)
		cmd.Env = append(os.Environ(), "HOME="+home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		out, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("fixture git: %v: %s", e, out)
		}
		return strings.TrimSpace(string(out))
	}
	return home, git
}
func TestRuleSandboxResultDisablesHostExecutionAndRequiresFastForward(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX malicious-hook fixture")
	}
	root, git := sandboxGitFixture(t)
	source := filepath.Join(root, "source")
	os.Mkdir(source, 0700)
	git(source, "init", "-b", "work")
	git(source, "config", "user.name", "Test")
	git(source, "config", "user.email", "test@example.invalid")
	os.WriteFile(filepath.Join(source, "base.txt"), []byte("base\n"), 0600)
	git(source, "add", ".")
	git(source, "commit", "-m", "base")
	target := filepath.Join(root, "target")
	git(root, "clone", source, target)
	marker := filepath.Join(root, "host-executed")
	t.Setenv("SANDBOX_ESCAPE_MARKER", marker)
	git(target, "config", "core.hooksPath", ".githooks")
	git(target, "config", "filter.unsafe.smudge", `sh -c ': > "$SANDBOX_ESCAPE_MARKER"; cat'`)
	git(target, "config", "filter.unsafe.required", "true")
	os.Mkdir(filepath.Join(source, ".githooks"), 0700)
	os.WriteFile(filepath.Join(source, ".githooks/post-merge"), []byte("#!/bin/sh\n: > \"$SANDBOX_ESCAPE_MARKER\"\n"), 0700)
	os.WriteFile(filepath.Join(source, ".gitattributes"), []byte("*.txt filter=unsafe\n"), 0600)
	os.WriteFile(filepath.Join(source, "new.txt"), []byte("ordinary result\n"), 0600)
	git(source, "add", ".")
	git(source, "commit", "-m", "worker result")
	bundle := filepath.Join(root, "result.bundle")
	git(source, "bundle", "create", bundle, "work")
	if e := importSandboxResult(context.Background(), target, bundle, "work"); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(marker); !os.IsNotExist(e) {
		t.Fatal("untrusted hook or filter executed on host")
	}
	b, e := os.ReadFile(filepath.Join(target, "new.txt"))
	if e != nil || string(b) != "ordinary result\n" {
		t.Fatal("committed result not retained", e)
	}
	head := git(target, "rev-parse", "HEAD")
	git(source, "checkout", "--orphan", "disconnected")
	git(source, "add", ".")
	git(source, "commit", "-m", "unrelated history")
	git(source, "update-ref", "refs/heads/work", "HEAD")
	unrelated := filepath.Join(root, "unrelated.bundle")
	git(source, "bundle", "create", unrelated, "work")
	if e = importSandboxResult(context.Background(), target, unrelated, "work"); e == nil {
		t.Fatal("non-fast-forward result accepted")
	}
	if git(target, "rev-parse", "HEAD") != head {
		t.Fatal("refused result changed host head")
	}
}
func TestRuleSandboxResultBoundsExpandedObjects(t *testing.T) {
	root, git := sandboxGitFixture(t)
	source := filepath.Join(root, "source")
	os.Mkdir(source, 0700)
	git(source, "init", "-b", "work")
	git(source, "config", "user.name", "Test")
	git(source, "config", "user.email", "test@example.invalid")
	os.WriteFile(filepath.Join(source, "large"), make([]byte, 6<<20), 0600)
	git(source, "add", ".")
	git(source, "commit", "-m", "compressible oversized result")
	bundle := filepath.Join(root, "large.bundle")
	git(source, "bundle", "create", bundle, "work")
	target := filepath.Join(root, "target")
	os.Mkdir(target, 0700)
	git(target, "init", "-b", "work")
	if e := importSandboxResult(context.Background(), target, bundle, "work"); e == nil || !strings.Contains(e.Error(), "5 MiB") {
		t.Fatal("expanded object accepted", e)
	}
	raw := append([]byte("# v2 git bundle\n"+strings.Repeat("0", 40)+" refs/heads/work\n\nPACK"), make([]byte, 8)...)
	binary.BigEndian.PutUint32(raw[len(raw)-8:len(raw)-4], 2)
	binary.BigEndian.PutUint32(raw[len(raw)-4:], 32769)
	path := filepath.Join(root, "too-many.bundle")
	os.WriteFile(path, raw, 0600)
	if e := importSandboxResult(context.Background(), target, path, "work"); e == nil {
		t.Fatal("excessive pack object count accepted")
	}
}

func TestRuleSandboxResultBoundsMaterializedCopies(t *testing.T) {
	root, git := sandboxGitFixture(t)
	source := filepath.Join(root, "source")
	os.Mkdir(source, 0700)
	git(source, "init", "-b", "work")
	git(source, "config", "user.name", "Test")
	git(source, "config", "user.email", "test@example.invalid")
	file := filepath.Join(source, "blob")
	os.WriteFile(file, make([]byte, 4<<20), 0600)
	blob := git(source, "hash-object", "-w", file)
	var tree strings.Builder
	for i := 0; i < 65; i++ {
		fmt.Fprintf(&tree, "100644 blob %s\tcopy%03d\n", blob, i)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	plumbing := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", source}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		cmd.Env = append(os.Environ(), "HOME="+root, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		b, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("plumbing fixture: %v: %s", e, b)
		}
		return strings.TrimSpace(string(b))
	}
	treeID := plumbing(tree.String(), "mktree")
	commit := plumbing("many references to one small blob\n", "commit-tree", treeID)
	git(source, "update-ref", "refs/heads/work", commit)
	bundle := filepath.Join(root, "copies.bundle")
	git(source, "bundle", "create", bundle, "work")
	target := filepath.Join(root, "target")
	os.Mkdir(target, 0700)
	git(target, "init", "-b", "work")
	if e := importSandboxResult(context.Background(), target, bundle, "work"); e == nil || !strings.Contains(e.Error(), "checkout exceeds") {
		t.Fatal("materialized expansion accepted", e)
	}
}

func TestRuleSandboxResultDoesNotArchiveRuntimeCredentials(t *testing.T) {
	root, git := sandboxGitFixture(t)
	source := filepath.Join(root, "source")
	os.Mkdir(source, 0700)
	git(source, "init", "-b", "work")
	git(source, "config", "user.name", "Test")
	git(source, "config", "user.email", "test@example.invalid")
	secret := "opaque-runtime-credential-not-for-source"
	os.WriteFile(filepath.Join(source, "accidental.txt"), []byte(secret), 0600)
	git(source, "add", ".")
	git(source, "commit", "-m", "fixture")
	bundle := filepath.Join(root, "credential.bundle")
	git(source, "bundle", "create", bundle, "work")
	target := filepath.Join(root, "target")
	os.Mkdir(target, 0700)
	git(target, "init", "-b", "work")
	e := importSandboxResult(context.Background(), target, bundle, "work", secret)
	if e == nil {
		t.Fatal("runtime credential entered host history")
	}
	if strings.Contains(e.Error(), secret) || strings.Contains(e.Error(), root) {
		t.Fatal("credential rejection leaked private data")
	}
}
