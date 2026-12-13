package dashboard

import (
	"context"
	"errors"

	"github.com/hev/kit/internal/blob"
)

// ImageReader must be bound to the authenticated caller's scope. It must
// enforce access on each lookup and bound the read to MaxImageBytes.
type ImageReader = func(context.Context, string) ([]byte, error)
type ImageMeta = blob.Meta

const MaxImageBytes = blob.DefaultMaxBytes

// InspectTraceImage applies the same raster allowlist and cap as capture.
func InspectTraceImage(data []byte) (ImageMeta, error) {
	m, err := blob.New("", MaxImageBytes).Check(data)
	if err != nil {
		return ImageMeta{}, errors.New("invalid trace image")
	}
	return m, nil
}
