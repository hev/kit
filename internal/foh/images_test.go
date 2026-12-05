package foh

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/hev/kit/internal/imagine"
	"github.com/hev/kit/internal/termimg"
)

const imagineHelperEnv = "HEV_FOH_IMAGINE_HELPER"

// TestImagineHelperProcess is the fake generator /imagine runs in tests.
func TestImagineHelperProcess(t *testing.T) {
	mode := os.Getenv(imagineHelperEnv)
	if mode == "" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	switch mode {
	case "ok":
		n := 1
		for i, a := range args {
			if a == "--n" && i+1 < len(args) {
				fmt.Sscanf(args[i+1], "%d", &n)
			}
		}
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("gen-%d.png", i)
			_ = os.WriteFile(name, gradientPNG(24, 12), 0o600)
			fmt.Println(name)
		}
		_ = os.WriteFile("argv.txt", []byte(strings.Join(args, "\n")), 0o600)
		os.Exit(0)
	case "sleep":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "fail":
		fmt.Fprintf(os.Stderr, "quota exceeded for key %s\n", os.Getenv("GEMINI_API_KEY"))
		os.Exit(2)
	}
	os.Exit(9)
}

func gradientPNG(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{uint8(x * 10), uint8(y * 20), 90, 255})
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

func fakeGenerator(t *testing.T, mode string) func() (imagine.Generator, error) {
	t.Helper()
	t.Setenv(imagineHelperEnv, mode)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return func() (imagine.Generator, error) {
		return imagine.Generator{Argv: []string{exe, "-test.run=^TestImagineHelperProcess$", "--"}, Source: "env"}, nil
	}
}

func imageTUI(t *testing.T, proto termimg.Protocol) *TUI {
	t.Helper()
	m, _ := newTestTUI(t, &scripted{replies: []ChatResult{{Content: "nice picture"}}})
	m.opts.Color = true
	m.opts.Images = termimg.NewRenderer(termimg.Options{Protocol: proto})
	m.opts.ImagineDir = t.TempDir()
	return m
}

// runImagineCmd executes the /imagine command batch and delivers its result.
func runImagineCmd(t *testing.T, m *TUI, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command")
	}
	var cmds []tea.Cmd
	if b, ok := cmd().(tea.BatchMsg); ok {
		cmds = b
	} else {
		t.Fatal("expected a batch")
	}
	delivered := false
	for _, c := range cmds {
		if c == nil {
			continue
		}
		msg := c()
		if _, tick := msg.(hevSlashTickMsg); tick {
			continue
		}
		if _, ok := msg.(imagineDoneMsg); ok {
			delivered = true
		}
		m.Update(msg)
	}
	if !delivered {
		t.Fatal("imagine never finished")
	}
}

func attach(t *testing.T, m *TUI, label string, data []byte) {
	t.Helper()
	att, err := buildImageAttachment(data, label)
	if err != nil {
		t.Fatal(err)
	}
	m.addPendingImage(att)
}

func TestPendingAttachmentThumbnailsRule(t *testing.T) {
	data := gradientPNG(40, 20)
	// Kept: color + half-blocks show thumbnails beside the badge.
	m := imageTUI(t, termimg.ProtocolHalfBlock)
	attach(t, m, "a.png", data)
	attach(t, m, "b.png", gradientPNG(20, 40))
	strip := m.renderPendingAttachments(100)
	if !strings.Contains(ansi.Strip(strip), "2 image(s) attached: a.png") || strings.Count(strip, "\n") < pendingThumbRows {
		t.Fatalf("thumbnail strip:\n%s", strip)
	}
	rows := strings.Split(strip, "\n")[1:]
	if len(rows) > pendingThumbRows || !termimg.IsImageLine(rows[0]) || strings.Count(ansi.Strip(rows[0]), "▀") < pendingThumbCols {
		t.Fatalf("two thumbnails side by side within %d rows, got %d rows", pendingThumbRows, len(rows))
	}
	if !strings.Contains(m.View(), "▀") {
		t.Fatal("view shows thumbnails")
	}

	// Kept: Kitty places thumbnails with placeholders and uploads out of band.
	k := imageTUI(t, termimg.ProtocolKitty)
	attach(t, k, "a.png", data)
	v := k.View()
	if !strings.ContainsRune(v, termimg.Placeholder) || !strings.HasPrefix(v, "\x1b_Ga=T,f=100") {
		t.Fatalf("kitty view must start with the upload and carry placeholders: %q", v[:min(60, len(v))])
	}
	if strings.Contains(v, "\x1bPtmux;") {
		t.Fatal("no tmux wrapping unless the renderer is told so")
	}

	// Refused: color off or images off keep only the text badge.
	for name, mut := range map[string]func(*TUI){
		"no color":   func(m *TUI) { m.opts.Color = false },
		"images off": func(m *TUI) { m.opts.Images = nil },
	} {
		m := imageTUI(t, termimg.ProtocolHalfBlock)
		mut(m)
		attach(t, m, "a.png", data)
		strip := m.renderPendingAttachments(100)
		v := m.View()
		if strings.Contains(strip, "\n") || strings.Contains(strip, "▀") || strings.ContainsRune(v, termimg.Placeholder) || strings.Contains(v, "\x1b_G") {
			t.Fatalf("%s: badge only, got %q", name, strip)
		}
		if !strings.Contains(ansi.Strip(strip), "1 image(s) attached: a.png") {
			t.Fatalf("%s: badge missing", name)
		}
		if name == "no color" && strings.Contains(v, "▀") {
			t.Fatalf("%s: no half-blocks", name)
		}
	}
}

func TestUserTurnRendersAttachedImagesInline(t *testing.T) {
	m := imageTUI(t, termimg.ProtocolHalfBlock)
	attach(t, m, "shot.png", gradientPNG(30, 30))
	drain(t, m, submit(m, "what is this"))
	var user *entry
	for i := range m.entries {
		if m.entries[i].kind == entryUser {
			user = &m.entries[i]
		}
	}
	if user == nil || len(user.images) != 1 {
		t.Fatal("user entry keeps its images")
	}
	m.markInlineImages()
	out := m.renderEntry(user, 100, false)
	lines := strings.Split(out, "\n")
	img := 0
	for _, l := range lines {
		if termimg.IsImageLine(l) {
			img++
		}
	}
	if img == 0 || img > transcriptImgRows || !strings.Contains(ansi.Strip(lines[0]), "[image: shot.png") {
		t.Fatalf("user entry: %d image rows\n%s", img, out)
	}
	// Plain mode keeps the badge and no pixels.
	m.opts.Color = false
	if strings.Contains(m.renderEntry(user, 100, false), "▀") {
		t.Fatal("no pixels without color")
	}
}

func TestInlineImageBudgetKeepsNewest(t *testing.T) {
	m := imageTUI(t, termimg.ProtocolHalfBlock)
	att, _ := buildImageAttachment(gradientPNG(4, 4), "x.png")
	for i := 0; i < inlineImageBudget+3; i++ {
		m.entries = append(m.entries, entry{kind: entryUser, text: "x", images: []ImageAttachment{att}})
	}
	m.markInlineImages()
	for i, e := range m.entries {
		want := i >= 3
		if e.inline != want {
			t.Fatalf("entry %d inline=%v want %v", i, e.inline, want)
		}
	}
}

func TestBackgroundGridLeavesImageRowsIntact(t *testing.T) {
	img, err := termimg.Decode(gradientPNG(10, 10))
	if err != nil {
		t.Fatal(err)
	}
	half := " " + termimg.HalfBlock(img, 6, 1, color.RGBA{})[0]
	ph := " " + termimg.KittyPlaceholders(0x01000005, 6, 1)[0]
	// Rows 2 and 6 are grid rows (rowStep 4, rowOff 2).
	lines := []string{"", "", half, "", "", "", ph, "", "", "", ""}
	out := applyBackgroundGrid(lines, 80)
	if out[2] != half || out[6] != ph {
		t.Fatal("grid must not touch image rows")
	}
	if !strings.Contains(out[10], "·") {
		t.Fatal("grid still paints blank grid rows")
	}
	text := []string{"", "", " hello"}
	if !strings.Contains(applyBackgroundGrid(text, 80)[2], "·") {
		t.Fatal("grid still paints beside text rows")
	}
}

func TestImagineRendersGeneratedImagesAndAttaches(t *testing.T) {
	m := imageTUI(t, termimg.ProtocolHalfBlock)
	m.opts.Imagine = fakeGenerator(t, "ok")
	m.opts.ImagineTimeout = 30 * time.Second
	runImagineCmd(t, m, m.command("/imagine a cozy alpine cabin in pixel art --n 2 --model flux"))
	last := m.entries[len(m.entries)-1]
	if last.kind != entryImage || len(last.images) != 2 || m.imagineRunning != 0 {
		t.Fatalf("last entry %+v running %d", last, m.imagineRunning)
	}
	argv, _ := os.ReadFile(filepath.Join(m.opts.ImagineDir, "argv.txt"))
	if string(argv) != "a cozy alpine cabin in pixel art\n--n\n2\n--model\nflux" {
		t.Fatalf("generator argv %q", argv)
	}
	v := m.View()
	pv := ansi.Strip(v)
	if !strings.Contains(v, "▀") || !strings.Contains(pv, "1. ") || !strings.Contains(pv, "2. ") || !strings.Contains(pv, "/attach") ||
		!strings.Contains(last.detail, "gen-0.png") || !strings.Contains(last.detail, "gen-1.png") {
		t.Fatalf("imagine result not rendered:\n%s", pv)
	}
	// Attach result 2, then everything.
	m.command("/attach 2")
	if len(m.pendingImages) != 1 || m.pendingImages[0].Label != "gen-1.png" {
		t.Fatalf("pending %+v", m.pendingImages)
	}
	m.command("/attach 9")
	if !strings.Contains(m.entries[len(m.entries)-1].text, "no image 9") {
		t.Fatal("out of range attach refused")
	}
	m.pendingImages = nil
	m.command("/attach")
	if len(m.pendingImages) != 2 {
		t.Fatal("bare /attach attaches the whole result")
	}
	// --edit with pending images routes the command (not a turn) and passes --in.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/imagine make it snowy --edit")})
	_ = cmd
	_, cmd = m.Update(key(tea.KeyEnter))
	runImagineCmd(t, m, cmd)
	argv, _ = os.ReadFile(filepath.Join(m.opts.ImagineDir, "argv.txt"))
	if strings.Count(string(argv), "--in\n") != 2 || !strings.HasPrefix(string(argv), "make it snowy\n") {
		t.Fatalf("edit argv %q", argv)
	}
	if len(m.pendingImages) != 0 || m.busy {
		t.Fatal("--edit consumes the attachments and starts no agent turn")
	}
	if left, _ := filepath.Glob(filepath.Join(m.opts.ImagineDir, ".edit-*")); len(left) != 0 {
		t.Fatalf("staged edit inputs are removed: %v", left)
	}
}

func TestImagineRefusesAndFailsCleanly(t *testing.T) {
	m := imageTUI(t, termimg.ProtocolHalfBlock)
	m.opts.Imagine = fakeGenerator(t, "ok")
	// Refused: empty prompt shows usage and runs nothing.
	for _, in := range []string{"/imagine", "/imagine   ", "/imagine --n 2"} {
		before := len(m.entries)
		if cmd := m.command(in); cmd != nil {
			t.Fatalf("%q must not run", in)
		}
		if len(m.entries) != before+1 || !strings.Contains(m.entries[len(m.entries)-1].text, "usage: /imagine") {
			t.Fatalf("%q: no usage help: %+v", in, m.entries[len(m.entries)-1])
		}
	}
	if m.command("/imagine x --n 9") != nil || m.command("/imagine x --aspect wide") != nil {
		t.Fatal("invalid flags refused")
	}
	if m.command("/imagine --edit fix it") != nil || !strings.Contains(m.entries[len(m.entries)-1].text, "--edit needs") {
		t.Fatal("--edit with nothing to edit refused")
	}

	// Failure: redacted, no hang.
	secret := "AIzaSyFAKEFAKEFAKEFAKEFAKEFAKE12345"
	t.Setenv("GEMINI_API_KEY", secret)
	m.opts.Imagine = fakeGenerator(t, "fail")
	runImagineCmd(t, m, m.command("/imagine a cat"))
	last := m.entries[len(m.entries)-1]
	if last.kind != entryError || !strings.Contains(last.text, "status 2") || strings.Contains(last.text, secret) || strings.Contains(plain(m), secret) {
		t.Fatalf("failure entry %+v", last)
	}

	// Timeout: bounded.
	m.opts.Imagine = fakeGenerator(t, "sleep")
	m.opts.ImagineTimeout = 300 * time.Millisecond
	start := time.Now()
	runImagineCmd(t, m, m.command("/imagine a slow cat"))
	if time.Since(start) > 10*time.Second || !strings.Contains(m.entries[len(m.entries)-1].text, "timed out") || m.imagineRunning != 0 {
		t.Fatalf("timeout entry %+v", m.entries[len(m.entries)-1])
	}

	// Not configured: actionable message without the home path.
	home := os.Getenv("HOME")
	m.opts.Imagine = func() (imagine.Generator, error) { return imagine.Resolve(imagine.Lookup{}) }
	t.Setenv(imagine.EnvCmd, "")
	if m.command("/imagine x") != nil {
		t.Fatal("no generator, nothing runs")
	}
	msg := m.entries[len(m.entries)-1].text
	if !strings.Contains(msg, "[imagine]") || strings.Contains(msg, home) {
		t.Fatalf("not-configured message %q", msg)
	}
}

func TestImagineCancelOnQuit(t *testing.T) {
	m := imageTUI(t, termimg.ProtocolHalfBlock)
	m.opts.Imagine = fakeGenerator(t, "sleep")
	cmd := m.command("/imagine a cat")
	if cmd == nil || m.imagineRunning != 1 {
		t.Fatal("imagine should start")
	}
	m.command("/quit")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, c := range cmd().(tea.BatchMsg) {
			if c != nil {
				if msg, ok := c().(imagineDoneMsg); ok && msg.err == nil {
					t.Error("cancelled run must not succeed")
				}
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("quit must cancel the generator")
	}
}

func TestImageTeardownDeletesKittyUploads(t *testing.T) {
	m := imageTUI(t, termimg.ProtocolKitty)
	attach(t, m, "a.png", gradientPNG(8, 8))
	_ = m.View()
	if out := m.ImageTeardown(); !strings.Contains(out, "a=d,d=I") {
		t.Fatalf("teardown %q", out)
	}
	var none *TUI = imageTUI(t, termimg.ProtocolHalfBlock)
	none.opts.Images = nil
	if none.ImageTeardown() != "" {
		t.Fatal("no renderer, no teardown")
	}
	_ = context.Background
}

// TestAttachFileRule: /attach PATH keeps readable png/jpeg/gif/webp files
// within the size and count caps, and refuses everything else without
// echoing the path.
func TestAttachFileRule(t *testing.T) {
	m := imageTUI(t, termimg.ProtocolHalfBlock)
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Kept: a real image file, quoted or not.
	good := write("shot one.png", gradientPNG(8, 8))
	m.command("/attach " + good)
	m.command("/attach '" + good + "'")
	if len(m.pendingImages) != 2 || m.pendingImages[0].Label != "shot one.png" || m.pendingImages[0].Path != good {
		t.Fatalf("pending %+v", m.pendingImages)
	}
	m.pendingImages = nil

	// Refused: not an image, fake image bytes, empty, oversize, missing.
	big := make([]byte, maxAttachImageBytes+1)
	copy(big, gradientPNG(2, 2))
	for name, tc := range map[string]struct {
		path string
		want string
	}{
		"text file":  {write("notes.txt", []byte("hi")), "not an image file"},
		"fake png":   {write("fake.png", []byte("plain text, not pixels")), "unsupported image type"},
		"empty":      {write("empty.png", nil), "image file is empty"},
		"oversize":   {write("big.png", big), "exceeds 10.0 MB limit"},
		"missing":    {filepath.Join(dir, "gone.png"), "not an image file"},
		"directory":  {dir, "not an image file"},
		"multi-line": {good + "\n" + good, "not an image file"},
	} {
		m.command("/attach " + tc.path)
		last := m.entries[len(m.entries)-1]
		if len(m.pendingImages) != 0 || last.kind != entryError || !strings.Contains(last.text, tc.want) {
			t.Fatalf("%s: want refusal %q, got %+v (pending %d)", name, tc.want, last, len(m.pendingImages))
		}
		if strings.Contains(last.text, dir) {
			t.Fatalf("%s: refusal leaks the local path: %q", name, last.text)
		}
	}

	// Refused: more than maxPendingImages on one message.
	for i := 0; i < maxPendingImages+1; i++ {
		m.command("/attach " + good)
	}
	if len(m.pendingImages) != maxPendingImages || !strings.Contains(m.entries[len(m.entries)-1].text, "maximum") {
		t.Fatalf("cap: pending %d", len(m.pendingImages))
	}
	// Esc clears the attachments.
	m.Update(key(tea.KeyEsc))
	if len(m.pendingImages) != 0 {
		t.Fatal("Esc clears pending images")
	}
}

// TestImageTurnTellsModelTheFile: the gateway is text-only, so a turn with
// images sends the typed text plus one note per image (name, type, size,
// saved path) and never the base64 bytes; a turn without images sends the
// text unchanged.
func TestImageTurnTellsModelTheFile(t *testing.T) {
	p := &scripted{replies: []ChatResult{{Content: "nice picture"}, {Content: "plain"}}}
	m, _ := newTestTUI(t, p)
	m.opts.Images = termimg.NewRenderer(termimg.Options{Protocol: termimg.ProtocolHalfBlock})
	path := filepath.Join(t.TempDir(), "cabin.png")
	data := gradientPNG(12, 12)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	m.command("/attach " + path)
	drain(t, m, submit(m, "what is this"))
	drain(t, m, submit(m, "and this?"))
	if len(p.requests) != 2 {
		t.Fatalf("requests %d", len(p.requests))
	}
	lastUser := func(req ChatRequest) string {
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if req.Messages[i].Role == "user" {
				return req.Messages[i].Content
			}
		}
		return ""
	}
	first := lastUser(p.requests[0])
	if !strings.HasPrefix(first, "what is this\n\n[attached image: cabin.png, image/png, ") || !strings.Contains(first, "saved at "+path+"]") {
		t.Fatalf("image turn prompt %q", first)
	}
	att, _ := buildImageAttachment(data, "cabin.png")
	if strings.Contains(first, att.Data[:32]) {
		t.Fatal("image bytes must not ride in the text prompt")
	}
	if second := lastUser(p.requests[1]); second != "and this?" {
		t.Fatalf("text turn prompt %q", second)
	}
	if len(m.pendingImages) != 0 {
		t.Fatal("sending consumes the attachments")
	}

	// Kept: images with no text still send.
	p.replies = append(p.replies, ChatResult{Content: "ok"})
	m.command("/attach " + path)
	drain(t, m, submit(m, ""))
	if len(p.requests) != 3 || !strings.HasPrefix(lastUser(p.requests[2]), "[attached image: cabin.png") {
		t.Fatalf("image-only turn: %d requests", len(p.requests))
	}
}
