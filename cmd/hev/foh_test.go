package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hev/kit/internal/foh"
	"github.com/hev/kit/internal/secrets"
)

// runHevChild runs this test binary as hev (see TestMain) with an isolated
// HOME and no inherited provider keys.
func runHevChild(t *testing.T, home string, env []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	base := []string{"HEV_TEST_AS_HEV=1", "HOME=" + home, "USERPROFILE=" + home, "PATH=" + os.Getenv("PATH"), "TMUX_TMPDIR=" + t.TempDir()}
	if v := os.Getenv("SYSTEMROOT"); v != "" {
		base = append(base, "SYSTEMROOT="+v)
	}
	cmd.Env = append(base, env...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	code = 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errOut.String(), code
}

func TestFOHShowMascot(t *testing.T) {
	home := t.TempDir()
	out, errOut, code := runHevChild(t, home, nil, "foh", "--show-mascot")
	if code != 0 || !strings.Contains(out, "\x1b[38;2;") || strings.Count(strings.TrimRight(out, "\n"), "\n") != 19 {
		t.Fatalf("default: code=%d stderr=%q lines=%d", code, errOut, strings.Count(out, "\n"))
	}
	for _, tc := range []struct {
		name string
		env  []string
		args []string
	}{
		{"--no-color", nil, []string{"foh", "--show-mascot", "--no-color"}},
		{"NO_COLOR", []string{"NO_COLOR=1"}, []string{"foh", "--show-mascot"}},
	} {
		out, errOut, code := runHevChild(t, home, tc.env, tc.args...)
		if code != 0 || strings.ContainsRune(out, '\x1b') || !strings.Contains(out, "@") {
			t.Fatalf("%s: code=%d out=%q stderr=%q", tc.name, code, out, errOut)
		}
	}
}

func TestFOHOnceSelectsGatewayAlias(t *testing.T) {
	const key = "hev_0123456789abcdef0123456789abcdef"
	requests := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request foh.ChatRequest
		if r.URL.Path != "/v1/inference/chat/completions" || r.Header.Get("Authorization") != "Bearer "+key ||
			json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("expected an authenticated gateway request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case requests <- request.Model:
		default:
			t.Error("unexpected gateway request")
		}
		if request.Model == "unavailable-alias" {
			http.Error(w, "alias unavailable", http.StatusBadRequest)
			return
		}
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer srv.Close()
	home := t.TempDir()
	configPath := filepath.Join(home, "config.toml")
	if err := os.WriteFile(configPath, []byte(fmt.Sprintf("[foh]\nbase_url = %q\nmodel = \"claude-opus-5.5\"\n", srv.URL)), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ flag, want string }{
		{"", "claude-opus-5.5"},
		{"claude-sonnet-5.5", "claude-sonnet-5.5"},
		{"catalog-model-2", "catalog-model-2"},
		{"unavailable-alias", "unavailable-alias"},
		{"openai/gpt", ""},
	} {
		args := []string{"foh", "--once", "ping"}
		if tc.flag != "" {
			args = append(args, "--model", tc.flag)
		}
		_, stderr, code := runHevChild(t, home, []string{"HEV_API_KEY=" + key, "HEV_CONFIG=" + configPath}, args...)
		if tc.want == "" {
			if code == 0 || !strings.Contains(stderr, "unsupported hev kit model") || len(requests) != 0 {
				t.Fatalf("unsupported model should fail before network access: %d, %q", code, stderr)
			}
			continue
		}
		if tc.flag == "unavailable-alias" {
			if code == 0 || !strings.Contains(stderr, "alias unavailable") {
				t.Fatalf("gateway model refusal should surface to the user: %d, %q", code, stderr)
			}
		} else if code != 0 {
			t.Fatalf("gateway alias failed: %d, %q", code, stderr)
		}
		select {
		case got := <-requests:
			if got != tc.want {
				t.Fatalf("gateway received %q, want %q", got, tc.want)
			}
		default:
			t.Fatal("gateway received no request")
		}
	}
}

func TestFOHOnce(t *testing.T) {
	const key = "hev_0123456789abcdef0123456789abcdef"
	var gotModel, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		sc := bufio.NewScanner(r.Body)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			if i := strings.Index(sc.Text(), `"model":"`); i >= 0 {
				rest := sc.Text()[i+9:]
				gotModel = rest[:strings.IndexByte(rest, '"')]
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"pong\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	home := t.TempDir()
	out, errOut, code := runHevChild(t, home, []string{"HEV_API_KEY=" + key, "HEV_FOH_BASE_URL=" + srv.URL},
		"foh", "--once", "ping")
	if code != 0 || strings.TrimSpace(out) != "pong" {
		t.Fatalf("code=%d out=%q stderr=%q", code, out, errOut)
	}
	if gotModel != "hev-core" || gotAuth != "Bearer "+key {
		t.Fatalf("model=%q auth ok=%v", gotModel, gotAuth == "Bearer "+key)
	}
	sessions, _ := filepath.Glob(filepath.Join(home, ".hev", "foh", "sessions", "*.jsonl"))
	if len(sessions) != 1 {
		t.Fatalf("sessions = %v", sessions)
	}
	b, _ := os.ReadFile(sessions[0])
	if strings.Contains(string(b), key) || !strings.Contains(string(b), `"model":"hev-core"`) {
		t.Fatalf("session = %s", b)
	}

	// No key: a clear error and a non-zero exit, no session.
	home2 := t.TempDir()
	_, errOut, code = runHevChild(t, home2, nil, "foh", "--once", "ping")
	if code == 0 || !strings.Contains(errOut, "HEV_API_KEY") {
		t.Fatalf("no key: code=%d stderr=%q", code, errOut)
	}
}

func TestFOHOnceClubKitHostedAndLegacyKeyFailClosed(t *testing.T) {
	hevKey := "hev_" + strings.Repeat("a1B2", 8)
	hkKey := "hk_" + strings.Repeat("Ab9_-1", 7) + "A"

	var gotPath, gotAuth string
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hosted pong %s\"}}]}\n\ndata: [DONE]\n\n", hevKey)
	}))
	defer srv.Close()

	// Signed in via [kit] table in config.toml: routes to <kit_api>/v1/inference and scrubs hev_ key from session trace.
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".hev")
	os.MkdirAll(cfgDir, 0o700)
	os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(fmt.Sprintf("[kit]\napi = %q\nkey = %q\n", srv.URL, hevKey)), 0o600)

	out, errOut, code := runHevChild(t, home, nil, "foh", "--once", "ping")
	if code != 0 || !strings.Contains(out, "hosted pong") {
		t.Fatalf("hosted code=%d out=%q stderr=%q", code, out, errOut)
	}
	if gotPath != "/v1/inference/chat/completions" || gotAuth != "Bearer "+hevKey {
		t.Fatalf("path=%q auth ok=%v", gotPath, gotAuth == "Bearer "+hevKey)
	}
	sessions, _ := filepath.Glob(filepath.Join(home, ".hev", "foh", "sessions", "*.jsonl"))
	if len(sessions) != 1 {
		t.Fatalf("sessions = %v", sessions)
	}
	b, _ := os.ReadFile(sessions[0])
	if strings.Contains(string(b), hevKey) || strings.Contains(string(b), hevKey[4:]) {
		t.Fatalf("session leaked hev_ key: %s", b)
	}

	// Legacy hk_ key fails closed before any network request and never leaks the secret.
	hitsBefore := hits
	homeLegacy := t.TempDir()
	os.MkdirAll(filepath.Join(homeLegacy, ".hev"), 0o700)
	os.WriteFile(filepath.Join(homeLegacy, ".hev", "config.toml"), []byte(fmt.Sprintf("[kit]\napi = %q\nkey = %q\n", srv.URL, hkKey)), 0o600)
	_, errOut, code = runHevChild(t, homeLegacy, nil, "foh", "--once", "ping")
	if code == 0 || hits != hitsBefore {
		t.Fatalf("legacy hk_ key: code=%d hits=%d (before=%d) stderr=%q", code, hits, hitsBefore, errOut)
	}
	if strings.Contains(errOut, hkKey) || strings.Contains(errOut, hkKey[3:]) {
		t.Fatalf("legacy hk_ error leaked secret: %q", errOut)
	}
	if !strings.Contains(errOut, "hev login") {
		t.Fatalf("legacy hk_ error missing guidance: %q", errOut)
	}
}

func TestFOHScopedCredentialRefCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake credential resolver uses a shell script")
	}
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(filepath.Join(home, ".hev"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	// Generate the sentinel only while resolving the reference over stdin.
	const provider = `#!/bin/sh
printf '%s\n' "$*" >> "$OP_ARGV"
[ "$#" = 1 ] && [ "$1" = inject ] || exit 2
awk '{
  if (sub(/^\{\{ op:\/\/vault\/alpha\/credential \}\}/, "")) c="A"
  else if (sub(/^\{\{ op:\/\/vault\/beta\/credential \}\}/, "")) c="B"
  else if (match($0, /extra-[C-H]/)) {
    c=substr($0,RSTART+6,1)
    sub(/^\{\{ op:\/\/vault\/extra-[C-H]\/credential \}\}/, "")
  }
  else exit 2
  printf "hev_"; for(i=0;i<32;i++) printf "%s",c; printf "%s",$0
}'
`
	if err := os.WriteFile(filepath.Join(bin, "op"), []byte(provider), 0700); err != nil {
		t.Fatal(err)
	}
	keyA := "hev_" + strings.Repeat("A", 32)
	keyB := "hev_" + strings.Repeat("B", 32)
	var turnSteps atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		workspace := ""
		switch key {
		case keyA:
			workspace = "team-a"
		case keyB:
			workspace = "team-b"
		default:
			for letter := byte('C'); letter <= 'H'; letter++ {
				if key == "hev_"+strings.Repeat(string(letter), 32) {
					workspace = "team-" + strings.ToLower(string(letter))
				}
			}
		}
		if workspace == "" {
			t.Error("hosted request did not use a configured credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/whoami":
			fmt.Fprintf(w, `{"author":{"id":"user"},"team":{"id":%q}}`, workspace)
		case "/v1/inference/chat/completions":
			var request foh.ChatRequest
			if json.NewDecoder(r.Body).Decode(&request) != nil {
				t.Error("malformed synthetic inference request")
				return
			}
			if request.Model != foh.DefaultModel {
				t.Error("unexpected scoped inference alias")
			}
			if len(request.Messages) > 0 && (strings.Contains(request.Messages[len(request.Messages)-1].Content, "multi-step ping") ||
				request.Messages[len(request.Messages)-1].Role == "tool") {
				step := turnSteps.Add(1)
				if workspace != "team-a" {
					t.Error("multi-step turn changed credentials")
				}
				if step <= 7 {
					fmt.Fprintf(w, "data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-%d","type":"function","function":{"name":"glob","arguments":"{\"pattern\":\"*.none\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n", step)
					return
				}
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\ndata: [DONE]\n\n", workspace+" "+key)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := `[kit]
api = %q
[[foh.key_scopes]]
name = "alpha"
account = "user"
workspace = "team-a"
api_key_ref = "op://vault/alpha/credential"
[[foh.key_scopes]]
name = "beta"
account = "user"
workspace = "team-b"
api_key_ref = "op://vault/beta/credential"
`
	if err := os.WriteFile(filepath.Join(home, ".hev", "config.toml"), []byte(fmt.Sprintf(cfg, server.URL)), 0600); err != nil {
		t.Fatal(err)
	}
	argv := filepath.Join(home, "hev-argv")
	opArgv := filepath.Join(home, "op-argv")
	env := []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HEV_SECRETS_CACHE=off",
		"OP_SERVICE_ACCOUNT_TOKEN=synthetic-op-service-token",
		"HEV_TEST_ARGV_LOG=" + argv,
		"OP_ARGV=" + opArgv,
		"HEV_API_KEY=unused-process-credential",
	}
	_, stderr, code := runHevChild(t, home, env, "foh", "--once", "ping")
	if code == 0 || !strings.Contains(stderr, "select a configured account") {
		t.Fatal("CLI did not reject the missing selection")
	}
	for _, scope := range []struct{ name, workspace string }{{"alpha", "team-a"}, {"beta", "team-b"}} {
		out, _, code := runHevChild(t, home, env, "foh", "--once", "ping", "--model", "scope/"+scope.name+"/hev-core")
		if code != 0 || strings.TrimSpace(out) != scope.workspace+" [REDACTED]" {
			t.Fatal("CLI did not route to the requested workspace or leaked output")
		}
	}
	calls, err := os.ReadFile(opArgv)
	if err != nil || string(calls) != "inject\ninject\n" {
		t.Fatal("credential resolver did not use exactly one argument-free reference injection per scope")
	}
	// Each workload starts with its own empty ledger and the default policy.
	newHome := func(config string) string {
		t.Helper()
		h := t.TempDir()
		if err := os.Mkdir(filepath.Join(h, ".hev"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h, ".hev", "config.toml"), []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		return h
	}
	burstHome := newHome(fmt.Sprintf(cfg, server.URL))
	contendedHome := newHome(fmt.Sprintf(cfg, server.URL))
	turnHome := newHome(fmt.Sprintf(cfg, server.URL))
	child := func(h, scope, message, workspace string) {
		childEnv := append(append([]string(nil), env...),
			"OP_ARGV="+filepath.Join(h, "op-argv"), "HEV_TEST_ARGV_LOG="+filepath.Join(h, "hev-argv"))
		out, stderr, code := runHevChild(t, h, childEnv, "foh", "--once", message, "--model", "scope/"+scope+"/"+foh.DefaultModel)
		if code != 0 || !strings.HasSuffix(strings.TrimSpace(out), workspace+" [REDACTED]") ||
			strings.Contains(stderr, keyA) || strings.Contains(stderr, keyB) {
			t.Errorf("%s did not complete with the selected workspace and redacted output (exit %d)", scope, code)
		}
	}
	burst := func(h string) {
		var calls sync.WaitGroup
		for i := range 8 {
			calls.Go(func() {
				if i%2 == 0 {
					child(h, "alpha", "ping", "team-a")
				} else {
					child(h, "beta", "ping", "team-b")
				}
			})
		}
		calls.Wait()
	}
	var workloads sync.WaitGroup
	workloads.Go(func() { burst(burstHome) })
	workloads.Go(func() {
		// Model three reads that a continuing turn charged before the cold
		// processes reached the ledger. The last cold call needs window three.
		for range 3 {
			child(contendedHome, "alpha", "ping", "team-a")
		}
		burst(contendedHome)
	})
	workloads.Go(func() { child(turnHome, "alpha", "multi-step ping", "team-a") })
	workloads.Wait()
	if turnSteps.Load() != 8 {
		t.Errorf("multi-step turn made %d inference requests, want 8", turnSteps.Load())
	}
	for _, workload := range []struct {
		home  string
		reads int
	}{{burstHome, 8}, {contendedHome, 11}, {turnHome, 8}} {
		calls, err := os.ReadFile(filepath.Join(workload.home, "op-argv"))
		if err != nil || string(calls) != strings.Repeat("inject\n", workload.reads) {
			t.Errorf("expected %d argument-free credential reads", workload.reads)
		}
		data, err := os.ReadFile(filepath.Join(workload.home, ".hev", "secrets", "budget.json"))
		var ledger struct{ Spends []secrets.Spend }
		if err != nil || json.Unmarshal(data, &ledger) != nil || len(ledger.Spends) != workload.reads {
			t.Errorf("expected %d charged reads in one isolated ledger", workload.reads)
			continue
		}
		for _, spend := range ledger.Spends {
			var used int
			for _, other := range ledger.Spends {
				age := spend.At.Sub(other.At)
				if age >= 0 && age < time.Minute && spend.Caller == other.Caller {
					used += other.Requests
				}
				if spend.Caller != other.Caller {
					t.Error("workload did not share one caller budget")
				}
			}
			if used > 5 {
				t.Error("workload exceeded five charged reads in a rolling minute")
			}
		}
	}
	for _, h := range []string{home, burstHome, contendedHome, turnHome} {
		data, err := os.ReadFile(filepath.Join(h, "hev-argv"))
		if err != nil || len(data) == 0 {
			t.Error("missing CLI process argument evidence")
		}
	}
	for _, h := range []string{home, burstHome, contendedHome, turnHome} {
		err := filepath.WalkDir(h, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			for letter := 'A'; letter <= 'H'; letter++ {
				if bytes.Contains(data, []byte("hev_"+strings.Repeat(string(letter), 32))) {
					t.Error("CLI trace, process arguments, or another file contained a credential")
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestFOHOnceReasoningEffort(t *testing.T) {
	const key = "hev_0123456789abcdef0123456789abcdef"
	requests := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error("invalid chat request")
		}
		select {
		case requests <- request:
		default:
			t.Error("unexpected extra chat request")
		}
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer server.Close()
	for _, tt := range []struct {
		name, config, want string
		args               []string
		reject             bool
	}{
		{name: "gateway default"},
		{name: "configured", config: "medium", want: "medium"},
		{name: "flag overrides", config: "medium", args: []string{"--effort", "none"}, want: "none"},
		{name: "empty flag restores default", config: "medium", args: []string{"--effort="}},
		{name: "invalid config", config: key, reject: true},
		{name: "invalid flag", args: []string{"--effort", key}, reject: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			configPath := filepath.Join(home, "config.toml")
			if err := os.WriteFile(configPath, []byte(fmt.Sprintf("[foh]\nbase_url = %q\neffort = %q\n", server.URL, tt.config)), 0600); err != nil {
				t.Fatal(err)
			}
			_, stderr, code := runHevChild(t, home, []string{"HEV_API_KEY=" + key, "HEV_CONFIG=" + configPath},
				append([]string{"foh", "--once", "ping"}, tt.args...)...)
			if tt.reject {
				if code == 0 || !strings.Contains(stderr, "unsupported reasoning effort") ||
					strings.Contains(stderr, key) || len(requests) != 0 {
					t.Fatal("expected invalid effort to fail locally with a safe diagnostic")
				}
				return
			}
			if code != 0 {
				t.Fatalf("reasoning effort command failed: %s", stderr)
			}
			select {
			case request := <-requests:
				got, present := request["reasoning_effort"]
				if present != (tt.want != "") || (present && got != tt.want) {
					t.Fatalf("unexpected reasoning_effort field: %v (present %t)", got, present)
				}
			default:
				t.Fatal("missing chat request")
			}
		})
	}
}

func TestFOHPickerReceptionGatewayPrompt(t *testing.T) {
	const key = "hev_0123456789abcdef0123456789abcdef"
	const prompt = "Gateway reception appended to Kit system prompt"
	var sawPrompt atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/prompts/reception" {
			hash := sha256.Sum256([]byte(prompt))
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "reception", "sha256": fmt.Sprintf("%x", hash), "prompt": prompt})
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		sawPrompt.Store(strings.Contains(string(body), prompt) && strings.Contains(string(body), "You are hev kit"))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"pong\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	out, _, code := runHevChild(t, t.TempDir(), []string{"HEV_API_KEY=" + key, "HEV_FOH_BASE_URL=" + srv.URL, "HEV_PICK_RECEPTION=1"}, "kit", "--once", "ping")
	if code != 0 || strings.TrimSpace(out) != "pong" || !sawPrompt.Load() {
		t.Fatal("Kit picker reception did not use gateway system prompt")
	}
}

func TestFOHLocalOfflineOnceCLI(t *testing.T) {
	for _, configMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("config-%t", configMode), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					t.Error("keyless local request authenticated")
				}
				if r.URL.Path == "/v1/models" {
					fmt.Fprint(w, `{"data":[{"id":"nvidia/model"}]}`)
					return
				}
				if r.URL.Path != "/v1/chat/completions" {
					t.Errorf("unexpected path %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				var req foh.ChatRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				if req.Model != "nvidia/model" {
					t.Errorf("wire model %s", req.Model)
				}
				if calls.Add(1) == 1 {
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"Read context first\",\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"path\\\":\\\"../../go.mod\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
				} else {
					var thought, tool bool
					for _, m := range req.Messages {
						if m.Role == "assistant" && m.Reasoning == "Read context first" {
							thought = true
						}
						if m.Role == "tool" && strings.Contains(m.Content, "module github.com/hev/kit") {
							tool = true
						}
					}
					if !thought || !tool {
						t.Error("tool history/reasoning missing")
					}
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Offline turn complete\"}}]}\n\ndata: [DONE]\n\n")
				}
			}))
			defer server.Close()
			home := t.TempDir()
			configPath := filepath.Join(home, "config.toml")
			env := []string{"HEV_CONFIG=" + configPath, "NO_COLOR=1"}
			if configMode {
				if err := os.WriteFile(configPath, []byte(fmt.Sprintf("[foh.local]\nbase_url = %q\n", server.URL+"/v1")), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				env = append(env, "HEV_FOH_LOCAL_BASE_URL="+server.URL+"/v1")
			}
			// The child inherits neither credentials nor login state.
			out, stderr, code := runHevChild(t, home, env, "kit", "--once", "read project context")
			if code != 0 || !strings.Contains(out, "Offline turn complete") || calls.Load() != 2 {
				t.Fatalf("offline CLI code=%d out=%q stderr=%q calls=%d", code, out, stderr, calls.Load())
			}
		})
	}
}
