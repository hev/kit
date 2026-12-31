package search

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestBodyOneLegPairPerPhrasing(t *testing.T) {
	body, err := Query{Phrasings: []string{"port collides", " ", "5432"}, TopK: 5,
		Filter: []any{"board", "Eq", "tooling"}, Attrs: []string{"text"}}.Body()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(body)
	want := `{"queries":[` +
		`{"filters":["board","Eq","tooling"],"include":["text"],"limit":5,"rank_by":["text","ANN",["Embed","port collides"]]},` +
		`{"filters":["board","Eq","tooling"],"include":["text"],"limit":5,"rank_by":["text","BM25","port collides"]},` +
		`{"filters":["board","Eq","tooling"],"include":["text"],"limit":5,"rank_by":["text","ANN",["Embed","5432"]]},` +
		`{"filters":["board","Eq","tooling"],"include":["text"],"limit":5,"rank_by":["text","BM25","5432"]}` +
		`]}`
	if string(raw) != want {
		t.Fatalf("body\n got %s\nwant %s", raw, want)
	}
}

func TestPhrasingLimits(t *testing.T) {
	if _, err := (Query{}).Body(); err == nil {
		t.Fatal("no phrasings accepted")
	}
	if _, err := (Query{Phrasings: strings.Split("a b c d e f g h i", " ")}).Body(); err == nil {
		t.Fatal("nine phrasings accepted")
	}
	if _, err := (Query{Phrasings: []string{"a", "b"}}).HybridTextBody(nil); err == nil {
		t.Fatal("HybridText took two phrasings")
	}
	if _, err := (Query{Phrasings: []string{"a", "b"}}).AutoBody(nil); err == nil {
		t.Fatal("Auto took two phrasings")
	}
}

// Auto hands the gateway the phrasing and an inline Embed; which legs run,
// and the fusing, are the gateway's.
func TestAutoBodyCarriesTheEmbed(t *testing.T) {
	body, err := Query{Phrasings: []string{"port collides"}, TopK: 5, Attrs: []string{"text"}}.AutoBody(map[string]any{"fuzziness": 0})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(body)
	if want := `{"include":["text"],"limit":5,"rank_by":["text","Auto","port collides",{"fuzziness":0,"vector":["Embed","port collides"]}]}`; string(raw) != want {
		t.Fatalf("body\n got %s\nwant %s", raw, want)
	}
}

func TestRowsBothEnvelopes(t *testing.T) {
	type row struct {
		ID string `json:"id"`
	}
	for _, raw := range []string{`{"results":[{"rows":[{"id":"a"}]}]}`, `{"rows":[{"id":"a"}]}`} {
		rows, err := Rows[row]([]byte(raw))
		if err != nil || len(rows) != 1 || rows[0].ID != "a" {
			t.Fatalf("%s: %v %v", raw, rows, err)
		}
	}
	fused, err := Rows[row]([]byte(`{"results":[{"rows":[{"id":"a"},{"id":"b"}]},{"rows":[{"id":"c"},{"id":"b"}]}]}`))
	if err != nil || len(fused) != 3 || fused[0].ID != "b" || fused[1].ID != "a" || fused[2].ID != "c" {
		t.Fatalf("multi-query fusion: %v %v", fused, err)
	}
	if _, err := Rows[row]([]byte(`{"error":"nope"}`)); err == nil {
		t.Fatal("error envelope read as rows")
	}
}

func TestSince(t *testing.T) {
	for in, want := range map[string]time.Duration{"7d": 168 * time.Hour, "2w": 336 * time.Hour, "36h": 36 * time.Hour} {
		if got, err := ParseSince(in); err != nil || got != want {
			t.Errorf("ParseSince(%q) = %v %v", in, got, err)
		}
	}
	if _, err := ParseSince("soon"); err == nil {
		t.Error("ParseSince(soon) accepted")
	}
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	f, _ := Since("ts", "1d", time.RFC3339, now)
	if got, _ := json.Marshal(f); string(got) != `["ts","Gte","2026-09-25T12:00:00Z"]` {
		t.Errorf("Since = %s", got)
	}
	if And() != nil || And(nil, "x") != "x" {
		t.Error("And")
	}
}

func TestQueryWindow(t *testing.T) {
	q := Query{Phrasings: []string{"example"}, TopK: 1001}
	body, err := q.Body()
	if err != nil {
		t.Fatal(err)
	}
	for _, leg := range body["queries"].([]map[string]any) {
		if leg["limit"] != 1000 {
			t.Fatal(leg)
		}
	}
	for _, build := range []func(map[string]any) (map[string]any, error){q.HybridTextBody, q.AutoBody} {
		body, err := build(nil)
		if err != nil || body["limit"] != 1000 {
			t.Fatal(body, err)
		}
	}
}
