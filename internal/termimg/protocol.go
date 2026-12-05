// Package termimg renders images inline in a terminal. It speaks the Kitty
// graphics protocol with Unicode placeholders (Kitty, Ghostty, WezTerm, also
// through tmux passthrough) and falls back to truecolor half-blocks anywhere
// else. It is pure Go: decoding uses the standard library plus x/image/webp.
package termimg

import (
	"os"
	"strings"
)

// Protocol is how images reach the terminal.
type Protocol int

const (
	// ProtocolNone renders nothing; callers show their text metadata instead.
	ProtocolNone Protocol = iota
	// ProtocolHalfBlock paints two pixels per cell with ▀ and 24-bit color.
	ProtocolHalfBlock
	// ProtocolKitty transmits the image out of band and places it with
	// U+10EEEE placeholder cells.
	ProtocolKitty
)

func (p Protocol) String() string {
	switch p {
	case ProtocolKitty:
		return "kitty"
	case ProtocolHalfBlock:
		return "halfblock"
	default:
		return "off"
	}
}

// EnvVar overrides detection: auto, kitty, halfblock or off.
const EnvVar = "HEV_IMAGE_PROTOCOL"

// Env is what detection looks at. Getenv defaults to os.Getenv.
type Env struct {
	Getenv func(string) string
	// TTY reports whether the output is an interactive terminal.
	TTY bool
	// Color reports whether the caller renders color at all.
	Color bool
}

func (e Env) get(k string) string {
	if e.Getenv == nil {
		return os.Getenv(k)
	}
	return e.Getenv(k)
}

// Detect picks the protocol. Non-TTY output, disabled color, NO_COLOR,
// TERM=dumb and HEV_IMAGE_PROTOCOL=off all return ProtocolNone. An explicit
// kitty or halfblock wins over auto-detection; auto selects Kitty in Kitty,
// Ghostty and WezTerm (their variables survive into tmux) and half-blocks
// everywhere else.
func Detect(e Env) Protocol {
	if !e.TTY || !e.Color || e.get("NO_COLOR") != "" || e.get("TERM") == "dumb" {
		return ProtocolNone
	}
	switch strings.ToLower(strings.TrimSpace(e.get(EnvVar))) {
	case "off", "none", "0", "false", "no":
		return ProtocolNone
	case "kitty":
		return ProtocolKitty
	case "halfblock", "half-block", "blocks":
		return ProtocolHalfBlock
	}
	if kittyCapable(e) {
		return ProtocolKitty
	}
	return ProtocolHalfBlock
}

// InTmux reports whether output passes through tmux, so Kitty escapes need
// DCS passthrough wrapping.
func InTmux(e Env) bool { return e.get("TMUX") != "" }

func kittyCapable(e Env) bool {
	if e.get("KITTY_WINDOW_ID") != "" || e.get("GHOSTTY_RESOURCES_DIR") != "" || e.get("WEZTERM_EXECUTABLE") != "" {
		return true
	}
	switch strings.ToLower(e.get("TERM_PROGRAM")) {
	case "ghostty", "wezterm", "kitty":
		return true
	}
	term := strings.ToLower(e.get("TERM"))
	return strings.Contains(term, "kitty") || strings.Contains(term, "ghostty") || strings.Contains(term, "wezterm")
}
