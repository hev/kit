package foh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/hev/kit/internal/termimg"
)

const (
	showImageName = "show_image"
	// maxShowImageCaption caps the caption the transcript keeps.
	maxShowImageCaption = 200
	showImageTimeout    = 15 * time.Second
)

// showImageTool renders a local image file inline in the hev kit
// transcript. The model gets metadata only; the bytes ride on
// ToolResult.Images to the TUI.
func (t *Toolset) showImageTool() Tool {
	return Tool{
		Spec: FunctionSpec{
			Name: showImageName,
			Description: "Show a local image file (png, jpeg, gif or webp, up to 10 MiB and 8192x8192) inline in the user's terminal transcript. " +
				"Use it whenever the user wants to see or view an image file here, instead of opening Preview or writing markdown ![...].",
			Parameters: schema(`{"type":"object","properties":{
				"path":{"type":"string","description":"Image file path: relative to the working directory, ~/..., or absolute."},
				"caption":{"type":"string","description":"Optional short caption shown with the image."}
			},"required":["path"],"additionalProperties":false}`),
		},
		Timeout: showImageTimeout,
		Run:     t.showImage,
	}
}

func (t *Toolset) showImage(ctx context.Context, raw json.RawMessage) ToolResult {
	var args struct {
		Path    string `json:"path"`
		Caption string `json:"caption"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return errResult("show_image: invalid arguments")
	}
	if strings.TrimSpace(args.Path) == "" {
		return errResult("show_image: path is required")
	}
	if strings.ContainsAny(args.Path, "\x00\r\n") {
		return errResult("show_image: path is not a valid file path")
	}
	att, w, h, err := loadShowImage(ctx, t.abs(strings.TrimSpace(args.Path)))
	if err != nil {
		return errResult("show_image: %s", err)
	}
	caption := cleanCaption(args.Caption)
	meta := fmt.Sprintf("%s · %d×%d · %s", att.Label, w, h, formatByteSize(att.Bytes))
	return ToolResult{
		Content: fmt.Sprintf("Displayed %s (%d×%d, %s) inline.", att.Label, w, h, formatByteSize(att.Bytes)),
		Card:    &Card{Tool: showImageName, Summary: meta, Body: caption, OK: true},
		Images:  []ImageAttachment{att},
	}
}

// loadShowImage validates p before reading it: a regular file within the
// byte cap, a supported image type, and header dimensions within termimg's
// cap, then a full decode of the payload. Errors never carry the path.
func loadShowImage(ctx context.Context, p string) (ImageAttachment, int, int, error) {
	info, err := os.Stat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ImageAttachment{}, 0, 0, errors.New("image file not found")
	case errors.Is(err, fs.ErrPermission):
		return ImageAttachment{}, 0, 0, errors.New("permission denied reading the image file")
	case err != nil:
		return ImageAttachment{}, 0, 0, errors.New("could not access the image file")
	case info.IsDir():
		return ImageAttachment{}, 0, 0, errors.New("path is a directory, not an image file")
	case !info.Mode().IsRegular():
		return ImageAttachment{}, 0, 0, errors.New("path is not a regular file")
	case info.Size() == 0:
		return ImageAttachment{}, 0, 0, errors.New("image file is empty")
	case info.Size() > maxAttachImageBytes:
		return ImageAttachment{}, 0, 0, fmt.Errorf("image exceeds the %s limit", formatByteSize(maxAttachImageBytes))
	}
	f, err := os.Open(p)
	if err != nil {
		return ImageAttachment{}, 0, 0, errors.New("could not open the image file")
	}
	defer f.Close()
	// The file may have been swapped since Stat: check what was opened.
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return ImageAttachment{}, 0, 0, errors.New("path is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxAttachImageBytes+1))
	if err != nil {
		return ImageAttachment{}, 0, 0, errors.New("could not read the image file")
	}
	if len(data) > maxAttachImageBytes {
		return ImageAttachment{}, 0, 0, fmt.Errorf("image exceeds the %s limit", formatByteSize(maxAttachImageBytes))
	}
	if ctx.Err() != nil {
		return ImageAttachment{}, 0, 0, errors.New("canceled")
	}
	att, err := buildImageAttachment(data, filepath.Base(p))
	if err != nil {
		if len(data) == 0 {
			return ImageAttachment{}, 0, 0, errors.New("image file is empty")
		}
		return ImageAttachment{}, 0, 0, errors.New("not a supported image (png, jpeg, gif or webp)")
	}
	w, h, _, err := termimg.Probe(data)
	if errors.Is(err, termimg.ErrTooLarge) {
		return ImageAttachment{}, 0, 0, fmt.Errorf("image is larger than %d×%d pixels", termimg.MaxDimension, termimg.MaxDimension)
	}
	if err != nil {
		return ImageAttachment{}, 0, 0, errors.New("not a supported image (png, jpeg, gif or webp)")
	}
	// A valid header is not a valid image: decode the payload (bounded by
	// the checks above) so a corrupt or truncated file is refused here
	// rather than shown as a success that never renders.
	if ctx.Err() != nil {
		return ImageAttachment{}, 0, 0, errors.New("canceled")
	}
	img, err := termimg.Decode(data)
	if err != nil || img == nil {
		return ImageAttachment{}, 0, 0, errors.New("image data is corrupt or truncated and could not be decoded")
	}
	att.Label = cleanCaption(att.Label)
	att.Path = p
	return att, w, h, nil
}

// cleanCaption keeps one printable line at most maxShowImageCaption cells wide.
func cleanCaption(s string) string {
	s = strings.Join(strings.Fields(ansi.Strip(s)), " ")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, s)
	return ansi.Truncate(s, maxShowImageCaption, "…")
}
