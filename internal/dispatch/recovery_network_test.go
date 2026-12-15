package dispatch

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRecoveryNetworkDefersAndResumes(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 8\n")
	start := time.Date(2026, 12, 13, 17, 50, 0, 0, time.UTC)
	setNow(start.Add(5 * time.Minute))
	worker := createInterruptedWorkerFixture(t, "network-worker", start, false)
	orch := createInterruptedOrchestratorFixture(t, "network-orch", start, 61234)
	setBoot("boot-network-return")
	online, probes, launches := false, 0, 0
	recoveryNetworkReady = func(context.Context) bool { probes++; return online }
	runLauncher = func(string, string) error { launches++; return nil }
	recoveryOrchestratorLauncher = func(string) error { launches++; return nil }
	bounds := map[string]*RecoveryEvidence{}
	for sweep := 1; sweep <= 3; sweep++ {
		rep, err := SweepRecovery(context.Background())
		if err != nil || rep.Deferred != 2 || launches != 0 || probes != sweep {
			t.Fatalf("sweep %d: %+v err=%v probes=%d launches=%d", sweep, rep, err, probes, launches)
		}
		for _, dir := range []string{worker, orch} {
			rec, ok := LoadRecoveryRecord(dir)
			if !ok || rec.Status != "deferred" || rec.Reason != "waiting for network" || rec.Attempts != 0 || rec.Bound == nil {
				t.Fatalf("offline record: %+v", rec)
			}
			if sweep == 1 {
				bounds[dir] = rec.Bound
			} else if !reflect.DeepEqual(bounds[dir], rec.Bound) {
				t.Fatalf("bound changed: %+v -> %+v", bounds[dir], rec.Bound)
			}
		}
	}
	online = true
	rep, err := SweepRecovery(context.Background())
	if err != nil || rep.Recovered != 2 || launches != 2 || probes != 4 {
		t.Fatalf("online: %+v err=%v launches=%d probes=%d", rep, err, launches, probes)
	}
	for _, dir := range []string{worker, orch} {
		rec, _ := LoadRecoveryRecord(dir)
		if rec.Attempts != 1 {
			t.Fatalf("online attempts: %+v", rec)
		}
	}
}

func TestRecoveryNetworkDeferredOperatorControls(t *testing.T) {
	for _, action := range []string{"stop", "close", "disable", "hold"} {
		t.Run(action, func(t *testing.T) {
			setNow, setBoot := setupRecoveryEnv(t, "cap = 8\n")
			start := time.Date(2026, 12, 13, 17, 50, 0, 0, time.UTC)
			setNow(start.Add(5 * time.Minute))
			worker := createInterruptedWorkerFixture(t, "network-control", start, false)
			orch := createInterruptedOrchestratorFixture(t, "network-control-orch", start, 61235)
			setBoot("boot-network-control")
			online := false
			recoveryNetworkReady = func(context.Context) bool { return online }
			runLauncher = func(string, string) error { t.Fatal("worker launched after control"); return nil }
			recoveryOrchestratorLauncher = func(string) error { t.Fatal("orchestrator launched after control"); return nil }
			if rep, err := SweepRecovery(context.Background()); err != nil || rep.Deferred != 2 {
				t.Fatalf("offline: %+v %v", rep, err)
			}
			switch action {
			case "stop":
				for _, dir := range []string{worker, orch} {
					if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
			case "close":
				if _, err := closeRun(worker, Request{Note: "closed while offline"}); err != nil {
					t.Fatal(err)
				}
				// Orchestrators have stop rather than the worker close command.
				if err := os.WriteFile(filepath.Join(orch, "stop"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "disable":
				for _, name := range []string{"network-control", "o-network-control-orch"} {
					if _, err := ControlItemRecovery(name, true, false, "offline review"); err != nil {
						t.Fatal(err)
					}
				}
			case "hold":
				if _, err := SetRecoveryHold(time.Hour, "offline review", "test"); err != nil {
					t.Fatal(err)
				}
			}
			online = true
			for i := 0; i < 2; i++ {
				if rep, err := SweepRecovery(context.Background()); err != nil || rep.Recovered != 0 {
					t.Fatalf("controlled: %+v %v", rep, err)
				}
				for _, dir := range []string{worker, orch} {
					rec, _ := LoadRecoveryRecord(dir)
					if rec.Attempts != 0 {
						t.Fatalf("attempt consumed: %+v", rec)
					}
				}
			}
		})
	}
}

func TestRecoveryNetworkProbeTimeout(t *testing.T) {
	start := time.Now()
	called := false
	// A deterministic blackhole: no response until the dial deadline expires.
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		called = true
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > recoveryNetworkTimeout {
			t.Fatal("unbounded dial")
		}
		if network != "tcp" || address != "blackhole.invalid:443" {
			t.Fatalf("unexpected target %s %s", network, address)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if probeRecoveryEndpoint(context.Background(), "https://blackhole.invalid", 25*time.Millisecond, dial) || !called {
		t.Fatal("blackhole was ready")
	}
	if time.Since(start) > time.Second {
		t.Fatal("probe exceeded bound")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if probeRecoveryEndpoint(ctx, "https://blackhole.invalid", time.Hour, dial) {
		t.Fatal("canceled probe ready")
	}
}

func TestRecoveryNetworkPreservesAcceptedBoot(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 8\n")
	start := time.Date(2026, 12, 13, 17, 50, 0, 0, time.UTC)
	setNow(start.Add(time.Minute))
	worker := createInterruptedWorkerFixture(t, "network-pinned-worker", start, false)
	orch := createInterruptedOrchestratorFixture(t, "network-pinned-orch", start, 61236)
	for _, item := range []struct {
		dir, kind, name, span string
		round                 int
	}{{worker, "run", "network-pinned-worker", "1111111111111111", 0}, {orch, "orch", "network-pinned-orch", "", 1}} {
		markRecoveryChildSignaled(item.dir, item.kind, item.name, start, item.span, "terminated", "running", item.round)
		finishRecoveryActive(item.dir)
	}
	setBoot("boot-network-pinned")
	online := false
	recoveryNetworkReady = func(context.Context) bool { return online }
	launches := 0
	runLauncher = func(string, string) error { launches++; return nil }
	recoveryOrchestratorLauncher = func(string) error { launches++; return nil }
	for _, elapsed := range []time.Duration{2 * time.Minute, 20 * time.Minute} {
		setNow(start.Add(elapsed))
		rep, err := SweepRecovery(context.Background())
		if err != nil || rep.Deferred != 2 || launches != 0 {
			t.Fatalf("offline: %+v %v", rep, err)
		}
		for _, dir := range []string{worker, orch} {
			rec, _ := LoadRecoveryRecord(dir)
			if rec.Bound == nil || rec.LastEnded == nil || rec.LastEnded.AcceptedBootID != "boot-network-pinned" || rec.Attempts != 0 {
				t.Fatalf("lost acceptance: %+v", rec)
			}
		}
	}
	online = true
	if rep, err := SweepRecovery(context.Background()); err != nil || rep.Recovered != 2 || launches != 2 {
		t.Fatalf("online: %+v %v launches=%d", rep, err, launches)
	}
}

func TestRecoveryNetworkConfiguredEndpoint(t *testing.T) {
	setupRecoveryEnv(t, "")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	endpoint := "http://" + listener.Addr().String()
	for _, key := range []string{"HEVLAYER_ENDPOINT", "LAYER_ENDPOINT"} {
		t.Setenv(key, "")
	}
	cfg := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("HEV_CONFIG", cfg)
	if err := os.WriteFile(cfg, []byte("[layer]\nendpoint = \""+endpoint+"\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if !probeRecoveryNetwork(context.Background()) {
		t.Fatal("configured listening endpoint offline")
	}
	t.Setenv("HEVLAYER_ENDPOINT", "http://127.0.0.1:0")
	if probeRecoveryNetwork(context.Background()) {
		t.Fatal("environment override ignored")
	}
	t.Setenv("HEVLAYER_ENDPOINT", strings.Replace(endpoint, "http:", "https:", 1))
	if !probeRecoveryNetwork(context.Background()) {
		t.Fatal("TCP readiness should not require TLS or credentials")
	}
}
