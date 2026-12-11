//go:build linux

package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunnerRuntimeKeepsOrgSnapshotBoundaries(t *testing.T) {
	x, ref, remote := syncFixture(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p, err := x.Store.exact(ref)
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec '" + strings.ReplaceAll(executable, "'", "'\\''") + "' -test.run=^TestRemoteRestoreVMHelper$ -- \"$@\"\n"
	if err = os.WriteFile(filepath.Join(p, "firecracker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	x.Config.Prefix = "sandboxes/orgs/org-a/"
	if err = x.Push(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	scratch, err := os.MkdirTemp("", "runner-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(scratch)
	backend := &vmRunner{scratch: scratch, remote: RemoteConfig{Bucket: "test-bucket", Prefix: "sandboxes/"}, objects: remote}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	order := RunnerOrder{Run: RunRequest{Argv: []string{"true"}, Timeout: 1}}
	if err = backend.Run(ctx, "org-a", order); err != nil {
		t.Fatal(err)
	}
	if err = backend.Run(ctx, "org-b", order); err == nil {
		t.Fatal("B restored A's snapshot")
	}
	for key := range remote.gets {
		if !strings.HasPrefix(key, "sandboxes/orgs/org-a/") && !strings.HasPrefix(key, "sandboxes/orgs/org-b/") {
			t.Fatalf("escaped org namespace: %s", key)
		}
	}
	inventory, err := (Store{Dir: filepath.Join(scratch, "orgs", "org-a")}).List()
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory.Active) != 0 {
		t.Fatal("VM not reaped")
	}
}
