package outboxrelay

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/hev/kit/internal/layerwire"

	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTP implements Layer's row/query wire for a dedicated projection namespace.
// Configuration is explicit; it does not consult environment or stored secrets.
// The namespace must not be shared with trace indexing or another destination.
type HTTP struct {
	Endpoint, Namespace, APIKey string
	Client                      *http.Client
}

type wireDocument struct {
	ID      string `json:"id"`
	Key     string `json:"idempotency_key"`
	Order   string `json:"order_id"`
	Payload string `json:"payload_json"`
	Text    string `json:"text"`
}

func (h HTTP) request(ctx context.Context, path string, body any, out any) error {
	if h.Endpoint == "" || h.Namespace == "" {
		return errors.New("explicit Layer endpoint and namespace required")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return layerwire.Request(ctx, h.Client, h.Endpoint, h.APIKey, http.MethodPost, layerwire.Prefix+url.PathEscape(h.Namespace)+path, body, out, 1<<20)
}
func (h HTTP) Put(ctx context.Context, d Document) error {
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Rows   int    `json:"rows_upserted"`
	}
	row := wireDocument{d.ID, d.Key, d.Order, string(d.Payload), string(d.Payload)}
	schema := map[string]any{}
	for _, name := range []string{"idempotency_key", "order_id", "payload_json", "text"} {
		schema[name] = map[string]any{"type": "string"}
	}
	// Text is searchable without asking Layer for transactions or batch guarantees.
	schema["text"] = map[string]any{"type": "string", "full_text_search": true}
	err := h.request(ctx, "/write", map[string]any{"upsert_rows": []wireDocument{row}, "schema": schema}, &out)
	if err != nil {
		return err
	}
	if out.Error != "" || out.Rows != 1 {
		return errors.New("Layer did not acknowledge one document")
	}
	return nil
}
func (h HTTP) Inspect(ctx context.Context, id string) (*Document, error) {
	var out struct {
		Rows  []wireDocument `json:"rows"`
		Error string         `json:"error"`
	}
	err := h.request(ctx, "/query", map[string]any{"filters": []any{"id", "Eq", id}, "rank_by": []any{"id", "asc"}, "limit": 1}, &out)
	if err != nil {
		return nil, err
	}
	if out.Error != "" {
		return nil, errors.New("Layer query failed")
	}
	if len(out.Rows) == 0 {
		return nil, nil
	}
	row := out.Rows[0]
	if row.ID != id || !json.Valid([]byte(row.Payload)) {
		return nil, ErrConflict
	}
	var value any
	dec := json.NewDecoder(strings.NewReader(row.Payload))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return &Document{ID: row.ID, Key: row.Key, Order: row.Order, Payload: canonical}, nil
}
