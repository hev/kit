package foh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const clipboardTimeout = 5 * time.Second

// errNoClipboardImage reports that the clipboard holds no image.
var errNoClipboardImage = errors.New("no image on the clipboard (copy an image, or paste an image file path)")

// clipboardImageReader is replaced in tests so they never touch the host clipboard.
var clipboardImageReader = readClipboardImage

// readClipboardImage reads an image from the OS clipboard through the
// platform's own tools, bounded by clipboardTimeout.
func readClipboardImage(ctx context.Context) (ImageAttachment, error) {
	ctx, cancel := context.WithTimeout(ctx, clipboardTimeout)
	defer cancel()
	var data []byte
	switch runtime.GOOS {
	case "darwin":
		data = readDarwinClipboard(ctx)
	case "linux", "freebsd", "openbsd", "netbsd":
		data = readUnixClipboard(ctx)
	case "windows":
		data = readWindowsClipboard(ctx)
	}
	if len(data) == 0 {
		return ImageAttachment{}, errNoClipboardImage
	}
	if len(data) > maxPasteImageBytes {
		return ImageAttachment{}, fmt.Errorf("clipboard image exceeds the %s limit", formatByteSize(maxPasteImageBytes))
	}
	return buildImageAttachment(data, "clipboard.png")
}

// readLimited runs a clipboard tool and keeps at most one byte past the limit.
func readLimited(ctx context.Context, name string, args ...string) []byte {
	path, err := exec.LookPath(name)
	if err != nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, path, args...)
	out := limitedBuffer{max: maxPasteImageBytes + 1}
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return nil
	}
	return out.buf.Bytes()
}

func readClipboardFile(ctx context.Context, run func(dir string) error) []byte {
	dir, err := os.MkdirTemp("", "hev-foh-clip-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	if ctx.Err() != nil || run(dir) != nil {
		return nil
	}
	f, err := os.Open(filepath.Join(dir, "clip.png"))
	if err != nil {
		return nil
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, maxPasteImageBytes+1))
	return data
}

func readDarwinClipboard(ctx context.Context) []byte {
	if data := readLimited(ctx, "pngpaste", "-"); len(data) > 0 {
		return data
	}
	return readClipboardFile(ctx, func(dir string) error {
		png, tiff := filepath.Join(dir, "clip.png"), filepath.Join(dir, "clip.tiff")
		script := `on run argv
	try
		set imgData to the clipboard as «class PNGf»
		set target to item 1 of argv
		set kind to "png"
	on error
		try
			set imgData to the clipboard as TIFF picture
			set target to item 2 of argv
			set kind to "tiff"
		on error
			return "none"
		end try
	end try
	set fp to open for access POSIX file target with write permission
	write imgData to fp
	close access fp
	return kind
end run`
		out, err := exec.CommandContext(ctx, "osascript", "-e", script, png, tiff).Output()
		if err != nil {
			return err
		}
		switch strings.TrimSpace(string(out)) {
		case "png":
			return nil
		case "tiff":
			return exec.CommandContext(ctx, "sips", "-s", "format", "png", tiff, "--out", png).Run()
		}
		return errNoClipboardImage
	})
}

func readUnixClipboard(ctx context.Context) []byte {
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if data := readLimited(ctx, "wl-paste", "--no-newline", "--type", "image/png"); len(data) > 0 {
			return data
		}
	}
	return readLimited(ctx, "xclip", "-selection", "clipboard", "-t", "image/png", "-o")
}

func readWindowsClipboard(ctx context.Context) []byte {
	return readClipboardFile(ctx, func(dir string) error {
		// The temp output path is passed as a single-quoted PowerShell literal.
		ps := `param($out) Add-Type -AssemblyName System.Windows.Forms; Add-Type -AssemblyName System.Drawing; ` +
			`$img = [System.Windows.Forms.Clipboard]::GetImage(); if ($img -eq $null) { exit 1 }; ` +
			`$img.Save($out, [System.Drawing.Imaging.ImageFormat]::Png)`
		return exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-STA", "-Command",
			"& {"+ps+"} '"+strings.ReplaceAll(filepath.Join(dir, "clip.png"), "'", "''")+"'").Run()
	})
}
