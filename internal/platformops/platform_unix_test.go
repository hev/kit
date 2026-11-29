//go:build !windows

package platformops

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLockExclusionReleaseAndNoFollow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	release, e := LockPath(path, false)
	if e != nil {
		t.Fatal(e)
	}
	_, e = LockPath(path, true)
	if !IsLockBusy(e) {
		t.Fatalf("lock failed to exclude writer: %v", e)
	}
	release()
	again, e := LockPath(path, true)
	if e != nil {
		t.Fatal(e)
	}
	again()
	target := filepath.Join(t.TempDir(), "target")
	if e = os.WriteFile(target, []byte("sentinel"), 0600); e != nil {
		t.Fatal(e)
	}
	link := filepath.Join(t.TempDir(), "symlink")
	if e = os.Symlink(target, link); e != nil {
		t.Fatal(e)
	}
	if release, e := LockPath(link, false); e == nil {
		release()
		t.Fatal("followed lock symlink")
	}
	b, e := os.ReadFile(target)
	if e != nil || string(b) != "sentinel" {
		t.Fatalf("target modified: %s %v", b, e)
	}
}

func TestLockPathAcrossExec(t *testing.T) {
	const childLockPath = "HEV_TEST_INHERITED_LOCK_PATH"
	if path := os.Getenv(childLockPath); path != "" {
		var lock unix.Stat_t
		if err := unix.Stat(path, &lock); err != nil {
			t.Fatal(err)
		}
		var limit unix.Rlimit
		if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
			t.Fatal(err)
		}
		for fd := 0; uint64(fd) < min(uint64(limit.Cur), 1<<20); fd++ {
			var open unix.Stat_t
			if unix.Fstat(fd, &open) == nil && open.Dev == lock.Dev && open.Ino == lock.Ino {
				t.Fatalf("child inherited lock descriptor %d", fd)
			}
		}
		// Signal readiness, then stay alive until the parent finishes reacquiring.
		if _, err := os.Stdout.WriteString("ready\n"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}

	path := filepath.Join(t.TempDir(), "lock")
	release, err := LockPath(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, executable, "-test.run=^TestLockPathAcrossExec$")
	child.Env = append(os.Environ(), childLockPath+"="+path)
	child.Stderr = os.Stderr
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_, _ = io.Copy(io.Discard, stdout)
		if err := child.Wait(); err != nil {
			t.Errorf("lock descriptor check in child: %v", err)
		}
	}()

	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("child did not confirm absence of inherited lock descriptor: %q, %v", line, err)
	}
	if unlock, err := LockPath(path, true); !IsLockBusy(err) {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("nonblocking acquisition must refuse a held lock, got %v", err)
	}
	release()
	release = nil
	unlock, err := LockPath(path, true)
	if err != nil {
		t.Fatalf("released lock must be acquirable while the child lives: %v", err)
	}
	unlock()
}
