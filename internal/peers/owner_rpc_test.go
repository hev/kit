package peers

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
)

// ownerFixture isolates HEV_CONFIG (so owner keys and idempotency records
// live in a temp dir), issues a real owner key for "laptop", installs the
// grant fixture (testCred is grant alice) and records every owner runner
// call. Authentication goes through the real hashed key file.
func ownerFixture(t *testing.T) (token string, calls *[]dispatch.Request, grantCalls *[]grantCall) {
	t.Helper()
	grantCalls, _ = grantFixture(t, nil)
	tok, err := hevdnet.IssueOwnerKey("", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	old := dispatchOwnerRunner
	mu := &sync.Mutex{}
	got := []dispatch.Request{}
	dispatchOwnerRunner = func(_ context.Context, q dispatch.Request) dispatch.Response {
		mu.Lock()
		got = append(got, q)
		n := len(got)
		mu.Unlock()
		return dispatch.Response{Message: "owner did " + q.Action + " #" + string(rune('0'+n))}
	}
	t.Cleanup(func() { dispatchOwnerRunner = old })
	return tok, &got, grantCalls
}

func postOwner(h http.Handler, owner, grant, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, DispatchRPCPath, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testListener)
	if owner != "" {
		req.Header.Set(dispatch.HEVDOwnerHeader, owner)
	}
	if grant != "" {
		req.Header.Set(dispatch.HEVDGrantHeader, grant)
	}
	if key != "" {
		req.Header.Set(dispatch.HEVDIdempotencyHeader, key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// ownerOnly are owner-authority requests: validate (a validation-reserve and
// a start carrying a validation record), rework, resolve, amend, adopt,
// compact and the orchestrator mutations.
var ownerOnly = []string{
	`{"action":"rework","name":"run-a","note":"again"}`,
	`{"action":"say","name":"run-a","note":"use pg","resolve":"db"}`,
	`{"action":"amend","name":"run-a","order":"x"}`,
	`{"action":"adopt","name":"run-a","to":"laptop/foh"}`,
	`{"action":"compact","name":"run-a"}`,
	`{"action":"validation-reserve","name":"run-a"}`,
	`{"action":"start","name":"v-run-a","order":"x","validation_record":{"name":"run-a"}}`,
	`{"action":"orchestrator-apply","name":"fleet","order":"---\nname: fleet\n---\n"}`,
	`{"action":"say","name":"o-fleet","note":"hi","orchestrator":"fleet"}`,
	`{"action":"wake","name":"o-fleet"}`,
	`{"action":"stop","name":"o-fleet"}`,
	`{"action":"retire","name":"o-fleet"}`,
	`{"action":"start","name":"run-b","order":"x","orchestrator":"fleet"}`,
	`{"action":"say","name":"o-fleet","note":"hi"}`,
	`{"action":"close","name":"o-fleet"}`,
}

// Rule (owner isolation): owner-authority requests run only for a current
// owner key. The listener token alone and a grant credential alone are
// refused (401/403) and run nothing; the owner key runs each of them,
// carrying the full request (orchestrator, resolve, validation) as the
// owner's SSH path would.
func TestOwnerAuthorityNeedsOwnerKey(t *testing.T) {
	tok, calls, grantCalls := ownerFixture(t)
	h := New().Handler(testListener)
	for _, body := range ownerOnly {
		// Refused: listener token only.
		if w := postOwner(h, "", "", hevdnet.NewIdempotencyKey(), body); w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized {
			t.Fatalf("token only %.60s: %d", body, w.Code)
		}
		// Refused: a grant credential. (A grant stop of o-NAME passes the
		// HTTP layer as a grant action and is refused by ownership in the
		// child: TestOwnerEndToEnd.)
		if strings.HasPrefix(body, `{"action":"stop"`) {
			continue
		}
		if w := postOwner(h, "", testCred, hevdnet.NewIdempotencyKey(), body); w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized && w.Code != http.StatusBadRequest {
			t.Fatalf("grant %.60s: %d", body, w.Code)
		}
	}
	if len(*calls) != 0 || len(*grantCalls) != 0 {
		t.Fatalf("refused owner requests ran: %v %v", *calls, *grantCalls)
	}
	// Refused: no listener token even with an owner key.
	req := httptest.NewRequest(http.MethodPost, DispatchRPCPath, strings.NewReader(ownerOnly[0]))
	req.Header.Set(dispatch.HEVDOwnerHeader, tok)
	req.Header.Set(dispatch.HEVDIdempotencyHeader, hevdnet.NewIdempotencyKey())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatal("owner key without listener token:", w.Code)
	}
	// Kept: the owner key runs every one, with its owner fields intact.
	for _, body := range ownerOnly {
		if w := postOwner(h, tok, "", hevdnet.NewIdempotencyKey(), body); w.Code != http.StatusOK {
			t.Fatalf("owner %.60s: %d %s", body, w.Code, w.Body.String())
		}
	}
	if len(*calls) != len(ownerOnly) {
		t.Fatalf("ran %d of %d", len(*calls), len(ownerOnly))
	}
	if (*calls)[1].Resolve != "db" || (*calls)[6].ValidationRecord.Name != "run-a" || (*calls)[8].Orchestrator != "fleet" {
		t.Fatalf("owner fields dropped: %+v", *calls)
	}
}

// Rule: an owner key is refused, before anything runs, for an unknown,
// malformed, rotated or revoked key, alongside a grant, for an action hevd
// does not serve to owners (update, secrets, the API bridges, anything
// unknown), for bulk transfers, for unknown fields, and for a mutation
// without a valid idempotency key. Reads it may send need no key.
func TestOwnerRefusals(t *testing.T) {
	tok, calls, _ := ownerFixture(t)
	h := New().Handler(testListener)
	stop := `{"action":"stop","name":"run-a"}`
	for _, bad := range []string{"hevo_short", "hevg_" + strings.Repeat("A", 43), "hevo_" + strings.Repeat("Z", 43), "Bearer " + tok} {
		if w := postOwner(h, bad, "", hevdnet.NewIdempotencyKey(), stop); w.Code != http.StatusUnauthorized {
			t.Fatalf("bad owner key: %d", w.Code)
		}
	}
	if w := postOwner(h, tok, testCred, hevdnet.NewIdempotencyKey(), stop); w.Code != http.StatusBadRequest {
		t.Fatal("owner and grant together:", w.Code)
	}
	for _, action := range []string{"update", "update-hold", "secrets-summary", "orders-api", "peers-api", "peers", "sweep", "workspace-gc", "compact-all", "attach-route", "mirror-snapshot", "amend-import", "exec", ""} {
		if w := postOwner(h, tok, "", hevdnet.NewIdempotencyKey(), `{"action":"`+action+`","name":"run-a"}`); w.Code != http.StatusForbidden {
			t.Fatalf("%q served to an owner key: %d", action, w.Code)
		}
	}
	for body, want := range map[string]int{
		`{"action":"start","name":"run-a","transfer":"YnVuZGxl"}`:      http.StatusForbidden,
		`{"action":"start","name":"run-a","smuggle":1}`:                http.StatusBadRequest,
		`{"action":"stop","name":"../etc"}`:                            http.StatusForbidden,
		`{"action":"stop","name":"run-a","workspace_name":"a b"}`:      http.StatusForbidden,
		`{"action":"stop","name":"run-a"}{"action":"start"}`:           http.StatusBadRequest,
		`{"action":"start","name":"run-a","meta":{"workspace":"a b"}}`: http.StatusForbidden,
	} {
		if w := postOwner(h, tok, "", hevdnet.NewIdempotencyKey(), body); w.Code != want {
			t.Fatalf("%s: %d want %d", body, w.Code, want)
		}
	}
	for _, key := range []string{"", "ik_short"} {
		if w := postOwner(h, tok, "", key, stop); w.Code != http.StatusBadRequest {
			t.Fatalf("mutation key %q: %d", key, w.Code)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("refused requests ran: %+v", *calls)
	}
	// Kept: an owner read without a key.
	if w := postOwner(h, tok, "", "", `{"action":"admission-ls"}`); w.Code != http.StatusOK {
		t.Fatal("owner read:", w.Code)
	}
	// Rotation: the old key is refused on its next use, the new one works.
	newTok, err := hevdnet.RotateOwnerKey("", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if w := postOwner(h, tok, "", hevdnet.NewIdempotencyKey(), stop); w.Code != http.StatusUnauthorized {
		t.Fatal("rotated key accepted:", w.Code)
	}
	if w := postOwner(h, newTok, "", hevdnet.NewIdempotencyKey(), stop); w.Code != http.StatusOK {
		t.Fatal("new key refused:", w.Code)
	}
	// Revocation: refused immediately.
	if err := hevdnet.RevokeOwnerKey("", "laptop"); err != nil {
		t.Fatal(err)
	}
	if w := postOwner(h, newTok, "", hevdnet.NewIdempotencyKey(), stop); w.Code != http.StatusUnauthorized {
		t.Fatal("revoked key accepted:", w.Code)
	}
	if len(*calls) != 2 {
		t.Fatalf("calls %d", len(*calls))
	}
}

// Rule (idempotency): an owner mutation replayed with its key returns the
// recorded result and runs once; the same key with another body, another
// owner key or a grant credential is refused (409).
func TestOwnerIdempotentReplayAndConflict(t *testing.T) {
	tok, calls, _ := ownerFixture(t)
	other, err := hevdnet.IssueOwnerKey("", "mini")
	if err != nil {
		t.Fatal(err)
	}
	h := New().Handler(testListener)
	key := hevdnet.NewIdempotencyKey()
	body := `{"action":"rework","name":"run-a","note":"again"}`
	first := postOwner(h, tok, "", key, body)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "owner did rework #1") {
		t.Fatal(first.Code, first.Body.String())
	}
	for i := 0; i < 2; i++ {
		again := postOwner(h, tok, "", key, body)
		if again.Code != http.StatusOK || again.Body.String() != first.Body.String() || again.Header().Get("Idempotent-Replay") != "true" {
			t.Fatal("replay:", again.Code, again.Body.String())
		}
	}
	if w := postOwner(h, tok, "", key, `{"action":"rework","name":"run-a","note":"other"}`); w.Code != http.StatusConflict {
		t.Fatal("different body:", w.Code)
	}
	if w := postOwner(h, other, "", key, body); w.Code != http.StatusConflict {
		t.Fatal("other owner key:", w.Code)
	}
	if w := postOwner(h, "", testCred, key, `{"action":"stop","name":"run-a"}`); w.Code != http.StatusConflict {
		t.Fatal("grant reusing an owner key:", w.Code)
	}
	if len(*calls) != 1 {
		t.Fatalf("mutation ran %d times", len(*calls))
	}
}

// Rule (secrets): no owner key value reaches a reply, the idempotency
// record, the key file or the process log, on success or refusal.
func TestOwnerKeyNeverLeaks(t *testing.T) {
	tok, _, _ := ownerFixture(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	h := New().Handler(testListener)
	var replies strings.Builder
	for _, cred := range []string{tok, "hevo_" + strings.Repeat("Q", 43)} {
		for _, body := range []string{`{"action":"stop","name":"run-a"}`, `{"action":"update"}`, `{"bad`} {
			w := postOwner(h, cred, "", hevdnet.NewIdempotencyKey(), body)
			replies.WriteString(w.Body.String())
			for _, v := range w.Header() {
				replies.WriteString(strings.Join(v, " "))
			}
		}
	}
	var files strings.Builder
	_ = filepath.WalkDir(filepath.Dir(hevdnet.ConfigPath()), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			files.Write(b)
		}
		return nil
	})
	for _, where := range []string{replies.String(), files.String(), logs.String()} {
		if strings.Contains(where, tok) || strings.Contains(where, strings.TrimPrefix(tok, "hevo_")) || strings.Contains(where, "QQQQQQQQ") {
			t.Fatal("owner key leaked")
		}
	}
	if !strings.Contains(files.String(), hevdnet.OwnerTokenHash(tok)) {
		t.Fatal("key file does not hold the hash")
	}
	var rec idemRecord
	entries, _ := os.ReadDir(idempotency().dir)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(idempotency().dir, e.Name()))
		_ = json.Unmarshal(b, &rec)
		if rec.Grant != "owner:laptop" {
			t.Fatalf("record principal %q", rec.Grant)
		}
	}
}
