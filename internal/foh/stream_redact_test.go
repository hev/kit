package foh

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGatewayStreamEmitsSafeTextBeforeDone(t *testing.T) {
	early := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(promptProfileHeader, GatewayPromptProfile)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"Ready "}}]}`)
		w.(http.Flusher).Flush()
		select {
		case <-early:
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"go"}}]}`)
			fmt.Fprintln(w, "data: [DONE]")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	var output strings.Builder
	signaled := false
	result, err := NewClient(server.URL, testKey).Stream(ctx, ChatRequest{}, func(d Delta) {
		output.WriteString(d.Text)
		if !signaled && output.String() == "Ready " {
			close(early)
			signaled = true
		}
	})
	if err != nil || output.String() != "Ready go" || result.Content != output.String() {
		t.Fatalf("callback and result must stream the same safe text: %q, %q, %v", output.String(), result.Content, err)
	}
}

func TestGatewayStreamRedactsEveryCredentialSplit(t *testing.T) {
	const keep = "before ![alt](https://example.com/x.png) "
	for _, tc := range []struct{ name, label, token string }{
		{"hev", "", "hev_" + strings.Repeat("b", 32)},
		{"hvl", "", "hvl_" + strings.Repeat("c", 32)},
		{"hk", "", "hk_" + strings.Repeat("d-_", 30)},
		{"sk", "", "sk-ant-" + strings.Repeat("e", 90)},
		{"aws", "", "AKIA" + strings.Repeat("F", 16)},
		{"aws temporary", "", "ASIA" + strings.Repeat("G", 16)},
		{"known", "", "embedded" + testKey},
		{"authorization", "Authorization: Bearer ", "custom.token/value"},
		{"field", `"api_key": "`, strings.Repeat("custom-token", 10)},
		{"jwt", "", "eyJ" + strings.Repeat("Z", 20) + ".abcdefgh.ijklmnop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := tc.label + tc.token
			for split := 1; split < len(input); split++ {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set(promptProfileHeader, GatewayPromptProfile)
					for _, part := range []string{keep + input[:split], input[split:] + " after"} {
						fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", part)
					}
					fmt.Fprintln(w, "data: [DONE]")
				}))
				var output strings.Builder
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				result, err := NewClient(server.URL, testKey).Stream(ctx, ChatRequest{}, func(d Delta) {
					output.WriteString(d.Text)
				})
				cancel()
				server.Close()
				want := keep + tc.label + redacted + " after"
				if tc.name == "known" {
					want = keep + "embedded" + redacted + " after"
				}
				if err != nil || output.String() != want || result.Content != want {
					t.Fatalf("split %d: callback text %q, result text %q, error %v", split, output.String(), result.Content, err)
				}
			}
		})
	}
}

func TestStreamRedactorPreservesOrdinaryText(t *testing.T) {
	const input = "é 🦊 hev_dispatch hvl_abcdefghijklmnopqrstuvwxyz_metric sk-short hk_short AKIA1234 the bearer of news api_key: sample"
	var output strings.Builder
	var r streamRedactor
	for _, c := range input {
		output.WriteString(r.write(string(c), false))
	}
	output.WriteString(r.write("", true))
	if output.String() != input {
		t.Fatalf("ordinary text changed to %q", output.String())
	}
}
