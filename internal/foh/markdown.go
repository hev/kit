package foh

import (
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"
	"sync"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"
)

var (
	hevCmdStyle   = lipgloss.NewStyle().Bold(true).Foreground(brandInk)
	hevBadgeStyle = lipgloss.NewStyle().Bold(true).Foreground(hlCyan)

	// hevCmdRe matches plain-text `hev <subcommand>...` tokens inside rendered
	// Markdown or tool lines so hev CLI invocations share one consistent style.
	hevCmdRe = regexp.MustCompile(`\bhev\s+(?:up|d|s|dispatch|orchestrate|steer|secrets|cluster|peers|board|traces|watch|workspace|foh|cron|service|preview|evidence|pro|review|skills|hooks|update|config|context|swarm|climb|login|status|down|stop)\b(?:[ \t]+(?:--?[a-zA-Z0-9_-]+|[a-zA-Z0-9_./:@-]+))*`)
)

type mdCacheKey struct {
	width int
	color bool
}

var (
	mdMu        sync.Mutex
	mdRenderers = map[mdCacheKey]*glamour.TermRenderer{}
)

func getMarkdownRenderer(width int, color bool) *glamour.TermRenderer {
	if width < 20 {
		width = 20
	}
	key := mdCacheKey{width: width, color: color}
	mdMu.Lock()
	defer mdMu.Unlock()
	if r, ok := mdRenderers[key]; ok {
		return r
	}
	// Cap cache size so terminal resizes never grow unbounded.
	if len(mdRenderers) >= 16 {
		clear(mdRenderers)
	}
	styleOpt := glamour.WithStandardStyle("notty")
	if color {
		styleOpt = glamour.WithStyles(darkMarkdownStyle())
	}
	r, err := glamour.NewTermRenderer(styleOpt, glamour.WithWordWrap(width))
	if err != nil {
		return nil
	}
	mdRenderers[key] = r
	return r
}

// darkMarkdownStyle is Glamour's dark style with its orange-red accents
// (inline code, preprocessor comments) moved onto the hl* highlight palette,
// so orange stays reserved for the input cursor.
func darkMarkdownStyle() ansi.StyleConfig {
	cfg := styles.DarkStyleConfig
	cyan, amber := string(hlCyan), string(hlAmber)
	cfg.Code.Color = &cyan
	if cfg.CodeBlock.Chroma != nil {
		chroma := *cfg.CodeBlock.Chroma
		chroma.CommentPreproc.Color = &amber
		cfg.CodeBlock.Chroma = &chroma
	}
	return cfg
}

// fitLines keeps every rendered line within width. Glamour does not wrap
// code blocks or break words longer than the wrap width (URLs, paths, hashes),
// so those lines are hard-wrapped with their styling preserved.
func fitLines(s string, width int) string {
	if width <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	out := lines[:0:0]
	for _, l := range lines {
		if xansi.StringWidth(l) <= width {
			out = append(out, l)
			continue
		}
		if xansi.StringWidth(strings.TrimRight(xansi.Strip(l), " ")) <= width {
			// Only padding overflows: drop it rather than wrap blank cells.
			out = append(out, xansi.Truncate(l, width, ""))
			continue
		}
		out = append(out, strings.Split(xansi.Hardwrap(l, width, true), "\n")...)
	}
	return strings.Join(out, "\n")
}

// renderMarkdown formats assistant prose with Glamour and applies consistent
// hev-command styling. Falls back cleanly to wrapped plain text on error.
func renderMarkdown(text string, width int, color bool) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	r := getMarkdownRenderer(width, color)
	if r == nil {
		out := fitLines(lipgloss.NewStyle().Width(width).Render(text), width)
		if color {
			return styleHevCommands(out)
		}
		return out
	}
	rendered, err := r.Render(trimmed)
	if err != nil {
		return fitLines(lipgloss.NewStyle().Width(width).Render(text), width)
	}
	rendered = strings.Trim(rendered, "\n")
	if color {
		rendered = styleHevCommands(rendered)
	}
	return fitLines(rendered, width)
}

// styleHevCommands highlights `hev <subcommand> ...` invocations consistently
// across assistant prose and tool lines.
func styleHevCommands(s string) string {
	return hevCmdRe.ReplaceAllStringFunc(s, func(match string) string {
		return hevCmdStyle.Render(match)
	})
}

var (
	brailleFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	asciiFrames   = []string{"|", "/", "-", `\`}

	// alpineVerbs are the shimmering status phrases shown while hev kit is
	// thinking or working on a turn.
	alpineVerbs = []string{
		// Adam's originals
		"working on the crux…",
		"sticking the landing…",
		"fresh tracks in the trees…",
		"focusing on exit speed…",
		"making it lighter…",
		"figuring out what we actually need…",
		"don't bother me…",
		"getting coffee…",
		"getting to the top…",
		"bonking…",
		"hopefully not bonking…",
		"locked in…",
		"clicked…",
		"locked…",
		"vibing…",
		"checkout hevmind.com…",
		"normal people don't do this…",
		// Alpine / ski / climb additions
		"skinning up the ridge…",
		"reading the snowpack…",
		"clipping the chains…",
		"sending the pitch…",
		"checking the beta…",
		"shaving grams off the pack…",
		"waxing the bases…",
		"dropping into the chute…",
		"finding the fall line…",
		"chalking up…",
		"dialing the DIN…",
		"traversing the bowl…",
		"brewing at basecamp…",
		"spotting the line…",
		"earning the turns…",
	}
)

func pickAlpineVerb() string {
	return alpineVerbs[rand.IntN(len(alpineVerbs))]
}

// renderShimmer draws a sweeping highlight band across text for active
// thinking and tool-call states. Under color=false it returns plain text with
// an ASCII spinner.
func renderShimmer(text string, frame int, color bool) string {
	if !color {
		sp := asciiFrames[frame%len(asciiFrames)]
		return sp + " " + text
	}
	sp := lipgloss.NewStyle().Foreground(hlCyan).Bold(true).Render(brailleFrames[frame%len(brailleFrames)])
	runes := []rune(text)
	n := len(runes)
	if n == 0 {
		return sp
	}
	// Sweep peak across the string with a short pause between passes.
	span := n + 8
	peak := frame % span
	var b strings.Builder
	b.WriteString(sp)
	b.WriteByte(' ')
	for i, ch := range runes {
		dist := i - peak
		if dist < 0 {
			dist = -dist
		}
		var r, g, bl uint8
		switch {
		case dist == 0:
			r, g, bl = 250, 250, 245 // brand --ink (#FAFAF5)
		case dist == 1:
			r, g, bl = 125, 196, 228 // hlCyan (#7DC4E4)
		case dist == 2:
			r, g, bl = 180, 190, 254 // hlLavender (#B4BEFE)
		case dist == 3:
			r, g, bl = 216, 213, 204 // brand --ink-soft (#D8D5CC)
		default:
			r, g, bl = 107, 107, 102 // brand --muted (#6B6B66)
		}
		fmt.Fprintf(&b, "\x1b[38;2;%d;%d;%dm%c", r, g, bl, ch)
	}
	b.WriteString("\x1b[0m")
	return b.String()
}
