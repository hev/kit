package foh

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWebSearchToolGatewayAndCard(t *testing.T) {
	const secret = "private-test-value"
	const otherKey = "hvl_abcdefghijklmnopqrstuvwxyz012345"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/web/search" ||
			r.Header.Get("Authorization") != "Bearer "+testKey || r.Header.Get("Content-Type") != "application/json" {
			t.Error("incorrect search route, method or headers")
		}
		var req WebSearchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Query != "public docs "+redacted || req.NumResults != 5 ||
			strings.Join(req.IncludeDomains, ",") != "example.com" || strings.Join(req.ExcludeDomains, ",") != "example.net" {
			t.Error("incorrect search arguments or outbound redaction")
		}
		json.NewEncoder(w).Encode(WebSearchResponse{Query: req.Query, Results: []WebSearchResult{{
			Title: "Example documentation", URL: "https://example.com/docs?token=" + testKey,
			PublishedDate: "2026-12-01", Text: "Sample snippet " + otherKey + " " + secret,
		}}})
	}))
	defer server.Close()
	m, agent := newTestTUI(t, NewClient(server.URL, testKey))
	agent.Tools.AddSecret(secret)
	if !strings.Contains(strings.Join(agent.Tools.Names(), ","), webSearchName) {
		t.Fatal("search is not registered in native FOH")
	}

	search := call("web", webSearchName, `{"query":" public docs private-test-value ","include_domains":["example.com"],"exclude_domains":["example.net"]}`)
	result := agent.Tools.Run(context.Background(), search)
	if result.IsError || result.Card == nil || !result.Card.OK || result.Card.Tool != webSearchName ||
		result.Card.Summary != "1 results for public docs "+redacted {
		t.Fatal("incorrect search result card")
	}
	for _, part := range []string{"Example documentation", "https://example.com/docs", "2026-12-01", "Sample snippet", redacted} {
		if !strings.Contains(result.Content, part) {
			t.Errorf("search result missing %q", part)
		}
	}
	m.applyEvent(Event{Kind: EventToolStart, Call: search})
	m.applyEvent(Event{Kind: EventToolResult, Call: search, Result: result})
	entry := m.last(entryCard)
	if entry == nil || entry.card != result.Card || entry.running || !strings.Contains(entry.card.Body, "Example documentation") {
		t.Fatal("search result was not rendered as a completed TUI card")
	}
	m.expandCards = true
	rendered := m.renderCard(entry.card, 100, false)
	for _, part := range []string{"web search", "1 results for public docs", "Example documentation"} {
		if !strings.Contains(rendered, part) {
			t.Errorf("rendered search card missing %q", part)
		}
	}
	for _, token := range []string{testKey, otherKey, secret} {
		if strings.Contains(result.Content+result.Card.Body+result.Card.Summary+rendered, token) {
			t.Error("search result leaked a credential")
		}
	}
}

func TestWebSearchInvalidArgumentsStayLocal(t *testing.T) {
	tools := NewToolset(t.TempDir(), nil)
	tools.Register(tools.webSearchTool(func(_ context.Context, req WebSearchRequest) (WebSearchResponse, error) {
		if req.Query != "docs" || req.NumResults != 10 {
			t.Fatalf("unexpected gateway request: %+v", req)
		}
		return WebSearchResponse{}, nil
	}))
	for _, args := range []string{
		`{}`, `{"query":"  "}`, `{"query":3}`, `{"query":"docs","num_results":0}`,
		`{"query":"docs","num_results":11}`, `{"query":"docs","num_results":1.5}`,
		`{"query":"docs","num_results":"5"}`, `{"query":"docs","num_results":null}`,
		`{"query":"docs","include_domains":"example.com"}`,
	} {
		t.Run(args, func(t *testing.T) {
			if res := tools.Run(context.Background(), call("web", webSearchName, args)); !res.IsError {
				t.Fatal("invalid arguments accepted")
			}
		})
	}
	if res := tools.Run(context.Background(), call("web", webSearchName, `{"query":"docs","num_results":10}`)); res.IsError {
		t.Fatal(res.Content)
	}
}

func TestWebSearchOutputLimits(t *testing.T) {
	tools := NewToolset(t.TempDir(), nil)
	tools.Register(tools.webSearchTool(func(context.Context, WebSearchRequest) (WebSearchResponse, error) {
		result := WebSearchResponse{}
		for i := 0; i < 10; i++ {
			result.Results = append(result.Results, WebSearchResult{
				Title: "Docs", URL: "https://example.com/" + strings.Repeat("u", 3200),
				Text: strings.Repeat("s", 1500),
			})
		}
		return result, nil
	}))
	res := tools.Run(context.Background(), call("web", webSearchName, `{"query":"docs","num_results":10}`))
	if res.IsError || len(res.Content) != MaxToolOutput || !strings.Contains(res.Content, "bytes truncated") ||
		strings.Contains(res.Content, strings.Repeat("s", 1201)) || res.Card == nil || len(res.Card.Body) > 2400 {
		t.Fatal("expected capped model output, bounded snippets and compact card")
	}
}

func TestWebSearchGatewayRefusals(t *testing.T) {
	var requests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	search := WebSearchRequest{Query: "docs"}
	for _, tc := range []struct{ base, key, want string }{
		{target.URL, "hk_abcdefghijklmnopqrstuvwxyz012345", "legacy"},
		{target.URL, "hvl_abcdefghijklmnopqrstuvwxyz012345", "requires a Club Kit"},
		{"https://gateway.example.org", testKey, "untrusted origin"},
	} {
		_, err := NewClient(tc.base, tc.key).WebSearch(context.Background(), search)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.key) {
			t.Errorf("expected safe %q refusal", tc.want)
		}
	}
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	_, err := NewClient(redirect.URL, testKey).WebSearch(context.Background(), search)
	if err == nil || !strings.Contains(err.Error(), "redirect refused") || requests.Load() != 0 {
		t.Fatal("gateway credentials reached a refused destination")
	}
}

func TestWebSearchGatewayErrors(t *testing.T) {
	for _, tc := range []struct {
		code int
		want string
	}{
		{401, "authorization failed"}, {402, "budget exceeded"}, {404, "unavailable"},
		{502, "unavailable"}, {503, "unavailable"}, {200, "exceeds size limit"},
	} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				if tc.code == 200 {
					fmt.Fprint(w, strings.Repeat(" ", maxWebSearchResponse+1))
				}
				fmt.Fprintf(w, `{"error":"%s private upstream diagnostic"}`, testKey)
			}))
			defer server.Close()
			_, err := NewClient(server.URL, testKey).WebSearch(context.Background(), WebSearchRequest{Query: "docs"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), testKey) ||
				strings.Contains(err.Error(), "private upstream diagnostic") {
				t.Errorf("expected safe %q error", tc.want)
			}
		})
	}
}

type webSearchTransport func(*http.Request) (*http.Response, error)

func (f webSearchTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWebSearchGatewayDeadlineAndTransportRedaction(t *testing.T) {
	client := NewClient(DefaultKitServiceURL, testKey)
	client.HTTP = &http.Client{Transport: webSearchTransport(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if remaining := time.Until(deadline); !ok || remaining <= 0 || remaining > 20*time.Second {
			t.Error("gateway request did not have a 20-second deadline")
		}
		return nil, fmt.Errorf("connection failed for %s", testKey)
	})}
	_, err := client.WebSearch(context.Background(), WebSearchRequest{Query: "docs"})
	if err == nil || !strings.Contains(err.Error(), redacted) || strings.Contains(err.Error(), testKey) {
		t.Fatal("transport error was not scrubbed")
	}
}
