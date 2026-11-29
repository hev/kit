package layer

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// maxContextResponse bounds a contexts query response: one sealed snapshot
// (at most 16 MiB sealed, see dispatch.MaxContextArchiveBytes) and its
// JSON envelope.
const maxContextResponse = 24 << 20

// The contexts collection mirrors hev dispatch's content-addressed context
// archive in <namespace>-contexts: one row per bundle digest, id = digest,
// whose archive attribute is the sealed snapshot document. Rows are written
// once per digest and never change, so a replay on another machine can
// fetch a context by the digest its traces name.

// ContextsNamespace is the contexts collection beside a trace namespace.
func ContextsNamespace(namespace string) string { return namespace + "-contexts" }

func contextSchema() map[string]any {
	return map[string]any{
		"archive": map[string]any{"type": "string", "filterable": false},
	}
}

// PutContextArchive stores a sealed snapshot under its digest.
func (c *Client) PutContextArchive(ctx context.Context, digest string, sealed []byte) error {
	body := map[string]any{"upsert_rows": []map[string]any{{"id": digest, "archive": string(sealed)}}, "schema": contextSchema()}
	var out writeResponse
	if err := c.doContext(ctx, "POST", "/v2/namespaces/"+ContextsNamespace(c.Namespace), body, &out); err != nil {
		return err
	}
	if out.Status != "OK" && out.Error != "" {
		return fmt.Errorf("layer write: %s", out.Error)
	}
	return nil
}

// GetContextArchive returns the sealed snapshot with the digest, or nil
// when the collection has none.
func (c *Client) GetContextArchive(ctx context.Context, digest string) ([]byte, error) {
	body := map[string]any{"filters": []any{"id", "Eq", digest}, "top_k": 1, "include_attributes": []string{"archive"}}
	var out struct {
		Rows []struct {
			ID      string `json:"id"`
			Archive string `json:"archive"`
		} `json:"rows"`
		Error string `json:"error"`
	}
	if err := c.doContextBounded(ctx, "POST", "/v2/namespaces/"+ContextsNamespace(c.Namespace)+"/query", body, &out, maxContextResponse); err != nil {
		if missingNamespace(err) {
			return nil, nil
		}
		return nil, err
	}
	if out.Error != "" {
		return nil, fmt.Errorf("layer query: %s", out.Error)
	}
	for _, r := range out.Rows {
		if r.ID == digest {
			return []byte(r.Archive), nil
		}
	}
	return nil, nil
}

// FindContextDigests lists up to limit mirrored digests starting with the
// lowercase hex prefix.
func (c *Client) FindContextDigests(ctx context.Context, prefix string, limit int) ([]string, error) {
	// Hex digits sort below "g", so [prefix, prefix+"g") is the prefix range.
	body := map[string]any{
		"filters": []any{"And", []any{[]any{"id", "Gte", prefix}, []any{"id", "Lt", prefix + "g"}}},
		"rank_by": []any{"id", "asc"}, "top_k": limit, "include_attributes": []string{"id"},
	}
	var out struct {
		Rows []struct {
			ID string `json:"id"`
		} `json:"rows"`
		Error string `json:"error"`
	}
	if err := c.doContextBounded(ctx, "POST", "/v2/namespaces/"+ContextsNamespace(c.Namespace)+"/query", body, &out, 1<<20); err != nil {
		if missingNamespace(err) {
			return nil, nil
		}
		return nil, err
	}
	if out.Error != "" {
		return nil, fmt.Errorf("layer query: %s", out.Error)
	}
	var ids []string
	for _, r := range out.Rows {
		if strings.HasPrefix(r.ID, prefix) {
			ids = append(ids, r.ID)
		}
	}
	return ids, nil
}

// missingNamespace reports a query against a collection never written.
func missingNamespace(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Status == 404
}
