package peers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/internal/nodes"
)

const (
	testListener = "listener-token-0123456789abcdefghijkl"
	testCred     = "hevg_BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	otherCred    = "hevg_CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
)

type grantCall struct {
	ID string
	Q  dispatch.Request
}

// grantFixture isolates the idempotency store, authenticates testCred as
// grant alice (and otherCred as bob), and records every runner call.
func grantFixture(t *testing.T, run func(dispatch.Request) dispatch.Response) (*[]grantCall, *sync.Mutex) {
	t.Helper()
	t.Setenv("HEV_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	oldAuth, oldRun := grantAuthenticator, dispatchGrantRunner
	grantAuthenticator = func(tok string) (nodes.Access, error) {
		switch tok {
		case testCred:
			return nodes.Access{ID: "alice1", Name: "alice"}, nil
		case otherCred:
			return nodes.Access{ID: "bob1", Name: "bob"}, nil
		}
		return nodes.Access{}, errors.New("access revoked or unknown")
	}
	var mu sync.Mutex
	calls := []grantCall{}
	dispatchGrantRunner = func(_ context.Context, id string, q dispatch.Request) dispatch.Response {
		mu.Lock()
		calls = append(calls, grantCall{id, q})
		mu.Unlock()
		if run != nil {
			return run(q)
		}
		return dispatch.Response{Message: "did " + q.Action}
	}
	t.Cleanup(func() { grantAuthenticator, dispatchGrantRunner = oldAuth, oldRun })
	return &calls, &mu
}

func postGrant(h http.Handler, cred, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, DispatchRPCPath, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testListener)
	if cred != "" {
		req.Header.Set(dispatch.HEVDGrantHeader, cred)
	}
	if key != "" {
		req.Header.Set(dispatch.HEVDIdempotencyHeader, key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// Rule (identity): a grant request needs the listener token and a known
// grant credential; it acts as that grant, and a body that claims another
// sender or requester, or carries any field outside the grant body, is
// refused before anything runs. Claims that match the grant are kept.
func TestGrantIdentityAndSmugglingRefused(t *testing.T) {
	calls, _ := grantFixture(t, nil)
	h := New().Handler(testListener)
	key := hevdnet.NewIdempotencyKey
	// No listener token: refused even with a valid grant.
	req := httptest.NewRequest(http.MethodPost, DispatchRPCPath, strings.NewReader(`{"action":"stop","name":"run-a"}`))
	req.Header.Set(dispatch.HEVDGrantHeader, testCred)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatal("grant without listener token:", w.Code)
	}
	if w := postGrant(h, "hevg_DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD", key(), `{"action":"stop","name":"run-a"}`); w.Code != http.StatusUnauthorized {
		t.Fatal("unknown grant:", w.Code)
	}
	refused := map[string]int{
		`{"action":"stop","name":"run-a","sender":"local:hev"}`:                            http.StatusForbidden,
		`{"action":"start","name":"run-a","requested_by":"local:hev"}`:                     http.StatusForbidden,
		`{"action":"start","name":"run-a","sender":"bob"}`:                                 http.StatusForbidden,
		`{"action":"start","name":"run-a","transfer":"YnVuZGxl"}`:                          http.StatusBadRequest,
		`{"action":"start","name":"run-a","cap":9}`:                                        http.StatusBadRequest,
		`{"action":"start","name":"run-a","workspace":"other"}`:                            http.StatusBadRequest,
		`{"action":"start","name":"run-a","orchestrator":"fleet"}`:                         http.StatusBadRequest,
		`{"action":"start","name":"run-a","meta":{"sender":"local:hev"}}`:                  http.StatusBadRequest,
		`{"action":"start","name":"run-a","meta":{"namespace":"ns"}}`:                      http.StatusBadRequest,
		`{"action":"start","name":"run-a","scope_owner":{"ssh":"x"}}`:                      http.StatusBadRequest,
		`{"action":"start","name":"run-a","admission_only":true}`:                          http.StatusBadRequest,
		`{"action":"say","name":"run-a","resolve":"db","note":"x"}`:                        http.StatusBadRequest,
		`{"action":"start","name":"run-a","trace":{"trace_id":"x","sender":"evil"}}`:       http.StatusBadRequest,
		`{"action":"start","name":"run-a","caller":{"session":"s","command":"rm"}}`:        http.StatusBadRequest,
		`{"action":"stop","name":"../etc"}`:                                                http.StatusForbidden,
		`{"action":"stop","name":"run-a","workspace_name":"a b"}`:                          http.StatusForbidden,
		`{"action":"close","name":"run-a","superseded_by":"x\ny"}`:                         http.StatusForbidden,
		`{"action":"stop","name":"run-a"}{"action":"start"}`:                               http.StatusBadRequest,
		`{"action":"start","name":"run-a","order":"` + strings.Repeat("x", 300<<10) + `"}`: http.StatusForbidden,
	}
	for body, want := range refused {
		if w := postGrant(h, testCred, key(), body); w.Code != want {
			t.Fatalf("%.80s answered %d, want %d: %s", body, w.Code, want, w.Body.String())
		}
	}
	// Unserved actions, including any shell or arbitrary-command route.
	for _, action := range []string{"rework", "retry", "amend", "update", "update-hold", "orchestrator-apply", "orchestrator-notice-ack", "peers", "peers-api", "orders-api", "peer-send", "clean", "list", "show", "logs", "secrets-summary", "member-notices", "validation-result", "exec", "shell", ""} {
		if w := postGrant(h, testCred, key(), `{"action":"`+action+`","name":"run-a"}`); w.Code == http.StatusOK || w.Code == http.StatusAccepted {
			t.Fatalf("%q served to a grant: %d", action, w.Code)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("refused requests ran: %+v", *calls)
	}
	// Kept: a claim equal to the grant, and trace provenance.
	if w := postGrant(h, testCred, key(), `{"action":"stop","name":"run-a","sender":"alice","requested_by":"alice","trace":{"trace_id":"t1"}}`); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	if len(*calls) != 1 || (*calls)[0].ID != "alice1" || (*calls)[0].Q.Meta.TraceID != "t1" || (*calls)[0].Q.Meta.Sender != "" || (*calls)[0].Q.Cap != 0 {
		t.Fatalf("%+v", *calls)
	}
}

// Rule (safe mutations): a mutation needs a valid key; an exact replay
// returns the original result without running again; the same key with a
// different body, or from another grant, is refused.
func TestGrantIdempotentReplayAndConflict(t *testing.T) {
	n := 0
	calls, _ := grantFixture(t, func(q dispatch.Request) dispatch.Response {
		n++
		return dispatch.Response{Message: "launched #" + string(rune('0'+n))}
	})
	h := New().Handler(testListener)
	body := `{"action":"start","name":"run-a","order":"x"}`
	for _, bad := range []string{"", "ik_short", "IK_00000000000000000000000000000000", "ik_0000000000000000000000000000000g"} {
		if w := postGrant(h, testCred, bad, body); w.Code != http.StatusBadRequest {
			t.Fatalf("key %q: %d", bad, w.Code)
		}
	}
	key := hevdnet.NewIdempotencyKey()
	first := postGrant(h, testCred, key, body)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "launched #1") {
		t.Fatal(first.Code, first.Body.String())
	}
	for i := 0; i < 3; i++ {
		again := postGrant(h, testCred, key, body)
		if again.Code != http.StatusOK || again.Body.String() != first.Body.String() || again.Header().Get("Idempotent-Replay") != "true" {
			t.Fatal("replay:", again.Code, again.Body.String())
		}
	}
	if w := postGrant(h, testCred, key, `{"action":"start","name":"run-b","order":"x"}`); w.Code != http.StatusConflict {
		t.Fatal("different body same key:", w.Code)
	}
	if w := postGrant(h, otherCred, key, body); w.Code != http.StatusConflict {
		t.Fatal("other grant same key:", w.Code)
	}
	if len(*calls) != 1 {
		t.Fatalf("mutation ran %d times", len(*calls))
	}
	// Reads through a grant need no key and are not recorded.
	if w := postGrant(h, testCred, "", `{"action":"admission-ls"}`); w.Code != http.StatusOK {
		t.Fatal("grant read:", w.Code)
	}
}

// Rule (at most once): concurrent identical launches with one key, a
// client that gave up, and a replay while the launch still runs all leave
// exactly one launch; the replay reports the outcome as unknown (202), and
// a replay after it finished returns the result.
func TestGrantLaunchAtMostOnce(t *testing.T) {
	release := make(chan struct{})
	var launches atomic.Int32
	grantFixture(t, func(q dispatch.Request) dispatch.Response {
		launches.Add(1)
		<-release
		return dispatch.Response{Message: "launched"}
	})
	old := dispatchMutationWait
	dispatchMutationWait = 200 * time.Millisecond
	t.Cleanup(func() { dispatchMutationWait = old })
	h := New().Handler(testListener)
	key := hevdnet.NewIdempotencyKey()
	body := `{"action":"start","name":"run-a","order":"x"}`
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = postGrant(h, testCred, key, body).Code
		}(i)
	}
	wg.Wait()
	for _, c := range codes {
		if c != http.StatusAccepted {
			t.Fatalf("a launch still running answered %d, want 202", c)
		}
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		w := postGrant(h, testCred, key, body)
		if w.Code == http.StatusOK {
			if !strings.Contains(w.Body.String(), "launched") {
				t.Fatal(w.Body.String())
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("launch never finished")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if launches.Load() != 1 {
		t.Fatalf("launched %d times", launches.Load())
	}
}

// Rule: a key left pending by a hevd that stopped mid-mutation is never run
// again: every replay is "outcome unknown".
func TestGrantInterruptedKeyIsNeverRerun(t *testing.T) {
	calls, _ := grantFixture(t, nil)
	h := New().Handler(testListener)
	key := hevdnet.NewIdempotencyKey()
	body := `{"action":"stop","name":"run-a"}`
	b := dispatch.HEVDGrantBody{}
	_ = json.Unmarshal([]byte(body), &b)
	s := idempotency()
	os.MkdirAll(s.dir, 0700)
	if err := writeRecord(filepath.Join(s.dir, key+".json"), idemRecord{Key: key, Fingerprint: fingerprint("alice1", b), State: "pending", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if w := postGrant(h, testCred, key, body); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), "inspect") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if len(*calls) != 0 {
		t.Fatal("interrupted mutation was rerun")
	}
}

// Rule (bounds): records expire after the TTL and at most idemMax are kept;
// finished records make room, and a store full of unfinished ones refuses a
// new mutation before running it.
func TestIdempotencyStoreIsBounded(t *testing.T) {
	release := make(chan struct{})
	block := false
	calls, mu := grantFixture(t, func(q dispatch.Request) dispatch.Response {
		if block {
			<-release
		}
		return dispatch.Response{Message: "ok"}
	})
	oldMax, oldTTL, oldWait := idemMax, idemTTL, dispatchMutationWait
	idemMax, dispatchMutationWait = 3, 100*time.Millisecond
	t.Cleanup(func() { idemMax, idemTTL, dispatchMutationWait = oldMax, oldTTL, oldWait })
	h := New().Handler(testListener)
	for i := 0; i < 6; i++ {
		if w := postGrant(h, testCred, hevdnet.NewIdempotencyKey(), `{"action":"stop","name":"run-a"}`); w.Code != http.StatusOK {
			t.Fatal(i, w.Code)
		}
	}
	entries, _ := os.ReadDir(idempotency().dir)
	if len(entries) > idemMax {
		t.Fatalf("%d records kept, cap %d", len(entries), idemMax)
	}
	// Expiry: everything older than the TTL goes.
	idemTTL = time.Nanosecond
	time.Sleep(time.Millisecond)
	idempotency().mu.Lock()
	left := idempotency().prune(time.Now())
	idempotency().mu.Unlock()
	if left != 0 {
		t.Fatalf("%d expired records kept", left)
	}
	idemTTL = time.Hour
	// Unfinished records cannot be pruned: a full store refuses.
	block = true
	for i := 0; i < idemMax; i++ {
		if w := postGrant(h, testCred, hevdnet.NewIdempotencyKey(), `{"action":"stop","name":"run-a"}`); w.Code != http.StatusAccepted {
			t.Fatal(i, w.Code)
		}
	}
	mu.Lock()
	before := len(*calls)
	mu.Unlock()
	if w := postGrant(h, testCred, hevdnet.NewIdempotencyKey(), `{"action":"stop","name":"run-a"}`); w.Code != http.StatusServiceUnavailable {
		t.Fatal("full store accepted a mutation:", w.Code)
	}
	mu.Lock()
	after := len(*calls)
	mu.Unlock()
	if after != before {
		t.Fatal("refused mutation ran")
	}
	close(release)
	waitIdle(t)
}

// waitIdle waits for detached mutations to record their results, so none
// writes into a test directory being removed.
func waitIdle(t *testing.T) {
	t.Helper()
	s := idempotency()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		n := len(s.running)
		s.mu.Unlock()
		if n == 0 {
			return
		}
	}
	t.Fatal("detached mutations still running")
}

// Rule: a client that times out on a grant mutation reports the outcome
// as unknown and does not resend; the target finishes the mutation once,
// and the recorded key replays its result.
func TestGrantClientTimeoutNeverDoubleLaunches(t *testing.T) {
	var launches atomic.Int32
	grantFixture(t, func(q dispatch.Request) dispatch.Response {
		launches.Add(1)
		time.Sleep(2 * time.Second)
		return dispatch.Response{Message: "launched once"}
	})
	srv := httptest.NewServer(New().Handler(testListener))
	t.Cleanup(srv.Close)
	cfg := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(cfg, []byte("[peers.hosts.buildbox]\nurl = \""+srv.URL+"\"\ntoken = \""+testListener+"\"\ngrant = \""+testCred+"\"\n"), 0600)
	t.Setenv("HEV_CONFIG", cfg)
	dial, header, total := hevdnet.DialTimeout, hevdnet.ResponseHeaderTimeout, hevdnet.RequestTimeout
	hevdnet.DialTimeout, hevdnet.ResponseHeaderTimeout, hevdnet.RequestTimeout = 500*time.Millisecond, 700*time.Millisecond, time.Second
	t.Cleanup(func() {
		hevdnet.DialTimeout, hevdnet.ResponseHeaderTimeout, hevdnet.RequestTimeout = dial, header, total
	})
	start := time.Now()
	_, err := dispatch.RPC(context.Background(), dispatch.Host{SSH: "buildbox"}, dispatch.Request{Action: "start", Name: "run-a", Order: "x"})
	var unknown *dispatch.OutcomeUnknownError
	if !errors.As(err, &unknown) || time.Since(start) > 2*time.Second {
		t.Fatalf("want a bounded outcome-unknown error, got %v after %v", err, time.Since(start))
	}
	time.Sleep(2500 * time.Millisecond)
	body, _ := json.Marshal(dispatch.HEVDGrantBody{Action: "start", Name: "run-a", Order: "x"})
	w := postGrant(New().Handler(testListener), testCred, unknown.Key, string(body))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "launched once") {
		t.Fatal(w.Code, w.Body.String())
	}
	if launches.Load() != 1 {
		t.Fatalf("launched %d times", launches.Load())
	}
}
