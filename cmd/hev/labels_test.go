package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
)

func isolatedLabels(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_CONFIG", filepath.Join(home, ".hev", "config.toml"))
	for _, key := range []string{"HEV_API_KEY", "HEV_FOH_BASE_URL", "HEV_KIT_SERVICE"} {
		t.Setenv(key, "")
	}
	return filepath.Join(home, ".hev", "labels")
}

func runLabelCLI(args ...string) (string, error) {
	root := &cobra.Command{Use: "hev", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(newLabelCmd(), newEvalCmd(), newRetroCmd())
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

func labelCLIJSON[T any](t *testing.T, args ...string) T {
	t.Helper()
	out, err := runLabelCLI(append(args, "--json")...)
	if err != nil {
		t.Fatalf("%s: %v", args[:2], err)
	}
	var value T
	if err := json.Unmarshal([]byte(out), &value); err != nil {
		t.Fatalf("%s: invalid JSON output", args[:2])
	}
	return value
}

func TestLabelsLocalUpdatesAndCounts(t *testing.T) {
	dir := isolatedLabels(t)
	status := func() retroCounts {
		return labelCLIJSON[retroCounts](t, "retro", "status")
	}
	if got := status(); got != (retroCounts{}) {
		t.Fatalf("empty counts: %+v", got)
	}
	for _, tc := range []struct {
		args []string
		want runLabel
	}{
		{[]string{"label", "../run", "--good", "--note", "reliable"}, runLabel{ID: "../run", Kind: "order", Verdict: "gold", Note: "reliable"}},
		{[]string{"label", "same-id", "--kind", "session", "--bad", "regression"}, runLabel{ID: "same-id", Kind: "session", Verdict: "bad", Reason: "regression"}},
		{[]string{"eval", "pin", "same-id", "--kind", "session", "--rule", "verify result"}, runLabel{ID: "same-id", Kind: "session", Verdict: "bad", Reason: "regression", PinnedEval: true, EvalRule: "verify result"}},
		{[]string{"eval", "pin", "same-id", "--kind", "turn", "--rule", "verify output"}, runLabel{ID: "same-id", Kind: "turn", Verdict: "gold", PinnedEval: true, EvalRule: "verify output"}},
		{[]string{"label", "same-id", "--kind", "turn", "--exclude"}, runLabel{ID: "same-id", Kind: "turn", Verdict: "exclude", EvalRule: "verify output"}},
	} {
		if got := labelCLIJSON[runLabel](t, tc.args...); got != tc.want {
			t.Fatalf("label: got %+v, want %+v", got, tc.want)
		}
	}
	if want := (retroCounts{Gold: 1, Bad: 1, Exclude: 1, PinnedEvals: 1}); status() != want {
		t.Fatal("status did not count the three targets and surviving pin")
	}
	out, err := runLabelCLI("retro", "status")
	if err != nil || !strings.Contains(out, "pinned_evals: 1") {
		t.Fatalf("plain-text status: %q, %v", out, err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) != 3 {
		t.Fatalf("expected one local record per target, found %d", len(files))
	}
}

func TestLabelsRejectInvalidInputBeforeStoreAccess(t *testing.T) {
	dir := isolatedLabels(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"label", "run", "--good", "--bad=broken"}, "exactly one"},
		{[]string{"label", "run"}, "exactly one"},
		{[]string{"label", "run", "--bad="}, "requires a reason"},
		{[]string{"label", "run", "--good", "--kind", "other"}, "--kind"},
		{[]string{"label", "run", "--exclude", "--pin-eval", "--rule", "check"}, "cannot be combined"},
		{[]string{"label", "run", "--good", "--rule", "check"}, "requires --pin-eval"},
		{[]string{"eval", "pin", "run"}, "requires --rule"},
		{[]string{"label", "--good"}, "target ID"},
		{[]string{"retro", "status", "run"}, "no positional"},
	} {
		if _, err := runLabelCLI(tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: expected %q, got %v", tc.args, tc.want, err)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("invalid commands touched the local store")
	}
}

func TestLabelsGatewayWireContract(t *testing.T) {
	dir := isolatedLabels(t)
	key := "hev_" + strings.Repeat("K", 32)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("incorrect gateway authorization")
		}
		switch n {
		case 1, 2:
			if r.Method != http.MethodPost || r.URL.Path != "/v1/labels" || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("unexpected mutation route: %s %s", r.Method, r.URL.Path)
			}
			var got map[string]any
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Error("invalid label payload")
			}
			want := map[string]any{"target_id": "run", "target_kind": "turn", "pinned_eval": true, "eval_rule": "check content"}
			if n == 1 {
				want["verdict"], want["reason_tag"], want["ideal_note"] = "bad", "regression", "retry"
			}
			if len(got) != len(want) {
				t.Errorf("expected %d payload fields, got %d", len(want), len(got))
			}
			for k, v := range want {
				if got[k] != v {
					t.Errorf("incorrect payload field %s", k)
				}
			}
			fmt.Fprint(w, `{"target_id":"run","target_kind":"turn","verdict":"bad","reason_tag":"regression","ideal_note":"retry","pinned_eval":true,"eval_rule":"check content"}`)
		case 3:
			if r.Method != http.MethodGet || r.URL.Path != "/v1/labels/queue" {
				t.Errorf("unexpected status route: %s %s", r.Method, r.URL.Path)
			}
			fmt.Fprint(w, `{"summary":{"gold":30,"bad":12,"exclude":4,"pinned_evals":7},"items":[]}`)
		default:
			t.Error("unexpected gateway request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	cfg := fmt.Sprintf("[kit]\napi = %q\nkey = %q\n", server.URL, key)
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("HEV_CONFIG"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"label", "run", "--kind", "turn", "--bad", "regression", "--note", "retry", "--pin-eval", "--rule", "check content"},
		{"eval", "pin", "run", "--kind", "turn", "--rule", "check content"},
	} {
		if got := labelCLIJSON[runLabel](t, args...); !got.PinnedEval || got.Verdict != "bad" || got.Note != "retry" {
			t.Fatal("CLI did not return the saved gateway label")
		}
	}
	if got := labelCLIJSON[retroCounts](t, "retro", "status"); got != (retroCounts{Gold: 30, Bad: 12, Exclude: 4, PinnedEvals: 7}) {
		t.Fatalf("gateway counts: %+v", got)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("gateway mode touched the local store")
	}
}

func TestLabelSecretsAreRefusedOrRedacted(t *testing.T) {
	dir := isolatedLabels(t)
	key := "hev_" + strings.Repeat("a", 32)
	legacy := "hk_" + strings.Repeat("b", 43)
	layer := "hvl_" + strings.Repeat("c", 32)
	provider := "sk-ant-" + strings.Repeat("d", 32)
	reference := "op://test-vault/test-item/password"
	credentials := []string{key, legacy, layer, provider, reference}
	const sha = "df24a878cd53d4698da37c1d56adaee6d827afeb"
	const benign = "missed-task-scope / risk-management / disk-space / " + sha
	text := benign + " " + strings.Join(credentials, " ")
	check := func(value string) {
		t.Helper()
		for _, secret := range credentials {
			if strings.Contains(value, secret) {
				t.Fatal("output contains an unredacted credential")
			}
		}
	}
	got := labelCLIJSON[runLabel](t, "label", sha, "--bad", "missed-task-scope", "--pin-eval", "--rule", text, "--note", text)
	if got.ID != sha || got.Reason != "missed-task-scope" || !strings.HasPrefix(got.Note, benign) || !strings.HasPrefix(got.EvalRule, benign) {
		t.Fatal("redaction changed benign label text or the target ID")
	}
	check(got.Reason + got.Note + got.EvalRule)
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatal("expected one stored local label")
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	check(string(data))
	if out, err := runLabelCLI("label", key, "--good"); err == nil || !strings.Contains(err.Error(), "target ID") {
		t.Fatal("credential-bearing ID was accepted")
	} else {
		check(out + err.Error())
	}
	if out, err := runLabelCLI("label", "run", "--good="+provider); err == nil {
		t.Fatal("invalid flag value was accepted")
	} else {
		check(out + err.Error())
	}

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Location", "/"+key)
		w.WriteHeader(http.StatusTemporaryRedirect)
		fmt.Fprint(w, text)
	}))
	defer server.Close()
	t.Setenv("HEV_FOH_BASE_URL", server.URL+"/v1/inference")
	for _, key := range []string{legacy, layer, provider} {
		t.Setenv("HEV_API_KEY", key)
		for _, args := range [][]string{{"label", "run", "--good"}, {"eval", "pin", "run", "--rule", "check"}, {"retro", "status"}} {
			out, err := runLabelCLI(args...)
			if err == nil {
				t.Fatalf("%s accepted an unsupported credential", args[:2])
			}
			check(out + err.Error())
		}
	}
	if calls.Load() != 0 {
		t.Fatal("unsupported credentials reached the gateway")
	}
	t.Setenv("HEV_API_KEY", key)
	out, err := runLabelCLI("label", "run", "--good")
	if err == nil || !strings.Contains(err.Error(), "HTTP 307") || calls.Load() != 1 {
		t.Fatal("expected a single failed gateway request without a redirect")
	}
	check(out + err.Error())
}
