package dispatch

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func diedTestRun(t *testing.T, name string, r Result, reply string) string {
	t.Helper()
	dir := filepath.Join(Root(), name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	m := Meta{Start: r.Start, Branch: "d/" + name}
	m.Name, m.Host, m.Reply = name, "worker-host", reply
	if err := WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(filepath.Join(dir, "result.json"), r); err != nil {
		t.Fatal(err)
	}
	return dir
}

func diedTestResult(t *testing.T, dir string) Result {
	t.Helper()
	var r Result
	if err := readJSON(filepath.Join(dir, "result.json"), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDiedSweepNotifiesOncePerAttemptAfterWatermark(t *testing.T) {
	queueTestHome(t)
	now := time.Now().UTC()
	diedTestRun(t, "historical", Result{Start: now.Add(-time.Hour)}, "foh/original")
	start := now.Add(time.Second)
	var calls []time.Time
	var send func(context.Context, []string, Meta, Result) error
	send = func(_ context.Context, _ []string, m Meta, r Result) error {
		if State(&r, false) != "died" || m.Reply != "foh/new" || m.Name != "worker" {
			t.Fatalf("unexpected notice: %s %s %s", m.Name, m.Reply, State(&r, false))
		}
		for _, want := range []string{m.Host, m.Name, m.Branch, "hev dispatch show", "hev dispatch logs"} {
			if !strings.Contains(noticeSummary(m, r), want) {
				t.Fatalf("notice missing %q: %s", want, noticeSummary(m, r))
			}
		}
		calls = append(calls, r.Start)
		// A second sweeper can inspect the result while delivery is in flight.
		return sweepDiedRuns(context.Background(), r.Start.Add(diedLaunchGrace), func(context.Context, []string, Meta, Result) error {
			t.Fatal("attempt was claimed again during delivery")
			return nil
		})
	}
	sweep := func(at time.Time, want int) {
		t.Helper()
		if err := sweepDiedRuns(context.Background(), at, send); err != nil {
			t.Fatal(err)
		}
		if len(calls) != want {
			t.Fatalf("sent %d notices, want %d", len(calls), want)
		}
	}
	sweep(now, 0)
	dir := diedTestRun(t, "worker", Result{Start: start}, "foh/new")
	sweep(start.Add(time.Second), 0)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDiedSweepSupervisorFixture$")
	child.Env = append(os.Environ(), "HEV_TEST_DIED_SUPERVISOR=1")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	if err := writeProcessRecord(filepath.Join(dir, "supervisor.json"), child.Process.Pid); err != nil {
		t.Fatal(err)
	}
	sweep(start.Add(diedLaunchGrace), 0)
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	sweep(start.Add(diedLaunchGrace), 1)
	sweep(start.Add(time.Minute), 1)
	if r := diedTestResult(t, dir); !r.DiedNoticeStart.Equal(start) || r.NotifyError != "" || State(&r, false) != "died" {
		t.Fatalf("first attempt state: %+v", r)
	}

	newStart := start.Add(2 * time.Minute)
	diedTestRun(t, "worker", Result{Start: newStart}, "foh/new")
	sweep(newStart.Add(diedLaunchGrace), 2)
	sweep(newStart.Add(time.Minute), 2)
	if !calls[0].Equal(start) || !calls[1].Equal(newStart) {
		t.Fatalf("wrong attempts notified: %v", calls)
	}
}

func TestDiedSweepSupervisorFixture(t *testing.T) {
	if os.Getenv("HEV_TEST_DIED_SUPERVISOR") == "1" {
		time.Sleep(time.Minute)
	}
}

func TestDiedSweepRejectsNonDiedRuns(t *testing.T) {
	queueTestHome(t)
	now := time.Now().UTC()
	send := func(_ context.Context, _ []string, m Meta, _ Result) error {
		if m.Name != "eligible" {
			t.Fatalf("unexpected notice for %s", m.Name)
		}
		return nil
	}
	if err := sweepDiedRuns(context.Background(), now, send); err != nil {
		t.Fatal(err)
	}
	start := now.Add(time.Second)
	for name, r := range map[string]Result{
		"eligible": {}, "completed": {End: start}, "closed": {ClosedAt: start},
		"halted": {Halted: true}, "stopped": {Stopped: true},
		"unconfirmed": {LaunchUnconfirmed: true}, "admitting": {},
	} {
		r.Start = start
		dir := diedTestRun(t, name, r, "foh/new")
		if name == "admitting" {
			if err := reserve(dir); err != nil {
				t.Fatal(err)
			}
		}
	}
	diedTestRun(t, "no-target", Result{Start: start}, "")
	if err := sweepDiedRuns(context.Background(), start.Add(diedLaunchGrace), send); err != nil {
		t.Fatal(err)
	}
	if r := diedTestResult(t, filepath.Join(Root(), "eligible")); !r.DiedNoticeStart.Equal(start) {
		t.Fatal("eligible run was not notified")
	}
}

func TestDiedSweepFailureIsBoundedRecordedAndAdoptable(t *testing.T) {
	queueTestHome(t)
	now := time.Now().UTC()
	if err := sweepDiedRuns(context.Background(), now, nil); err != nil {
		t.Fatal(err)
	}
	start := now.Add(time.Second)
	dir := diedTestRun(t, "unreachable", Result{Start: start}, "foh/old")
	calls := 0
	send := func(ctx context.Context, _ []string, _ Meta, _ Result) error {
		calls++
		<-ctx.Done()
		return errors.New("private-token /private/host/path")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	at := start.Add(diedLaunchGrace)
	if err := sweepDiedRuns(ctx, at, send); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
	r := diedTestResult(t, dir)
	if r.NotifyError != "died notification delivery interrupted: context deadline exceeded" || !r.DiedNoticeStart.Equal(start) {
		t.Fatalf("unexpected persisted failure: %q", r.NotifyError)
	}
	if err := sweepDiedRuns(context.Background(), at, send); err != nil || calls != 1 {
		t.Fatalf("failure was retried automatically: calls=%d err=%v", calls, err)
	}

	if runtime.GOOS != "windows" {
		output := filepath.Join(t.TempDir(), "notice")
		t.Setenv("HEV_TEST_DIED_OUTPUT", output)
		config := "notify = ['sh', '-c', 'printf \"%s\\n\" \"$@\" > \"$HEV_TEST_DIED_OUTPUT\"', 'notice', '{reply}', '{state}', '{summary}']\n"
		if err := os.WriteFile(ConfigPath(""), []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		adopt, err := AdoptRun("unreachable", "foh/new")
		if err != nil || !adopt.Retried || adopt.RetryError != "" {
			t.Fatalf("adopt = %+v, %v", adopt, err)
		}
		body, err := os.ReadFile(output)
		if err != nil || !strings.HasPrefix(string(body), "foh/new\ndied\nsupervisor died on worker-host") {
			t.Fatalf("adopt notice = %q, %v", body, err)
		}
		r = diedTestResult(t, dir)
		if r.NotifyError != "" || !r.DiedNoticeStart.Equal(start) {
			t.Fatalf("adopt lost attempt claim or retained failure: %+v", r)
		}
	}
}
