//go:build linux

package dispatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/hev/kit/internal/sandbox"
)

// Opt-in: uses only a caller-provided disposable snapshot store. The CI run
// still exercises the rule tests without requiring KVM or provider credentials.
func TestSandboxKVMCommitReturn(t *testing.T) {
	storeDir := os.Getenv("HEV_SANDBOX_KVM_STORE")
	if storeDir == "" || runtime.GOOS != "linux" {
		t.Skip("set HEV_SANDBOX_KVM_STORE to a disposable built store")
	}
	root, git := sandboxGitFixture(t)
	source := filepath.Join(root, "source")
	os.Mkdir(source, 0700)
	git(source, "init", "-b", "main")
	git(source, "config", "user.name", "Test")
	git(source, "config", "user.email", "test@example.invalid")
	os.WriteFile(filepath.Join(source, "hello.txt"), []byte("base\n"), 0600)
	git(source, "add", ".")
	git(source, "commit", "-m", "base")
	target := filepath.Join(root, "target")
	git(root, "clone", source, target)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	store := sandbox.Store{Dir: storeDir}
	recipe := sandbox.Defaults()
	recipe.Size = "small"
	recipe.Network = "none"
	snapshot, e := store.Resolve("", "", "default")
	if e != nil {
		t.Fatal(e)
	}
	// The small snapshot has its own size-specific pointer.
	pointer, e := os.Readlink(filepath.Join(filepath.Dir(snapshot), "current-small"))
	if e != nil {
		t.Fatal(e)
	}
	memory := filepath.Join(filepath.Dir(snapshot), pointer, "memory")
	digest := func() [32]byte {
		t.Helper()
		f, e := os.Open(memory)
		if e != nil {
			t.Fatal(e)
		}
		defer f.Close()
		h := sha256.New()
		if _, e = io.Copy(h, f); e != nil {
			t.Fatal(e)
		}
		var out [32]byte
		copy(out[:], h.Sum(nil))
		return out
	}
	before := digest()
	v, _, e := store.Restore(ctx, "", "", "default", recipe)
	if e != nil {
		t.Fatal(e)
	}
	defer v.Close()
	bundle, e := sandbox.Bundle(ctx, source, "main")
	if e != nil {
		t.Fatal(e)
	}
	if e = v.Checkout(ctx, bundle, "main"); e != nil {
		t.Fatal(e)
	}
	secret := "fake-runtime-credential-not-for-snapshot"
	var log bytes.Buffer
	output := sandbox.Output{Writer: &log, Values: []string{secret}}
	script := "set -e; git checkout -B work; git config user.name Test; git config user.email test@example.invalid; echo returned > result.txt; git add result.txt; git commit -m returned; printf '%s\\n' \"$OPENAI_API_KEY\"; printf done > /run/status.md; printf '%s' \"$OPENAI_API_KEY\" > /run/report.md"
	result, e := v.Run(ctx, sandbox.RunRequest{Argv: []string{"sh", "-c", script}, Env: map[string]string{"OPENAI_API_KEY": secret}, Timeout: 20}, func(b []byte) { output.Write(b) })
	output.Flush()
	if e != nil || result.Code != 0 {
		t.Fatal("real task failed", e)
	}
	if bytes.Contains(log.Bytes(), []byte(secret)) {
		t.Fatal("runtime credential leaked to task log")
	}
	if sandbox.Redact(result.Files["report.md"], secret) != "[redacted]" {
		t.Fatal("report credential not redacted")
	}
	if e = v.Close(); e != nil {
		t.Fatal(e)
	}
	if digest() != before {
		t.Fatal("runtime activation mutated the immutable snapshot")
	}
	data, e := base64.StdEncoding.DecodeString(result.Bundle)
	if e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(root, "return.bundle")
	os.WriteFile(path, data, 0600)
	if e = importSandboxResult(ctx, target, path, "work", secret); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(filepath.Join(target, "result.txt"))
	if e != nil || string(b) != "returned\n" {
		t.Fatal("VM commit did not return", e)
	}
	inv, e := store.List()
	if e != nil || len(inv.Active) != 0 {
		t.Fatal("owned VM remained after result delivery", e)
	}
	if _, e = os.Stat(v.Dir); !os.IsNotExist(e) {
		t.Fatal("runtime directory remained")
	}
}
