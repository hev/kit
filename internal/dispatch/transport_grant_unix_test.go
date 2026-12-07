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
	"testing"
	"time"

	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/internal/testenv"
)

const testGrant = "hevg_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

// grantHosts writes an endpoint with a grant credential for buildbox.
func grantHosts(t *testing.T, url string, grant bool) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	body := "[peers.hosts.buildbox]\nurl = \"" + url + "\"\ntoken = \"secret-token-0123456789abcdefghijklmnop\"\n"
	if grant {
		body += "grant = \"" + testGrant + "\"\n"
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_CONFIG", path)
}

type grantSeen struct {
	Body  map[string]any
	Grant string
	Key   string
}

// fakeGrantHEVD answers grant requests with status, recording each one.
func fakeGrantHEVD(t *testing.T, status int, seen *[]grantSeen) string {
	t.Helper()
	var mu = make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu <- struct{}{}
		defer func() { <-mu }()
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		*seen = append(*seen, grantSeen{Body: body, Grant: r.Header.Get(HEVDGrantHeader), Key: r.Header.Get(HEVDIdempotencyHeader)})
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"refused here"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(Response{Message: "via-hevd"})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Rule (hevd success means zero SSH): every grant action reaches hevd with
// the grant credential, a fresh valid idempotency key for each mutation,
// none of the client's launch authority, and no ssh call.
func TestGrantActionsUseHEVDWithZeroSSH(t *testing.T) {
	sshRan := sshProbe(t, false)
	var seen []grantSeen
	grantHosts(t, fakeGrantHEVD(t, http.StatusOK, &seen), true)
	actions := []string{"start", "say", "stop", "close", "steer", "admission-add", "admission-remove", "admission-ls"}
	for _, action := range actions {
		q := Request{Action: action, Name: "run-a", Cap: 9, Workspace: "hosted", Meta: Meta{Sender: "local:hev", RequestedBy: "local:hev", Namespace: "ns", HarnessWrapper: []string{"wrap"}, ConfigPath: "/x", TraceID: "abc"}}
		if strings.HasPrefix(action, "admission") {
			q.Name, q.URL = "", "https://example.com/r.git"
		}
		r, err := RPC(context.Background(), Host{SSH: "buildbox"}, q)
		if err != nil || r.Message != "via-hevd" {
			t.Fatal(action, r, err)
		}
	}
	if sshRan() {
		t.Fatal("ssh ran for a grant action with a configured grant")
	}
	if len(seen) != len(actions) {
		t.Fatalf("hevd saw %d requests for %d actions", len(seen), len(actions))
	}
	keys := map[string]bool{}
	for i, s := range seen {
		if s.Grant != testGrant {
			t.Fatal("grant credential missing", i)
		}
		for _, banned := range []string{"cap", "workspace", "meta", "transfer", "orchestrator", "sender", "requested_by"} {
			if _, ok := s.Body[banned]; ok {
				t.Fatalf("%s carried %q: %v", actions[i], banned, s.Body)
			}
		}
		if HEVDMutation(actions[i]) {
			if !hevdnet.ValidIdempotencyKey(s.Key) || keys[s.Key] {
				t.Fatalf("%s key %q invalid or reused", actions[i], s.Key)
			}
			keys[s.Key] = true
		} else if s.Key != "" {
			t.Fatalf("read %s sent a key", actions[i])
		}
	}
}

// Rule (no fallback, safe mutations): a grant mutation whose endpoint is
// wedged, errors or answers 202 fails within the bound as outcome unknown,
// is sent exactly once and never over SSH; refused and unreachable ones are
// definitive transport errors, also without SSH.
func TestGrantMutationFailuresNeverRetryOrUseSSH(t *testing.T) {
	defer testenv.ShortHEVDBounds(t)()
	var errSeen, acceptedSeen, refusedSeen []grantSeen
	cases := []struct {
		name, url string
		seen      *[]grantSeen
		unknown   bool
	}{
		{"blackhole", "http://" + testenv.Blackhole(t), nil, true},
		{"server-error", fakeGrantHEVD(t, http.StatusInternalServerError, &errSeen), &errSeen, true},
		{"accepted-pending", fakeGrantHEVD(t, http.StatusAccepted, &acceptedSeen), &acceptedSeen, true},
		{"refused", "http://127.0.0.1:1", nil, false},
		{"forbidden", fakeGrantHEVD(t, http.StatusForbidden, &refusedSeen), &refusedSeen, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sshRan := sshProbe(t, false)
			grantHosts(t, c.url, true)
			start := time.Now()
			_, err := RPC(context.Background(), Host{SSH: "buildbox"}, Request{Action: "start", Name: "run-a", Order: "---\nname: run-a\nhost: buildbox\nrepo: kit\n---\nx\n"})
			if err == nil {
				t.Fatal("failure reported as success")
			}
			if IsOutcomeUnknown(err) != c.unknown {
				t.Fatalf("outcome-unknown=%v for %v", IsOutcomeUnknown(err), err)
			}
			if c.unknown && (!strings.Contains(err.Error(), "inspect") || !strings.Contains(err.Error(), "ik_")) {
				t.Fatal("ambiguous outcome does not ask for inspection:", err)
			}
			if !c.unknown && !IsTransportError(err) {
				t.Fatal("definitive failure is not a transport error:", err)
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Fatalf("took %v, past the hevd bound", took)
			}
			if sshRan() {
				t.Fatal("ssh ran after a hevd failure")
			}
			if c.seen != nil && len(*c.seen) != 1 {
				t.Fatalf("sent %d times", len(*c.seen))
			}
			if strings.Contains(err.Error(), testGrant) || strings.Contains(err.Error(), "secret-token") {
				t.Fatal("error leaks a credential:", err)
			}
		})
	}
}

// Rule: what a grant cannot carry is decided before any network call.
// Owner-authority requests and mutations to a reads-only endpoint use SSH
// under auto transport and are refused under transport = "hevd"; a grant
// endpoint never sees them.
func TestGrantRoutingByOperationClass(t *testing.T) {
	var seen []grantSeen
	url := fakeGrantHEVD(t, http.StatusOK, &seen)
	owner := []Request{
		{Action: "start", Name: "run-a", Transfer: []byte("bundle")},
		{Action: "start", Name: "run-a", Orchestrator: "fleet"},
		{Action: "start", Name: "run-a", Meta: Meta{Parent: "p"}},
		{Action: "say", Name: "run-a", Resolve: "db", Note: "x"},
		{Action: "say", Name: "run-a", FromValidation: true},
		{Action: "start", Name: "run-a", AdmissionOnly: true},
		{Action: "rework", Name: "run-a"},
		{Action: "update"},
		{Action: "orchestrator-apply"},
		{Action: "review-fetch", Name: "run-a", Bundle: true},
	}
	grantHosts(t, url, true)
	for _, q := range owner {
		if via, _, err := hostTransport(Host{SSH: "buildbox"}, q); err != nil || via != TransportSSH {
			t.Fatalf("auto %s chose %q: %v", q.Action, via, err)
		}
		if _, _, err := hostTransport(Host{SSH: "buildbox", Transport: TransportHEVD}, q); err == nil {
			t.Fatalf("transport hevd did not refuse %s", q.Action)
		}
	}
	// End to end for two of them: auto runs ssh, hevd refuses without ssh.
	for _, q := range []Request{owner[0], owner[6]} {
		sshRan := sshProbe(t, false)
		if _, err := RPC(context.Background(), Host{SSH: "buildbox"}, q); err != nil || !sshRan() {
			t.Fatalf("auto %s did not use ssh: %v", q.Action, err)
		}
		sshRan = sshProbe(t, false)
		if _, err := RPC(context.Background(), Host{SSH: "buildbox", Transport: TransportHEVD}, q); err == nil || sshRan() {
			t.Fatalf("transport hevd did not refuse %s: %v", q.Action, err)
		}
	}
	// A reads-only endpoint keeps mutations on SSH, or refuses under hevd.
	grantHosts(t, url, false)
	sshRan := sshProbe(t, false)
	if _, err := RPC(context.Background(), Host{SSH: "buildbox"}, Request{Action: "stop", Name: "run-a"}); err != nil || !sshRan() {
		t.Fatal("reads-only endpoint mutation did not use ssh", err)
	}
	sshRan = sshProbe(t, false)
	if _, err := RPC(context.Background(), Host{SSH: "buildbox", Transport: TransportHEVD}, Request{Action: "stop", Name: "run-a"}); err == nil || sshRan() || !strings.Contains(err.Error(), "no owner key or grant credential") {
		t.Fatal("transport hevd without a grant was not refused", err)
	}
	if len(seen) != 0 {
		t.Fatalf("hevd saw %d requests it must not serve", len(seen))
	}
}

// Rule: an invalid endpoint (bad url, short token, malformed grant, group-
// readable host file) refuses rather than choosing SSH.
func TestInvalidEndpointRefusesTransport(t *testing.T) {
	for name, body := range map[string]string{
		"bad-url":     "url = \"ftp://x\"\ntoken = \"secret-token-0123456789abcdefghijklmnop\"\n",
		"short-token": "url = \"http://127.0.0.1:9\"\ntoken = \"short\"\n",
		"bad-grant":   "url = \"http://127.0.0.1:9\"\ntoken = \"secret-token-0123456789abcdefghijklmnop\"\ngrant = \"nope\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			os.WriteFile(path, []byte("[peers.hosts.buildbox]\n"+body), 0600)
			t.Setenv("HEV_CONFIG", path)
			sshRan := sshProbe(t, false)
			for _, action := range []string{"list", "stop"} {
				_, err := RPC(context.Background(), Host{SSH: "buildbox"}, Request{Action: action, Name: "run-a"})
				if err == nil || sshRan() || !strings.Contains(err.Error(), "not choosing a transport") {
					t.Fatal(action, err, sshRan())
				}
			}
		})
	}
	dir := t.TempDir()
	t.Setenv("HEV_CONFIG", filepath.Join(dir, "config.toml"))
	os.MkdirAll(filepath.Join(dir, "peers-hosts"), 0700)
	os.WriteFile(filepath.Join(dir, "peers-hosts", "buildbox.toml"), []byte("url = \"http://127.0.0.1:9\"\ntoken = \"secret-token-0123456789abcdefghijklmnop\"\n"), 0644)
	sshRan := sshProbe(t, false)
	if _, err := RPC(context.Background(), Host{SSH: "buildbox"}, Request{Action: "list"}); err == nil || sshRan() || strings.Contains(err.Error(), "secret-token") {
		t.Fatal("group-readable endpoint file accepted", err)
	}
}

// Kept: a host's endpoint setting names its [peers.hosts] entry when the
// SSH alias is an address.
func TestEndpointNameOverridesSSHAlias(t *testing.T) {
	var seen []grantSeen
	url := fakeGrantHEVD(t, http.StatusOK, &seen)
	grantHosts(t, url, true)
	sshRan := sshProbe(t, false)
	if _, err := RPC(context.Background(), Host{SSH: "hev@100.64.0.9", Endpoint: "buildbox"}, Request{Action: "stop", Name: "run-a"}); err != nil || sshRan() || len(seen) != 1 {
		t.Fatal(err, sshRan(), len(seen))
	}
}
