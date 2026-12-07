package termimg

import (
	"fmt"
	"image"
	"image/color"
	"strconv"
	"strings"
)

// Placeholder is the Kitty Unicode placeholder rune.
const Placeholder = '\U0010EEEE'

// halfBlockRowStart opens every half-block row. It doubles as the marker
// IsImageLine looks for.
const halfBlockRowStart = "\x1b[0m\x1b[38;2;"

// ChunkSize is the largest base64 payload in one Kitty escape.
const ChunkSize = 4096

// MaxCells bounds either side of a Kitty placement: the row and column
// diacritic table has 297 entries.
var MaxCells = len(diacritics)

// IsImageLine reports whether a rendered line carries image cells (Kitty
// placeholders or half-block pixels), which decorators must leave alone.
func IsImageLine(line string) bool {
	return strings.ContainsRune(line, Placeholder) || strings.Contains(line, halfBlockRowStart)
}

// HalfBlock renders img as exactly rows lines of cols cells. Each cell is a
// ▀ with the top pixel as foreground and the bottom pixel as background;
// transparency is flattened onto bg. Every line ends with a reset.
func HalfBlock(img image.Image, cols, rows int, bg color.RGBA) []string {
	if cols <= 0 || rows <= 0 {
		return nil
	}
	px := Resize(img, cols, rows*2)
	lines := make([]string, rows)
	for y := 0; y < rows; y++ {
		var b strings.Builder
		b.Grow(cols * 40)
		b.WriteString("\x1b[0m")
		last := ""
		for x := 0; x < cols; x++ {
			tr, tg, tb := flatten(px.NRGBAAt(x, 2*y), bg)
			br, bgc, bb := flatten(px.NRGBAAt(x, 2*y+1), bg)
			sgr := "\x1b[38;2;" + rgbStr(tr, tg, tb) + ";48;2;" + rgbStr(br, bgc, bb) + "m"
			if sgr != last {
				b.WriteString(sgr)
				last = sgr
			}
			b.WriteString("▀")
		}
		b.WriteString("\x1b[0m")
		lines[y] = b.String()
	}
	return lines
}

func rgbStr(r, g, b uint8) string {
	return strconv.Itoa(int(r)) + ";" + strconv.Itoa(int(g)) + ";" + strconv.Itoa(int(b))
}

// KittyTransmit returns the escapes that upload a PNG (base64 in b64) as
// image id and create a virtual placement of cols×rows cells for Unicode
// placeholders. Payload chunks never exceed ChunkSize. With tmux set, each
// escape is wrapped in DCS passthrough with its ESC bytes doubled.
func KittyTransmit(id uint32, b64 string, cols, rows int, tmux bool) string {
	var b strings.Builder
	first := true
	for first || len(b64) > 0 {
		n := min(len(b64), ChunkSize)
		chunk := b64[:n]
		b64 = b64[n:]
		more := 0
		if len(b64) > 0 {
			more = 1
		}
		var ctrl string
		if first {
			ctrl = fmt.Sprintf("a=T,f=100,t=d,U=1,i=%d,c=%d,r=%d,q=2,m=%d", id, cols, rows, more)
			first = false
		} else {
			ctrl = fmt.Sprintf("m=%d,q=2", more)
		}
		b.WriteString(wrap("\x1b_G"+ctrl+";"+chunk+"\x1b\\", tmux))
	}
	return b.String()
}

// KittyDelete returns the escape that deletes image id's placements and
// frees its data.
func KittyDelete(id uint32, tmux bool) string {
	return wrap(fmt.Sprintf("\x1b_Ga=d,d=I,i=%d,q=2\x1b\\", id), tmux)
}

func wrap(seq string, tmux bool) string {
	if !tmux {
		return seq
	}
	return "\x1bPtmux;" + strings.ReplaceAll(seq, "\x1b", "\x1b\x1b") + "\x1b\\"
}

// KittyPlaceholders returns rows lines of cols placeholder cells for image
// id. The low byte of id rides in a 256-color foreground (which tmux keeps
// even without truecolor) and the high byte in the third diacritic, so the
// lines are plain text cells to any layout code.
func KittyPlaceholders(id uint32, cols, rows int) []string {
	cols, rows = min(cols, MaxCells), min(rows, MaxCells)
	if cols <= 0 || rows <= 0 {
		return nil
	}
	low := id & 0xff
	high := diacritics[(id>>24)&0xff]
	lines := make([]string, rows)
	for y := 0; y < rows; y++ {
		var b strings.Builder
		b.Grow(cols*12 + 16)
		b.WriteString("\x1b[38;5;" + strconv.Itoa(int(low)) + "m")
		for x := 0; x < cols; x++ {
			b.WriteRune(Placeholder)
			b.WriteRune(diacritics[y])
			b.WriteRune(diacritics[x])
			b.WriteRune(high)
		}
		b.WriteString("\x1b[39m")
		lines[y] = b.String()
	}
	return lines
}
