package foh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

const catalogTestKey = "hev_12345678901234567890123456789012"

type catalogTransport func(*http.Request) (*http.Response, error)

func (f catalogTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGatewayModelsCatalogAndFallback(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   []GatewayModel
		err    string
	}{
		{"chat aliases only", 200, `{"data":[{"id":"hev-core-outer","tier":"outer","description":"Balanced"}, {"id":"curated","description":"` + catalogTestKey + `\ntext"}, {"id":"provider/model"},{"id":"hev-core-outer"}]}`,
			[]GatewayModel{{ID: "hev-core-outer", Tier: "outer", Description: "Balanced"}, {ID: "curated", Description: "[REDACTED] text"}}, ""},
		{"older gateway", 404, "", defaultGatewayModels(), ""},
		{"unavailable gateway", 503, "", defaultGatewayModels(), ""},
		{"older catalog without aliases", 200, `{"data":[{"id":"provider/model"}]}`, defaultGatewayModels(), ""},
		{"auth failure", 401, catalogTestKey, nil, "HTTP 401"},
		{"malformed catalog", 200, catalogTestKey, nil, "invalid gateway model catalog"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/inference/models" || r.Header.Get("Authorization") != "Bearer "+catalogTestKey {
					t.Error("expected authenticated GET to the catalog")
				}
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			models, err := NewClient(server.URL, catalogTestKey).Models(context.Background())
			if !reflect.DeepEqual(models, tt.want) || (err != nil) != (tt.err != "") {
				t.Fatal("unexpected catalog or error")
			}
			if err != nil && (!strings.Contains(err.Error(), tt.err) || strings.Contains(err.Error(), catalogTestKey)) {
				t.Fatal("expected safe catalog diagnostic")
			}
		})
	}

	client := NewClient(DefaultKitServiceURL, catalogTestKey)
	client.HTTP = &http.Client{Transport: catalogTransport(func(r *http.Request) (*http.Response, error) {
		if _, ok := r.Context().Deadline(); !ok {
			t.Error("catalog request lacks a deadline")
		}
		return nil, errors.New(catalogTestKey)
	})}
	models, err := client.Models(context.Background())
	if err != nil || !reflect.DeepEqual(models, defaultGatewayModels()) {
		t.Fatal("expected fallback on transport error")
	}
}

func TestGatewayModelsProtectCredentials(t *testing.T) {
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("catalog followed a redirect")
	}))
	defer redirectTarget.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+catalogTestKey {
			t.Error("unexpected catalog authorization")
		}
		http.Redirect(w, r, redirectTarget.URL, http.StatusTemporaryRedirect)
	}))
	defer gateway.Close()
	for _, tt := range []struct{ url, key, want string }{
		{gateway.URL, "hk_123456789012345678901234", "legacy"},
		{"https://api.openai.com", catalogTestKey, "third-party"},
		{gateway.URL, catalogTestKey, "HTTP 307"},
	} {
		models, err := NewClient(tt.url, tt.key).Models(context.Background())
		if models != nil || err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), tt.key) {
			t.Fatal("expected catalog request to fail closed with a safe error")
		}
	}
}

func TestModelPickerSwitchPreservesThread(t *testing.T) {
	requests := make(chan ChatRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/inference/models":
			fmt.Fprint(w, `{"data":[{"id":"hev-core-mantle","tier":"mantle","description":"Fast answers"},{"id":"hev-core","tier":"default","description":"Default model"},{"id":"curated","tier":"outer","description":"Balanced answers"}]}`)
		case "/v1/inference/chat/completions":
			var request ChatRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error("invalid chat request")
			}
			requests <- request
			sse(w, `{"choices":[{"delta":{"content":"continued"}}]}`)
		default:
			t.Error("unexpected gateway route")
		}
	}))
	defer server.Close()
	m, agent := newTestTUI(t, NewClient(server.URL, catalogTestKey))
	history := []Message{{Role: "user", Content: "First question"}, {Role: "assistant", Content: "First answer"}}
	agent.LoadHistory(history)
	m.entries = []entry{{kind: entryAssistant, text: "First answer"}}

	m.Update(submit(m, "/model")())
	for _, want := range []string{"› " + DefaultModel + " (active)", "mantle · Fast answers", "outer · Balanced answers"} {
		if !strings.Contains(plain(m), want) {
			t.Fatalf("picker missing %q", want)
		}
	}
	m.Update(key(tea.KeyDown))
	if !strings.Contains(plain(m), "› curated") {
		t.Fatal("Down did not move the selection")
	}
	m.Update(key(tea.KeyEsc))
	if m.modelPicker != nil || agent.Model() != DefaultModel || len(m.entries) != 1 {
		t.Fatal("Escape changed the model or transcript")
	}
	stale := submit(m, "/model")
	m.Update(key(tea.KeyEsc))
	open := submit(m, "/model")
	m.Update(stale())
	if !m.modelPicker.loading {
		t.Fatal("a canceled load replaced a newer picker")
	}
	m.Update(open())
	m.Update(key(tea.KeyUp))
	m.Update(runes("j"))
	m.Update(runes("k"))
	m.Update(key(tea.KeyEnter))
	if m.modelPicker != nil || agent.Model() != "hev-core-mantle" || !reflect.DeepEqual(agent.History(), history) {
		t.Fatal("picker did not preserve the thread while switching")
	}
	if view := plain(m); !strings.Contains(view, "First answer") || !strings.Contains(view, "model set to hev-core-mantle") ||
		!strings.Contains(m.statusChromeBar(120), "hev-core-mantle") {
		t.Fatal("switch did not update the transcript and status chrome")
	}
	if err := agent.Run(context.Background(), "Continue", func(Event) {}); err != nil {
		t.Fatal(err)
	}
	request := <-requests
	// hev core: no client system message, so the prior history leads.
	if request.Model != "hev-core-mantle" || len(request.Messages) < 3 || request.PromptProfile != GatewayPromptProfile ||
		!reflect.DeepEqual(request.Messages[0:2], history) {
		t.Fatalf("subsequent request did not use the selected model and prior history: %+v", request)
	}
	if cmd := submit(m, "/model curated"); cmd != nil || agent.Model() != "curated" || m.modelPicker != nil {
		t.Fatal("direct alias switch did not remain immediate")
	}
}

func TestReasoningEffortCommand(t *testing.T) {
	m, agent := newTestTUI(t, &scripted{})
	for _, effort := range []string{"none", "low", "medium", "high"} {
		submit(m, "/effort "+effort)
		if agent.request(WorkspaceContext{}).ReasoningEffort != effort || !strings.HasSuffix(ansi.Strip(m.statusChromeBar(120)), agent.Model()+" · "+effort) {
			t.Fatalf("reasoning effort %q did not reach the request and status bar", effort)
		}
	}
	submit(m, "/effort "+catalogTestKey)
	if agent.Effort() != "high" || strings.Contains(plain(m), catalogTestKey) ||
		!strings.Contains(plain(m), errReasoningEffort.Error()) {
		t.Fatal("invalid effort must retain the previous value and render a safe diagnostic")
	}
	submit(m, "/model hev-core-inner")
	if agent.request(WorkspaceContext{}).ReasoningEffort != "high" {
		t.Fatal("switching models changed reasoning effort")
	}
	submit(m, "/effort")
	if bar := ansi.Strip(m.statusChromeBar(120)); agent.request(WorkspaceContext{}).ReasoningEffort != "" || !strings.HasSuffix(bar, "hev-core-inner") ||
		strings.Contains(bar, "effort") || strings.Contains(bar, "default") || strings.Contains(plain(m), "gateway") {
		t.Fatal("bare effort command did not restore the gateway default")
	}
}

func TestGatewayRejectsInvalidReasoningEffort(t *testing.T) {
	client := NewClient(DefaultKitServiceURL, catalogTestKey)
	client.HTTP = &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
		t.Error("sent invalid reasoning effort to the gateway")
		return nil, errors.New("unexpected request")
	})}
	_, err := client.Stream(context.Background(), ChatRequest{ReasoningEffort: catalogTestKey}, nil)
	if !errors.Is(err, errReasoningEffort) || strings.Contains(err.Error(), catalogTestKey) {
		t.Fatal("expected a safe validation error for invalid reasoning effort")
	}
}
