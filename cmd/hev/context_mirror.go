package main

import (
	"context"
	"fmt"
	"os"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/storagemode"
)

// A workspace on Layer mirrors every archived dispatch context into its
// <namespace>-contexts collection, so hev context show/export and hev
// dispatch replay can fetch a digest the local archive lacks. Without a
// Layer key there is no mirror and only the local archive is read.
func init() {
	dispatch.NewContextMirror = openContextMirror
	dispatch.SetMirrorWarn(func(s string) { fmt.Fprintln(os.Stderr, "hev:", s) })
}

func openContextMirror() (dispatch.ContextMirror, error) {
	// Peek first: a host with no Layer intent never reads a secret.
	mode, err := storagemode.Resolve(storagemode.Options{ConfigKey: true, Peek: true})
	if err != nil {
		return nil, fmt.Errorf("context mirror: the Layer key is configured but unreadable")
	}
	if mode.Mode != storagemode.Layer {
		return nil, nil
	}
	t, err := openTarget("", nil)
	if err != nil {
		return nil, fmt.Errorf("context mirror: cannot open the Layer store")
	}
	if t.Layer == nil {
		return nil, nil
	}
	cl := *t.Layer
	cl.Timeout = dispatch.MirrorTimeout
	return layerContextMirror{&cl}, nil
}

type layerContextMirror struct{ c *layer.Client }

func (m layerContextMirror) PutContext(ctx context.Context, digest string, sealed []byte) error {
	return m.c.PutContextArchive(ctx, digest, sealed)
}

func (m layerContextMirror) GetContext(ctx context.Context, digest string) ([]byte, error) {
	b, err := m.c.GetContextArchive(ctx, digest)
	if err == nil && b == nil {
		return nil, dispatch.ErrContextNotFound
	}
	return b, err
}

func (m layerContextMirror) FindContexts(ctx context.Context, prefix string, limit int) ([]string, error) {
	return m.c.FindContextDigests(ctx, prefix, limit)
}
