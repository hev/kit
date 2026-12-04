package foh

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func TestAutoRoutesEachTurnAndPersistsSelection(t *testing.T) {
	const inner = "hev-core-inner-0-0"
	const outer = "hev-core-outer-0-0"
	const explicit = "claude-opus-5.5"
	chosen := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+catalogTestKey {
			t.Error("gateway request lacked authorization")
		}
		switch r.URL.Path {
		case "/v1/inference/models":
			fmt.Fprint(w, `{"data":[{"id":"hev-core-outer-0-0"},{"id":"hev-core-inner-0-0"},{"id":"claude-opus-5.5"},{"id":"auto"}]}`)
		case "/v1/choose":
			var request struct {
				Mode       string
				Prompt     string
				Candidates []string
			}
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" ||
				json.NewDecoder(r.Body).Decode(&request) != nil || request.Mode != "route" ||
				!reflect.DeepEqual(request.Candidates, []string{inner, outer}) {
				t.Error("invalid routing request")
			}
			switch request.Prompt {
			case "First prompt":
				fmt.Fprintf(w, `{"choice":%q}`, inner)
			case "Second prompt":
				fmt.Fprintf(w, `{"choice":%q}`, outer)
			default:
				t.Error("routing received a prompt outside the auto turns")
			}
		case "/v1/inference/chat/completions":
			var request ChatRequest
			if json.NewDecoder(r.Body).Decode(&request) != nil {
				t.Error("invalid completion request")
			}
			chosen <- request.Model
			sse(w, `{"choices":[{"delta":{"content":"answer"}}]}`)
		case "/v1/labels":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected gateway endpoint")
		}
	}))
	defer server.Close()
	m, agent := newTestTUI(t, NewClient(server.URL, catalogTestKey))
	session, err := OpenSession(t.TempDir(), catalogTestKey)
	if err != nil {
		t.Fatal("could not open test session")
	}
	defer session.Close()
	agent.Session = session

	m.Update(submit(m, "/model")())
	if strings.Count(plain(m), "Route each turn automatically") != 1 {
		t.Fatal("picker must offer the built-in auto selection")
	}
	m.Update(key(tea.KeyEsc))
	submit(m, "/model auto")
	for _, turn := range []struct{ prompt, model string }{{"First prompt", inner}, {"Second prompt", outer}} {
		drain(t, m, submit(m, turn.prompt))
		if !strings.Contains(m.statusChromeBar(120), "auto → "+turn.model) || agent.Model() != autoModel {
			t.Fatal("auto selection or routed status was lost")
		}
	}
	drain(t, m, submit(m, "/escalate"))
	if agent.Model() != autoModel {
		t.Fatal("escalation did not restore auto selection")
	}
	submit(m, "/model "+explicit)
	drain(t, m, submit(m, "Explicit prompt"))
	for _, want := range []string{inner, outer, explicit, explicit} {
		select {
		case got := <-chosen:
			if got != want {
				t.Fatal("completion did not use the expected concrete alias")
			}
		default:
			t.Fatal("missing completion")
		}
	}
	data, err := os.ReadFile(session.Path)
	if err != nil {
		t.Fatal("could not read test session")
	}
	var selected bool
	var routed []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var record Record
		if json.Unmarshal([]byte(line), &record) != nil {
			t.Fatal("invalid session trace record")
		}
		if record.Type == "model" && record.Model == autoModel {
			selected = true
		}
		if record.Type == "assistant" {
			routed = append(routed, record.Model)
		}
	}
	if !selected || !reflect.DeepEqual(routed, []string{inner, outer, explicit, explicit}) {
		t.Fatal("trace must retain auto selection and attribute answers to concrete models")
	}
}

func TestAutoRoutingFallbackUsesGatewayDefault(t *testing.T) {
	const privatePath = "/private/routing-diagnostic"
	for _, tc := range []struct {
		name, catalog, reply, want string
		status                     int
	}{
		{"unavailable", "", catalogTestKey + privatePath, autoFallbackModel, 503},
		{"invalid choice", "", `{"choice":"` + catalogTestKey + privatePath + `"}`, autoFallbackModel, 200},
		{"filtered choice", `{"data":[{"id":"hev-core-outer-0-0"},{"id":"gateway-default","tier":"default"}]}`, `{"choice":"hev-core-inner-0-0"}`, "gateway-default", 200},
		{"timeout", "", "", autoFallbackModel, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/inference/models":
					if tc.catalog == "" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					fmt.Fprint(w, tc.catalog)
				case "/v1/choose":
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.reply)
				case "/v1/inference/chat/completions":
					var request ChatRequest
					if json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != tc.want {
						t.Error("completion must use the fallback model")
					}
					sse(w, `{"choices":[{"delta":{"content":"fallback answer"}}]}`)
				default:
					t.Error("unexpected gateway endpoint")
				}
			}))
			defer server.Close()
			client := NewClient(server.URL, catalogTestKey)
			client.HTTP = &http.Client{Transport: catalogTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/choose" {
					deadline, ok := r.Context().Deadline()
					if !ok || time.Until(deadline) > 5*time.Second {
						t.Error("routing HTTP timeout must be bounded by five seconds")
					}
					if tc.status == 0 {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
				}
				return http.DefaultTransport.RoundTrip(r)
			})}
			if tc.status == 0 {
				client.HTTP.Timeout = 250 * time.Millisecond
			}
			m, _ := newTestTUI(t, client)
			submit(m, "/model auto")
			drain(t, m, submit(m, "Question"))
			view := plain(m)
			if !strings.Contains(view, "fallback answer") || strings.Contains(view, catalogTestKey) || strings.Contains(view, privatePath) ||
				!strings.Contains(m.statusChromeBar(120), "auto → "+tc.want) {
				t.Fatal("routing failure did not recover with safe fallback output")
			}
		})
	}
}

func TestAutoModelStartupSelection(t *testing.T) {
	t.Setenv("HEV_FOH_MODEL", "")
	for _, tc := range []struct{ config, flag string }{{"auto", ""}, {"hev-core", "auto"}} {
		if got, err := (Config{Model: tc.config}).ResolveModel(tc.flag); got != autoModel || err != nil {
			t.Fatal("startup must accept auto from config and the model flag")
		}
	}
}
