package termimg

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

func testPNG(t testing.TB, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{uint8(x * 255 / max(1, w-1)), uint8(y * 255 / max(1, h-1)), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDetectRules(t *testing.T) {
	cases := []struct {
		name  string
		env   map[string]string
		tty   bool
		color bool
		want  Protocol
	}{
		// Refused: no TTY, no color, NO_COLOR, TERM=dumb, explicit off.
		{"non-tty refuses even with override", map[string]string{EnvVar: "kitty", "KITTY_WINDOW_ID": "1"}, false, true, ProtocolNone},
		{"color off refuses", map[string]string{EnvVar: "halfblock"}, true, false, ProtocolNone},
		{"NO_COLOR refuses", map[string]string{"NO_COLOR": "1", "TERM_PROGRAM": "ghostty"}, true, true, ProtocolNone},
		{"TERM=dumb refuses", map[string]string{"TERM": "dumb"}, true, true, ProtocolNone},
		{"off override refuses kitty terminal", map[string]string{EnvVar: "off", "KITTY_WINDOW_ID": "3"}, true, true, ProtocolNone},
		// Overrides win over detection.
		{"kitty override in plain terminal", map[string]string{EnvVar: "kitty", "TERM": "xterm-256color"}, true, true, ProtocolKitty},
		{"halfblock override in ghostty", map[string]string{EnvVar: "halfblock", "TERM_PROGRAM": "ghostty"}, true, true, ProtocolHalfBlock},
		// Auto-detection keeps Kitty-capable terminals, with and without tmux.
		{"kitty window", map[string]string{"KITTY_WINDOW_ID": "1"}, true, true, ProtocolKitty},
		{"ghostty resources", map[string]string{"GHOSTTY_RESOURCES_DIR": "/x"}, true, true, ProtocolKitty},
		{"wezterm executable", map[string]string{"WEZTERM_EXECUTABLE": "/x"}, true, true, ProtocolKitty},
		{"term program ghostty", map[string]string{"TERM_PROGRAM": "ghostty"}, true, true, ProtocolKitty},
		{"term xterm-kitty", map[string]string{"TERM": "xterm-kitty"}, true, true, ProtocolKitty},
		{"ghostty inside tmux", map[string]string{"TMUX": "/tmp/s,1,0", "TERM": "tmux-256color", "TERM_PROGRAM": "tmux", "GHOSTTY_RESOURCES_DIR": "/x"}, true, true, ProtocolKitty},
		{"auto explicit", map[string]string{EnvVar: "auto", "WEZTERM_EXECUTABLE": "/x"}, true, true, ProtocolKitty},
		// Everything else gets half-blocks.
		{"plain tmux", map[string]string{"TMUX": "/tmp/s,1,0", "TERM": "tmux-256color", "TERM_PROGRAM": "tmux"}, true, true, ProtocolHalfBlock},
		{"apple terminal", map[string]string{"TERM_PROGRAM": "Apple_Terminal", "TERM": "xterm-256color"}, true, true, ProtocolHalfBlock},
		{"unknown override is auto", map[string]string{EnvVar: "sixel"}, true, true, ProtocolHalfBlock},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Detect(Env{Getenv: envOf(tc.env), TTY: tc.tty, Color: tc.color})
			if got != tc.want {
				t.Fatalf("Detect = %v, want %v", got, tc.want)
			}
		})
	}
	if !InTmux(Env{Getenv: envOf(map[string]string{"TMUX": "x"})}) || InTmux(Env{Getenv: envOf(nil)}) {
		t.Fatal("InTmux must follow $TMUX")
	}
}

var apcRE = regexp.MustCompile(`\x1b_G([^;]*);([^\x1b]*)\x1b\\`)

func TestKittyTransmitChunksAndWrapping(t *testing.T) {
	payload := strings.Repeat("QUJD", 2600) // 10400 bytes → 3 chunks
	plain := KittyTransmit(0x2a00000b, payload, 7, 3, false)
	if strings.Contains(plain, "\x1bPtmux;") || strings.Contains(plain, "\x1b\x1b") {
		t.Fatal("no tmux wrapping without $TMUX")
	}
	m := apcRE.FindAllStringSubmatch(plain, -1)
	if len(m) != 3 {
		t.Fatalf("chunks = %d, want 3", len(m))
	}
	var joined strings.Builder
	for i, c := range m {
		if len(c[2]) > ChunkSize {
			t.Fatalf("chunk %d is %d bytes", i, len(c[2]))
		}
		joined.WriteString(c[2])
		wantMore := "m=1"
		if i == len(m)-1 {
			wantMore = "m=0"
		}
		if !strings.Contains(c[1], wantMore) {
			t.Fatalf("chunk %d control %q lacks %s", i, c[1], wantMore)
		}
	}
	if joined.String() != payload {
		t.Fatal("chunks do not reassemble the payload")
	}
	for _, k := range []string{"a=T", "f=100", "U=1", "i=704643083", "c=7", "r=3", "q=2"} {
		if !strings.Contains(m[0][1], k) {
			t.Fatalf("first chunk control %q lacks %s", m[0][1], k)
		}
	}
	if strings.Contains(m[1][1], "a=T") {
		t.Fatal("continuation chunks carry only m and q")
	}

	wrapped := KittyTransmit(0x2a00000b, payload, 7, 3, true)
	if n := strings.Count(wrapped, "\x1bPtmux;"); n != 3 {
		t.Fatalf("tmux wraps = %d, want one per chunk", n)
	}
	// Unwrapping restores the plain escapes exactly.
	var un strings.Builder
	for _, part := range strings.Split(wrapped, "\x1bPtmux;")[1:] {
		inner := strings.TrimSuffix(part, "\x1b\\")
		un.WriteString(strings.ReplaceAll(inner, "\x1b\x1b", "\x1b"))
	}
	if un.String() != plain {
		t.Fatal("tmux passthrough must double every inner ESC and nothing else")
	}
	if got := KittyDelete(9, false); got != "\x1b_Ga=d,d=I,i=9,q=2\x1b\\" {
		t.Fatalf("delete = %q", got)
	}
	if got := KittyDelete(9, true); got != "\x1bPtmux;\x1b\x1b_Ga=d,d=I,i=9,q=2\x1b\x1b\\\x1b\\" {
		t.Fatalf("tmux delete = %q", got)
	}
}

func TestKittyPlaceholdersExactGrid(t *testing.T) {
	id := uint32(0x07<<24 | 0x2c)
	lines := KittyPlaceholders(id, 5, 3)
	if len(lines) != 3 {
		t.Fatalf("rows = %d", len(lines))
	}
	for y, l := range lines {
		if w := ansi.StringWidth(l); w != 5 {
			t.Fatalf("row %d width %d, want 5", y, w)
		}
		if !strings.HasPrefix(l, "\x1b[38;5;44m") || !strings.HasSuffix(l, "\x1b[39m") {
			t.Fatalf("row %d lacks the id color: %q", y, l)
		}
		rs := []rune(ansi.Strip(l))
		if len(rs) != 5*4 {
			t.Fatalf("row %d runes = %d", y, len(rs))
		}
		for x := 0; x < 5; x++ {
			cell := rs[x*4 : x*4+4]
			if cell[0] != Placeholder || cell[1] != diacritics[y] || cell[2] != diacritics[x] || cell[3] != diacritics[7] {
				t.Fatalf("cell (%d,%d) = %U", x, y, cell)
			}
		}
		if !IsImageLine(l) {
			t.Fatal("placeholder rows are image lines")
		}
	}
	if KittyPlaceholders(id, 0, 3) != nil || KittyPlaceholders(id, 3, 0) != nil {
		t.Fatal("empty boxes render nothing")
	}
	if got := KittyPlaceholders(id, 1000, 1); ansi.StringWidth(got[0]) != MaxCells {
		t.Fatal("columns cap at the diacritic table")
	}
}

func TestHalfBlockExactGridAndResets(t *testing.T) {
	img, err := Decode(testPNG(t, 40, 40))
	if err != nil {
		t.Fatal(err)
	}
	lines := HalfBlock(img, 12, 6, color.RGBA{})
	if len(lines) != 6 {
		t.Fatalf("rows = %d", len(lines))
	}
	for y, l := range lines {
		if w := ansi.StringWidth(l); w != 12 {
			t.Fatalf("row %d width %d", y, w)
		}
		if strings.Count(l, "▀") != 12 {
			t.Fatalf("row %d cells", y)
		}
		if !strings.HasPrefix(l, "\x1b[0m\x1b[38;2;") || !strings.HasSuffix(l, "▀\x1b[0m") {
			t.Fatalf("row %d must open with truecolor and end with a reset: %q", y, l[:min(40, len(l))])
		}
		if !strings.Contains(l, ";48;2;") {
			t.Fatal("background carries the lower pixel")
		}
		if !IsImageLine(l) {
			t.Fatal("half-block rows are image lines")
		}
	}
	// Kept: ordinary text and the mascot's own half-blocks are not image lines.
	for _, l := range []string{"hello", "\x1b[38;2;1;2;3;48;2;4;5;6m▀\x1b[0m", "\x1b[0m \x1b[49;38;2;1;1;1m▀"} {
		if IsImageLine(l) {
			t.Fatalf("%q is not an image line", l)
		}
	}
}

func TestFitKeepsAspect(t *testing.T) {
	for _, tc := range []struct{ w, h, mc, mr, c, r int }{
		{100, 100, 40, 10, 20, 10}, // square: twice as many cols as rows
		{200, 100, 40, 10, 40, 10},
		{400, 100, 40, 10, 40, 5},
		{100, 400, 40, 10, 5, 10},
		{1, 1000, 40, 10, 1, 10},
		{1000, 1, 40, 10, 40, 1},
	} {
		c, r := Fit(tc.w, tc.h, tc.mc, tc.mr)
		if c != tc.c || r != tc.r {
			t.Fatalf("Fit(%d,%d,%d,%d) = %d,%d want %d,%d", tc.w, tc.h, tc.mc, tc.mr, c, r, tc.c, tc.r)
		}
	}
}

// pngHeader forges a PNG whose IHDR claims w×h with no pixel data.
func pngHeader(w, h uint32) []byte {
	var b bytes.Buffer
	b.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = 8, 6
	binary.Write(&b, binary.BigEndian, uint32(13))
	chunk := append([]byte("IHDR"), ihdr...)
	b.Write(chunk)
	binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(chunk))
	return b.Bytes()
}

func TestDecodeSafetyRules(t *testing.T) {
	// Refused cleanly.
	refused := map[string][]byte{
		"empty":           nil,
		"over 10 MiB":     make([]byte, MaxBytes+1),
		"garbage":         []byte("not an image at all, just text"),
		"truncated png":   testPNG(t, 64, 64)[:80],
		"9000px wide":     pngHeader(9000, 10),
		"9000px tall":     pngHeader(10, 9000),
		"huge both sides": pngHeader(1<<30, 1<<30),
		"zero size":       pngHeader(0, 0),
	}
	for name, data := range refused {
		t.Run(name, func(t *testing.T) {
			img, err := Decode(data)
			if err == nil || img != nil {
				t.Fatal("must refuse")
			}
			if !errors.Is(err, ErrTooLarge) && !errors.Is(err, ErrInvalid) {
				t.Fatalf("err %v is neither ErrTooLarge nor ErrInvalid", err)
			}
		})
	}
	if _, err := Decode(pngHeader(9000, 10)); !errors.Is(err, ErrTooLarge) {
		t.Fatal("oversized dimensions report ErrTooLarge")
	}
	// Kept: every stdlib format at the limits' edge.
	nrgba := image.NewNRGBA(image.Rect(0, 0, 8, 4))
	var jb, gb bytes.Buffer
	_ = jpeg.Encode(&jb, nrgba, nil)
	_ = gif.Encode(&gb, nrgba, nil)
	for name, data := range map[string][]byte{"png": testPNG(t, 8, 4), "jpeg": jb.Bytes(), "gif": gb.Bytes(), "wide png": testPNG(t, MaxDimension, 1)} {
		img, err := Decode(data)
		if err != nil || img == nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestRendererHalfBlockCachesAndFallsBack(t *testing.T) {
	r := NewRenderer(Options{Protocol: ProtocolHalfBlock})
	loads := 0
	load := func() ([]byte, error) { loads++; return testPNG(t, 20, 10), nil }
	b, err := r.Render("k", load, 30, 6)
	if err != nil || b.Rows != 6 || b.Cols != 24 || len(b.Lines) != 6 {
		t.Fatalf("block %+v err %v", b, err)
	}
	if _, err := r.Render("k", load, 30, 6); err != nil || loads != 1 {
		t.Fatalf("cache hit must not reload (loads=%d)", loads)
	}
	if r.Drain() != "" {
		t.Fatal("half-blocks emit no out-of-band escapes")
	}
	if _, err := r.Render("bad", func() ([]byte, error) { return []byte("nope"), nil }, 30, 6); !errors.Is(err, ErrInvalid) {
		t.Fatalf("corrupt image err = %v", err)
	}
	if NewRenderer(Options{Protocol: ProtocolNone}) != nil {
		t.Fatal("ProtocolNone has no renderer")
	}
	var nilR *Renderer
	if _, err := nilR.Render("k", load, 10, 10); err == nil || nilR.Drain() != "" || nilR.Clear() != "" {
		t.Fatal("a nil renderer renders nothing")
	}
}

func TestRendererKittyLRUEvictsWithDeletes(t *testing.T) {
	r := NewRenderer(Options{Protocol: ProtocolKitty, CacheSize: 3})
	data := testPNG(t, 30, 30)
	load := func() ([]byte, error) { return data, nil }
	ids := map[string]string{}
	for _, k := range []string{"a", "b", "c"} {
		b, err := r.Render(k, load, 10, 5)
		if err != nil {
			t.Fatal(err)
		}
		ids[k] = idOf(t, b.Lines[0])
	}
	out := r.Drain()
	if strings.Count(out, "a=T") != 3 || strings.Contains(out, "a=d") {
		t.Fatalf("three uploads and no deletes, got %q", out[:min(80, len(out))])
	}
	// Touch a so b is the oldest; d evicts b.
	if _, err := r.Render("a", load, 10, 5); err != nil {
		t.Fatal(err)
	}
	if r.Drain() != "" {
		t.Fatal("a cached, transmitted image is not re-sent")
	}
	if _, err := r.Render("d", load, 10, 5); err != nil {
		t.Fatal(err)
	}
	out = r.Drain()
	if !strings.Contains(out, "a=d,d=I,i="+ids["b"]+",") {
		t.Fatalf("evicting b must delete its image, got %q", deletes(out))
	}
	if strings.Contains(out, "i="+ids["a"]+",q=2\x1b") || strings.Contains(out, "i="+ids["c"]+",q=2\x1b") {
		t.Fatal("only the evicted image is deleted")
	}
	if r.Len() != 3 {
		t.Fatalf("cache len %d, want cap 3", r.Len())
	}
	// Invalidate re-sends on the next render, once.
	r.Invalidate()
	_, _ = r.Render("a", load, 10, 5)
	_, _ = r.Render("a", load, 10, 5)
	if n := strings.Count(r.Drain(), "a=T"); n != 1 {
		t.Fatalf("re-transmit count %d, want 1", n)
	}
	// Clear deletes every live image.
	out = r.Clear()
	if strings.Count(out, "a=d") != 3 || r.Len() != 0 {
		t.Fatalf("clear deleted %d", strings.Count(out, "a=d"))
	}
}

func TestRendererFrameWindow(t *testing.T) {
	r := NewRenderer(Options{Protocol: ProtocolKitty})
	if _, err := r.Render("a", func() ([]byte, error) { return testPNG(t, 8, 8), nil }, 4, 2); err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(100, 0)
	if !strings.Contains(r.Frame(t0), "a=T") || !strings.Contains(r.Frame(t0.Add(100*time.Millisecond)), "a=T") {
		t.Fatal("uploads stay in frames within the window")
	}
	if r.Frame(t0.Add(time.Second)) != "" || r.Frame(t0.Add(2*time.Second)) != "" {
		t.Fatal("uploads drop out after the window")
	}
}

func TestJoinHorizontal(t *testing.T) {
	a := Block{Lines: []string{"aa", "aa"}, Cols: 2, Rows: 2}
	b := Block{Lines: []string{"bbb"}, Cols: 3, Rows: 1}
	got := JoinHorizontal([]Block{a, b}, 1, 10)
	if strings.Join(got, "|") != "aa bbb|aa" {
		t.Fatalf("got %q", got)
	}
	got = JoinHorizontal([]Block{a, b}, 1, 5)
	if strings.Join(got, "|") != "aa|aa|bbb" {
		t.Fatalf("wrap got %q", got)
	}
}

var idRE = regexp.MustCompile(`\x1b\[38;5;(\d+)m`)

func idOf(t *testing.T, line string) string {
	t.Helper()
	m := idRE.FindStringSubmatch(line)
	if m == nil {
		t.Fatal("no id color")
	}
	rs := []rune(ansi.Strip(line))
	high := -1
	for i, d := range diacritics {
		if d == rs[3] {
			high = i
		}
	}
	low, _ := strconv.Atoi(m[1])
	return strconv.FormatUint(uint64(high)<<24|uint64(low), 10)
}

func deletes(s string) []string {
	return regexp.MustCompile(`a=d[^\x1b]*`).FindAllString(s, -1)
}

// TestProbeRule: Probe reads dimensions from the header and refuses what
// Decode refuses (empty, over MaxBytes, over MaxDimension, not an image)
// without decoding pixels.
func TestProbeRule(t *testing.T) {
	var ok bytes.Buffer
	if err := png.Encode(&ok, image.NewGray(image.Rect(0, 0, 7, 3))); err != nil {
		t.Fatal(err)
	}
	if w, h, f, err := Probe(ok.Bytes()); err != nil || w != 7 || h != 3 || f != "png" {
		t.Fatalf("kept: got %d×%d %q %v", w, h, f, err)
	}
	var wide bytes.Buffer
	if err := png.Encode(&wide, image.NewGray(image.Rect(0, 0, MaxDimension+1, 1))); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		data []byte
		want error
	}{
		"empty":    {nil, ErrInvalid},
		"garbage":  {[]byte("not an image at all"), ErrInvalid},
		"too big":  {make([]byte, MaxBytes+1), ErrTooLarge},
		"too wide": {wide.Bytes(), ErrTooLarge},
	} {
		if _, _, _, err := Probe(tc.data); !errors.Is(err, tc.want) {
			t.Fatalf("%s: want %v, got %v", name, tc.want, err)
		}
	}
}
