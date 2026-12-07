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

const testOwner = "hevo_OOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOOO"

// ownerHosts writes an endpoint for buildbox with an owner key and,
// optionally, a grant credential.
func ownerHosts(t *testing.T, url string, grant bool) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	body := "[peers.hosts.buildbox]\nurl = \"" + url + "\"\ntoken = \"secret-token-0123456789abcdefghijklmnop\"\nowner = \"" + testOwner + "\"\n"
	if grant {
		body += "grant = \"" + testGrant + "\"\n"
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_CONFIG", path)
}

type ownerSeen struct {
	Body         map[string]any
	Owner, Grant string
	Key          string
}

func fakeOwnerHEVD(t *testing.T, status int, seen *[]ownerSeen) string {
	t.Helper()
	mu := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu <- struct{}{}
		defer func() { <-mu }()
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		*seen = append(*seen, ownerSeen{Body: body, Owner: r.Header.Get(HEVDOwnerHeader), Grant: r.Header.Get(HEVDGrantHeader), Key: r.Header.Get(HEVDIdempotencyHeader)})
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"refused here"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(Response{Message: "via-hevd-owner", Active: false})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// ownerRequests are the owner-authority operations the order moves:
// validate (reserve, result, and a start carrying a validation record),
// rework, retry, amend, adopt, resolve, compact, close, stop, say, and the
// orchestrator's apply, say, wake, stop, retire, adopt, follow's
// admission-only registration and an orchestrator-identity start.
var ownerRequests = []Request{
	{Action: "validation-reserve", Name: "run-a"},
	{Action: "validation-result", Name: "run-a"},
	{Action: "start", Name: "v-run-a", Order: "x", ValidationRecord: ValidationRecord{Name: "run-a"}},
	{Action: "rework", Name: "run-a", Note: "again"},
	{Action: "rework", Name: "run-a", FromValidation: true},
	{Action: "retry", Name: "run-a"},
	{Action: "amend", Name: "run-a", Order: "x"},
	{Action: "adopt", Name: "run-a", To: "laptop/foh"},
	{Action: "say", Name: "run-a", Resolve: "db", Note: "use pg"},
	{Action: "compact", Name: "run-a"},
	{Action: "close", Name: "run-a"},
	{Action: "stop", Name: "run-a"},
	{Action: "say", Name: "run-a", Note: "hi"},
	{Action: "orchestrator-apply", Name: "fleet", Order: "spec"},
	{Action: "orchestrator-apply", Name: "follow-1", Order: "spec", ScopeOwner: &Host{SSH: "oven"}, AdmissionOnly: true},
	{Action: "orchestrator-scope-remove", Name: "follow-1"},
	{Action: "peer-send", Name: "o-fleet", Note: "hi"},
	{Action: "wake", Name: "o-fleet"},
	{Action: "stop", Name: "o-fleet"},
	{Action: "retire", Name: "o-fleet"},
	{Action: "adopt", Name: "o-fleet", To: "laptop/foh"},
	{Action: "start", Name: "run-b", Order: "x", Orchestrator: "fleet"},
	{Action: "orchestrator-notice-ack", IDs: []string{"n1"}},
	{Action: "say", Name: "o-fleet", Note: "hi"},
	{Action: "close", Name: "o-fleet"},
	{Action: "steer", Name: "o-fleet", Note: "hi"},
}

// Rule (owner key routes owner authority to hevd): with an owner key on the
// endpoint, every owner-authority operation goes to hevd with the owner key
// (never the grant, even when one is configured), the full request (its
// owner fields intact), a fresh idempotency key per mutation and no ssh.
func TestOwnerActionsUseHEVDWithZeroSSH(t *testing.T) {
	t.Setenv("HEV_ORCHESTRATOR", "")
	sshRan := sshProbe(t, false)
	var seen []ownerSeen
	ownerHosts(t, fakeOwnerHEVD(t, http.StatusOK, &seen), true)
	for _, q := range ownerRequests {
		if _, err := rpcTransport(context.Background(), Host{SSH: "buildbox", Transport: TransportHEVD}, q); err != nil {
			t.Fatal(q.Action, q.Name, err)
		}
	}
	if sshRan() {
		t.Fatal("ssh ran for an owner action with an owner key")
	}
	if len(seen) != len(ownerRequests) {
		t.Fatalf("hevd saw %d of %d", len(seen), len(ownerRequests))
	}
	keys := map[string]bool{}
	for i, s := range seen {
		q := ownerRequests[i]
		if s.Owner != testOwner || s.Grant != "" {
			t.Fatalf("%s: owner %q grant %q", q.Action, s.Owner, s.Grant)
		}
		if s.Body["action"] != q.Action {
			t.Fatalf("body %v", s.Body)
		}
		if !hevdnet.ValidIdempotencyKey(s.Key) || keys[s.Key] {
			t.Fatalf("%s key %q invalid or reused", q.Action, s.Key)
		}
		keys[s.Key] = true
	}
	if seen[8].Body["resolve"] != "db" || seen[21].Body["orchestrator"] != "fleet" || seen[14].Body["admission_only"] != true {
		t.Fatal("owner fields dropped")
	}
	// Owner reads carry no key.
	seen = nil
	if _, err := rpcTransport(context.Background(), Host{SSH: "buildbox"}, Request{Action: "admission-ls"}); err != nil || len(seen) != 1 || seen[0].Key != "" || seen[0].Owner != testOwner {
		t.Fatal("owner read:", err, seen)
	}
}

// Rule (no silent fallback): an owner mutation whose endpoint refuses,
// errors, answers 202, is wedged or is down fails within the hevd bound and
// never runs ssh; once the connection opened it is outcome unknown and
// names its idempotency key; it is sent exactly once; no error carries the
// owner key or the listener token.
func TestOwnerMutationFailuresNeverRetryOrUseSSH(t *testing.T) {
	defer testenv.ShortHEVDBounds(t)()
	var errSeen, acceptedSeen, refusedSeen, unauthSeen, missingSeen []ownerSeen
	cases := []struct {
		name, url string
		seen      *[]ownerSeen
		unknown   bool
	}{
		{"blackhole", "http://" + testenv.Blackhole(t), nil, true},
		{"server-error", fakeOwnerHEVD(t, http.StatusInternalServerError, &errSeen), &errSeen, true},
		{"accepted-pending", fakeOwnerHEVD(t, http.StatusAccepted, &acceptedSeen), &acceptedSeen, true},
		{"refused", "http://127.0.0.1:1", nil, false},
		{"forbidden", fakeOwnerHEVD(t, http.StatusForbidden, &refusedSeen), &refusedSeen, false},
		{"revoked", fakeOwnerHEVD(t, http.StatusUnauthorized, &unauthSeen), &unauthSeen, false},
		{"older-hevd", fakeOwnerHEVD(t, http.StatusNotFound, &missingSeen), &missingSeen, false},
	}
	for _, c := range cases {
		for _, q := range []Request{{Action: "rework", Name: "run-a", Note: "x"}, {Action: "orchestrator-apply", Name: "fleet", Order: "spec"}, {Action: "wake", Name: "o-fleet"}} {
			t.Run(c.name+"/"+q.Action, func(t *testing.T) {
				if c.seen != nil {
					*c.seen = nil
				}
				sshRan := sshProbe(t, false)
				ownerHosts(t, c.url, false)
				start := time.Now()
				_, err := RPC(context.Background(), Host{SSH: "buildbox"}, q)
				if err == nil {
					t.Fatal("failure reported as success")
				}
				if IsOutcomeUnknown(err) != c.unknown {
					t.Fatalf("outcome-unknown=%v for %v", IsOutcomeUnknown(err), err)
				}
				if c.unknown && (!strings.Contains(err.Error(), "outcome unknown") || !strings.Contains(err.Error(), "ik_")) {
					t.Fatal("ambiguous outcome does not say so:", err)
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
				if strings.Contains(err.Error(), testOwner) || strings.Contains(err.Error(), "OOOOOOOO") || strings.Contains(err.Error(), "secret-token") {
					t.Fatal("error leaks a credential:", err)
				}
			})
		}
	}
}

// Rule (operation class, both sides): without an owner key, owner-only
// operations stay on SSH under auto transport and are refused under
// transport = "hevd"; with one, bulk transfers (repository transfer,
// review bundle) and actions hevd does not serve to owners (update,
// secrets) still stay on SSH or are refused, and hevd never sees them.
// Kept: grant actions with no owner authority still use the grant when
// there is no owner key.
func TestOwnerRoutingByOperationClass(t *testing.T) {
	var seen []ownerSeen
	url := fakeOwnerHEVD(t, http.StatusOK, &seen)
	grantHosts(t, url, true) // grant, no owner key
	for _, q := range []Request{{Action: "rework", Name: "run-a"}, {Action: "orchestrator-apply"}, {Action: "wake", Name: "o-fleet"}, {Action: "say", Name: "run-a", Resolve: "db"}} {
		if via, _, err := hostTransport(Host{SSH: "buildbox"}, q); err != nil || via != TransportSSH {
			t.Fatalf("auto %s without owner key chose %q: %v", q.Action, via, err)
		}
		if _, _, err := hostTransport(Host{SSH: "buildbox", Transport: TransportHEVD}, q); err == nil || !strings.Contains(err.Error(), "owner-key issue") {
			t.Fatalf("transport hevd %s without owner key: %v", q.Action, err)
		}
	}
	if via, r, err := hostTransport(Host{SSH: "buildbox"}, Request{Action: "stop", Name: "run-a"}); err != nil || via != TransportHEVD || r.auth != hevdAuthGrant {
		t.Fatal("grant stop without owner key:", via, r.auth, err)
	}
	ownerHosts(t, url, true)
	for _, q := range []Request{
		{Action: "start", Name: "run-a", Transfer: []byte("bundle")},
		{Action: "amend", Name: "run-a", Transfer: []byte("bundle")},
		{Action: "review-fetch", Name: "run-a", Bundle: true},
		{Action: "update"},
		{Action: "update-hold"},
		{Action: "secrets-summary"},
		{Action: "workspace-gc"},
	} {
		if via, _, err := hostTransport(Host{SSH: "buildbox"}, q); err != nil || via != TransportSSH {
			t.Fatalf("auto %s chose %q: %v", q.Action, via, err)
		}
		if _, _, err := hostTransport(Host{SSH: "buildbox", Transport: TransportHEVD}, q); err == nil {
			t.Fatalf("transport hevd did not refuse %s", q.Action)
		}
	}
	// Reads stay on the listener token even with an owner key.
	if via, r, err := hostTransport(Host{SSH: "buildbox"}, Request{Action: "show", Name: "run-a"}); err != nil || via != TransportHEVD || r.auth != hevdAuthToken {
		t.Fatal("read route:", via, r.auth, err)
	}
	if len(seen) != 0 {
		t.Fatalf("hevd saw %d requests", len(seen))
	}
}

// Rule (an orchestrator name is owner authority, both sides): on an endpoint
// with a grant credential and no owner key, o-NAME stop/say/close/steer is
// never sent with the grant: it uses SSH under auto transport and is refused
// under transport = "hevd", and hevd sees nothing. Kept: the same requests
// go over hevd with the owner key once the endpoint has one, and a run name
// that merely contains "o-" keeps the grant route.
func TestOrchestratorNamesNeedOwnerKey(t *testing.T) {
	var seen []ownerSeen
	url := fakeOwnerHEVD(t, http.StatusOK, &seen)
	grantHosts(t, url, true) // grant, no owner key
	orch := []Request{
		{Action: "stop", Name: "o-fleet"},
		{Action: "say", Name: "o-fleet", Note: "hi"},
		{Action: "close", Name: "o-fleet"},
		{Action: "steer", Name: "o-fleet", Note: "hi"},
	}
	for _, q := range orch {
		if via, _, err := hostTransport(Host{SSH: "buildbox"}, q); err != nil || via != TransportSSH {
			t.Fatalf("auto %s %s on grant-only endpoint chose %q: %v", q.Action, q.Name, via, err)
		}
		if _, _, err := hostTransport(Host{SSH: "buildbox", Transport: TransportHEVD}, q); err == nil || !strings.Contains(err.Error(), "owner-key issue") || strings.Contains(err.Error(), "invalid run name") {
			t.Fatalf("transport hevd %s %s on grant-only endpoint: %v", q.Action, q.Name, err)
		}
		if _, err := NewHEVDGrantBody(q); err == nil {
			t.Fatalf("grant body accepted %s %s", q.Action, q.Name)
		}
	}
	for _, name := range []string{"run-a", "foo-o-bar"} {
		if via, r, err := hostTransport(Host{SSH: "buildbox"}, Request{Action: "stop", Name: name}); err != nil || via != TransportHEVD || r.auth != hevdAuthGrant {
			t.Fatal("grant stop of", name, via, r.auth, err)
		}
	}
	if len(seen) != 0 {
		t.Fatalf("hevd saw %d requests on the grant-only endpoint", len(seen))
	}
	ownerHosts(t, url, true)
	t.Setenv("HEV_ORCHESTRATOR", "")
	for _, q := range orch {
		if via, r, err := hostTransport(Host{SSH: "buildbox", Transport: TransportHEVD}, q); err != nil || via != TransportHEVD || r.auth != hevdAuthOwner {
			t.Fatalf("owner %s %s: %q %q %v", q.Action, q.Name, via, r.auth, err)
		}
		if _, err := rpcTransport(context.Background(), Host{SSH: "buildbox", Transport: TransportHEVD}, q); err != nil {
			t.Fatal(q.Action, err)
		}
	}
	if len(seen) != len(orch) {
		t.Fatalf("hevd saw %d of %d", len(seen), len(orch))
	}
	for _, s := range seen {
		if s.Owner != testOwner || s.Grant != "" {
			t.Fatalf("owner %q grant %q", s.Owner, s.Grant)
		}
	}
}

// Rule (target check): CheckHEVDOwnerRequest refuses actions outside the
// owner set, bulk transfers and malformed names, and keeps every owner
// request the client sends.
func TestCheckHEVDOwnerRequest(t *testing.T) {
	for _, q := range ownerRequests {
		if err := CheckHEVDOwnerRequest(q); err != nil {
			t.Fatalf("kept %s refused: %v", q.Action, err)
		}
	}
	for _, q := range []Request{
		{Action: "update"}, {Action: "secrets-summary"}, {Action: "orders-api"}, {Action: "peers"}, {Action: "list"}, {Action: ""},
		{Action: "start", Name: "run-a", Transfer: []byte("x")},
		{Action: "review-fetch", Name: "run-a", Bundle: true},
		{Action: "stop", Name: "../x"},
		{Action: "stop", Name: "run-a", WorkspaceName: "a b"},
	} {
		if err := CheckHEVDOwnerRequest(q); err == nil {
			t.Fatalf("refused %+v kept", q)
		}
	}
}
