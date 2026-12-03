package foh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestImageGenGatewayAndCard(t *testing.T) {
	image := []byte("image bytes")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/images/generate" ||
			r.Header.Get("Authorization") != "Bearer "+testKey || r.Header.Get("Content-Type") != "application/json" {
			t.Error("incorrect image generation route, method, or headers")
		}
		var req imageGenRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req != (imageGenRequest{Prompt: "A pencil sketch", Model: "pro", AspectRatio: "1:1", Size: "1K"}) {
			t.Errorf("unexpected gateway request: %+v", req)
		}
		json.NewEncoder(w).Encode(imageGenResponse{MIMEType: "image/jpeg", Data: image, Model: "pro", LatencyMS: 42})
	}))
	defer server.Close()
	m, agent := newTestTUI(t, NewClient(server.URL, testKey))
	request := call("image", imageGenName, `{"prompt":" A pencil sketch ","out_path":"sketch.png"}`)
	m.applyEvent(Event{Kind: EventToolStart, Call: request})
	if entry := m.last(entryCard); entry == nil || !entry.running {
		t.Fatal("expected a running image generation card")
	}
	result := agent.Tools.Run(context.Background(), request)
	if result.IsError || result.Card == nil || !result.Card.OK {
		t.Fatalf("expected a successful image generation card: %s", result.Content)
	}
	data, err := os.ReadFile(filepath.Join(agent.Tools.Cwd, "sketch.jpg"))
	if err != nil || !bytes.Equal(data, image) {
		t.Fatal("expected decoded bytes saved with the JPEG extension")
	}
	if _, err := os.Stat(filepath.Join(agent.Tools.Cwd, "sketch.png")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("output must use only the normalized extension")
	}
	m.applyEvent(Event{Kind: EventToolResult, Call: request, Result: result})
	m.expandCards = true
	entry := m.last(entryCard)
	if entry == nil || entry.running || entry.card != result.Card {
		t.Fatal("expected a completed image generation card")
	}
	card := m.renderCard(entry.card, 100, false)
	for _, want := range []string{"image gen", "A pencil sketch", "Model pro", "sketch.jpg", "Size 11 bytes"} {
		if !strings.Contains(card, want) {
			t.Errorf("rendered card missing %q", want)
		}
	}
	if !strings.Contains(result.Content, "image/jpeg") || !strings.Contains(result.Content, "42 ms") {
		t.Fatal("result must include MIME type and latency")
	}
}

func TestImageGenWorkspaceBoundary(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		json.NewEncoder(w).Encode(imageGenResponse{MIMEType: "image/png", Data: []byte("image"), Model: "flash"})
	}))
	defer server.Close()
	tools := NewToolset(t.TempDir(), nil)
	NewAgent(NewClient(server.URL, testKey), tools, DefaultModel, "")
	outside := t.TempDir()
	link := filepath.Join(tools.Cwd, "outside")
	if err := os.Symlink(outside, link); err != nil && !os.IsPermission(err) {
		t.Fatal(err)
	}
	run := func(path string) ToolResult {
		args, err := json.Marshal(map[string]string{"prompt": "A pencil sketch", "out_path": path})
		if err != nil {
			t.Fatal(err)
		}
		return tools.Run(context.Background(), call("image", imageGenName, string(args)))
	}

	for _, path := range []string{"../escape.png", filepath.Join(outside, "outside.png"), "outside/escape.png", "."} {
		if res := run(path); !res.IsError || strings.Contains(res.Content, outside) || strings.Contains(res.Content, path) && len(path) > 1 {
			t.Errorf("expected a path refusal without local details for %q", path)
		}
	}
	t.Setenv("HOME", tools.Cwd)
	t.Setenv("USERPROFILE", tools.Cwd)
	if res := run("image.png"); !res.IsError || !strings.Contains(res.Content, "home directory") {
		t.Fatal("expected home workspace refusal")
	}
	t.Setenv("HOME", outside)
	t.Setenv("USERPROFILE", outside)
	if requests.Load() != 0 {
		t.Fatal("refused paths must never reach the gateway")
	}
	if res := run(filepath.Join(tools.Cwd, "local")); res.IsError {
		t.Fatal(res.Content)
	}
	if res := run(""); res.IsError || !strings.Contains(res.Content, "-a-pencil-sketch.png") {
		t.Fatal("expected a timestamped prompt slug and the returned extension")
	}
}

func TestImageGenRefusesSymlinkSwapAndExistingOutput(t *testing.T) {
	tools := NewToolset(t.TempDir(), nil)
	outside := t.TempDir()
	parent := filepath.Join(tools.Cwd, "images")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	tools.Register(tools.imageGenTool(func(context.Context, imageGenRequest) (imageGenResponse, error) {
		if err := os.Remove(parent); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, parent); err != nil {
			if os.IsPermission(err) {
				t.Skip("symlink creation requires permission")
			}
			t.Fatal(err)
		}
		return imageGenResponse{MIMEType: "image/png", Data: []byte("image")}, nil
	}))
	request := call("image", imageGenName, `{"prompt":"Sketch","out_path":"images/sketch.jpg"}`)
	if res := tools.Run(context.Background(), request); !res.IsError {
		t.Fatal("expected a symlink substituted by the gateway to be refused")
	}
	if _, err := os.Stat(filepath.Join(outside, "sketch.png")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("image escaped the workspace")
	}
	if err := os.Remove(parent); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "sketch.png")
	if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	tools.Register(tools.imageGenTool(func(context.Context, imageGenRequest) (imageGenResponse, error) {
		return imageGenResponse{MIMEType: "image/png", Data: []byte("image")}, nil
	}))
	res := tools.Run(context.Background(), request)
	data, err := os.ReadFile(target)
	if !res.IsError || err != nil || string(data) != "original" {
		t.Fatal("existing normalized output must be preserved")
	}
}

func TestImageGenGatewayRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		mime string
		size int
		want string
	}{
		{"mime", 200, "text/plain", 1, "unsupported MIME type"},
		{"oversize", 200, "image/webp", maxImageBytes + 1, "20 MB size limit"},
		{"unavailable", 503, "", 0, "unavailable (HTTP 503)"},
		{"auth", 401, "", 0, "authorization failed (HTTP 401)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := NewToolset(t.TempDir(), nil)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				if tc.code == 200 {
					json.NewEncoder(w).Encode(imageGenResponse{MIMEType: tc.mime, Data: make([]byte, tc.size)})
				} else {
					fmt.Fprintf(w, "upstream diagnostic: %s %s", testKey, tools.Cwd)
				}
			}))
			defer server.Close()
			NewAgent(NewClient(server.URL, testKey), tools, DefaultModel, "")
			result := tools.Run(context.Background(), call("image", imageGenName, `{"prompt":"Sketch"}`))
			if !result.IsError || !strings.Contains(result.Content, tc.want) {
				t.Fatalf("expected %q refusal", tc.want)
			}
			for _, private := range []string{testKey, tools.Cwd, "upstream diagnostic"} {
				if strings.Contains(result.Content, private) {
					t.Fatal("error leaked private gateway or workspace details")
				}
			}
			if entries, err := os.ReadDir(tools.Cwd); err != nil || len(entries) != 0 {
				t.Fatal("refused response must leave the workspace empty")
			}
		})
	}
}

func TestImageGenGatewayDeadline(t *testing.T) {
	client := NewClient(DefaultKitServiceURL, testKey)
	client.HTTP = &http.Client{Transport: webSearchTransport(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if remaining := time.Until(deadline); !ok || remaining <= 64*time.Second || remaining > 65*time.Second {
			t.Error("expected a 65-second gateway deadline")
		}
		return nil, errors.New("private upstream diagnostic")
	})}
	if _, err := client.generateImage(context.Background(), imageGenRequest{Prompt: "Sketch"}); err == nil ||
		err.Error() != "image generation request failed" {
		t.Fatal("transport failure must discard upstream diagnostics")
	}
}

func TestImageGenUsesVerifiedCredentialScope(t *testing.T) {
	var identityCalls, imageCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			t.Error("image generation must use the selected credential")
		}
		switch r.URL.Path {
		case "/v1/whoami":
			identityCalls.Add(1)
			fmt.Fprint(w, `{"author":{"id":"member"},"team":{"id":"team"}}`)
		case "/v1/images/generate":
			imageCalls.Add(1)
			var req imageGenRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
				req.Model != "flash" || req.AspectRatio != "16:9" || req.Size != "2K" {
				t.Error("image options must stay independent of the chat model")
			}
			json.NewEncoder(w).Encode(imageGenResponse{MIMEType: "image/webp", Data: []byte("image"), Model: "flash"})
		default:
			t.Error("unexpected gateway route")
		}
	}))
	defer server.Close()
	provider := &scopedInference{
		service: server.URL,
		scopes:  []KeyScope{{Name: "work", Account: "member", Workspace: "team", APIKeyRef: "work-key"}},
		resolve: func(_ context.Context, ref string) (string, error) {
			if ref != "work-key" {
				t.Error("unexpected credential reference")
			}
			return testKey, nil
		},
	}
	tools := NewToolset(t.TempDir(), nil)
	agent := NewAgent(provider, tools, "scope/unknown/hev-core", "")
	request := call("image", imageGenName, `{"prompt":"Sketch","model":"flash","aspect_ratio":"16:9","size":"2K","out_path":"sketch.jpg"}`)
	if res := tools.Run(context.Background(), request); !res.IsError || identityCalls.Load() != 0 || imageCalls.Load() != 0 {
		t.Fatal("an unknown scope must fail before making requests")
	}
	agent.model = "scope/work/hev-core"
	if res := tools.Run(context.Background(), request); res.IsError || !strings.Contains(res.Content, "sketch.webp") ||
		identityCalls.Load() != 1 || imageCalls.Load() != 1 {
		t.Fatalf("the selected scope must verify and return a WebP image: %s", res.Content)
	}
}
