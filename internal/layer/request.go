package layer

import (
	"encoding/json"
	"fmt"
	"maps"

	"github.com/hev/kit/pkg/search"
)

// Request sends a native Layer wire request using the client's shared transport,
// authentication, timeout and error handling. Callers own the request schema.
func (c *Client) Request(method, path string, body, out any) error {
	return c.do(method, path, body, out)
}

// TextField is the declaration for a namespace's one searched text column on
// this client's store: full-text always, embedded where the store can. A
// caller that owns its own schema (an app namespace) declares its text column
// with it so it embeds the way the trace archive does.
func (c *Client) TextField() map[string]any { return c.textField() }

// SearchRows runs kit's hybrid retrieval over any namespace the client names,
// by the same route `hev traces search` takes on this store, and returns the
// rows as maps. Rows carry whatever relevance attribute the store reports
// ("$dist" or "$score"), and are in reciprocal rank order.
func (c *Client) SearchRows(query string, topK int, filter any, attrs []string) ([]map[string]any, error) {
	if topK <= 0 {
		topK = 10
	}
	route, err := c.Caps.SearchRoute()
	if err != nil {
		return nil, err
	}
	body, err := c.multiQueryBody(query, topK, filter, attrs)
	if route == RouteHybridText {
		body, err = c.hybridTextBody(query, topK, filter, attrs)
	}
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err := c.do("POST", "/layer/v0/namespaces/"+c.Namespace+"/query", body, &raw); err != nil {
		if isNamespaceMissing(err) {
			return nil, nil
		}
		return nil, err
	}
	return search.Rows[map[string]any](raw)
}

type pagination struct {
	After   string `json:"after"`
	HasMore bool   `json:"has_more"`
}

// queryPages follows opaque Layer page tokens without changing the original
// filters or retaining a cursor when a projection is retried.
func queryPages[T any](c *Client, namespace string, query map[string]any) ([]T, error) {
	body := maps.Clone(query)
	var rows []T
	for {
		var out struct {
			Rows       []T        `json:"rows"`
			Error      string     `json:"error"`
			Pagination pagination `json:"pagination"`
		}
		if err := c.do("POST", "/layer/v0/namespaces/"+namespace+"/query", body, &out); err != nil {
			return nil, err
		}
		if out.Error != "" {
			return nil, fmt.Errorf("layer query: %s", out.Error)
		}
		rows = append(rows, out.Rows...)
		if out.Pagination.After == "" && !out.Pagination.HasMore {
			return rows, nil
		}
		if out.Pagination.After == "" || body["after"] == out.Pagination.After || len(out.Rows) == 0 {
			return nil, fmt.Errorf("layer pagination did not advance")
		}
		body["after"] = out.Pagination.After
	}
}
