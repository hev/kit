package hygiene

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Both Docker allowlists accept bounded literal names and refuse anything
// that could become a flag, wildcard, path, or multiple argv tokens.
func TestValidateDockerMaintenanceOptions(t *testing.T) {
	for _, timeout := range []string{"", "10s", "2m", "10m"} {
		cfg := Config{
			DockerDFTimeout:      timeout,
			PruneVolumePrefixes:  slices.Repeat([]string{"buildx_cache.1-"}, 32),
			RegistryGCContainers: slices.Repeat([]string{"registry.1"}, 8),
		}
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, timeout := range []string{"invalid", "9s", "10m1s", "0s"} {
		cfg := Config{DockerDFTimeout: timeout}
		if cfg.Validate() == nil {
			t.Errorf("accepted timeout %q", timeout)
		}
	}
	for _, name := range []string{"", "-flag", "with space", "secret/path", "a*", "a;rm", "é", "name\nnext", strings.Repeat("n", 256)} {
		for _, cfg := range []Config{{PruneVolumePrefixes: []string{name}}, {RegistryGCContainers: []string{name}}} {
			if err := cfg.Validate(); err == nil {
				t.Errorf("accepted invalid Docker name %q", name)
			}
		}
	}
	for _, cfg := range []Config{
		{PruneVolumePrefixes: slices.Repeat([]string{"cache_"}, 33)},
		{RegistryGCContainers: slices.Repeat([]string{"registry"}, 9)},
	} {
		if cfg.Validate() == nil {
			t.Errorf("accepted oversize allowlist: %+v", cfg)
		}
	}
}

// Report only the ten largest Docker volume rows, and retain only validated
// Docker names, sizes, and the selected persistent label bit.
func TestSystemVolumeUsageIsBoundedAndRedacted(t *testing.T) {
	var verbose strings.Builder
	fmt.Fprintln(&verbose, "Images space usage:\nimage 0 99TB\n\nLocal Volumes space usage:\nVOLUME NAME LINKS SIZE")
	for i := 1; i <= 14; i++ {
		fmt.Fprintf(&verbose, "volume-%02d %d %dGB\n", i, i%3, i)
	}
	fmt.Fprintln(&verbose, "/home/private/mount 3 999TB\ninvalid 0 /private/token\n\nBuild cache space usage:\ncache 0 300GB")
	f := &fakeDocker{api: "1.47"}
	r := systemRunner(t, f)
	r.SystemExec = func(ctx context.Context, cmd string, args ...string) ([]byte, error) {
		switch {
		case slices.Equal(args, []string{"system", "df", "-v"}):
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) < time.Minute || time.Until(deadline) > 3*time.Minute {
				t.Fatalf("unexpected Docker df deadline %v", deadline)
			}
			return []byte(verbose.String()), nil
		case slices.Equal(args, []string{"volume", "ls", "--filter", "label=hev.persistent=true", "--format", "{{.Name}}"}):
			return []byte("volume-14\n/private/token\n"), nil
		}
		return f.exec(ctx, cmd, args...)
	}
	rep, err := r.SystemStatus(context.Background(), Config{DockerDFTimeout: "3m"})
	if err != nil || rep.Docker.Error != "" || len(rep.Docker.TopVolumes) != 10 {
		t.Fatalf("unexpected status: %+v, %v", rep.Docker, err)
	}
	for i, volume := range rep.Docker.TopVolumes {
		n := 14 - i
		if volume.Name != fmt.Sprintf("volume-%02d", n) || volume.SizeBytes != uint64(n)*1_000_000_000 || volume.Persistent != (i == 0) || volume.Links != n%3 {
			t.Fatalf("unexpected volume %d: %+v", i, volume)
		}
	}
	data, _ := json.Marshal(rep)
	if strings.Contains(string(data), "/private/") {
		t.Fatal("volume status leaked private path")
	}

	r.SystemExec = func(ctx context.Context, cmd string, args ...string) ([]byte, error) {
		if slices.Equal(args, []string{"system", "df", "-v"}) {
			return nil, errors.New("/private/token from stderr")
		}
		if len(args) > 1 && args[1] == "df" {
			return []byte(`{"Type":"/private/token","Size":"1GB (/private/token)","Reclaimable":"/private/token"}`), nil
		}
		return f.exec(ctx, cmd, args...)
	}
	rep, err = r.SystemStatus(context.Background(), Config{})
	data, _ = json.Marshal(rep)
	if err != nil || rep.Docker.Error == "" || strings.Contains(string(data), "/private/") {
		t.Fatalf("expected redacted Docker diagnostic: %s, %v", data, err)
	}
}

// Only dangling, nonpersistent volumes matching the prefix may reach
// non-forced, bounded rm batches. Dry runs must only query and plan.
func TestPrefixVolumePruneKeepsProtectedAndAttachedVolumes(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		f := &fakeDocker{api: "1.47"}
		r := systemRunner(t, f)
		var removed []string
		r.DiskFree = func(string) (uint64, error) {
			return 100 + uint64(len(removed))*10, nil
		}
		r.SystemExec = func(ctx context.Context, cmd string, args ...string) ([]byte, error) {
			switch {
			case slices.Equal(args, []string{"system", "df", "-v"}):
				return []byte("Local Volumes space usage:\nVOLUME NAME LINKS SIZE\ncache-attached-running 1 1GB\ncache-attached-stopped 1 2GB\n"), nil
			case len(args) > 2 && slices.Equal(args[:3], []string{"volume", "ls", "--filter"}):
				switch args[3] {
				case "label=hev.persistent=true":
					return []byte("cache-permanent\n"), nil
				case "dangling=true":
					var list strings.Builder
					fmt.Fprintln(&list, `"cache-permanent" true`)
					fmt.Fprintln(&list, `"different-unused" false`)
					for i := 0; i < dockerVolumeBatch+1; i++ {
						fmt.Fprintf(&list, "\"cache-%d\" false\n", i)
					}
					return []byte(list.String()), nil
				}
			case len(args) > 2 && slices.Equal(args[:2], []string{"volume", "rm"}):
				if dryRun || args[2] != "--" || len(args[3:]) > dockerVolumeBatch {
					t.Fatalf("unsafe removal: %v", args)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("volume removal lacks deadline")
				}
				removed = append(removed, args[3:]...)
				return nil, nil
			}
			return f.exec(ctx, cmd, args...)
		}
		rep, err := r.RunSystem(context.Background(), Config{PruneVolumePrefixes: []string{"cache-"}}, dryRun)
		if err != nil || len(rep.Errors) > 0 {
			t.Fatalf("unexpected errors: %v %v", rep.Errors, err)
		}
		wantFreed := int64(len(removed)) * 10
		if rep.BytesFreed != wantFreed || rep.Docker.BytesFreed != wantFreed {
			t.Fatalf("reclaimed bytes: pass=%d Docker=%d, want %d", rep.BytesFreed, rep.Docker.BytesFreed, wantFreed)
		}
		var volumes, batches int
		for _, action := range rep.Docker.Actions {
			if action.Command == "docker volume rm" {
				batches++
				volumes += action.VolumeCount
				if action.Action != map[bool]string{false: "ran", true: "planned"}[dryRun] {
					t.Fatalf("unexpected action: %+v", action)
				}
			}
		}
		if batches != 2 || volumes != dockerVolumeBatch+1 {
			t.Fatalf("unexpected batches: %+v", rep.Docker.Actions)
		}
		if !dryRun {
			for i := 0; i < volumes; i++ {
				if len(removed) != volumes || removed[i] != fmt.Sprintf("cache-%d", i) {
					t.Fatalf("unexpected removals: %v", removed)
				}
			}
		}
	}
}

// Registry GC runs only on validated running containers. Dry runs plan
// the same target and stopped, missing, and unlisted containers stay untouched.
func TestRegistryGCOnlyRunsConfiguredRunningContainers(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		f := &fakeDocker{api: "1.47"}
		r := systemRunner(t, f)
		hits := 0
		r.SystemExec = func(ctx context.Context, cmd string, args ...string) ([]byte, error) {
			switch args[0] {
			case "container":
				if args[1] != "inspect" {
					break
				}
				switch args[len(args)-1] {
				case "running":
					return []byte("/running true\n"), nil
				case "stopped":
					return []byte("/stopped false\n"), nil
				case "missing":
					return nil, errors.New("/private/token")
				default:
					t.Fatalf("unexpected inspect: %v", args)
				}
			case "exec":
				hits++
				want := []string{"exec", "running", "bin/registry", "garbage-collect", "--delete-untagged", "/etc/docker/registry/config.yml"}
				if dryRun || !slices.Equal(args, want) {
					t.Fatalf("unexpected exec: %v", args)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("registry GC lacks deadline")
				}
				return nil, nil
			}
			return f.exec(ctx, cmd, args...)
		}
		cfg := Config{RegistryGCContainers: []string{"running", "stopped", "missing"}}
		rep, err := r.RunSystem(context.Background(), cfg, dryRun)
		if err != nil || len(rep.Errors) > 0 {
			t.Fatalf("unexpected errors: %v %v", rep.Errors, err)
		}
		want := []string{"ran", "skipped", "skipped"}
		if dryRun {
			want[0] = "planned"
		} else if hits != 1 {
			t.Fatalf("expected exactly one Docker exec, got %d", hits)
		}
		var actions []string
		for _, act := range rep.Docker.Actions {
			if act.Command == "docker exec registry garbage-collect" {
				actions = append(actions, act.Action)
			}
		}
		data, _ := json.Marshal(rep)
		if !slices.Equal(actions, want) || strings.Contains(string(data), "/private/") {
			t.Fatalf("unexpected registry report: %s", data)
		}
		cfg.RegistryGCContainers = []string{"-flag"}
		if _, err := r.RunSystem(context.Background(), cfg, dryRun); err == nil {
			t.Fatal("invalid target should stop before invoking Docker")
		}
	}
}

// The net disk gain supplements Docker totals when registry GC runs. A
// concurrent writer can erase the gain without erasing Docker's own totals.
func TestSystemRegistryGCReclaimedBytes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		after    uint64
		reported string
		want     int64
	}{
		{"net gain", 900, "1B", 800},
		{"no change", 100, "1B", 4},
		{"net loss", 1, "1B", 4},
		{"net loss without totals", 1, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDocker{api: "1.47", reclaimed: tc.reported}
			r := systemRunner(t, f)
			free := uint64(100)
			r.DiskFree = func(string) (uint64, error) { return free, nil }
			r.SystemExec = func(ctx context.Context, cmd string, args ...string) ([]byte, error) {
				switch {
				case len(args) > 1 && args[0] == "container" && args[1] == "inspect":
					return []byte("/cache true\n"), nil
				case args[0] == "exec":
					free = tc.after
					return nil, nil
				}
				return f.exec(ctx, cmd, args...)
			}
			rep, err := r.RunSystem(context.Background(), Config{RegistryGCContainers: []string{"cache"}}, false)
			if err != nil || len(rep.Errors) > 0 || rep.FreeBytesAfter != tc.after || rep.BytesFreed != tc.want || rep.Docker.BytesFreed != tc.want {
				t.Fatalf("want %d bytes reclaimed: %+v (%v)", tc.want, rep, err)
			}
		})
	}
}

// A real run publishes a complete readable snapshot. Dry runs cannot replace
// it and stale data loses to working live status but survives Docker timeouts.
func TestSystemStatusSnapshotFreshStaleAndDryRun(t *testing.T) {
	f := &fakeDocker{api: "1.47"}
	r := systemRunner(t, f)
	now := time.Now().UTC()
	r.Now = func() time.Time { return now }
	r.SystemStatusPath = filepath.Join(t.TempDir(), "state", "status.json")
	if _, err := r.RunSystem(context.Background(), Config{}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.SystemStatusPath); !os.IsNotExist(err) {
		t.Fatalf("dry run created cache: %v", err)
	}
	rep, err := r.RunSystem(context.Background(), Config{}, false)
	if err != nil || len(rep.Errors) != 0 {
		t.Fatalf("real run: %v %v", err, rep.Errors)
	}
	initial, err := os.ReadFile(r.SystemStatusPath)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(r.SystemStatusPath); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o644) {
		t.Fatalf("snapshot mode: %v %v", info, err)
	}
	now = now.Add(time.Minute)
	if _, err := r.RunSystem(context.Background(), Config{}, true); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(r.SystemStatusPath)
	if err != nil || string(after) != string(initial) {
		t.Fatal("dry run replaced the system cache")
	}
	r.SystemExec = func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("fresh status should avoid subprocesses")
		return nil, nil
	}
	for _, cfg := range []Config{{}, helperConfig()} {
		st, err := r.StatusContext(context.Background(), cfg)
		if err != nil || !st.Cached || st.CachedAt == nil || st.Docker.Delegated != (cfg.SystemHelper != "") {
			t.Fatalf("expected cached user status: %+v %v", st, err)
		}
	}
	st, err := r.SystemStatus(context.Background(), Config{})
	if err != nil || !st.Cached || !st.CachedAt.Equal(now.Add(-time.Minute)) || st.CurrentFreeBytes != rep.FreeBytesAfter {
		t.Fatalf("expected fresh system snapshot: %+v %v", st, err)
	}

	now = now.Add(DefaultEvery)
	r.SystemExec = f.exec
	st, err = r.SystemStatus(context.Background(), Config{})
	if err != nil || st.Cached || len(st.Docker.Usage) != 4 {
		t.Fatalf("live status should beat stale snapshot: %+v %v", st, err)
	}
	r.SystemExec = func(ctx context.Context, cmd string, args ...string) ([]byte, error) {
		if cmd == "sudo" || args[0] == "system" {
			return nil, context.DeadlineExceeded
		}
		return f.exec(ctx, cmd, args...)
	}
	st, err = r.SystemStatus(context.Background(), Config{})
	if err != nil || !st.Cached || len(st.Docker.Usage) != 4 {
		t.Fatalf("timed-out Docker df should fall back to stale snapshot: %+v %v", st, err)
	}
	st, err = r.StatusContext(context.Background(), helperConfig())
	if err != nil || !st.Cached || !st.Docker.Delegated || len(st.Docker.Usage) != 4 {
		t.Fatalf("delegation failure should fall back to stale snapshot: %+v %v", st, err)
	}
}

func TestSystemStatusWriteFailureIsRedactedAndNonfatal(t *testing.T) {
	f := &fakeDocker{api: "1.47"}
	r := systemRunner(t, f)
	parent := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.SystemStatusPath = filepath.Join(parent, "status.json")
	rep, err := r.RunSystem(context.Background(), Config{}, false)
	if err != nil || !slices.Equal(rep.Errors, []string{"could not write system hygiene status snapshot"}) {
		t.Fatalf("expected a redacted warning and successful pass: %v %v", err, rep.Errors)
	}
}
