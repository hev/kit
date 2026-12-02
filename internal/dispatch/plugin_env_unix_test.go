//go:build !windows

package dispatch

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func allowChildProbes(*testing.T) {}

func TestPluginOnlyEnvUnix(t *testing.T) {
	spec, dump := testPluginOnlyEnv(t)
	t.Setenv("HEV_ORCHESTRATOR", "parent")
	t.Setenv("DISPATCH_ALLOWED", "forwarded")
	rejectTmux(t)
	dir := filepath.Join(Root(), "env-supervisor")
	if e := os.MkdirAll(filepath.Join(dir, "wt"), 0700); e != nil {
		t.Fatal(e)
	}
	m := Meta{Start: time.Now().UTC(), LaunchResolved: true, LaunchEnv: []string{pluginSecret, "HEV_ORCHESTRATOR", "DISPATCH_ALLOWED", "DISPATCH_ENV_DUMP"}, Order: Order{Name: "env-supervisor", Repo: "app"}}
	if e := WriteJSON(filepath.Join(dir, "meta.json"), m); e != nil {
		t.Fatal(e)
	}
	if e := launch(dir, "env-supervisor"); e != nil {
		t.Fatal(e)
	}
	env := readEnvDump(t, dump, filepath.Base(os.Args[0]))
	assertSupervisorEnvironment(t, env)
	exe := filepath.Join(t.TempDir(), "orchestrator-env")
	installEnvDump(t, filepath.Dir(exe), filepath.Base(exe))
	if _, err := launchOrchestratorDetached(exe, spec.Name); err != nil {
		t.Fatal(err)
	}
	assertSupervisorEnvironment(t, readEnvDump(t, dump, filepath.Base(exe)))
}

func assertSupervisorEnvironment(t *testing.T, env []string) {
	t.Helper()
	if !slices.Contains(env, "DISPATCH_ALLOWED=forwarded") {
		t.Fatal("supervisor environment not forwarded")
	}
	for _, key := range []string{pluginSecret, otherSecret, "HEV_ORCHESTRATOR"} {
		if hasEnv(env, key) {
			t.Fatalf("supervisor received %s", key)
		}
	}
}
