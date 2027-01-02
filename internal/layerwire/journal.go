package layerwire

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/layerenv"
	sdk "github.com/hev/layer/clients/go"
)

// Journal is shared by peers and dispatch. A configured backend failure is
// returned to callers so an interrupted send cannot silently fork into files.
type Journal struct {
	Endpoint, Key, Namespace string
	Err                      error
}

func PeerJournal() *Journal {
	var cfg struct {
		Layer struct {
			Endpoint, Namespace string
			Key                 string `toml:"api_key"`
		}
		Peers struct{ Store, Namespace string }
	}
	_, err := toml.DecodeFile(layerenv.ConfigPath(), &cfg)
	if err != nil && !os.IsNotExist(err) {
		return &Journal{Err: err}
	}
	switch cfg.Peers.Store {
	case "file", "files":
		return nil
	case "", "layer":
	default:
		return &Journal{Err: fmt.Errorf("unknown peers store %q", cfg.Peers.Store)}
	}
	j := &Journal{Endpoint: cfg.Layer.Endpoint, Key: cfg.Layer.Key, Namespace: cfg.Layer.Namespace}
	if v := layerenv.Get("HEVLAYER_ENDPOINT"); v != "" {
		j.Endpoint = v
	}
	if v := layerenv.Get("HEVLAYER_NAMESPACE"); v != "" {
		j.Namespace = v
	}
	if v := layerenv.Get("HEVLAYER_API_KEY"); v != "" {
		j.Key = v
	}
	if j.Key == layerenv.PlaceholderKey {
		j.Key = ""
	}
	_, ref := layerenv.KeyRef()
	if cfg.Peers.Store == "" && j.Key == "" && ref == "" {
		return nil
	}
	if j.Endpoint == "" && (j.Key != "" || ref != "") {
		j.Endpoint = layerenv.HostedEndpoint
	}
	if j.Endpoint == "" {
		if cfg.Peers.Store == "" {
			return nil
		}
		j.Err = errors.New("peers store layer requires a Layer endpoint")
		return j
	}
	if j.Key == "" && ref != "" {
		j.Key, j.Err = layerenv.ReadKey()
	}
	if j.Namespace == "" {
		j.Namespace = "hev-traces"
	}
	j.Namespace += "-peers"
	if cfg.Peers.Namespace != "" {
		j.Namespace = cfg.Peers.Namespace
	}
	return j
}

type Document struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Host       string `json:"host"`
	Stream     string `json:"stream"`
	Payload    string `json:"payload"`
	PayloadSHA string `json:"payload_sha"`
	Created    int64  `json:"created"`
}

func NewDocument(kind, host, stream, key string, value any) (Document, error) {
	payload, err := json.Marshal(value)
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{kind, host, stream, key}, "\x00"))))
	return Document{id, kind, host, stream, string(payload), digest(payload), time.Now().UnixMilli()}, err
}

func (j *Journal) request(op string, body, out any) error {
	if j.Err != nil {
		return j.Err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return Request(ctx, nil, j.Endpoint, j.Key, "POST", Prefix+url.PathEscape(j.Namespace)+"/"+op, body, out, 0)
}

func digest(payload []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(payload))
}

func (j *Journal) Insert(d Document) (bool, error) {
	return j.upsert(d, []any{"id", "Eq", nil})
}

// UpsertLatest prevents delayed heartbeats from replacing newer inventory.
func (j *Journal) UpsertLatest(d Document) (bool, error) {
	return j.upsert(d, []any{"Or", []any{[]any{"id", "Eq", nil}, []any{"created", "Lte", d.Created}}})
}

func (j *Journal) upsert(d Document, condition []any) (bool, error) {
	schema := map[string]any{}
	for _, field := range []string{"kind", "host", "stream", "payload_sha"} {
		schema[field] = map[string]any{"type": "string", "filterable": true}
	}
	schema["payload"] = map[string]any{"type": "string", "filterable": false}
	schema["created"] = map[string]any{"type": "int", "filterable": true}
	return j.write(map[string]any{"schema": schema, "upsert_rows": []Document{d}, "upsert_condition": condition})
}

// Replace guards mutable notice leases against concurrent acknowledgements.
func (j *Journal) Replace(d Document, value any) (bool, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return false, err
	}
	return j.write(map[string]any{"patch_rows": []map[string]string{{"id": d.ID, "payload": string(payload), "payload_sha": digest(payload)}}, "patch_condition": []any{"payload_sha", "Eq", d.PayloadSHA}})
}

func (j *Journal) write(body any) (bool, error) {
	var result struct {
		Affected *int `json:"rows_affected"`
		Error    string
	}
	err := j.request("write", body, &result)
	if err != nil {
		return false, err
	}
	if result.Error != "" {
		return false, errors.New(result.Error)
	}
	if result.Affected == nil {
		return false, errors.New("Layer conditional write missing rows_affected")
	}
	return *result.Affected > 0, nil
}

// Empty host or stream selects all values for that field.
func (j *Journal) Documents(kind, host, stream string) ([]Document, error) {
	return j.query(kind, host, stream, nil)
}

// Recent limits inventory scans to the live heartbeat window.
func (j *Journal) Recent(kind, host, stream string, since time.Time) ([]Document, error) {
	return j.query(kind, host, stream, []any{"created", "Gt", since.UnixMilli()})
}

func (j *Journal) query(kind, host, stream string, extra []any) ([]Document, error) {
	filters := []any{[]any{"kind", "Eq", kind}}
	if extra != nil {
		filters = append(filters, extra)
	}
	if host != "" {
		filters = append(filters, []any{"host", "Eq", host})
	}
	if stream != "" {
		filters = append(filters, []any{"stream", "Eq", stream})
	}
	const limit = 1000
	body := map[string]any{"consistency": "strong", "limit": limit, "filters": []any{"And", filters}, "rank_by": []any{"id", "asc"}, "include": []string{"kind", "host", "stream", "payload", "payload_sha", "created"}}
	var docs []Document
	seen := map[string]bool{}
	cursor := ""
	for {
		var page struct {
			Rows       []Document
			Pagination struct {
				After   string
				HasMore bool `json:"has_more"`
			}
			Error string
		}
		err := j.request("query", body, &page)
		if err != nil {
			var failure *sdk.HevlayerError
			if len(docs) == 0 && errors.As(err, &failure) && failure.StatusCode == 404 {
				return nil, nil
			}
			return nil, err
		}
		if page.Error != "" {
			return nil, errors.New(page.Error)
		}
		for _, d := range page.Rows {
			if d.Kind != kind || host != "" && d.Host != host || stream != "" && d.Stream != stream || d.ID == "" {
				return nil, errors.New("invalid Layer journal row")
			}
			if !seen[d.ID] {
				docs = append(docs, d)
				seen[d.ID] = true
			}
		}
		after := page.Pagination.After
		if after == "" && page.Pagination.HasMore {
			return nil, errors.New("Layer journal missing pagination cursor")
		}
		if after == "" && len(page.Rows) < limit {
			return docs, nil
		}
		if len(page.Rows) == 0 || page.Rows[len(page.Rows)-1].ID <= cursor {
			return nil, errors.New("Layer journal pagination stalled")
		}
		cursor = page.Rows[len(page.Rows)-1].ID
		if after != "" {
			if body["after"] == after {
				return nil, errors.New("Layer journal cursor repeated")
			}
			body["after"] = after
		} else {
			delete(body, "after")
			body["filters"] = []any{"And", append(slices.Clone(filters), []any{"id", "Gt", cursor})}
		}
	}
}
