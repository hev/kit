package foh

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxPasteImageBytes = 10 << 20 // per attached image, before base64
	maxPendingImages   = 8
)

var supportedImageTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// ImageAttachment is one image attached to a user message. Data is base64 and
// is only ever written to a gateway request, never to the session log.
type ImageAttachment struct {
	MediaType string
	Data      string
	Bytes     int
	Label     string
}

// ImageMeta is the session-log record of an attachment: no image bytes.
type ImageMeta struct {
	MediaType string `json:"media_type"`
	Bytes     int    `json:"bytes"`
	Label     string `json:"label,omitempty"`
}

// Meta returns the attachment's loggable metadata.
func (a ImageAttachment) Meta() ImageMeta {
	return ImageMeta{MediaType: a.MediaType, Bytes: a.Bytes, Label: a.Label}
}

// DataURL is the OpenAI-compatible image_url value.
func (a ImageAttachment) DataURL() string {
	return "data:" + a.MediaType + ";base64," + a.Data
}

func (a ImageAttachment) validate() error {
	if !supportedImageTypes[a.MediaType] {
		return fmt.Errorf("unsupported image type %q: attach PNG, JPEG, GIF or WebP", a.MediaType)
	}
	if a.Bytes <= 0 || a.Data == "" || base64.StdEncoding.DecodedLen(len(a.Data)) < a.Bytes {
		return errors.New("image attachment is empty or malformed")
	}
	if a.Bytes > maxPasteImageBytes {
		return fmt.Errorf("image exceeds the %s limit", formatByteSize(maxPasteImageBytes))
	}
	return nil
}

// marker is the text that stands in for an image in logs and transcripts.
func (a ImageAttachment) marker() string {
	label := a.Label
	if label == "" {
		label = "image"
	}
	return fmt.Sprintf("[image: %s · %s · %s]", label, a.MediaType, formatByteSize(a.Bytes))
}

func imageMarkers(images []ImageAttachment) string {
	markers := make([]string, 0, len(images))
	for _, img := range images {
		markers = append(markers, img.marker())
	}
	return strings.Join(markers, " ")
}

// MarshalJSON keeps plain string content for text messages and encodes
// messages with images as OpenAI-compatible content parts.
func (m Message) MarshalJSON() ([]byte, error) {
	type plain Message
	if len(m.Images) == 0 {
		return json.Marshal(plain(m))
	}
	type imageURL struct {
		URL string `json:"url"`
	}
	type part struct {
		Type     string    `json:"type"`
		Text     string    `json:"text,omitempty"`
		ImageURL *imageURL `json:"image_url,omitempty"`
	}
	parts := make([]part, 0, len(m.Images)+1)
	if m.Content != "" {
		parts = append(parts, part{Type: "text", Text: m.Content})
	}
	for _, img := range m.Images {
		parts = append(parts, part{Type: "image_url", ImageURL: &imageURL{URL: img.DataURL()}})
	}
	return json.Marshal(struct {
		Role       string     `json:"role"`
		Content    []part     `json:"content"`
		ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
		ToolCallID string     `json:"tool_call_id,omitempty"`
		Name       string     `json:"name,omitempty"`
	}{m.Role, parts, m.ToolCalls, m.ToolCallID, m.Name})
}

func formatByteSize(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KiB", max(1, (n+512)/(1<<10)))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// buildImageAttachment sniffs the bytes (never trusting a file extension or
// clipboard label) and accepts only PNG, JPEG, GIF and WebP within the limit.
func buildImageAttachment(data []byte, label string) (ImageAttachment, error) {
	if len(data) == 0 {
		return ImageAttachment{}, errors.New("image is empty")
	}
	if len(data) > maxPasteImageBytes {
		return ImageAttachment{}, fmt.Errorf("image exceeds the %s limit", formatByteSize(maxPasteImageBytes))
	}
	mt := http.DetectContentType(data)
	if !supportedImageTypes[mt] {
		return ImageAttachment{}, errors.New("unsupported image type: attach PNG, JPEG, GIF or WebP")
	}
	if label == "" {
		label = "image"
	}
	return ImageAttachment{MediaType: mt, Data: base64.StdEncoding.EncodeToString(data), Bytes: len(data), Label: label}, nil
}

func imageExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	}
	return false
}

// unquotePastedPath strips shell quotes, file:// and the backslash escapes
// terminals add when a file is dragged in.
func unquotePastedPath(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && ((s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"')) {
		s = s[1 : len(s)-1]
	}
	s = strings.TrimPrefix(s, "file://")
	s = strings.NewReplacer(`\ `, " ", `\(`, "(", `\)`, ")", `\[`, "[", `\]`, "]", `\'`, "'", `\&`, "&").Replace(s)
	if s == "~" || strings.HasPrefix(s, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			s = filepath.Join(home, strings.TrimPrefix(s, "~"))
		}
	}
	return s
}

// loadImageFile reports ok=false when raw is not a path to an existing image
// file, so the paste falls through as text. ok=true with an error means it
// named an image file that cannot be attached. Errors never echo the path.
func loadImageFile(raw string) (att ImageAttachment, ok bool, err error) {
	if strings.ContainsAny(raw, "\r\n") || len(raw) > 4096 {
		return ImageAttachment{}, false, nil
	}
	p := unquotePastedPath(raw)
	if p == "" || !imageExt(p) {
		return ImageAttachment{}, false, nil
	}
	info, statErr := os.Stat(p)
	if statErr != nil || !info.Mode().IsRegular() {
		return ImageAttachment{}, false, nil
	}
	name := filepath.Base(p)
	if info.Size() > maxPasteImageBytes {
		return ImageAttachment{}, true, fmt.Errorf("%s exceeds the %s image limit", name, formatByteSize(maxPasteImageBytes))
	}
	f, openErr := os.Open(p)
	if openErr != nil {
		return ImageAttachment{}, true, fmt.Errorf("could not open %s", name)
	}
	defer f.Close()
	data, readErr := io.ReadAll(io.LimitReader(f, maxPasteImageBytes+1))
	if readErr != nil {
		return ImageAttachment{}, true, fmt.Errorf("could not read %s", name)
	}
	att, err = buildImageAttachment(data, name)
	if err != nil {
		return ImageAttachment{}, true, fmt.Errorf("%s: %w", name, err)
	}
	return att, true, nil
}
