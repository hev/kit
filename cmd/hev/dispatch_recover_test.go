package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
)

func TestDispatchRecoverCLIOperatorControlsAndViews(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PEERS_SELF", "test-host")
	t.Setenv("HEV_ORCHESTRATOR", "")

	cfgDir := filepath.Join(home, ".config", "hev")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "dispatch.toml")
	if err := os.WriteFile(cfgPath, []byte("cap = 2\n[hosts.local]\nlocal = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_DISPATCH_CONFIG", cfgPath)

	// Apply an orchestrator and simulate an abrupt supervisor crash mid-round.
	spec := "---\nkind: orchestrator\nname: cli-orch\ngoal: Keep green\nmode: loop\nevery: 15m\nuntil: goal\nmax_lifetime: 24h\nharness: codex\nreply: owner\nmanages:\n  runs: {names: [run-a]}\nauthority: [say]\n---\nCheck runs.\n"
	if _, err := dispatch.ApplyOrchestrator(spec, false); err != nil {
		t.Fatal(err)
	}
	orchDir := dispatch.OrchestratorDir("cli-orch")
	orchStart := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	deadTok := "18446744073709551001"
	supCreatedJSON := `"` + deadTok + `"`
	if runtime.GOOS == "windows" {
		supCreatedJSON = deadTok
	} else if runtime.GOOS != "linux" {
		deadTok = "utc:1970-01-02T00:00:01.000001Z"
		supCreatedJSON = `"` + deadTok + `"`
	}
	if err := os.WriteFile(filepath.Join(orchDir, "supervisor.json"), []byte(`{"pid":999993,"created":`+supCreatedJSON+`}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateRaw := `{"name":"cli-orch","state":"running","goal":"Keep green","mode":"loop","start":` + mustJSONTime(t, orchStart) + `,"rounds":1}`
	if err := os.WriteFile(filepath.Join(orchDir, "state.json"), []byte(stateRaw+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 0. Unenrolled dead supervisor.json without a recovery.json lease fails closed.
	unenrolledOut, err := runDispatchView(t, "recover", "--dry-run")
	if err != nil {
		t.Fatalf("recover --dry-run on unenrolled orchestrator failed: %v\n%s", err, unenrolledOut)
	}
	if strings.Contains(unenrolledOut, "would recover") || !strings.Contains(unenrolledOut, "unenrolled legacy supervisor without recovery lease") {
		t.Fatalf("expected unenrolled dead supervisor.json to fail closed, got:\n%s", unenrolledOut)
	}

	// Seed a confirmed complete active lease matching supervisor.json and state.json.
	bootOut, err := runDispatchView(t, "recover", "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var initStatus dispatch.RecoveryReport
	if err := json.Unmarshal([]byte(bootOut), &initStatus); err != nil {
		t.Fatal(err)
	}
	recRaw := `{"version":1,"kind":"orch","name":"cli-orch","status":"active","first_seen_at":` + mustJSONTime(t, orchStart) +
		`,"active":{"boot_id":` + mustJSONString(t, initStatus.BootID) + `,"pid":999993,"created":` + mustJSONString(t, deadTok) + `,"attempt_start":` + mustJSONTime(t, orchStart) + `,"phase":"running","round":1,"updated_at":` + mustJSONTime(t, orchStart) + `}}`
	if err := os.WriteFile(filepath.Join(orchDir, "recovery.json"), []byte(recRaw+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run preview reports would-recover without mutating recovery.json.
	out, err := runDispatchView(t, "recover", "--dry-run")
	if err != nil {
		t.Fatalf("recover --dry-run failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "[dry-run]") || !strings.Contains(out, "o-cli-orch") || !strings.Contains(out, "would recover") {
		t.Fatalf("unexpected dry-run output:\n%s", out)
	}

	// 2. Host-wide hold with secret + local path in --reason scrubs both and blocks recovery.
	holdOut, err := runDispatchView(t, "recover", "hold", "--for", "1h", "--reason", "maintenance at /home/hev/secret-path "+fakeLeakKey)
	if err != nil {
		t.Fatalf("recover hold failed: %v\n%s", err, holdOut)
	}
	if strings.Contains(holdOut, "/home/hev") || strings.Contains(holdOut, fakeLeakKey) {
		t.Fatalf("hold output leaked path or secret:\n%s", holdOut)
	}

	statusJSON, err := runDispatchView(t, "recover", "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rep dispatch.RecoveryReport
	if err := json.Unmarshal([]byte(statusJSON), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Hold == nil || strings.Contains(rep.Hold.Reason, fakeLeakKey) || strings.Contains(rep.Hold.Reason, "/home/hev") {
		t.Fatalf("status json hold invalid or unredacted: %+v", rep.Hold)
	}

	heldSweepOut, err := runDispatchView(t, "recover")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(heldSweepOut, "held") {
		t.Fatalf("expected held action in sweep output:\n%s", heldSweepOut)
	}

	// 3. Per-item disable & enable --reset, plus release hold.
	if _, err := runDispatchView(t, "recover", "disable", "o-cli-orch", "--reason", "debugging /tmp/local-path"); err != nil {
		t.Fatal(err)
	}
	if _, err := runDispatchView(t, "recover", "release"); err != nil {
		t.Fatal(err)
	}

	// Show --brief on orchestrator surfaces scrubbed disabled recovery reason.
	var briefBuf bytes.Buffer
	b, err := localOrchestratorBrief("cli-orch", "local", orchDir)
	if err != nil {
		t.Fatal(err)
	}
	printOrchestratorBrief(&briefBuf, b)
	if !strings.Contains(briefBuf.String(), "Recovery:") || !strings.Contains(briefBuf.String(), "disabled") || strings.Contains(briefBuf.String(), "/tmp/local-path") {
		t.Fatalf("orchestrate show --brief missing or unredacted Recovery line:\n%s", briefBuf.String())
	}

	if out, err := runDispatchView(t, "recover", "enable", "o-cli-orch", "--reset"); err != nil || !strings.Contains(out, "attempt counter reset") {
		t.Fatalf("recover enable --reset failed: %v\n%s", err, out)
	}
	// Pre-upgrade orchestrator retains surviving supervisor.json eligibility after hold + disable + release + enable.
	afterHoldDryRun, err := runDispatchView(t, "recover", "--dry-run")
	if err != nil || !strings.Contains(afterHoldDryRun, "o-cli-orch") || !strings.Contains(afterHoldDryRun, "would recover") {
		t.Fatalf("expected o-cli-orch to remain eligible after hold release and enable, got err=%v:\n%s", err, afterHoldDryRun)
	}

	// Replacing state.json generation after bound hold/disable/enable causes recover --dry-run (even after enable --reset) to refuse launch.
	replacedStateRaw := `{"name":"cli-orch","state":"running","goal":"Keep green","mode":"loop","start":` + mustJSONTime(t, time.Now().UTC()) + `,"rounds":2}`
	if err := os.WriteFile(filepath.Join(orchDir, "state.json"), []byte(replacedStateRaw+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runDispatchView(t, "recover", "enable", "o-cli-orch", "--reset"); err != nil {
		t.Fatal(err)
	}
	afterReplaceDryRun, err := runDispatchView(t, "recover", "--dry-run")
	if err != nil || strings.Contains(afterReplaceDryRun, "would recover") {
		t.Fatalf("expected replaced o-cli-orch to be refused after enable --reset, got err=%v:\n%s", err, afterReplaceDryRun)
	}

	// Dispatch show --brief also prints Recovery: when recovery.json has notable state.
	var runBrief bytes.Buffer
	printDispatchBrief(&runBrief, dispatch.Response{
		Active: false,
		Files: map[string]string{
			"meta.json":     `{"name":"demo-run","host":"oven","branch":"d/demo-run"}`,
			"result.json":   `{"exit_code":1}`,
			"recovery.json": `{"version":1,"kind":"run","name":"demo-run","status":"exhausted","attempts":3,"max_attempts":3,"reason":"recovery attempts exhausted (3/3)"}`,
		},
	}, 0)
	if !strings.Contains(runBrief.String(), "Recovery: exhausted: recovery attempts exhausted (3/3)") {
		t.Fatalf("dispatch show --brief missing Recovery summary:\n%s", runBrief.String())
	}
}

func mustJSONTime(t *testing.T, ts time.Time) string {
	t.Helper()
	b, err := json.Marshal(ts)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
