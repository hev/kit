//go:build !windows

package dispatch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hev/kit/internal/testenv"
)

// sshProbe puts an ssh stub first on PATH. It records that it ran and
// answers like `hev dispatch rpc`, or sleeps when hang is set.
func sshProbe(t *testing.T, hang bool) func() bool {
	t.Helper()
	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-called")
	body := "#!/bin/sh\n: > '" + marker + "'\ncat >/dev/null\nprintf '{\"names\":[\"via-ssh\"]}\\n'\n"
	if hang {
		body = "#!/bin/sh\n: > '" + marker + "'\nexec sleep 30\n"
	}
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}
}

// hevdHosts writes a [peers.hosts] table naming url for buildbox.
func hevdHosts(t *testing.T, url string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[peers.hosts.buildbox]\nurl = \""+url+"\"\ntoken = \"secret-token-0123456789abcdefghijklmnop\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_CONFIG", path)
}

func fakeHEVD(t *testing.T, status int, hits *atomic.Int32, seen *Request) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != HEVDRPCPath || r.Header.Get("Authorization") != "Bearer secret-token-0123456789abcdefghijklmnop" {
			t.Errorf("unexpected request %s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		if seen != nil {
			_ = json.NewDecoder(r.Body).Decode(seen)
		}
		if status != http.StatusOK {
			http.Error(w, "nope", status)
			return
		}
		_ = json.NewEncoder(w).Encode(Response{Names: []string{"via-hevd"}, Running: 2})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Rule: a served read to a host with an endpoint goes through hevd and runs
// no ssh; the request carries only the fields the read needs.
func TestHEVDReadMakesZeroSSHCalls(t *testing.T) {
	sshRan := sshProbe(t, false)
	var hits atomic.Int32
	var seen Request
	hevdHosts(t, fakeHEVD(t, http.StatusOK, &hits, &seen))
	for _, action := range []string{"list", "show", "orchestrator-notices"} {
		r, err := RPC(context.Background(), Host{SSH: "buildbox"}, Request{Action: action, Name: "run-a", Cap: 9, Transfer: []byte("x"), Meta: Meta{Order: Order{Name: "smuggled"}}})
		if err != nil || len(r.Names) != 1 || r.Names[0] != "via-hevd" {
			t.Fatal(action, r, err)
		}
		if seen.Action != action || seen.Cap != 0 || seen.Transfer != nil || seen.Meta.Name != "" {
			t.Fatalf("%s request not sanitized: %+v", action, seen)
		}
	}
	if sshRan() || hits.Load() != 3 {
		t.Fatalf("ssh ran=%v hevd hits=%d", sshRan(), hits.Load())
	}
}

// Rule: a configured endpoint that is wedged, refuses or answers an error
// returns a transport error within its bound and never runs ssh.
func TestHEVDFailureNeverFallsBackToSSH(t *testing.T) {
	defer testenv.ShortHEVDBounds(t)()
	var hits atomic.Int32
	cases := map[string]string{
		"blackhole": "http://" + testenv.Blackhole(t),
		"refused":   "http://127.0.0.1:1",
		"error":     fakeHEVD(t, http.StatusInternalServerError, &hits, nil),
		"forbidden": fakeHEVD(t, http.StatusForbidden, &hits, nil),
	}
	for name, url := range cases {
		t.Run(name, func(t *testing.T) {
			sshRan := sshProbe(t, false)
			hevdHosts(t, url)
			start := time.Now()
			_, err := RPC(context.Background(), Host{SSH: "buildbox"}, Request{Action: "list"})
			if err == nil || !IsTransportError(err) {
				t.Fatalf("want transport error, got %v", err)
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Fatalf("took %v, past the hevd bound", took)
			}
			if sshRan() {
				t.Fatal("ssh ran after a hevd failure")
			}
			if strings.Contains(err.Error(), "secret-token-0123456789abcdefghijklmnop") {
				t.Fatal("error leaks the token:", err)
			}
		})
	}
}

// Rule: Inventory (hev dispatch ls/hosts) reports a wedged hevd host as
// unreachable within the bound instead of hanging.
func TestInventoryWedgedHEVDIsBounded(t *testing.T) {
	defer testenv.ShortHEVDBounds(t)()
	sshRan := sshProbe(t, false)
	hevdHosts(t, "http://"+testenv.Blackhole(t))
	start := time.Now()
	inv := Inventory(Config{Hosts: map[string]Host{"buildbox": {SSH: "buildbox", Cap: 2}}}, "")
	if r := inv["buildbox"]; r.Reachable || !strings.Contains(r.Error, "not falling back to ssh") {
		t.Fatalf("%+v", r)
	}
	if took := time.Since(start); took > 3*time.Second || sshRan() {
		t.Fatalf("took %v, ssh ran=%v", took, sshRan())
	}
}

// Rule: an older hevd's authenticated 404 is definitive, so auto transport
// uses SSH; a host that selects transport hevd refuses instead.
func TestHEVDNotServedUsesSSHOnlyInAuto(t *testing.T) {
	var hits atomic.Int32
	hevdHosts(t, fakeHEVD(t, http.StatusNotFound, &hits, nil))
	sshRan := sshProbe(t, false)
	r, err := RPC(context.Background(), Host{SSH: "buildbox"}, Request{Action: "list"})
	if err != nil || !sshRan() || len(r.Names) != 1 || r.Names[0] != "via-ssh" {
		t.Fatal(r, err, sshRan())
	}
	sshRan = sshProbe(t, false)
	_, err = RPC(context.Background(), Host{SSH: "buildbox", Transport: TransportHEVD}, Request{Action: "list"})
	if err == nil || sshRan() {
		t.Fatal("explicit hevd transport used ssh", err)
	}
}

// Kept: explicit legacy SSH still works when selected, even with an
// endpoint configured, and actions hevd does not serve still use SSH.
func TestExplicitSSHAndUnservedActions(t *testing.T) {
	var hits atomic.Int32
	hevdHosts(t, fakeHEVD(t, http.StatusOK, &hits, nil))
	sshRan := sshProbe(t, false)
	r, err := RPC(context.Background(), Host{SSH: "buildbox", Transport: TransportSSH}, Request{Action: "list"})
	if err != nil || !sshRan() || r.Names[0] != "via-ssh" || hits.Load() != 0 {
		t.Fatal(r, err, sshRan(), hits.Load())
	}
	sshRan = sshProbe(t, false)
	if _, err := RPC(context.Background(), Host{SSH: "buildbox"}, Request{Action: "stop", Name: "run-a"}); err != nil || !sshRan() || hits.Load() != 0 {
		t.Fatal("mutation did not stay on ssh", err, hits.Load())
	}
	// A host that selects hevd but has no endpoint is refused, not sent over SSH.
	sshRan = sshProbe(t, false)
	if _, err := RPC(context.Background(), Host{SSH: "elsewhere", Transport: TransportHEVD}, Request{Action: "list"}); err == nil || sshRan() {
		t.Fatal("missing endpoint was not refused", err)
	}
	if _, err := RPC(context.Background(), Host{SSH: "buildbox", Transport: "carrier-pigeon"}, Request{Action: "list"}); err == nil {
		t.Fatal("unknown transport accepted")
	}
}

// Rule: an unreadable endpoint table refuses a served read instead of
// guessing SSH, and does not quote the file.
func TestUnreadableEndpointTableRefuses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[peers]\ntoken = \"leak-me\"\nlisten = 5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_CONFIG", path)
	sshRan := sshProbe(t, false)
	_, err := RPC(context.Background(), Host{SSH: "buildbox"}, Request{Action: "list"})
	if err == nil || sshRan() || strings.Contains(err.Error(), "leak-me") || strings.Contains(err.Error(), path) {
		t.Fatal(err, sshRan())
	}
}

// Rule: legacy SSH without a caller deadline is still bounded, and a read
// that times out is not retried.
func TestWedgedSSHIsBounded(t *testing.T) {
	t.Setenv("HEV_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	sshProbe(t, true)
	old := sshReadTimeout
	sshReadTimeout = time.Second
	defer func() { sshReadTimeout = old }()
	start := time.Now()
	_, err := RPC(context.Background(), Host{SSH: "buildbox"}, Request{Action: "list"})
	if err == nil || !IsTransportError(err) {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("wedged ssh held the caller for %v", took)
	}
}

// Rule: a mutation whose SSH outcome is unknown says so and is attempted
// exactly once.
func TestAmbiguousMutationIsNotRetried(t *testing.T) {
	t.Setenv("HEV_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	bin := t.TempDir()
	count := filepath.Join(bin, "count")
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\necho x >> '"+count+"'\ncat >/dev/null\nexit 255\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, err := RPC(context.Background(), Host{SSH: "buildbox"}, Request{Action: "stop", Name: "run-a"})
	if err == nil || !strings.Contains(err.Error(), "outcome is unknown") {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(count)
	if strings.Count(string(b), "x") != 1 {
		t.Fatalf("mutation attempted %d times", strings.Count(string(b), "x"))
	}
}
