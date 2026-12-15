package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRunCaptureReconcilesDispatchRecoveryOnStartupAndPeriodicTick(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell receiver fixture")
	}
	cfg, _ := isolate(t, "[layer]\napi_key = \"\"\n")
	home := os.Getenv("HOME")
	t.Setenv("PEERS_SELF", "test-host")

	cfgDir := filepath.Join(home, ".config", "hev")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "dispatch.toml")
	if err := os.WriteFile(cfgPath, []byte("cap = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_DISPATCH_CONFIG", cfgPath)

	// Install a fake HEV_DISPATCH_RECEIVER wrapper to prove runCapture calls
	// `dispatch recover --json` on startup and periodic scan ticks before died/queue sweeps.
	receiverCalls := filepath.Join(home, "receiver-calls.log")
	receiverScript := filepath.Join(home, "fake-receiver.sh")
	body := "#!/bin/sh\necho \"$*\" >> " + receiverCalls + "\n" +
		"if [ \"$1 $2\" = \"dispatch recover\" ]; then\n" +
		"  printf '{\"swept_at\":\"2026-12-13T18:00:00Z\",\"enabled\":true,\"max_attempts\":3,\"backoff\":\"30s\",\"max_backoff\":\"10m\",\"recovered\":1}\\n'\n" +
		"  exit 0\n" +
		"fi\nexit 0\n"
	if err := os.WriteFile(receiverScript, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_DISPATCH_RECEIVER", receiverScript)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	savedAfter := AfterCycle
	t.Cleanup(func() { AfterCycle = savedAfter })
	cycles := 0
	AfterCycle = func(context.Context, *slog.Logger) bool {
		cycles++
		if cycles >= 2 {
			cancel()
		}
		return false
	}

	primary, err := OpenTarget(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ScanInterval = 5 * time.Millisecond
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := new(daemonMetrics)
	if err := m.runCapture(ctx, cfg, home, primary, nil, nil, logger); err != nil && ctx.Err() == nil {
		t.Fatal(err)
	}

	if n := m.snapshot().Recoveries; n == nil || *n != uint64(cycles) {
		t.Fatal("did not accumulate observed recoveries")
	}
	rawCalls, err := os.ReadFile(receiverCalls)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(rawCalls), "dispatch recover --json") < 2 {
		t.Fatalf("expected startup + periodic recovery sweeps, got:\n%s", string(rawCalls))
	}
	st, err := ReadStatus()
	if err != nil {
		t.Fatal(err)
	}
	if st.Recovery == nil || st.Recovery.Recovered != 1 {
		t.Fatalf("daemon status did not record recovery report: %+v", st.Recovery)
	}
}
