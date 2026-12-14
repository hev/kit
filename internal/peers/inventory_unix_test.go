//go:build unix

package peers

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/peers/compat"
)

func TestInventoryListingHelper(t *testing.T) {
	if os.Getenv("TEST_PEERS_INVENTORY_HELPER") != "1" {
		return
	}
	os.Exit(compat.Main([]string{"ls", "--json", "-a"}, strings.NewReader(""), os.Stdout, os.Stderr, nil))
}

func inventoryScript(t *testing.T, dir, name, script string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func inventoryExecutable(t *testing.T, path string) {
	t.Helper()
	old := hevExecutable
	hevExecutable = func() (string, error) { return path, nil }
	t.Cleanup(func() { hevExecutable = old })
}

func assertInventoryChildStopped(t *testing.T, pidfile, ps string) {
	t.Helper()
	data, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	for _, pid := range strings.Fields(string(data)) {
		if n, err := strconv.Atoi(pid); err != nil || n <= 1 {
			t.Fatalf("invalid fixture PID %q", pid)
		}
		deadline := time.Now().Add(time.Second)
		for {
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			out, err := exec.CommandContext(ctx, ps, "-o", "stat=", "-p", pid).Output()
			cancel()
			state := strings.TrimSpace(string(out))
			if strings.HasPrefix(state, "Z") || (state == "" && err == nil) {
				break
			}
			if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 && state == "" {
				break // ps found no process with this PID
			}
			if time.Now().After(deadline) {
				t.Fatalf("inventory child %s is still running (state %q, ps error %v)", pid, state, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// A hung git and its descendants must stop within the lookup budget, while
// concurrent fast git metadata and both pane rows survive the HTTP request.
func TestInventoryIsolatesHungPane(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	realPS, err := exec.LookPath("ps")
	if err != nil {
		t.Skip("ps unavailable")
	}
	dir := t.TempDir()
	// compat prepends $HOME/.local/bin and host package-manager directories.
	// Put every fake there so Homebrew's real tmux cannot outrank the fixture.
	bin := filepath.Join(dir, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(dir, "fast")
	t.Setenv("HOME", dir)
	t.Setenv("PEERS_NO_SELF", "1")
	t.Setenv("TEST_PEERS_FAST_REPO", repo)
	t.Setenv("TEST_PEERS_SLOW_REPO", filepath.Join(dir, "slow"))
	t.Setenv("TEST_PEERS_LOOKUP_PIDS", filepath.Join(dir, "pids"))
	t.Setenv("TEST_PEERS_FAST_STARTED", filepath.Join(dir, "fast-started"))
	t.Setenv("TEST_PEERS_OVERLAP", filepath.Join(dir, "overlap"))
	t.Setenv("TEST_PEERS_REAL_GIT", realGit)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, realGit, "init", "-b", "inventory/healthy", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	inventoryScript(t, bin, "tmux", `
case "$2" in
  list-panes)
    printf '%%1\037slow\0370\0370\03710001\037%s\037slow\0370\0370\037local\03742:$1:123\037\n' "$TEST_PEERS_SLOW_REPO"
    printf '%%2\037fast\0370\0370\03710002\037%s\037fast\0370\0370\037local\03742:$2:123\037\n' "$TEST_PEERS_FAST_REPO"
    ;;
esac
`)
	inventoryScript(t, bin, "ps", "exit 0\n")
	inventoryScript(t, bin, "git", `
case "$2" in
  "$TEST_PEERS_SLOW_REPO")
    sleep 30 &
    printf '%s %s\n' "$$" "$!" > "$TEST_PEERS_LOOKUP_PIDS"
    while [ ! -f "$TEST_PEERS_FAST_STARTED" ]; do sleep 0.01; done
    : > "$TEST_PEERS_OVERLAP"
    wait
    ;;
  *)
    : > "$TEST_PEERS_FAST_STARTED"
    exec "$TEST_PEERS_REAL_GIT" "$@"
    ;;
esac
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("TEST_PEERS_INVENTORY_HELPER", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_PEERS_TEST_EXE", exe)
	inventoryExecutable(t, inventoryScript(t, bin, "hev", `exec "$TEST_PEERS_TEST_EXE" -test.run '^TestInventoryListingHelper$'`+"\n"))

	start := time.Now()
	w := postInventory(New().Handler(testListener), testListener, `{"label":"mini","all":true}`)
	if elapsed := time.Since(start); w.Code != http.StatusOK || elapsed > 4*time.Second {
		t.Fatalf("inventory status %d after %s: %s", w.Code, elapsed, w.Body.String())
	}
	var doc struct {
		Panes []struct{ Address, Branch string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Panes) != 2 || doc.Panes[0].Address != "mini/slow" || doc.Panes[0].Branch != "" ||
		doc.Panes[1].Address != "mini/fast" || doc.Panes[1].Branch != "inventory/healthy" {
		t.Fatalf("unexpected pane metadata: %+v", doc.Panes)
	}
	if _, err := os.Stat(os.Getenv("TEST_PEERS_OVERLAP")); err != nil {
		t.Fatalf("git lookups did not overlap: %v", err)
	}
	pidfile := os.Getenv("TEST_PEERS_LOOKUP_PIDS")
	assertInventoryChildStopped(t, pidfile, realPS)

	// Cancellation of the HTTP request must also reach the separate git group.
	if err := os.Remove(pidfile); err != nil {
		t.Fatal(err)
	}
	ctx, cancelRequest := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancelRequest()
	finished := make(chan error, 1)
	go func() {
		_, err := runInventory(ctx, "mini", true)
		finished <- err
	}()
	for {
		info, err := os.Stat(pidfile)
		if err == nil && info.Size() > 0 {
			break
		}
		select {
		case err := <-finished:
			t.Fatalf("inventory exited before the lookup started: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancelRequest()
	if err := <-finished; err != inventoryError("peers inventory timed out on target") {
		t.Fatalf("canceled inventory: %v", err)
	}
	assertInventoryChildStopped(t, pidfile, realPS)
}

// A healthy command may finish and return its document. On deadline the
// inventory runner terminates the whole group, even if it ignores SIGTERM.
func TestInventoryTimeoutKillsProcessGroup(t *testing.T) {
	ps, err := exec.LookPath("ps")
	if err != nil {
		t.Skip("ps unavailable")
	}
	dir := t.TempDir()
	t.Setenv("TEST_INVENTORY_PIDS", filepath.Join(dir, "pids"))
	inventoryExecutable(t, inventoryScript(t, dir, "hev", `
if [ "$PEERS_HOST_LABEL" = healthy ]; then
    printf '{"at":1,"panes":[]}\n'
    exit
fi
trap '' TERM
sleep 30 &
printf '%s %s\n' "$$" "$!" > "$TEST_INVENTORY_PIDS"
wait
`))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if doc, err := runInventory(ctx, "healthy", false); err != nil || !json.Valid(doc) {
		t.Fatalf("healthy inventory: %s, %v", doc, err)
	}
	ctx, cancelTimeout := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancelTimeout()
	if _, err := runInventory(ctx, "slow", false); err != inventoryError("peers inventory timed out on target") {
		t.Fatalf("hung inventory: %v", err)
	}
	assertInventoryChildStopped(t, os.Getenv("TEST_INVENTORY_PIDS"), ps)
}
