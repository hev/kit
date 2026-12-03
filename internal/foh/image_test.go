package foh

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func tinyImage() image.Image {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	return img
}

func pngBytes(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, tinyImage()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func imageFixtures(t *testing.T) map[string][]byte {
	t.Helper()
	var j, g bytes.Buffer
	if jpeg.Encode(&j, tinyImage(), nil) != nil || gif.Encode(&g, tinyImage(), nil) != nil {
		t.Fatal("encode fixtures")
	}
	webp := append([]byte("RIFF\x1a\x00\x00\x00WEBPVP8 "), make([]byte, 14)...)
	return map[string][]byte{"image/png": pngBytes(t), "image/jpeg": j.Bytes(), "image/gif": g.Bytes(), "image/webp": webp}
}

func testImage(t *testing.T) ImageAttachment {
	t.Helper()
	att, err := buildImageAttachment(pngBytes(t), "shot.png")
	if err != nil {
		t.Fatal(err)
	}
	return att
}

// Capability is an allowlist: only curated aliases may carry images, and
// every other alias, scoped or not, is text-only.
func TestImageCapabilityRegistryFailsClosed(t *testing.T) {
	for _, model := range []string{"gpt-6-sol", "gpt-6-astra", "scope/work/gpt-6-sol", "scope/home/gpt-6-astra"} {
		if !SupportsImages(model) {
			t.Fatalf("%s should accept images", model)
		}
	}
	for _, model := range []string{"", DefaultModel, summaryModel, "scope/work/hev-core", "scope/work", "claude-sonnet-5.5",
		"gpt-6-sol-preview", "gpt-6", "openai/gpt-6-sol", "GPT-6-SOL", "scope/work/gpt-6-sol-x"} {
		if SupportsImages(model) {
			t.Fatalf("%q must be text-only", model)
		}
	}
	err := validateChatInput("scope/work/hev-core", []Message{{Role: "user", Content: "see", Images: []ImageAttachment{testImage(t)}}})
	var refusal *ImageInputError
	if !errors.As(err, &refusal) || refusal.Model != "hev-core" || !strings.Contains(err.Error(), "accepts text only") ||
		!strings.Contains(err.Error(), "gpt-6-sol") {
		t.Fatalf("text-only refusal should name the model and the image-capable aliases: %v", err)
	}
	if err := validateChatInput("gpt-6-sol", []Message{{Role: "tool", Content: "x", Images: []ImageAttachment{testImage(t)}}}); err == nil {
		t.Fatal("images on a non-user message must be refused")
	}
}

func TestMessageJSONKeepsTextStringAndEncodesImageParts(t *testing.T) {
	text, _ := json.Marshal(Message{Role: "user", Content: "hello"})
	if string(text) != `{"role":"user","content":"hello"}` {
		t.Fatalf("text message changed shape: %s", text)
	}
	tool, _ := json.Marshal(Message{Role: "tool", Content: "", ToolCallID: "c1", Name: "glob"})
	if string(tool) != `{"role":"tool","content":"","tool_call_id":"c1","name":"glob"}` {
		t.Fatalf("tool message changed shape: %s", tool)
	}
	img := testImage(t)
	b, err := json.Marshal(Message{Role: "user", Content: "what is this?", Images: []ImageAttachment{img, img}})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Role    string `json:"role"`
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL struct {
				URL string `json:"url"`
			} `json:"image_url"`
		} `json:"content"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Role != "user" || len(wire.Content) != 3 || wire.Content[0].Type != "text" || wire.Content[0].Text != "what is this?" ||
		wire.Content[1].Type != "image_url" || wire.Content[1].ImageURL.URL != "data:image/png;base64,"+img.Data {
		t.Fatalf("image message encoded wrong: %s", b)
	}
	only, _ := json.Marshal(Message{Role: "user", Images: []ImageAttachment{img}})
	if strings.Contains(string(only), `"type":"text"`) {
		t.Fatalf("an empty caption should not add a text part: %s", only)
	}
}

func TestGatewayImageGate(t *testing.T) {
	isolateHome(t)
	var hits atomic.Int32
	var body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var raw map[string]any
		json.NewDecoder(r.Body).Decode(&raw)
		body.Store(raw)
		sse(w, `{"choices":[{"delta":{"content":"a red pixel"}}]}`)
	}))
	defer srv.Close()
	client := NewClient(srv.URL, testKey)
	img := testImage(t)
	msgs := []Message{{Role: "user", Content: "describe", Images: []ImageAttachment{img}}}
	for _, model := range []string{DefaultModel, summaryModel, "claude-sonnet-5.5"} {
		if _, err := client.Stream(context.Background(), ChatRequest{Model: model, Messages: msgs}, nil); err == nil {
			t.Fatalf("%s accepted an image", model)
		}
	}
	if _, err := client.Stream(context.Background(), ChatRequest{Model: "gpt-6-sol", Messages: []Message{{Role: "user", Content: "data:image/png;base64,cG5n"}}}, nil); !errors.Is(err, errTextImage) {
		t.Fatalf("data URL text bypassed the gate on an image-capable model: %v", err)
	}
	huge := ImageAttachment{MediaType: "image/png", Data: strings.Repeat("A", 4<<20), Bytes: 3 << 20, Label: "big.png"}
	if _, err := client.Stream(context.Background(), ChatRequest{Model: "gpt-6-sol", Messages: []Message{{Role: "user", Images: []ImageAttachment{huge}}}}, nil); err == nil ||
		!strings.Contains(err.Error(), "gateway accepts up to") {
		t.Fatalf("oversized image request was not refused locally: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("refused requests reached the network %d times", hits.Load())
	}
	res, err := client.Stream(context.Background(), ChatRequest{Model: "gpt-6-sol", Messages: msgs}, nil)
	if err != nil || res.Content != "a red pixel" || hits.Load() != 1 {
		t.Fatalf("image request failed: %v %+v", err, res)
	}
	sent, _ := json.Marshal(body.Load())
	if !strings.Contains(string(sent), `"type":"image_url"`) || !strings.Contains(string(sent), "data:image/png;base64,"+img.Data) {
		t.Fatalf("gateway did not receive an image_url part: %s", sent)
	}
}

func TestScopedInferenceRefusesImagesBeforeCredentials(t *testing.T) {
	var resolved atomic.Int32
	p := &scopedInference{
		service: "https://kit.example.test",
		scopes:  []KeyScope{{Name: "work", Account: "a", Workspace: "w", APIKeyRef: "secret://x"}},
		resolve: func(context.Context, string) (string, error) { resolved.Add(1); return "", errors.New("no") },
	}
	msgs := []Message{{Role: "user", Content: "describe", Images: []ImageAttachment{testImage(t)}}}
	var refusal *ImageInputError
	if _, err := p.Stream(context.Background(), ChatRequest{Model: "scope/work/hev-core", Messages: msgs}, nil); !errors.As(err, &refusal) {
		t.Fatalf("scoped text-only alias accepted an image: %v", err)
	}
	if resolved.Load() != 0 {
		t.Fatal("image refusal resolved a credential first")
	}
	if _, err := p.Stream(context.Background(), ChatRequest{Model: "scope/work/gpt-6-sol", Messages: msgs}, nil); err == nil || resolved.Load() != 1 {
		t.Fatalf("scoped image-capable alias should pass the gate and reach credential resolution: %v", err)
	}
}

func TestAgentImageTurnsAndSessionMarkers(t *testing.T) {
	isolateHome(t)
	p := &scripted{replies: []ChatResult{{Content: "a red pixel"}, {Content: "still red"}}}
	a := NewAgent(p, NewToolset(t.TempDir(), noHev), DefaultModel, "SYS")
	log, err := OpenSession(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.Session = log
	img := testImage(t)
	if err := a.RunWithImages(context.Background(), "what is this?", []ImageAttachment{img}, nil); err == nil || len(p.requests) != 0 || len(a.History()) != 0 {
		t.Fatalf("text-only default model sent or kept an image turn: %v", err)
	}
	if err := a.setModel("gpt-6-sol"); err != nil {
		t.Fatal(err)
	}
	if err := a.RunWithImages(context.Background(), "what is this?", []ImageAttachment{img}, nil); err != nil {
		t.Fatal(err)
	}
	last := p.requests[0].Messages[len(p.requests[0].Messages)-1]
	if p.requests[0].Model != "gpt-6-sol" || len(last.Images) != 1 || last.Images[0].Data != img.Data {
		t.Fatalf("image did not reach the provider: %+v", last)
	}
	// Image-bearing history must never reach a text-only alias.
	if err := a.setModel(DefaultModel); err == nil || !strings.Contains(err.Error(), "/clear") || a.Model() != "gpt-6-sol" {
		t.Fatalf("switching an image thread to a text-only model was allowed: %v", err)
	}
	a.mu.Lock()
	a.model = DefaultModel // a caller that bypasses setModel is still gated
	a.mu.Unlock()
	if err := a.Run(context.Background(), "and now?", nil); err == nil || len(p.requests) != 1 {
		t.Fatalf("text-only model received image history: %v", err)
	}
	a.Reset()
	if err := a.setModel(DefaultModel); err != nil {
		t.Fatalf("/clear should allow text-only models again: %v", err)
	}
	log.Close()
	raw, err := os.ReadFile(log.Path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), img.Data) || strings.Contains(string(raw), "base64") || strings.Contains(string(raw), "data:image") {
		t.Fatal("session log carries image bytes")
	}
	var found bool
	for _, r := range readSession(t, log.Path) {
		if r.Type == "user" && len(r.Images) == 1 {
			found = r.Images[0] == ImageMeta{MediaType: "image/png", Bytes: img.Bytes, Label: "shot.png"} &&
				strings.Contains(r.Content, "what is this?") && strings.Contains(r.Content, "[image: shot.png · image/png")
		}
	}
	if !found {
		t.Fatal("session log is missing the image marker and metadata")
	}
}

func TestImageAttachmentsFromBytesAndFiles(t *testing.T) {
	dir := t.TempDir()
	for mt, data := range imageFixtures(t) {
		att, err := buildImageAttachment(data, "x")
		if err != nil || att.MediaType != mt || att.Bytes != len(data) {
			t.Fatalf("%s: %+v %v", mt, att, err)
		}
		if decoded, _ := base64.StdEncoding.DecodeString(att.Data); !bytes.Equal(decoded, data) {
			t.Fatalf("%s did not round-trip", mt)
		}
	}
	for name, data := range map[string][]byte{"svg": []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), "text": []byte("hello"), "empty": nil,
		"bmp": append([]byte("BM"), make([]byte, 64)...)} {
		if _, err := buildImageAttachment(data, "x"); err == nil {
			t.Fatalf("%s accepted as an image", name)
		}
	}
	if _, err := buildImageAttachment(append(pngBytes(t), make([]byte, maxPasteImageBytes)...), "x"); err == nil {
		t.Fatal("image over 10 MiB accepted")
	}

	spaced := filepath.Join(dir, "my shot (1).png")
	os.WriteFile(spaced, pngBytes(t), 0o644)
	escaped := strings.NewReplacer(" ", `\ `, "(", `\(`, ")", `\)`).Replace(spaced)
	for _, raw := range []string{spaced, "'" + spaced + "'", `"` + spaced + `"`, escaped, "file://" + spaced, "  " + spaced + "\t"} {
		att, ok, err := loadImageFile(raw)
		if !ok || err != nil || att.Label != "my shot (1).png" || att.MediaType != "image/png" {
			t.Fatalf("path %q did not attach: %v %v", raw, ok, err)
		}
	}
	notes := filepath.Join(dir, "notes.txt")
	os.WriteFile(notes, []byte("x"), 0o644)
	os.Mkdir(filepath.Join(dir, "dir.png"), 0o755)
	for _, raw := range []string{"look at photo.png please", filepath.Join(dir, "missing.png"), notes, filepath.Join(dir, "dir.png"), spaced + "\n" + spaced} {
		if _, ok, _ := loadImageFile(raw); ok {
			t.Fatalf("%q should paste as text", raw)
		}
	}
	fake := filepath.Join(dir, "secret-dir", "fake.png")
	os.MkdirAll(filepath.Dir(fake), 0o755)
	os.WriteFile(fake, []byte("not an image"), 0o644)
	big := filepath.Join(dir, "secret-dir", "big.png")
	os.WriteFile(big, make([]byte, maxPasteImageBytes+1), 0o644)
	for _, raw := range []string{fake, big} {
		_, ok, err := loadImageFile(raw)
		if !ok || err == nil || strings.Contains(err.Error(), "secret-dir") {
			t.Fatalf("%s: want a refusal that does not echo the directory, got ok=%v err=%v", filepath.Base(raw), ok, err)
		}
	}
}

func TestClipboardReaderRefusesNonImages(t *testing.T) {
	if _, err := buildImageAttachment([]byte("plain clipboard text"), "clipboard.png"); err == nil {
		t.Fatal("clipboard text accepted as an image")
	}
	b := limitedBuffer{max: 4}
	b.Write([]byte("abcdef"))
	if b.buf.String() != "abcd" {
		t.Fatal("clipboard reads must stay bounded")
	}
}

func paste(m *TUI, s string) { m.Update(tea.KeyMsg{Type: tea.KeyRunes, Paste: true, Runes: []rune(s)}) }

func TestTUIImageAttachmentFlow(t *testing.T) {
	p := &scripted{replies: []ChatResult{{Content: "a red pixel"}}}
	m, a := newTestTUI(t, p)
	path := filepath.Join(t.TempDir(), "shot.png")
	os.WriteFile(path, pngBytes(t), 0o644)

	typeText(m, "what is this? ")
	paste(m, path)
	if m.input.Value() != "what is this? " || len(m.pendingImages) != 1 {
		t.Fatalf("image path was not attached: input=%q images=%d", m.input.Value(), len(m.pendingImages))
	}
	if v := plain(m); !strings.Contains(v, "1/8 image(s): shot.png") || !strings.Contains(v, "Esc removes") || !strings.Contains(v, "hev-core is text-only") {
		t.Fatalf("pending attachment indicator missing:\n%s", v)
	}
	// Text-only model: refused before any request, draft and image kept.
	_, cmd := m.Update(key(tea.KeyEnter))
	if cmd != nil || len(p.requests) != 0 || m.input.Value() != "what is this? " || len(m.pendingImages) != 1 ||
		!strings.Contains(plain(m), "model hev-core accepts text only") {
		t.Fatalf("text-only refusal lost the draft or sent a request")
	}
	// A data URL pasted as text never bypasses the gate.
	paste(m, "data:image/png;base64,"+testImage(t).Data)
	if m.input.Value() != "what is this? " {
		t.Fatal("data URL paste changed the draft")
	}
	// Esc clears attachments; Ctrl+V adds them back from the clipboard.
	m.Update(key(tea.KeyEsc))
	if len(m.pendingImages) != 0 || strings.Contains(plain(m), "image(s):") {
		t.Fatal("Esc did not clear pending images")
	}
	clipboardImageReader = func(context.Context) (ImageAttachment, error) { return testImage(t), nil }
	defer func() { clipboardImageReader = readClipboardImage }()
	_, cmd = m.Update(key(tea.KeyCtrlV))
	if cmd == nil {
		t.Fatal("Ctrl+V did not read the clipboard")
	}
	m.Update(cmd())
	if len(m.pendingImages) != 1 || m.pendingImages[0].Label != "shot.png" {
		t.Fatal("clipboard image was not attached")
	}
	if cmd := submit(m, ""); cmd != nil || len(p.requests) != 0 {
		t.Fatal("submit on a text-only model sent a request")
	}
	m.input.Reset()
	if cmd := submit(m, "/model gpt-6-sol"); cmd != nil || a.Model() != "gpt-6-sol" || len(m.pendingImages) != 1 {
		t.Fatal("/model with pending images should keep them")
	}
	m.input.Reset()
	typeText(m, "what is this?")
	_, cmd = m.Update(key(tea.KeyEnter))
	drain(t, m, cmd)
	if len(p.requests) != 1 || len(m.pendingImages) != 0 || m.input.Value() != "" {
		t.Fatal("image turn was not sent")
	}
	last := p.requests[0].Messages[len(p.requests[0].Messages)-1]
	if len(last.Images) != 1 || !strings.HasSuffix(last.Content, "what is this?") {
		t.Fatalf("image turn sent wrong message: %+v", last)
	}
	if v := plain(m); !strings.Contains(v, "what is this? [image: shot.png · image/png") {
		t.Fatalf("transcript is missing the image marker:\n%s", v)
	}
	if err := a.setModel(DefaultModel); err == nil {
		t.Fatal("thread with images switched to a text-only model")
	}
}

func TestTUIImageLimitsAndErrors(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	clipboardImageReader = func(context.Context) (ImageAttachment, error) { return ImageAttachment{}, errNoClipboardImage }
	defer func() { clipboardImageReader = readClipboardImage }()
	_, cmd := m.Update(key(tea.KeyCtrlV))
	m.Update(cmd())
	if len(m.pendingImages) != 0 || !strings.Contains(plain(m), "no image on the clipboard") {
		t.Fatal("empty clipboard did not report")
	}
	for range maxPendingImages + 1 {
		m.addPendingImage(testImage(t))
	}
	if len(m.pendingImages) != maxPendingImages || !strings.Contains(plain(m), "at most 8 images") {
		t.Fatalf("image cap not enforced: %d", len(m.pendingImages))
	}
	if _, cmd := m.Update(key(tea.KeyCtrlV)); cmd != nil {
		t.Fatal("Ctrl+V read the clipboard past the cap")
	}
	// Raw image bytes and terminal image protocols are still refused.
	for _, raw := range []string{"\x89PNG\r\n\x1a\n\x00", "\x1b_Gf=100;x\x1b\\"} {
		paste(m, raw)
		if m.input.Value() != "" {
			t.Fatalf("raw image paste %q reached the draft", raw)
		}
	}
	m.busy = true
	m.opts.Agent.mu.Lock()
	m.opts.Agent.model = "gpt-6-sol"
	m.opts.Agent.mu.Unlock()
	typeText(m, "steer")
	if _, cmd := m.Update(key(tea.KeyEnter)); cmd != nil || m.input.Value() != "steer" || len(m.pendingImages) != maxPendingImages {
		t.Fatal("images were sent as a steer")
	}
}

func TestTUIMultiLinePasteCollapsesAndExpands(t *testing.T) {
	p := &scripted{replies: []ChatResult{{Content: "ok"}}}
	m, _ := newTestTUI(t, p)
	block := "line one\r\nline two\nline three\nline four"
	typeText(m, "review: ")
	paste(m, block)
	if got := m.input.Value(); got != "review: [38 chars, 4 lines pasted]" {
		t.Fatalf("paste did not collapse: %q", got)
	}
	paste(m, block)
	if !strings.Contains(m.input.Value(), "[38 chars, 4 lines pasted #2]") {
		t.Fatalf("second paste token is not unique: %q", m.input.Value())
	}
	paste(m, "short\npaste")
	if !strings.HasSuffix(m.input.Value(), "short\npaste") {
		t.Fatal("short paste should stay inline")
	}
	_, cmd := m.Update(key(tea.KeyEnter))
	drain(t, m, cmd)
	want := "review: line one\nline two\nline three\nline four" + "line one\nline two\nline three\nline four" + "short\npaste"
	last := p.requests[0].Messages[len(p.requests[0].Messages)-1].Content
	if !strings.HasSuffix(last, want) {
		t.Fatalf("pasted text was not expanded:\n%q", last)
	}
	if expandPastedTokens("[1 chars, 4 lines pasted]", map[string]string{"[1 chars, 4 lines pasted]": "[1 chars, 4 lines pasted]x"}) != "[1 chars, 4 lines pasted]x" {
		t.Fatal("expansion must not recurse")
	}
}
