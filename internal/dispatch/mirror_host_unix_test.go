//go:build !windows

package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/pkg/kitapi"
)

// The sender side: a mutation sent over SSH never carries this client's
// key. When the target answers that its own hevd mirrors the workspace, the
// client starts no watcher; otherwise it falls back to its own watcher,
// which only ever reads snapshots from the target.
func TestClientSkipsWatcherWhenHostMirrorsItself(t *testing.T) {
	ledgerHome(t)
	mirrorConfig(t, fmt.Sprintf("[kit]\napi=%q\nkey=%q\n", "https://kit.example", mirrorTestKey))
	now := time.Now().UTC()
	snapshot := kitapi.MirroredOrder{Name: "ssh-order", Host: "oven", State: "running", StartedAt: now, UpdatedAt: now}
	bin := t.TempDir()
	spy := filepath.Join(bin, "request")
	t.Setenv("MIRROR_SSH_REQUEST", spy)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := launchOrderMirror
	t.Cleanup(func() { launchOrderMirror = old })
	for _, hostMirrored := range []bool{true, false} {
		response, _ := json.Marshal(Response{Message: "started ssh-order", MirroredOrder: &snapshot, HostMirrored: hostMirrored})
		script := "#!/bin/sh\ncat > \"$MIRROR_SSH_REQUEST\"\ncat <<'EOF_RESPONSE'\n" + string(response) + "\nEOF_RESPONSE\n"
		if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		launched := 0
		launchOrderMirror = func(Host, string, *kitapi.MirroredOrder, bool, mirrorSignIn) { launched++ }
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := RPC(ctx, Host{SSH: "fake-oven"}, Request{Action: "start", Name: "ssh-order"})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(spy)
		if strings.Contains(string(raw), mirrorTestKey) || strings.Contains(string(raw), "kit.example") {
			t.Fatal("the request to the host carries the client's binding")
		}
		if want := map[bool]int{true: 0, false: 1}[hostMirrored]; launched != want {
			t.Fatalf("host_mirrored=%t: %d client watchers, want %d", hostMirrored, launched, want)
		}
	}
}

// The target side: Handle reports host_mirrored only for a workspace bound
// on this host with a live mirror loop.
func TestHandleReportsHostMirroring(t *testing.T) {
	ledgerHome(t)
	mirrorConfig(t, "[capture]\n")
	writeRun(t, fixtureRun{name: "seen", state: "done"})
	r, err := Handle(Request{Action: "list"})
	if err != nil || r.HostMirrored {
		t.Fatalf("unbound host reported mirroring: %v", err)
	}
	// A stale heartbeat from an earlier binding does not count either.
	_ = os.MkdirAll(mirrorRoot(), 0700)
	_ = WriteJSON(mirrorHeartbeatPath(), mirrorHeartbeat{At: time.Now(), Workspaces: []string{"hev"}})
	if HostMirrors("hev") {
		t.Fatal("heartbeat without a binding counted as mirroring")
	}
	mirrorConfig(t, fmt.Sprintf("[kit]\napi=%q\nkey=%q\n", "https://kit.example", mirrorTestKey))
	_ = WriteJSON(mirrorHeartbeatPath(), mirrorHeartbeat{At: time.Now().Add(-time.Hour), Workspaces: []string{"hev"}})
	if HostMirrors("hev") {
		t.Fatal("stale heartbeat counted as mirroring")
	}
	_ = WriteJSON(mirrorHeartbeatPath(), mirrorHeartbeat{At: time.Now(), Workspaces: []string{"hev"}})
	if r, _ = Handle(Request{Action: "list"}); !r.HostMirrored {
		t.Fatal("bound host with a live loop did not report mirroring")
	}
}
