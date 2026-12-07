package termimg

import (
	"bytes"
	"container/list"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"strings"
	"sync"
	"time"
)

// DefaultCacheSize bounds the rendered images (and live Kitty image IDs)
// a Renderer keeps.
const DefaultCacheSize = 32

// Kitty uploads are scaled to about this many pixels per cell, and never
// past maxKittyPixels on a side, to stay crisp without huge payloads.
const (
	kittyCellW     = 12
	kittyCellH     = 24
	maxKittyPixels = 1024
)

// pendingWindow is how long a queued escape stays in Frame output. A frame
// renderer that coalesces several views between flushes still writes it.
const pendingWindow = 500 * time.Millisecond

// Options configures a Renderer.
type Options struct {
	Protocol Protocol
	// Tmux wraps Kitty escapes in DCS passthrough.
	Tmux bool
	// Background is what transparent pixels flatten onto in half-blocks.
	Background color.RGBA
	// CacheSize caps cached renders; DefaultCacheSize when zero.
	CacheSize int
}

// Block is one rendered image: exactly Rows lines of Cols cells each.
type Block struct {
	Lines []string
	Cols  int
	Rows  int
}

type cacheEntry struct {
	key         string
	block       Block
	err         error
	id          uint32
	payload     string
	transmitted bool
}

type pendingSeq struct {
	seq   string
	first time.Time
}

// Renderer turns image bytes into Blocks and tracks Kitty uploads. It is
// safe for concurrent use.
type Renderer struct {
	mu      sync.Mutex
	opts    Options
	lru     *list.List
	entries map[string]*list.Element
	ids     map[uint32]bool
	pending []pendingSeq
	rng     *rand.Rand
}

// NewRenderer returns a Renderer, or nil for ProtocolNone.
func NewRenderer(opts Options) *Renderer {
	if opts.Protocol == ProtocolNone {
		return nil
	}
	if opts.CacheSize <= 0 {
		opts.CacheSize = DefaultCacheSize
	}
	if opts.Background == (color.RGBA{}) {
		opts.Background = color.RGBA{0x11, 0x11, 0x11, 0xff}
	}
	return &Renderer{
		opts:    opts,
		lru:     list.New(),
		entries: map[string]*list.Element{},
		ids:     map[uint32]bool{},
		rng:     rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), rand.Uint64())),
	}
}

// Protocol reports the renderer's protocol (ProtocolNone for nil).
func (r *Renderer) Protocol() Protocol {
	if r == nil {
		return ProtocolNone
	}
	return r.opts.Protocol
}

// Render returns the block for the image named key, fit inside
// maxCols×maxRows cells. load is called only on a cache miss. For Kitty,
// a block whose image is not on the terminal yet queues its upload.
func (r *Renderer) Render(key string, load func() ([]byte, error), maxCols, maxRows int) (Block, error) {
	if r == nil {
		return Block{}, errors.New("image rendering is off")
	}
	maxCols, maxRows = min(maxCols, MaxCells), min(maxRows, MaxCells)
	if maxCols <= 0 || maxRows <= 0 {
		return Block{}, errors.New("no room for an image")
	}
	ck := fmt.Sprintf("%s|%dx%d", key, maxCols, maxRows)
	r.mu.Lock()
	if el, ok := r.entries[ck]; ok {
		r.lru.MoveToFront(el)
		e := el.Value.(*cacheEntry)
		if e.err == nil && e.id != 0 && !e.transmitted {
			r.queue(KittyTransmit(e.id, e.payload, e.block.Cols, e.block.Rows, r.opts.Tmux))
			e.transmitted = true
		}
		block, err := e.block, e.err
		r.mu.Unlock()
		return block, err
	}
	r.mu.Unlock()

	// Decode and scale outside the lock.
	e := &cacheEntry{key: ck}
	var img image.Image
	data, err := load()
	if err == nil {
		img, err = Decode(data)
	}
	if err != nil {
		e.err = err
	} else {
		b := img.Bounds()
		cols, rows := Fit(b.Dx(), b.Dy(), maxCols, maxRows)
		switch r.opts.Protocol {
		case ProtocolKitty:
			e.payload, e.err = kittyPayload(img, cols, rows)
			e.block = Block{Cols: cols, Rows: rows}
		default:
			e.block = Block{Lines: HalfBlock(img, cols, rows, r.opts.Background), Cols: cols, Rows: rows}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if el, ok := r.entries[ck]; ok { // another caller won the race
		r.lru.MoveToFront(el)
		got := el.Value.(*cacheEntry)
		return got.block, got.err
	}
	if e.err == nil && r.opts.Protocol == ProtocolKitty {
		e.id = r.newID()
		e.block.Lines = KittyPlaceholders(e.id, e.block.Cols, e.block.Rows)
		r.queue(KittyTransmit(e.id, e.payload, e.block.Cols, e.block.Rows, r.opts.Tmux))
		e.transmitted = true
	}
	r.entries[ck] = r.lru.PushFront(e)
	for r.lru.Len() > r.opts.CacheSize {
		r.evict(r.lru.Back())
	}
	return e.block, e.err
}

func kittyPayload(img image.Image, cols, rows int) (string, error) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	tw, th := min(cols*kittyCellW, maxKittyPixels), min(rows*kittyCellH, maxKittyPixels)
	scale := min(1, float64(tw)/float64(w), float64(th)/float64(h))
	pw, ph := max(1, int(float64(w)*scale+0.5)), max(1, int(float64(h)*scale+0.5))
	var src image.Image = img
	if pw != w || ph != h {
		src = Resize(img, pw, ph)
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, src); err != nil {
		return "", fmt.Errorf("encode preview: %w", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// newID picks an unused image ID: a random low byte (the placeholder
// foreground) and a random high byte (the third diacritic), so several
// programs sharing one terminal rarely collide. Caller holds r.mu.
func (r *Renderer) newID() uint32 {
	for {
		id := uint32(1+r.rng.IntN(255))<<24 | uint32(1+r.rng.IntN(255))
		if !r.ids[id] {
			r.ids[id] = true
			return id
		}
	}
}

// evict drops el and queues a Kitty delete for its image. Caller holds r.mu.
func (r *Renderer) evict(el *list.Element) {
	e := el.Value.(*cacheEntry)
	r.lru.Remove(el)
	delete(r.entries, e.key)
	if e.id != 0 {
		delete(r.ids, e.id)
		r.queue(KittyDelete(e.id, r.opts.Tmux))
	}
}

func (r *Renderer) queue(seq string) {
	r.pending = append(r.pending, pendingSeq{seq: seq})
}

// Drain returns every queued escape (uploads and deletes) and clears the
// queue. Use it when writing straight to a terminal, before the lines.
func (r *Renderer) Drain() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, p := range r.pending {
		b.WriteString(p.seq)
	}
	r.pending = nil
	return b.String()
}

// Frame returns the queued escapes to embed in a frame rendered at now.
// Each escape stays in frames for a short window after it first appears,
// so a renderer that keeps only the latest of several frames still writes
// it, then it drops out.
func (r *Renderer) Frame(now time.Time) string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	kept := r.pending[:0]
	for _, p := range r.pending {
		if p.first.IsZero() {
			p.first = now
		}
		if now.Sub(p.first) > pendingWindow {
			continue
		}
		b.WriteString(p.seq)
		kept = append(kept, p)
	}
	r.pending = kept
	return b.String()
}

// Invalidate marks every Kitty image as not on the terminal, so the next
// Render of each uploads it again (after a tmux reattach, focus change or
// resize).
func (r *Renderer) Invalidate() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for el := r.lru.Front(); el != nil; el = el.Next() {
		e := el.Value.(*cacheEntry)
		if e.id != 0 {
			e.transmitted = false
		}
	}
}

// Clear empties the cache and returns the deletes for every live Kitty
// image, plus anything still queued, for teardown.
func (r *Renderer) Clear() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	for r.lru.Len() > 0 {
		r.evict(r.lru.Back())
	}
	r.mu.Unlock()
	return r.Drain()
}

// Len reports how many renders are cached.
func (r *Renderer) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lru.Len()
}

// JoinHorizontal lays blocks side by side with gap spaces between them,
// wrapping to a new band when the next block would pass maxWidth. Shorter
// blocks are padded with blank lines so every band is rectangular.
func JoinHorizontal(blocks []Block, gap, maxWidth int) []string {
	var out []string
	var band []Block
	width := 0
	flush := func() {
		if len(band) == 0 {
			return
		}
		h := 0
		for _, b := range band {
			h = max(h, b.Rows)
		}
		for y := 0; y < h; y++ {
			var line strings.Builder
			for i, b := range band {
				if i > 0 {
					line.WriteString(strings.Repeat(" ", gap))
				}
				if y < len(b.Lines) {
					line.WriteString(b.Lines[y])
				} else if i < len(band)-1 {
					line.WriteString(strings.Repeat(" ", b.Cols))
				}
			}
			out = append(out, strings.TrimRight(line.String(), " "))
		}
		band, width = nil, 0
	}
	for _, b := range blocks {
		if len(b.Lines) == 0 {
			continue
		}
		need := b.Cols
		if len(band) > 0 {
			need += gap
		}
		if len(band) > 0 && width+need > maxWidth {
			flush()
			need = b.Cols
		}
		band = append(band, b)
		width += need
	}
	flush()
	return out
}
