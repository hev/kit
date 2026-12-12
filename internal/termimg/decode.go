package termimg

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"  // register GIF
	_ "image/jpeg" // register JPEG
	_ "image/png"  // register PNG

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // register WebP
)

const (
	// MaxBytes is the largest encoded image accepted.
	MaxBytes = 10 << 20
	// MaxDimension bounds either side of a decoded image, checked from the
	// header before any pixel buffer is allocated.
	MaxDimension = 8192
)

var (
	// ErrTooLarge reports an image over MaxBytes or MaxDimension.
	ErrTooLarge = errors.New("image too large")
	// ErrInvalid reports bytes that are not a supported image.
	ErrInvalid = errors.New("not a supported image (png, jpeg, gif or webp)")
)

// Probe checks the byte size and reads the header's dimensions and format
// without allocating a pixel buffer. It enforces MaxBytes and MaxDimension.
func Probe(data []byte) (width, height int, format string, err error) {
	if len(data) == 0 {
		return 0, 0, "", fmt.Errorf("%w: empty", ErrInvalid)
	}
	if len(data) > MaxBytes {
		return 0, 0, "", fmt.Errorf("%w: %d bytes is over the %d MiB limit", ErrTooLarge, len(data), MaxBytes>>20)
	}
	cfg, format, err := decodeConfigSafe(data)
	if err != nil {
		return 0, 0, "", ErrInvalid
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, "", fmt.Errorf("%w: zero size", ErrInvalid)
	}
	if cfg.Width > MaxDimension || cfg.Height > MaxDimension {
		return 0, 0, "", fmt.Errorf("%w: %dx%d is over %dx%d", ErrTooLarge, cfg.Width, cfg.Height, MaxDimension, MaxDimension)
	}
	return cfg.Width, cfg.Height, format, nil
}

// Decode checks the size and header bounds, then decodes data.
func Decode(data []byte) (image.Image, error) {
	if _, _, _, err := Probe(data); err != nil {
		return nil, err
	}
	img, _, err := decodeSafe(data)
	if err != nil {
		return nil, ErrInvalid
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return nil, fmt.Errorf("%w: zero size", ErrInvalid)
	}
	if b.Dx() > MaxDimension || b.Dy() > MaxDimension {
		return nil, fmt.Errorf("%w: %dx%d is over %dx%d", ErrTooLarge, b.Dx(), b.Dy(), MaxDimension, MaxDimension)
	}
	return img, nil
}

// decodeConfigSafe turns a header-decoder panic on hostile input into an error.
func decodeConfigSafe(data []byte) (cfg image.Config, format string, err error) {
	defer func() {
		if r := recover(); r != nil {
			cfg, format, err = image.Config{}, "", ErrInvalid
		}
	}()
	return image.DecodeConfig(bytes.NewReader(data))
}

// decodeSafe turns a decoder panic on hostile input into an error.
func decodeSafe(data []byte) (img image.Image, format string, err error) {
	defer func() {
		if r := recover(); r != nil {
			img, format, err = nil, "", ErrInvalid
		}
	}()
	return image.Decode(bytes.NewReader(data))
}

// CellAspect is the assumed cell height to width ratio.
const CellAspect = 2.0

// Fit returns the largest cell box within (maxCols, maxRows) that keeps the
// aspect ratio of a w×h image, assuming cells twice as tall as wide.
func Fit(w, h, maxCols, maxRows int) (cols, rows int) {
	if w <= 0 || h <= 0 || maxCols <= 0 || maxRows <= 0 {
		return 0, 0
	}
	rows = maxRows
	cols = int(float64(rows)*CellAspect*float64(w)/float64(h) + 0.5)
	if cols > maxCols {
		cols = maxCols
		rows = int(float64(cols)*float64(h)/(CellAspect*float64(w)) + 0.5)
	}
	return max(1, cols), max(1, rows)
}

// Resize scales src to exactly w×h pixels.
func Resize(src image.Image, w, h int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	sb := src.Bounds()
	// A big reduction with Catmull-Rom costs a kernel per source pixel;
	// halve with an approximate pass first so previews stay fast.
	if sb.Dx() > 4*w && sb.Dy() > 4*h {
		mid := image.NewNRGBA(image.Rect(0, 0, 2*w, 2*h))
		draw.ApproxBiLinear.Scale(mid, mid.Bounds(), src, sb, draw.Src, nil)
		src, sb = mid, mid.Bounds()
	}
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, sb, draw.Src, nil)
	return dst
}

// flatten composites c over the background bg and returns opaque RGB.
func flatten(c color.NRGBA, bg color.RGBA) (r, g, b uint8) {
	if c.A == 255 {
		return c.R, c.G, c.B
	}
	a := uint32(c.A)
	mix := func(fg, back uint8) uint8 {
		return uint8((uint32(fg)*a + uint32(back)*(255-a) + 127) / 255)
	}
	return mix(c.R, bg.R), mix(c.G, bg.G), mix(c.B, bg.B)
}
