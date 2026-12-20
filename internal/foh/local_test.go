package foh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func isolateLocal(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HEV_API_KEY", "HEV_FOH_MODEL", "HEV_FOH_LOCAL_BASE_URL", "HEV_FOH_LOCAL_API_KEY"} {
		t.Setenv(name, "")
	}
}
func TestLocalConfig(t *testing.T) {
	isolateLocal(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, tc := range []struct {
		name, text string
		bad        bool
	}{
		{"valid", `[foh.local]
base_url = "http://localhost:8000/v1"
api_key_ref = "optional-ref"
models = ["nemotron-cascade-3", "nvidia/Nemotron-Labs-Cascade-3-30B-A3B"]
timeout_seconds = 12
`, false},
		{"unknown", "[foh.local]\nmodles = ['secret-value']", true},
		{"nested unknown", "[foh.local.extra]\nbase_url = 'secret-value'", true},
		{"negative", "[foh.local]\ntimeout_seconds = -1", true},
		{"invalid model", "[foh.local]\nmodels = ['bad model']", true},
		{"cloud", "[foh.local]\nbase_url = 'https://api.openai.com/v1'", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.text), 0600); err != nil {
				t.Fatal(err)
			}
			c, err := LoadConfig(path)
			if (err != nil) != tc.bad {
				t.Fatalf("LoadConfig: %v", err)
			}
			if err != nil && (strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "secret-value")) {
				t.Fatal("unsafe config error")
			}
			if tc.name == "valid" && (c.Local.TimeoutSeconds != 12 || len(c.Local.Models) != 2 || !c.localEnabled()) {
				t.Fatalf("config: %+v", c.Local)
			}
		})
	}
	t.Setenv("HEV_FOH_LOCAL_BASE_URL", "http://192.168.1.2:8080/v1")
	cfg := Config{Local: LocalConfig{BaseURL: "https://api.openai.com/v1"}}
	if cfg.localBaseURL() != "http://192.168.1.2:8080/v1" || cfg.validateLocal() != nil {
		t.Fatal("env did not override base URL")
	}
	disabled := false
	cfg.Local.Enabled = &disabled
	if cfg.localEnabled() {
		t.Fatal("enabled=false ignored")
	}
	if _, err := cfg.Gateway(context.Background()); !errors.Is(err, ErrNoAPIKey) {
		t.Fatalf("disabled local gateway: %v", err)
	}
	enabled := true
	t.Setenv("HEV_FOH_LOCAL_BASE_URL", "")
	cfg = Config{Local: LocalConfig{Enabled: &enabled}}
	if !cfg.localEnabled() || cfg.localBaseURL() != defaultLocalBaseURL {
		t.Fatal("enabled default URL")
	}
}

func TestLocalBaseURL(t *testing.T) {
	for _, raw := range []string{"http://127.0.0.1:8000/v1", "http://localhost/v1", "http://[::1]/v1", "http://10.1.2.3/v1", "http://172.16.0.2/v1", "http://192.168.0.1/v1", "http://169.254.1.2/v1", "http://100.64.1.2/v1", "http://studio.local/v1", "http://[fd7a:115c:a1e0::1]/v1", "https://inference.example/v1"} {
		if err := validateLocalBaseURL(raw); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	for _, raw := range []string{"http://8.8.8.8/v1", "http://example.com/v1", "ftp://localhost/v1", "http://user:pass@localhost/v1", "http://localhost/v1?key=secret", "http://localhost/v1#x", "://", "https://openrouter.ai/v1", "https://api.openai.com/v1", "https://CHATGPT.COM./v1", "https://api.anthropic.com/v1", "https://generativelanguage.googleapis.com/v1"} {
		if err := validateLocalBaseURL(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestLocalModelSelection(t *testing.T) {
	isolateLocal(t)
	for _, model := range []string{"local/nemotron-cascade-3", "local/nvidia/Nemotron-Labs-Cascade-3-30B-A3B", "local/qwen:latest"} {
		if got, err := (Config{}).ResolveModel(model); err != nil || got != model {
			t.Fatalf("%q: %q %v", model, got, err)
		}
	}
	for _, model := range []string{"local/", "local/a b", " local/a", "local/a\n", "local/a\x00", "local/a\u200b", "local/" + strings.Repeat("x", 513), "local/sk-" + strings.Repeat("a", 32)} {
		if _, err := (Config{}).ResolveModel(model); err == nil {
			t.Errorf("accepted %q", model)
		}
	}
	t.Setenv("HEV_FOH_LOCAL_API_KEY", "local")
	if got, err := (Config{}).ResolveModel("local/nvidia/model"); err != nil || got != "local/nvidia/model" {
		t.Fatalf("dummy key rejected selector: %s %v", got, err)
	}
	t.Setenv("HEV_FOH_LOCAL_API_KEY", "private-local-key")
	if _, err := (Config{}).ResolveModel("local/private-local-key"); err == nil {
		t.Fatal("accepted credential selector")
	}
}

func TestLocalModelsAndOfflineStartup(t *testing.T) {
	isolateLocal(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected discovery request")
		}
		fmt.Fprint(w, `{"data":[{"id":"nvidia/Nemotron-Labs-Cascade-3-30B-A3B"},{"id":"other"},{"id":"other"},{"id":"bad model"}]}`)
	}))
	defer server.Close()
	for _, fromEnv := range []bool{false, true} {
		cfg := Config{Local: LocalConfig{BaseURL: server.URL + "/v1"}}
		if fromEnv {
			cfg.Local.BaseURL = ""
			t.Setenv("HEV_FOH_LOCAL_BASE_URL", server.URL+"/v1")
		}
		p, err := cfg.Gateway(context.Background())
		if err != nil || p.ID() != "local" || len(ProviderSecrets(p)) != 0 {
			t.Fatalf("offline gateway: %v %v", p, err)
		}
		models, err := p.(*LocalClient).Models(context.Background())
		if err != nil || len(models) != 2 || models[0].ID != "local/nvidia/Nemotron-Labs-Cascade-3-30B-A3B" {
			t.Fatalf("models: %+v %v", models, err)
		}
		model, err := cfg.ResolveModel("")
		if err != nil || model != models[0].ID {
			t.Fatalf("default model: %s %v", model, err)
		}
		cfg.Model = "local/explicit"
		if model, err = cfg.ResolveModel(""); err != nil || model != cfg.Model {
			t.Fatalf("explicit model: %s %v", model, err)
		}
	}
}

func TestLocalDiscoveryFallbackAndDeadline(t *testing.T) {
	isolateLocal(t)
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
	defer stalled.Close()
	c := NewLocalClient(stalled.URL, "")
	c.FallbackModels = []string{"nvidia/model", "local/second"}
	start := time.Now()
	models, err := c.Models(context.Background())
	if err != nil || len(models) != 2 || models[0].ID != "local/nvidia/model" {
		t.Fatalf("fallback: %+v %v", models, err)
	}
	if elapsed := time.Since(start); elapsed < 4*time.Second || elapsed > 8*time.Second {
		t.Fatalf("discovery not bounded at 5s: %v", elapsed)
	}
	unavailable := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := unavailable.URL
	unavailable.Close()
	c = NewLocalClient(url, "")
	c.FallbackModels = []string{"configured"}
	if models, err = c.Models(context.Background()); err != nil || models[0].ID != "local/configured" {
		t.Fatalf("unreachable fallback: %v %v", models, err)
	}
	c.FallbackModels = nil
	if _, err = c.Models(context.Background()); err == nil || !strings.HasPrefix(err.Error(), "local:") {
		t.Fatalf("missing model error: %v", err)
	}
}

func TestLocalStreamToolReasoningAndSecrets(t *testing.T) {
	isolateLocal(t)
	for _, key := range []string{"", "private-local-key", "xyz", "local"} {
		t.Run(fmt.Sprintf("key-length-%d", len(key)), func(t *testing.T) {
			var requests []ChatRequest
			var requestsMu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wantAuth := ""
				if key != "" {
					wantAuth = "Bearer " + key
				}
				if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != wantAuth {
					t.Error("incorrect local path/auth")
				}
				var body struct {
					ChatRequest
					Stream  bool `json:"stream"`
					Options struct {
						Usage bool `json:"include_usage"`
					} `json:"stream_options"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body.Model != "nvidia/model" || !body.Stream || !body.Options.Usage {
					t.Errorf("wire body: %+v", body)
				}
				requestsMu.Lock()
				defer requestsMu.Unlock()
				requests = append(requests, body.ChatRequest)
				w.Header().Set("Content-Type", "text/event-stream")
				if len(requests) == 1 {
					thought := "think " + key + " more"
					frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"reasoning_content": thought, "tool_calls": []any{map[string]any{"index": 0, "id": "c1", "function": map[string]any{"name": "read_file", "arguments": `{"path":"notes.txt"}`}}}}, "finish_reason": "tool_calls"}}})
					fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
				} else {
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning\":\"finish\",\"content\":\"done\"}}]}\n\ndata: [DONE]\n\n")
				}
			}))
			defer server.Close()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hello "+key), 0600); err != nil {
				t.Fatal(err)
			}
			c := NewLocalClient(server.URL+"/v1", key)
			agent := NewAgent(c, NewToolset(dir, noHev, c.Secrets()...), "local/nvidia/model", "")
			session, err := OpenSession(t.TempDir(), c.Secrets()...)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			agent.Session = session
			var reasoning strings.Builder
			if err := agent.Run(context.Background(), "read notes", func(e Event) {
				if e.Kind == EventReasoning {
					reasoning.WriteString(e.Text)
				}
			}); err != nil {
				t.Fatal(err)
			}
			requestsMu.Lock()
			defer requestsMu.Unlock()
			if len(requests) != 2 {
				t.Fatalf("requests = %d", len(requests))
			}
			want := "think " + key + " more"
			if key != "" {
				want = "think [REDACTED] more"
			}
			var assistant Message
			for _, m := range requests[1].Messages {
				if m.Role == "assistant" {
					assistant = m
				}
				if m.Role == "tool" && !strings.Contains(m.Content, "hello") {
					t.Fatal("tool result missing")
				}
			}
			if assistant.Reasoning != want || len(assistant.ToolCalls) != 1 {
				t.Fatalf("history: %+v", assistant)
			}
			if !strings.Contains(reasoning.String(), want) {
				t.Fatalf("reasoning event: %s", reasoning.String())
			}
			if key != "" {
				data, err := os.ReadFile(session.Path)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), key) || strings.Contains(reasoning.String(), key) {
					t.Fatal("key leaked")
				}
			}
			if last := agent.History(); last[len(last)-1].Reasoning != "finish" {
				t.Fatalf("final reasoning: %+v", last)
			}
		})
	}
	b, err := json.Marshal(Message{Role: "assistant", Content: "hello"})
	if err != nil || strings.Contains(string(b), "reasoning_content") {
		t.Fatalf("empty reasoning serialized: %s %v", b, err)
	}
}

func TestLocalStreamErrorsAndTimeout(t *testing.T) {
	const key = "private-local-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, key+" failed /home/user/private/model.gguf C:\\Users\\private\\model.gguf", http.StatusUnauthorized)
	}))
	defer server.Close()
	c := NewLocalClient(server.URL, key)
	_, err := c.Stream(context.Background(), ChatRequest{Model: "local/model"}, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "local:") || strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "hev login") {
		t.Fatalf("unsafe local error: %v", err)
	}
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
	defer stalled.Close()
	c = NewLocalClient(stalled.URL, "")
	c.Timeout = 25 * time.Millisecond
	_, err = c.Stream(context.Background(), ChatRequest{Model: "local/model"}, nil)
	if !ErrTimeout(err) {
		t.Fatalf("request timeout: %v", err)
	}
}

func TestLocalRouterAndPicker(t *testing.T) {
	isolateLocal(t)
	const hostedKey = "hev_0123456789abcdef0123456789abcdef"
	t.Setenv("HEV_API_KEY", hostedKey)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			fmt.Fprint(w, `{"data":[{"id":"local-model"}]}`)
		case "/v1/inference/models":
			fmt.Fprint(w, `{"data":[{"id":"hev-core"}]}`)
		case "/chat/completions":
			if r.Header.Get("Authorization") != "" {
				t.Error("local got hosted key")
			}
			fmt.Fprintln(w, "data: [DONE]")
		case "/v1/inference/chat/completions":
			if r.Header.Get("Authorization") != "Bearer "+hostedKey {
				t.Error("hosted auth missing")
			}
			fmt.Fprintln(w, "data: [DONE]")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	cfg := Config{BaseURL: server.URL, Local: LocalConfig{BaseURL: server.URL}}
	p, err := cfg.Gateway(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ProviderSecrets(p), []string{hostedKey}) {
		t.Fatalf("router secrets: %v", ProviderSecrets(p))
	}
	for _, model := range []string{"hev-core", "local/local-model"} {
		if _, err := p.Stream(context.Background(), ChatRequest{Model: model}, nil); err != nil {
			t.Fatal(err)
		}
	}
	models, err := modelCatalogLoader(p, "hev-core")(context.Background())
	if err != nil || len(models) != 2 {
		t.Fatalf("combined catalog: %+v %v", models, err)
	}
	a := NewAgent(p, nil, "hev-core", "")
	if err := a.setModel("local/local-model"); err != nil || a.Model() != "local/local-model" || a.ProviderFor(a.Model()) != "local" {
		t.Fatalf("switch local: %s %v", a.Model(), err)
	}
	if err := a.setModel("hev-core"); err != nil || a.Model() != "hev-core" || a.ProviderFor(a.Model()) != "gateway" {
		t.Fatalf("switch hosted: %s %v", a.Model(), err)
	}
}

func TestLocalKeyRemovedFromToolEnvironment(t *testing.T) {
	t.Setenv("HEV_FOH_LOCAL_API_KEY", "private-local-key")
	for _, entry := range toolEnv() {
		if strings.HasPrefix(entry, "HEV_FOH_LOCAL_API_KEY=") || strings.Contains(entry, "private-local-key") {
			t.Fatal("local key leaked to subprocess environment")
		}
	}
}

func TestLocalSecretRefAndTimeoutConfig(t *testing.T) {
	isolateLocal(t)
	old := ResolveSecretRef
	defer func() { ResolveSecretRef = old }()
	resolved := 0
	ResolveSecretRef = func(context.Context, string) (string, error) { resolved++; return "resolved-key", nil }
	cfg := Config{Local: LocalConfig{BaseURL: "http://localhost:8000/v1", APIKeyRef: "optional-ref", TimeoutSeconds: 7}}
	p, err := cfg.Gateway(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c := p.(*LocalClient); c.APIKey != "resolved-key" || c.Timeout != 7*time.Second {
		t.Fatalf("client: %+v", c)
	}
	t.Setenv("HEV_FOH_LOCAL_API_KEY", "env-key")
	p, err = cfg.Gateway(context.Background())
	if err != nil || p.(*LocalClient).APIKey != "env-key" || resolved != 1 {
		t.Fatalf("env key override: %v %v %d", p, err, resolved)
	}
	t.Setenv("HEV_FOH_LOCAL_API_KEY", "")
	ResolveSecretRef = func(context.Context, string) (string, error) {
		return "", errors.New("private path /home/user/private")
	}
	if _, err := cfg.Gateway(context.Background()); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("secret resolution: %v", err)
	}
}

func TestLocalRefusesCloudEvenWithFallback(t *testing.T) {
	c := NewLocalClient("https://api.openai.com/v1", "")
	c.FallbackModels = []string{"model"}
	if _, err := c.Models(context.Background()); err == nil {
		t.Fatal("cloud catalog accepted")
	}
	if _, err := c.Stream(context.Background(), ChatRequest{Model: "local/model"}, nil); err == nil {
		t.Fatal("cloud stream accepted")
	}
}

func TestLocalPickerOmitsAuto(t *testing.T) {
	client := NewLocalClient("http://localhost:8000/v1", "")
	agent := NewAgent(client, nil, "local/model", "")
	tui := NewTUI(TUIOptions{Agent: agent})
	tui.modelPicker = &modelPicker{}
	tui.loadModelCatalog(modelCatalogMsg{picker: tui.modelPicker, models: []GatewayModel{{ID: "local/model"}, {ID: "local/another"}}})
	if len(tui.modelPicker.models) != 2 {
		t.Fatalf("picker has unsupported options: %+v", tui.modelPicker.models)
	}
	tui.switchModel("local/another")
	if agent.Model() != "local/another" {
		t.Fatalf("picker did not select local: %s", agent.Model())
	}
}

func TestLocalPickerKeepsHostedScope(t *testing.T) {
	router := &providerRouter{local: NewLocalClient("http://localhost:8000/v1", ""), hosted: &scopedInference{scopes: []KeyScope{{Name: "work"}}}}
	a := NewAgent(router, nil, "scope/work/hev-core", "")
	if err := a.setModel("local/nvidia/model"); err != nil {
		t.Fatal(err)
	}
	if router.hostedSelection() != "scope/work/hev-core" {
		t.Fatal("lost hosted scope")
	}
	if err := a.setModel("hev-core-inner"); err != nil || a.Model() != "scope/work/hev-core-inner" {
		t.Fatalf("scope switch back: %s %v", a.Model(), err)
	}
}
