package foh

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/hev/kit/internal/termimg"
)

// tinyWebP is a valid 1×1 lossless WebP (Go has no WebP encoder).
var tinyWebP = []byte("RIFF\x1a\x00\x00\x00WEBPVP8L\x0d\x00\x00\x00\x2f\x00\x00\x00\x10\x07\x10\x11\x11\x88\x88\xfe\x07\x00")

func encodedImage(t *testing.T, format string, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{uint8(x * 7), uint8(y * 11), 120, 255})
		}
	}
	var b bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&b, img)
	case "jpeg":
		err = jpeg.Encode(&b, img, nil)
	case "gif":
		err = gif.Encode(&b, img, nil)
	default:
		t.Fatalf("unknown format %s", format)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func writeFile(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func showImageArgs(path, caption string) string {
	b, _ := json.Marshal(map[string]string{"path": path, "caption": caption})
	return string(b)
}

// TestShowImageKeepsSupportedImages: a regular png, jpeg, gif or webp file
// within the caps is shown, whether the path is relative to cwd,
// ~-expanded or absolute. The model gets metadata only; the bytes ride on
// the result for the TUI.
func TestShowImageKeepsSupportedImages(t *testing.T) {
	home := isolateHome(t)
	cwd := t.TempDir()
	tools := NewToolset(cwd, noHev)
	fixtures := map[string][]byte{
		"png":  encodedImage(t, "png", 40, 30),
		"jpeg": encodedImage(t, "jpeg", 40, 30),
		"gif":  encodedImage(t, "gif", 40, 30),
		"webp": tinyWebP,
	}
	wantType := map[string]string{"png": "image/png", "jpeg": "image/jpeg", "gif": "image/gif", "webp": "image/webp"}
	for format, data := range fixtures {
		name := "shot." + format
		writeFile(t, filepath.Join(cwd, "pics", name), data)
		writeFile(t, filepath.Join(home, "pics", name), data)
		for form, path := range map[string]string{
			"relative": filepath.Join("pics", name),
			"home":     "~/pics/" + name,
			"absolute": filepath.Join(cwd, "pics", name),
		} {
			res := tools.Run(context.Background(), call("c", showImageName, showImageArgs(path, "the mascot")))
			if res.IsError {
				t.Fatalf("%s %s: %s", format, form, res.Content)
			}
			w, h := 40, 30
			if format == "webp" {
				w, h = 1, 1
			}
			want := "Displayed " + name + " (" + itoa(w) + "×" + itoa(h) + ", "
			if !strings.HasPrefix(res.Content, want) || !strings.HasSuffix(res.Content, ") inline.") {
				t.Fatalf("%s %s: metadata %q", format, form, res.Content)
			}
			if len(res.Content) > 120 || strings.Contains(res.Content, res.Images[0].Data[:16]) || strings.Contains(res.Content, "base64") {
				t.Fatalf("%s %s: the model text must stay short and carry no image bytes: %q", format, form, res.Content)
			}
			if len(res.Images) != 1 || res.Images[0].MediaType != wantType[format] || res.Images[0].Bytes != len(data) || res.Images[0].Label != name {
				t.Fatalf("%s %s: attached image %+v", format, form, res.Images)
			}
			if res.Card == nil || res.Card.Tool != showImageName || res.Card.Body != "the mascot" || !strings.Contains(res.Card.Summary, name) {
				t.Fatalf("%s %s: card %+v", format, form, res.Card)
			}
		}
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// TestShowImageRefusesBadPaths: an empty path, a missing file, a
// directory, a non-regular file, a non-image, an over-cap file and an
// over-cap image are refused with a clean error that names no path, and
// nothing is attached.
func TestShowImageRefusesBadPaths(t *testing.T) {
	isolateHome(t)
	cwd := t.TempDir()
	const secret = "sk-live-SECRET123"
	tools := NewToolset(cwd, noHev, secret)
	big := make([]byte, maxAttachImageBytes+1)
	copy(big, encodedImage(t, "png", 4, 4))
	var wide bytes.Buffer
	if err := png.Encode(&wide, image.NewGray(image.Rect(0, 0, termimg.MaxDimension+1, 1))); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(cwd, "notes.txt"), []byte("hello, not an image"))
	writeFile(t, filepath.Join(cwd, "fake.png"), []byte("\x89PNG\r\n\x1a\nthis is not really a png"))
	writeFile(t, filepath.Join(cwd, "empty.png"), nil)
	// Header-valid but undecodable: each probes fine and fails a full decode.
	fullPNG := encodedImage(t, "png", 40, 30)
	writeFile(t, filepath.Join(cwd, "truncated.png"), fullPNG[:len(fullPNG)/2])
	fullJPEG := encodedImage(t, "jpeg", 40, 30)
	sos := bytes.Index(fullJPEG, []byte{0xff, 0xda}) // cut inside the scan data
	if sos < 0 {
		t.Fatal("jpeg fixture has no SOS marker")
	}
	writeFile(t, filepath.Join(cwd, "truncated.jpg"), fullJPEG[:sos+20])
	corruptPNG := append([]byte(nil), fullPNG...)
	for i := 41; i < len(corruptPNG)-12; i++ { // keep the IHDR, garble the IDAT payload
		corruptPNG[i] ^= 0x5a
	}
	writeFile(t, filepath.Join(cwd, "corrupt.png"), corruptPNG)
	for _, f := range []string{"truncated.png", "truncated.jpg", "corrupt.png"} {
		data, _ := os.ReadFile(filepath.Join(cwd, f))
		if _, _, _, err := termimg.Probe(data); err != nil {
			t.Fatalf("fixture %s must pass the header probe: %v", f, err)
		}
		if _, err := termimg.Decode(data); err == nil {
			t.Fatalf("fixture %s must fail a full decode", f)
		}
	}
	writeFile(t, filepath.Join(cwd, "huge.png"), big)
	writeFile(t, filepath.Join(cwd, "wide.png"), wide.Bytes())
	if err := os.Mkdir(filepath.Join(cwd, "dir.png"), 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, path, want string }{
		{"empty path", "", "path is required"},
		{"blank path", "   ", "path is required"},
		{"missing", filepath.Join(secret, "missing.png"), "not found"},
		{"directory", "dir.png", "directory"},
		{"text file", "notes.txt", "not a supported image"},
		{"invalid bytes", "fake.png", "not a supported image"},
		{"empty file", "empty.png", "empty"},
		{"truncated png", "truncated.png", "could not be decoded"},
		{"truncated jpeg", "truncated.jpg", "could not be decoded"},
		{"corrupt png payload", "corrupt.png", "could not be decoded"},
		{"over 10 MiB", "huge.png", "10.0 MB limit"},
		{"over 8192px", "wide.png", "larger than 8192×8192"},
		{"newline", "a\nb.png", "not a valid file path"},
	}
	if runtime.GOOS != "windows" {
		cases = append(cases, struct{ name, path, want string }{"device", "/dev/null", "not a regular file"})
	}
	for _, tc := range cases {
		res := tools.Run(context.Background(), call("c", showImageName, showImageArgs(tc.path, "")))
		if !res.IsError || !strings.Contains(res.Content, tc.want) {
			t.Fatalf("%s: want error containing %q, got %+v", tc.name, tc.want, res.Content)
		}
		if len(res.Images) != 0 || res.Card != nil {
			t.Fatalf("%s: a refused call attaches nothing", tc.name)
		}
		for _, leak := range []string{secret, cwd, os.Getenv("HOME")} {
			if strings.Contains(res.Content, leak) {
				t.Fatalf("%s: error leaks %q: %s", tc.name, leak, res.Content)
			}
		}
	}
	// Refused: malformed arguments.
	if res := tools.Run(context.Background(), call("c", showImageName, `{"path":7}`)); !res.IsError {
		t.Fatal("non-string path must be refused")
	}
	// Kept and redacted: a secret in the caption is scrubbed.
	writeFile(t, filepath.Join(cwd, "ok.png"), encodedImage(t, "png", 4, 4))
	res := tools.Run(context.Background(), call("c", showImageName, showImageArgs("ok.png", "key "+secret+"\x1b[31m red")))
	if res.IsError || strings.Contains(res.Card.Body, secret) || strings.Contains(res.Card.Body, "\x1b") {
		t.Fatalf("caption must be scrubbed and plain: %+v", res.Card)
	}
}

// showImageTUI runs one agent turn that calls show_image on path.
func showImageTUI(t *testing.T, proto termimg.Protocol, color bool, path string) *TUI {
	t.Helper()
	m, _ := newTestTUI(t, &scripted{replies: []ChatResult{
		{ToolCalls: []ToolCall{call("s1", showImageName, showImageArgs(path, "hev mascot"))}},
		{Content: "There it is."},
	}})
	m.opts.Color = color
	m.opts.Images = termimg.NewRenderer(termimg.Options{Protocol: proto})
	drain(t, m, submit(m, "show it here"))
	return m
}

func shownEntry(t *testing.T, m *TUI) *entry {
	t.Helper()
	for i := range m.entries {
		if m.entries[i].kind == entryShown {
			return &m.entries[i]
		}
	}
	t.Fatalf("no show_image entry in %d entries", len(m.entries))
	return nil
}

// TestShowImageRendersInlineRule: with color and a graphics protocol the
// image renders inline under a compact header, within the row cap, and the
// background grid leaves its rows alone; with color off or
// HEV_IMAGE_PROTOCOL=off it is one text metadata line and no graphics
// escapes at all.
func TestShowImageRendersInlineRule(t *testing.T) {
	path := writeFile(t, filepath.Join(t.TempDir(), "hev-mascot.png"), encodedImage(t, "png", 60, 60))

	// Kept: half-blocks.
	m := showImageTUI(t, termimg.ProtocolHalfBlock, true, path)
	e := shownEntry(t, m)
	if len(e.images) != 1 || e.card == nil {
		t.Fatalf("entry %+v", e)
	}
	m.markInlineImages()
	out := m.renderEntry(e, 100, false)
	lines := strings.Split(out, "\n")
	rows := 0
	for _, l := range lines {
		if termimg.IsImageLine(l) {
			rows++
		}
	}
	if rows == 0 || rows > shownImgRows {
		t.Fatalf("want 1..%d image rows, got %d\n%s", shownImgRows, rows, out)
	}
	if head := ansi.Strip(lines[0]); !strings.Contains(head, "show image") || !strings.Contains(head, "hev mascot") {
		t.Fatalf("header: %q", head)
	}
	if tail := ansi.Strip(lines[len(lines)-1]); !strings.Contains(tail, "hev-mascot.png · 60×60") {
		t.Fatalf("metadata line: %q", tail)
	}
	view := m.View()
	gridded := 0
	for _, l := range strings.Split(view, "\n") {
		if termimg.IsImageLine(l) {
			gridded++
			if strings.Contains(ansi.Strip(l), "·") {
				t.Fatalf("background grid painted into an image row: %q", ansi.Strip(l))
			}
		}
	}
	if gridded != rows {
		t.Fatalf("view keeps %d image rows, want %d", gridded, rows)
	}
	if strings.Contains(ansi.Strip(view), "data:image") || strings.Contains(view, e.images[0].Data[:32]) {
		t.Fatal("view must not print the base64 bytes")
	}

	// Kept: Kitty uploads out of band and places with U+10EEEE placeholders.
	k := showImageTUI(t, termimg.ProtocolKitty, true, path)
	kv := k.View()
	if !strings.ContainsRune(kv, termimg.Placeholder) || !strings.HasPrefix(kv, "\x1b_Ga=T,f=100") {
		t.Fatalf("kitty view must upload then place: %q", kv[:min(60, len(kv))])
	}

	// Refused: color off, or the protocol off (a nil renderer).
	for name, setup := range map[string]func() *TUI{
		"color off": func() *TUI { return showImageTUI(t, termimg.ProtocolKitty, false, path) },
		"HEV_IMAGE_PROTOCOL=off": func() *TUI {
			proto := termimg.Detect(termimg.Env{TTY: true, Color: true, Getenv: func(k string) string {
				if k == termimg.EnvVar {
					return "off"
				}
				return ""
			}})
			return showImageTUI(t, proto, true, path)
		},
	} {
		m := setup()
		e := shownEntry(t, m)
		v := m.View()
		if strings.ContainsRune(v, termimg.Placeholder) || strings.Contains(v, "\x1b_G") || strings.Contains(v, "\x1bP") {
			t.Fatalf("%s: graphics escapes leaked into the view", name)
		}
		m.markInlineImages()
		raw := m.renderEntry(e, 100, false)
		if strings.Contains(raw, "▀") || strings.ContainsRune(raw, termimg.Placeholder) || strings.Contains(raw, "\x1b_G") {
			t.Fatalf("%s: the entry must carry no pixels:\n%s", name, raw)
		}
		out := ansi.Strip(raw)
		if !strings.Contains(out, "show image") || !strings.Contains(out, "hev-mascot.png · 60×60") {
			t.Fatalf("%s: text metadata missing:\n%s", name, out)
		}
		if n := strings.Count(out, "\n"); n != 1 {
			t.Fatalf("%s: header and metadata only, got %d lines:\n%s", name, n+1, out)
		}
	}
}

// TestShowImageFailureStaysAToolLine: a refused show_image stays a failed
// tool line and attaches nothing.
func TestShowImageFailureStaysAToolLine(t *testing.T) {
	m := showImageTUI(t, termimg.ProtocolHalfBlock, true, filepath.Join(t.TempDir(), "missing.png"))
	for _, e := range m.entries {
		if e.kind == entryShown || len(e.images) > 0 {
			t.Fatal("refused show_image must not render an image")
		}
	}
	found := false
	for _, e := range m.entries {
		if e.kind == entryTool && e.failed && strings.Contains(e.detail, "not found") {
			found = true
		}
	}
	if !found {
		t.Fatal("refused show_image shows a failed tool line")
	}
}

// TestShowImageBudgetBoundsInline: show_image entries count against the
// newest-N inline budget like every other transcript image.
func TestShowImageBudgetBoundsInline(t *testing.T) {
	m := imageTUI(t, termimg.ProtocolHalfBlock)
	att, _ := buildImageAttachment(gradientPNG(4, 4), "x.png")
	for i := 0; i < inlineImageBudget+2; i++ {
		m.entries = append(m.entries, entry{kind: entryShown, card: &Card{Tool: showImageName, Summary: "x.png"}, images: []ImageAttachment{att}})
	}
	m.markInlineImages()
	for i, e := range m.entries {
		if want := i >= 2; e.inline != want {
			t.Fatalf("entry %d inline=%v want %v", i, e.inline, want)
		}
	}
	if strings.Contains(m.renderEntry(&m.entries[0], 100, false), "▀") {
		t.Fatal("over-budget entries keep only text")
	}
}

// TestShowImageSendsTheModelMetadataOnly: the conversation history (and so
// the session trace, which records the same Content) carries the metadata
// text only.
func TestShowImageSendsTheModelMetadataOnly(t *testing.T) {
	path := writeFile(t, filepath.Join(t.TempDir(), "p.png"), encodedImage(t, "png", 20, 20))
	m := showImageTUI(t, termimg.ProtocolHalfBlock, true, path)
	for _, msg := range m.opts.Agent.History() {
		if msg.Role == "tool" && (len(msg.Content) > 200 || !strings.HasPrefix(msg.Content, "Displayed p.png")) {
			t.Fatalf("tool message to the model: %q", msg.Content)
		}
	}
}

func TestPromptMentionsShowImage(t *testing.T) {
	if !strings.Contains(BasePrompt, "show_image") || !strings.Contains(BasePrompt, "Preview") {
		t.Fatal("the hev kit prompt must steer image viewing to show_image")
	}
	isolateHome(t)
	composed, err := PromptComposer{Cwd: t.TempDir()}.Compose()
	if err != nil || !strings.Contains(composed, "show_image") {
		t.Fatalf("composed prompt must mention show_image: %v", err)
	}
	if !strings.Contains(strings.Join(NewToolset(t.TempDir(), noHev).Names(), ","), showImageName) {
		t.Fatal("show_image is registered")
	}
}
