package main

import (
	"io"
	"os"
	"strings"

	"github.com/hev/kit/internal/termimg"
	"golang.org/x/term"
)

// writerIsTTY reports whether w is an interactive terminal. Tests swap it.
var writerIsTTY = func(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// inlineImageRenderer returns a renderer for w, or nil when w is not a
// terminal, color is off, HEV_IMAGE_PROTOCOL=off, or the caller disabled
// images.
func inlineImageRenderer(w io.Writer, disabled bool) *termimg.Renderer {
	if disabled {
		return nil
	}
	env := termimg.Env{TTY: writerIsTTY(w), Color: true}
	return termimg.NewRenderer(termimg.Options{Protocol: termimg.Detect(env), Tmux: termimg.InTmux(env)})
}

// writeImageBlocks writes queued Kitty escapes and then the block lines,
// each indented.
func writeImageBlocks(w io.Writer, r *termimg.Renderer, blocks []termimg.Block, indent string, width int) {
	if len(blocks) == 0 {
		return
	}
	var b strings.Builder
	b.WriteString(r.Drain())
	for _, l := range termimg.JoinHorizontal(blocks, 2, max(8, width-len(indent))) {
		b.WriteString(indent + l + "\n")
	}
	_, _ = io.WriteString(w, b.String())
}

// readImageFile reads at most termimg.MaxBytes+1 bytes, so Decode can
// refuse an oversized file without reading all of it.
func readImageFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, termimg.MaxBytes+1))
}

func imageWidth(w io.Writer) int {
	if tw := terminalWidth(w); tw > 0 {
		return tw
	}
	return 80
}
