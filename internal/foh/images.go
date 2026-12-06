package foh

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/hev/kit/internal/imagine"
	"github.com/hev/kit/internal/termimg"
)

const (
	// Composer thumbnails and transcript images stay compact.
	pendingThumbRows   = 6
	pendingThumbCols   = 24
	transcriptImgRows  = 12
	transcriptImgCols  = 64
	transcriptGridRows = 10
	// show_image draws one file a little larger than other transcript images.
	shownImgRows = 16
	shownImgCols = 96
	// inlineImageBudget caps how many transcript images render inline (the
	// newest win); older ones keep their text badge. It stays under the
	// renderer's cache so a long transcript never thrashes uploads.
	inlineImageBudget = termimg.DefaultCacheSize / 2
	maxImagineRunning = 2
	retransmitDelay   = 300 * time.Millisecond
	// maxAttachImageBytes caps one attached image; maxPendingImages caps
	// how many ride on one message.
	maxAttachImageBytes = 10 << 20
	maxPendingImages    = 8
)

// ImageAttachment is an image attached to a user turn or produced by
// /imagine, held base64-encoded for the inline renderer.
type ImageAttachment struct {
	MediaType string
	Data      string
	Bytes     int
	Label     string
	// Key identifies the image bytes for the inline render cache.
	Key string
	// Path is the file the image came from, when there is one.
	Path string
}

func formatByteSize(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", max(1, (n+512)/(1<<10)))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func imageMediaTypeByExt(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return ""
	}
}

// loadImageFile loads raw, a path to a local image file, into an
// ImageAttachment. ok=false means raw is not an image file path (not an
// error); ok=true with err!=nil means it looked like an image but could not
// be loaded (too large, empty or not image bytes). Errors never carry the
// path.
func loadImageFile(raw string) (att ImageAttachment, ok bool, err error) {
	if strings.ContainsAny(raw, "\r\n") {
		return ImageAttachment{}, false, nil
	}
	p := strings.TrimSpace(raw)
	if len(p) >= 2 && (p[0] == '\'' && p[len(p)-1] == '\'' || p[0] == '"' && p[len(p)-1] == '"') {
		p = p[1 : len(p)-1]
	}
	p = expandHome(p)
	if p == "" || imageMediaTypeByExt(p) == "" {
		return ImageAttachment{}, false, nil
	}
	info, statErr := os.Stat(p)
	if statErr != nil || !info.Mode().IsRegular() {
		return ImageAttachment{}, false, nil
	}
	if info.Size() <= 0 {
		return ImageAttachment{}, true, errors.New("image file is empty")
	}
	if info.Size() > maxAttachImageBytes {
		return ImageAttachment{}, true, fmt.Errorf("image exceeds %s limit", formatByteSize(maxAttachImageBytes))
	}
	f, openErr := os.Open(p)
	if openErr != nil {
		return ImageAttachment{}, true, errors.New("could not open image file")
	}
	defer f.Close()
	data, readErr := io.ReadAll(io.LimitReader(f, maxAttachImageBytes+1))
	if readErr != nil {
		return ImageAttachment{}, true, errors.New("could not read image file")
	}
	att, buildErr := buildImageAttachment(data, filepath.Base(p))
	att.Path = p
	return att, true, buildErr
}

func buildImageAttachment(data []byte, label string) (ImageAttachment, error) {
	if len(data) == 0 {
		return ImageAttachment{}, errors.New("image is empty")
	}
	if len(data) > maxAttachImageBytes {
		return ImageAttachment{}, fmt.Errorf("image exceeds %s limit", formatByteSize(maxAttachImageBytes))
	}
	mt := http.DetectContentType(data)
	switch mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return ImageAttachment{}, fmt.Errorf("unsupported image type %s", mt)
	}
	if label == "" {
		label = "image"
	}
	return ImageAttachment{
		MediaType: mt,
		Data:      base64.StdEncoding.EncodeToString(data),
		Bytes:     len(data),
		Label:     label,
		Key:       fmt.Sprintf("sha256:%x", sha256.Sum256(data)),
	}, nil
}

func (m *TUI) addPendingImage(att ImageAttachment) {
	if len(m.pendingImages) >= maxPendingImages {
		m.entries = append(m.entries, entry{kind: entryError, text: fmt.Sprintf("maximum %d images per message", maxPendingImages)})
		return
	}
	m.pendingImages = append(m.pendingImages, att)
}

// startTurnWithImages sends text with the pending images. The transcript
// shows the images inline; the gateway carries text only, so the model is
// told each image's name and the file it is saved in.
func (m *TUI) startTurnWithImages(text string, images []ImageAttachment) tea.Cmd {
	text = strings.TrimSpace(text)
	display, prompt := text, text
	var badges, notes []string
	for _, img := range images {
		badges = append(badges, fmt.Sprintf("[image: %s · %s]", img.Label, formatByteSize(img.Bytes)))
		note := fmt.Sprintf("[attached image: %s, %s, %s", img.Label, img.MediaType, formatByteSize(img.Bytes))
		if img.Path != "" {
			note += ", saved at " + img.Path
		}
		notes = append(notes, note+"]")
	}
	if len(badges) > 0 {
		display = strings.TrimSpace(display + " " + strings.Join(badges, " "))
		prompt = strings.TrimSpace(prompt + "\n\n" + strings.Join(notes, "\n"))
	}
	m.entries = append(m.entries, entry{kind: entryUser, text: display, images: append([]ImageAttachment(nil), images...)})
	return m.runAgentTurn(prompt)
}

// renderPendingAttachments draws the composer's attachment badge, with
// thumbnails beside it when color and inline images are on.
func (m *TUI) renderPendingAttachments(width int) string {
	if len(m.pendingImages) == 0 {
		return ""
	}
	var names []string
	for _, img := range m.pendingImages {
		names = append(names, fmt.Sprintf("%s (%s)", img.Label, formatByteSize(img.Bytes)))
	}
	line := fmt.Sprintf("🖼 %d image(s) attached: %s · Esc clears", len(m.pendingImages), strings.Join(names, ", "))
	line = ansi.Truncate(line, max(16, width), "…")
	if !m.opts.Color {
		return " " + line
	}
	out := " " + hevCmdStyle.Render(line)
	for _, l := range m.imageLines(m.pendingImages, pendingThumbCols, pendingThumbRows, width-1) {
		out += "\n  " + l
	}
	return out
}

type imagineDoneMsg struct {
	callID string
	prompt string
	paths  []string
	images []ImageAttachment
	err    error
}

type imageRetransmitMsg struct{ gen int }

// isImageCommand reports whether text is /imagine or /attach (or the
// colon form), which act on pending images rather than sending them.
func isImageCommand(text string) bool {
	name, _, _ := strings.Cut(strings.TrimSpace(text), " ")
	name = strings.TrimPrefix(strings.TrimPrefix(name, "/"), ":")
	return (strings.HasPrefix(text, "/") || strings.HasPrefix(text, ":")) && (name == "imagine" || name == "attach")
}

// imageKey names an attachment's bytes for the render cache.
func imageKey(att ImageAttachment) string {
	if att.Key != "" {
		return att.Key
	}
	n := len(att.Data)
	return fmt.Sprintf("b64:%d:%s:%s", n, att.Data[:min(n, 64)], att.Data[max(0, n-64):])
}

// imageLines renders atts side by side within width, each image at most
// maxCols×maxRows cells. It returns nil when images are off or none render.
func (m *TUI) imageLines(atts []ImageAttachment, maxCols, maxRows, width int) []string {
	r := m.opts.Images
	if r == nil || !m.opts.Color || len(atts) == 0 || width < 8 {
		return nil
	}
	var blocks []termimg.Block
	for _, att := range atts {
		att := att
		b, err := r.Render(imageKey(att), func() ([]byte, error) {
			return base64.StdEncoding.DecodeString(att.Data)
		}, min(maxCols, width), maxRows)
		if err == nil {
			blocks = append(blocks, b)
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	return termimg.JoinHorizontal(blocks, 2, width)
}

// imageFrame returns out-of-band Kitty escapes to embed in this frame.
func (m *TUI) imageFrame() string {
	return m.opts.Images.Frame(time.Now())
}

// ImageTeardown returns escapes that delete every image kit uploaded; write
// it to the terminal after the program exits.
func (m *TUI) ImageTeardown() string { return m.opts.Images.Clear() }

// scheduleRetransmit re-uploads Kitty images once a burst of resizes settles.
func (m *TUI) scheduleRetransmit() tea.Cmd {
	if m.opts.Images.Protocol() != termimg.ProtocolKitty {
		return nil
	}
	m.retransmitGen++
	gen := m.retransmitGen
	return tea.Tick(retransmitDelay, func(time.Time) tea.Msg { return imageRetransmitMsg{gen: gen} })
}

// markInlineImages flags the entries whose images render inline: the newest
// ones, up to inlineImageBudget images.
func (m *TUI) markInlineImages() {
	budget := inlineImageBudget
	for i := len(m.entries) - 1; i >= 0; i-- {
		e := &m.entries[i]
		e.inline = false
		if n := len(e.images); n > 0 && budget >= n {
			e.inline = true
			budget -= n
		}
	}
}

func (m *TUI) imagineDir() string {
	if m.opts.ImagineDir != "" {
		return m.opts.ImagineDir
	}
	return filepath.Join(os.TempDir(), "hev-imagine")
}

func (m *TUI) resolveGenerator() (imagine.Generator, error) {
	if m.opts.Imagine != nil {
		return m.opts.Imagine()
	}
	return imagine.Resolve(imagine.Lookup{})
}

// runImagine handles /imagine: it parses flags, runs the generator in the
// background, and renders the result into the transcript.
func (m *TUI) runImagine(arg string) tea.Cmd {
	req, opt, err := imagine.ParseSlash(arg)
	if err != nil {
		if strings.TrimSpace(arg) == "" || err.Error() == "empty prompt" {
			m.entries = append(m.entries, entry{kind: entrySystem, text: imagine.SlashUsage,
				detail: "Generates images with HEV_IMAGINE_CMD, [imagine] cmd in ~/.hev/config.toml, or the nano-banana skill.\n" +
					"--edit feeds the attached images (or the last result) to the generator. /attach N attaches a result to your next message."})
			return nil
		}
		m.entries = append(m.entries, entry{kind: entryError, text: "/imagine: " + err.Error() + "\n" + imagine.SlashUsage})
		return nil
	}
	if err := req.Validate(); err != nil {
		m.entries = append(m.entries, entry{kind: entryError, text: "/imagine: " + err.Error()})
		return nil
	}
	if m.imagineRunning >= maxImagineRunning {
		m.system(fmt.Sprintf("/imagine: %d generations already running; wait for one to finish", m.imagineRunning))
		return nil
	}
	gen, err := m.resolveGenerator()
	if err != nil {
		m.entries = append(m.entries, entry{kind: entryError, text: "/imagine: " + imagine.Redact(err.Error())})
		return nil
	}
	dir := m.imagineDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		m.entries = append(m.entries, entry{kind: entryError, text: "/imagine: could not create the output folder"})
		return nil
	}
	if req.Out != "" && !filepath.IsAbs(req.Out) {
		req.Out = filepath.Join(m.opts.Cwd, expandHome(req.Out))
	}
	var cleanup []string
	if opt.Edit {
		switch {
		case len(m.pendingImages) > 0:
			for i, att := range m.pendingImages {
				p, err := writeEditInput(dir, i, att)
				if err != nil {
					removeAll(cleanup)
					m.entries = append(m.entries, entry{kind: entryError, text: "/imagine --edit: could not stage the attached image"})
					return nil
				}
				cleanup = append(cleanup, p)
				req.Inputs = append(req.Inputs, p)
			}
			m.pendingImages = nil
		case len(m.lastImagined) > 0:
			for _, att := range m.lastImagined {
				req.Inputs = append(req.Inputs, att.Path)
			}
		default:
			m.entries = append(m.entries, entry{kind: entryError, text: "/imagine --edit needs an attached image or an earlier /imagine result"})
			return nil
		}
		if len(req.Inputs) > imagine.MaxInputs {
			req.Inputs = req.Inputs[:imagine.MaxInputs]
		}
	}
	req.Dir = dir
	req.Timeout = m.opts.ImagineTimeout
	m.imagineSeq++
	callID := "imagine-" + strconv.Itoa(m.imagineSeq)
	label := "🎨 imagining · " + truncateLine(req.Prompt, 60)
	if opt.Edit {
		label = "🎨 editing · " + truncateLine(req.Prompt, 60)
	}
	m.entries = append(m.entries, entry{kind: entryTool, running: true, text: label, callID: callID})
	ctx, cancel := context.WithCancel(context.Background())
	if m.imagineCancels == nil {
		m.imagineCancels = map[string]context.CancelFunc{}
	}
	m.imagineCancels[callID] = cancel
	m.imagineRunning++
	run := func() tea.Msg {
		defer removeAll(cleanup)
		res, err := gen.Run(ctx, req)
		msg := imagineDoneMsg{callID: callID, prompt: req.Prompt, err: err}
		if err != nil {
			return msg
		}
		for _, p := range res.Paths {
			att, ok, lerr := loadImageFile(p)
			if !ok || lerr != nil {
				continue
			}
			att.Path = p
			msg.images = append(msg.images, att)
			msg.paths = append(msg.paths, p)
		}
		if len(msg.images) == 0 {
			msg.err = errors.New("the generator's output is not a readable image")
		}
		return msg
	}
	cmds := []tea.Cmd{run}
	if m.imagineRunning == 1 && m.hevRunning == 0 {
		cmds = append(cmds, hevSlashTick())
	}
	return tea.Batch(cmds...)
}

func writeEditInput(dir string, i int, att ImageAttachment) (string, error) {
	data, err := base64.StdEncoding.DecodeString(att.Data)
	if err != nil {
		return "", err
	}
	ext := ".png"
	switch att.MediaType {
	case "image/jpeg":
		ext = ".jpg"
	case "image/gif":
		ext = ".gif"
	case "image/webp":
		ext = ".webp"
	}
	f, err := os.CreateTemp(dir, fmt.Sprintf(".edit-%d-*%s", i, ext))
	if err != nil {
		return "", err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		os.Remove(f.Name())
		return "", errors.Join(werr, cerr)
	}
	return f.Name(), nil
}

func removeAll(paths []string) {
	for _, p := range paths {
		os.Remove(p)
	}
}

func (m *TUI) finishImagine(msg imagineDoneMsg) {
	if cancel := m.imagineCancels[msg.callID]; cancel != nil {
		cancel()
		delete(m.imagineCancels, msg.callID)
	}
	m.imagineRunning = max(0, m.imagineRunning-1)
	idx := -1
	for i := len(m.entries) - 1; i >= 0; i-- {
		if m.entries[i].callID == msg.callID {
			idx = i
			break
		}
	}
	var e entry
	if msg.err != nil {
		e = entry{kind: entryError, text: "/imagine: " + imagine.Redact(msg.err.Error())}
	} else {
		m.lastImagined = msg.images
		var detail []string
		for i, p := range msg.paths {
			detail = append(detail, fmt.Sprintf("%d. %s", i+1, p))
		}
		e = entry{kind: entryImage, text: msg.prompt, detail: strings.Join(detail, "\n"), images: msg.images}
	}
	if idx >= 0 {
		m.entries[idx] = e
	} else {
		m.entries = append(m.entries, e)
	}
}

func (m *TUI) cancelImagines() {
	for id, cancel := range m.imagineCancels {
		cancel()
		delete(m.imagineCancels, id)
	}
}

// attachCommand handles /attach: no argument attaches the last /imagine
// result, N attaches the Nth image of it, and anything else is a path.
func (m *TUI) attachCommand(arg string) {
	arg = strings.TrimSpace(arg)
	switch n, err := strconv.Atoi(arg); {
	case arg == "":
		if len(m.lastImagined) == 0 {
			m.system("usage: /attach [N|PATH] · attaches an image file, or result N of the last /imagine")
			return
		}
		for _, att := range m.lastImagined {
			m.addPendingImage(att)
		}
	case err == nil:
		if n < 1 || n > len(m.lastImagined) {
			m.entries = append(m.entries, entry{kind: entryError, text: fmt.Sprintf("/attach: no image %d in the last /imagine result", n)})
			return
		}
		m.addPendingImage(m.lastImagined[n-1])
	default:
		att, ok, lerr := loadImageFile(arg)
		switch {
		case !ok:
			m.entries = append(m.entries, entry{kind: entryError, text: "/attach: not an image file (png, jpeg, gif or webp)"})
		case lerr != nil:
			m.entries = append(m.entries, entry{kind: entryError, text: "/attach: " + lerr.Error()})
		default:
			m.addPendingImage(att)
		}
	}
}

// renderImageEntry draws an /imagine result: caption, images (a 2×2 grid
// for several), saved paths and the follow-up actions.
func (m *TUI) renderImageEntry(e *entry, width int) string {
	head := "🎨 " + truncateLine(e.text, max(10, width-4))
	if m.opts.Color {
		head = hevCmdStyle.Render("🎨 imagine") + " " + sysStyle.Render(truncateLine(e.text, max(10, width-14)))
	}
	out := []string{head}
	if e.inline {
		cols, rows := min(transcriptImgCols, width-2), transcriptImgRows
		if len(e.images) > 1 {
			cols, rows = max(8, (width-4)/2), transcriptGridRows
		}
		for _, l := range m.imageLines(e.images, cols, rows, width-2) {
			out = append(out, "  "+l)
		}
	}
	tail := ansi.Wrap(indentLines(e.detail, "  "), width, "")
	hint := ansi.Truncate("  /attach [N] to use in your next message · /imagine --edit PROMPT to iterate", width, "…")
	if m.opts.Color {
		tail = dimStyle.Render(tail)
		hint = dimStyle.Render(hint)
	}
	return strings.Join(append(out, tail, hint), "\n")
}

func indentLines(s, indent string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = indent + l
	}
	return strings.Join(lines, "\n")
}

// renderShownImage draws a show_image result: a compact header with the
// caption, the image (when inline images are on and it is within the
// budget), and its name, size and dimensions. Without color or a graphics
// protocol it stays text only.
func (m *TUI) renderShownImage(e *entry, width int) string {
	c := e.card
	if c == nil {
		c = &Card{Tool: showImageName, OK: true}
	}
	title := "show image"
	if m.opts.Color {
		title = m.toolName(showImageName, "🖼 show image")
	}
	header := m.statusDot(false) + " " + title
	if c.Body != "" {
		if m.opts.Color {
			header += dimStyle.Render(" · ") + c.Body
		} else {
			header += " · " + c.Body
		}
	}
	out := []string{ansi.Truncate(header, width, "…")}
	if e.inline {
		for _, l := range m.imageLines(e.images, min(shownImgCols, width-2), shownImgRows, width-2) {
			out = append(out, "  "+l)
		}
	}
	meta := ansi.Truncate("  "+c.Summary, width, "…")
	if m.opts.Color {
		meta = dimStyle.Render(meta)
	}
	return strings.Join(append(out, meta), "\n")
}
