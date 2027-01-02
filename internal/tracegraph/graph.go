// Package tracegraph is an opt-in metadata bridge to Layer's named graphs.
// Layer owns reference validation, adjacency and traversal.
package tracegraph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const MaxManifestBytes = 128 << 10
const maxResponseBytes = 4 << 20

// ID keeps namespace and document identity separate.
type ID struct {
	Namespace string `json:"namespace"`
	ID        string `json:"id"`
}
type Ref struct {
	Namespace string `json:"namespace"`
	ID        string `json:"id"`
	Revision  string `json:"revision"`
}

func (r Ref) Identity() ID { return ID{r.Namespace, r.ID} }

// Record deliberately excludes transcripts, prompts, tools and arbitrary attributes.
type Record struct {
	Namespace       string    `json:"namespace"`
	ID              string    `json:"id"`
	Kind            string    `json:"kind"`
	SessionID       string    `json:"session_id"`
	TraceID         string    `json:"trace_id,omitempty"`
	RunID           string    `json:"run_id,omitempty"`
	SourceNamespace string    `json:"source_namespace"`
	SourceRevision  string    `json:"source_revision,omitempty"`
	Label           string    `json:"label,omitempty"`
	BoardID         int64     `json:"board_id,omitempty"`
	Attempts        []Attempt `json:"attempts,omitempty"`
}

func (r Record) Identity() ID { return ID{r.Namespace, r.ID} }
func (r Record) Citations() [][]string {
	c := [][]string{{"hev", "traces", "show", r.SessionID, "--namespace", r.SourceNamespace}}
	if r.BoardID > 0 {
		c = append(c, []string{"hev", "board", "show", fmt.Sprint(r.BoardID)})
	}
	for _, a := range r.Attempts {
		c = append(c, []string{"hev", "traces", "show", a.SessionID, "--namespace", r.SourceNamespace})
	}
	return c
}

type Link struct {
	ID         string `json:"id"`
	From       ID     `json:"from"`
	To         ID     `json:"to"`
	Kind       string `json:"kind"`
	Provenance []ID   `json:"provenance"`
}
type Manifest struct {
	Version       int      `json:"version"`
	Records       []Record `json:"records"`
	Links         []Link   `json:"links"`
	DeleteLinks   []string `json:"delete_links"`
	DeleteRecords []ID     `json:"delete_records"`
}

func ReadManifest(r io.Reader) (Manifest, error) {
	var m Manifest
	b, err := io.ReadAll(io.LimitReader(r, MaxManifestBytes+1))
	if err != nil {
		return m, err
	}
	if len(b) > MaxManifestBytes {
		return m, errors.New("manifest exceeds 128 KiB")
	}
	if err := uniqueManifestKeys(json.NewDecoder(bytes.NewReader(b)), 0); err != nil {
		return m, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&m); err != nil {
		return m, fmt.Errorf("manifest: %w", err)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return m, errors.New("manifest must contain one JSON object")
	}
	return m, nil
}

// Duplicate JSON keys can hide a graph field behind a later empty value.
// Reject them at every level before decoding manifests or local refresh sources.
func uniqueManifestKeys(d *json.Decoder, depth int) error {
	// The scan checks structure, not numeric range; typed decoding follows it.
	d.UseNumber()
	if depth > 32 {
		return errors.New("JSON nesting exceeds limit")
	}
	token, err := d.Token()
	if err != nil {
		return errors.New("invalid JSON")
	}
	delim, compound := token.(json.Delim)
	if !compound {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			// encoding/json uses Unicode simple folding, not lowercasing.
			name = strings.Map(func(r rune) rune {
				// Canonicalize the entire fold cycle to its smallest rune.
				for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
					if next < r {
						r = next
					}
				}
				return r
			}, name)
			if err != nil || !ok || seen[name] {
				return errors.New("invalid or duplicate JSON key")
			}
			seen[name] = true
			if err := uniqueManifestKeys(d, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := uniqueManifestKeys(d, depth+1); err != nil {
				return err
			}
		}
	default:
		return errors.New("invalid JSON delimiter")
	}
	if _, err := d.Token(); err != nil {
		return errors.New("invalid JSON")
	}
	return nil
}

var label = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func validID(s string) bool {
	return len(s) > 0 && len(s) <= 512 && !strings.HasPrefix(s, "-") && !strings.ContainsAny(s, "\x00\r\n\t")
}
func (m Manifest) Validate(members []string, max int) error {
	if m.Version != 1 {
		return errors.New("manifest version must be 1")
	}
	if max < 1 || max > 100 {
		return errors.New("max-records must be 1..100")
	}
	if len(m.Records) > max || len(m.Links) > max || len(m.DeleteLinks)+len(m.DeleteRecords) > max {
		return errors.New("manifest exceeds explicit record/link/deletion cap")
	}
	if len(m.Records)+len(m.Links)+len(m.DeleteLinks)+len(m.DeleteRecords) == 0 {
		return errors.New("manifest is empty")
	}
	member := map[string]bool{}
	for _, ns := range members {
		if !label.MatchString(ns) || member[ns] {
			return errors.New("members must be distinct namespace labels")
		}
		member[ns] = true
	}
	if len(member) == 0 || len(member) > 32 {
		return errors.New("members must contain 1..32 namespaces")
	}
	check := func(id ID) error {
		if !member[id.Namespace] || !validID(id.ID) {
			return errors.New("record/reference is invalid or outside explicit members")
		}
		return nil
	}
	records := map[ID]bool{}
	deleted := map[ID]bool{}
	links := map[string]bool{}
	for _, id := range m.DeleteRecords {
		if err := check(id); err != nil {
			return err
		}
		if deleted[id] {
			return errors.New("duplicate record deletion")
		}
		deleted[id] = true
	}
	for _, id := range m.DeleteLinks {
		if !label.MatchString(id) || links[id] {
			return errors.New("invalid/duplicate link deletion")
		}
		links[id] = true
	}
	for _, r := range m.Records {
		id := r.Identity()
		if err := check(id); err != nil {
			return err
		}
		if records[id] || deleted[id] {
			return errors.New("duplicate or deleted record in upserts")
		}
		records[id] = true
		if !label.MatchString(r.Kind) || !validID(r.SessionID) || !label.MatchString(r.SourceNamespace) || r.BoardID < 0 || len(r.Label) > 240 || strings.ContainsAny(r.Label, "\r\n\x00") || len(r.SourceRevision) > 512 || len(r.TraceID) > 512 || len(r.RunID) > 512 {
			return errors.New("invalid metadata or missing session/source provenance")
		}
		if r.Kind == "session" && r.ID != r.SessionID {
			return errors.New("session record must preserve original session ID")
		}
		if len(r.Attempts) > 100 || (len(r.Attempts) > 0 && (r.Kind != "order" || r.Attempts[0].SessionID != r.SessionID)) {
			return errors.New("attempts require an order's original first session and at most 100 entries")
		}
		for i, a := range r.Attempts {
			if a.Number != i+1 || !validID(a.SessionID) || len(a.TraceID) > 512 || len(a.SourceRevision) > 512 {
				return errors.New("attempts require sequential numbers and original session IDs")
			}
		}
	}
	for _, l := range m.Links {
		if !label.MatchString(l.ID) || links[l.ID] || !label.MatchString(l.Kind) {
			return errors.New("invalid/duplicate/deleted link ID or kind")
		}
		links[l.ID] = true
		if len(l.Provenance) < 1 || len(l.Provenance) > 8 {
			return errors.New("link requires 1..8 explicit provenance records")
		}
		for _, id := range append([]ID{l.From, l.To}, l.Provenance...) {
			if err := check(id); err != nil {
				return err
			}
			if deleted[id] {
				return errors.New("link cites explicitly deleted record")
			}
		}
	}
	return nil
}

type Limits struct {
	Depth  int `json:"depth"`
	Fanout int `json:"fanout"`
	Work   int `json:"work"`
	Output int `json:"output"`
}

func (l Limits) Validate() error {
	if l.Depth < 1 || l.Depth > 8 || l.Fanout < 1 || l.Fanout > 64 || l.Work < 1 || l.Work > 4096 || l.Output < 1 || l.Output > 256 {
		return errors.New("limits: depth 1..8, fanout 1..64, work 1..4096, output 1..256")
	}
	return nil
}

type CitedLink struct {
	ID         string `json:"id"`
	From       Ref    `json:"from"`
	To         Ref    `json:"to"`
	Kind       string `json:"kind"`
	Provenance []Ref  `json:"provenance"`
}
type Path struct {
	Vertices []Ref       `json:"vertices"`
	Links    []CitedLink `json:"links"`
}
type Document struct {
	Reference        Ref          `json:"reference"`
	Record           Record       `json:"metadata"`
	Citations        [][]string   `json:"citations"`
	SourceLinks      []SourceLink `json:"source_links,omitempty"`
	NavigationNotice string       `json:"navigation_notice,omitempty"`
}
type Result struct {
	Paths     []Path     `json:"paths"`
	Documents []Document `json:"documents"`
	Notice    string     `json:"notice"`
}
type Client struct {
	base, graph, key string
	http             *http.Client
}

func New(endpoint, workspace, graph, key string) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u == nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("endpoint must be an explicit HTTP(S) origin without credentials, path, query or fragment")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()))) {
		return nil, errors.New("endpoint requires HTTPS except on loopback")
	}
	if !label.MatchString(workspace) || !label.MatchString(graph) {
		return nil, errors.New("workspace and graph must be explicit labels")
	}
	return &Client{base: strings.TrimRight(endpoint, "/"), graph: "/v2/namespaces/" + url.PathEscape(workspace) + "/graphs/" + url.PathEscape(graph), key: key, http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (c *Client) call(ctx context.Context, method, path string, body, out any) error {
	var b []byte
	var err error
	if body != nil {
		b, err = json.Marshal(body)
		if err != nil {
			return err
		}
		if len(b) > MaxManifestBytes {
			return errors.New("request exceeds 128 KiB")
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(b))
	if err != nil {
		return errors.New("invalid graph request")
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("graph request: %w", ctx.Err())
		}
		return errors.New("graph transport failed")
	}
	defer res.Body.Close()
	// Never echo error bodies or URLs: a gateway may include private records or credentials.
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("Layer graph request %s returned HTTP %d", method, res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return errors.New("reading graph response failed")
	}
	if len(data) > maxResponseBytes {
		return errors.New("graph response exceeds 4 MiB")
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return errors.New("invalid graph response JSON")
		}
	}
	return nil
}
func (c *Client) resolve(ctx context.Context, id ID) (Ref, error) {
	var r Ref
	err := c.call(ctx, "POST", c.graph+"/references", id, &r)
	if err == nil && (r.Identity() != id || r.Revision == "") {
		err = errors.New("gateway returned invalid reference")
	}
	return r, err
}
func (c *Client) Sync(ctx context.Context, m Manifest, members []string, max int) error {
	if err := m.Validate(members, max); err != nil {
		return err
	}
	if err := c.call(ctx, "PUT", c.graph, map[string]any{"namespaces": members}, nil); err != nil {
		return err
	}
	for _, id := range m.DeleteLinks {
		if err := c.call(ctx, "DELETE", c.graph+"/links/"+url.PathEscape(id), nil, nil); err != nil {
			return err
		}
	}
	for _, id := range m.DeleteRecords {
		if err := c.call(ctx, "POST", "/v2/namespaces/"+url.PathEscape(id.Namespace), map[string]any{"deletes": []string{id.ID}}, nil); err != nil {
			return err
		}
	}
	for _, r := range m.Records {
		// Do not send the routing namespace as a document attribute.
		b, _ := json.Marshal(r)
		var attrs map[string]any
		_ = json.Unmarshal(b, &attrs)
		delete(attrs, "namespace")
		if err := c.call(ctx, "POST", "/v2/namespaces/"+url.PathEscape(r.Namespace), map[string]any{"upsert_rows": []any{attrs}}, nil); err != nil {
			return err
		}
	}
	refs := map[ID]Ref{}
	resolve := func(id ID) (Ref, error) {
		if r, ok := refs[id]; ok {
			return r, nil
		}
		r, err := c.resolve(ctx, id)
		if err == nil {
			refs[id] = r
		}
		return r, err
	}
	for _, l := range m.Links {
		from, err := resolve(l.From)
		if err != nil {
			return err
		}
		to, err := resolve(l.To)
		if err != nil {
			return err
		}
		p := make([]Ref, 0, len(l.Provenance))
		for _, id := range l.Provenance {
			r, err := resolve(id)
			if err != nil {
				return err
			}
			p = append(p, r)
		}
		body := CitedLink{From: from, To: to, Kind: l.Kind, Provenance: p}
		// The immutable link ID is carried by the route, not the GraphLink body.
		if err := c.call(ctx, "PUT", c.graph+"/links/"+url.PathEscape(l.ID), map[string]any{"from": body.From, "to": body.To, "kind": body.Kind, "provenance": body.Provenance}, nil); err != nil {
			return err
		}
	}
	return nil
}
func (c *Client) Related(ctx context.Context, seed ID, limits Limits) (Result, error) {
	result := Result{Paths: []Path{}, Documents: []Document{}, Notice: "Bounded directed caller assertions; inspect cited sources. Empty paths mean missing proof, not proof of absence."}
	if !label.MatchString(seed.Namespace) || !validID(seed.ID) {
		return result, errors.New("invalid seed namespace/session")
	}
	if err := limits.Validate(); err != nil {
		return result, err
	}
	var expansion struct {
		Paths []Path `json:"paths"`
	}
	if err := c.call(ctx, "POST", c.graph+"/expand", map[string]any{"seed_ids": []ID{seed}, "limits": limits}, &expansion); err != nil {
		return result, err
	}
	if expansion.Paths != nil {
		result.Paths = expansion.Paths
	}
	if len(result.Paths) > limits.Output {
		return result, errors.New("gateway exceeded requested output limit")
	}
	refs := map[Ref]bool{}
	for _, p := range result.Paths {
		if len(p.Links) > limits.Depth || len(p.Vertices) != len(p.Links)+1 {
			return result, errors.New("invalid gateway path bounds")
		}
		for _, r := range p.Vertices {
			refs[r] = true
		}
		for _, l := range p.Links {
			for _, r := range l.Provenance {
				refs[r] = true
			}
		}
	}
	ordered := make([]Ref, 0, len(refs))
	for r := range refs {
		ordered = append(ordered, r)
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		return a.Revision < b.Revision
	})
	if len(ordered) > 100 {
		ordered = ordered[:100]
		result.Notice += " Metadata enrichment capped at 100 documents; paths retain all citations."
	}
	for _, r := range ordered {
		if !label.MatchString(r.Namespace) || !validID(r.ID) || r.Revision == "" {
			return result, errors.New("invalid cited reference")
		}
		var doc struct {
			Attributes Record `json:"attributes"`
		}
		if err := c.call(ctx, "GET", "/v2/namespaces/"+url.PathEscape(r.Namespace)+"/documents/"+url.PathEscape(r.ID), nil, &doc); err != nil {
			return result, err
		}
		current, err := c.resolve(ctx, r.Identity())
		if err != nil {
			return result, err
		}
		if current != r {
			return result, errors.New("cited source changed during metadata read; query again")
		}
		rec := doc.Attributes
		rec.Namespace = r.Namespace
		rec.ID = r.ID
		// Only the documented whitelist leaves the client, never arbitrary source attributes.
		if (Manifest{Version: 1, Records: []Record{rec}}).Validate([]string{rec.Namespace}, 1) != nil {
			continue
		}
		result.Documents = append(result.Documents, Document{Reference: r, Record: rec, Citations: rec.Citations()})
	}
	return result, nil
}
