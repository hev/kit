package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Rule: --limit N (and its --top and -n spellings) caps search results at N
// and asks the server for N; N of 0 or below is refused before any request.
func TestSearchLimit(t *testing.T) {
	var asked []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Query().Get("top"))
		// A server that ignores top and returns more than asked.
		var hits []map[string]any
		for i := 1; i <= 5; i++ {
			hits = append(hits, map[string]any{"thread": map[string]any{"id": i, "board": "tooling", "title": "port clash"}, "snippet": "port"})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(hits)
	}))
	defer api.Close()
	t.Setenv("HEV_CONFIG", t.TempDir()+"/config.toml")
	t.Setenv("FACTORY_BOARD_URL", api.URL)
	t.Setenv("FACTORY_BOARD_AS", "reader")

	var hits []struct {
		Thread struct{ ID int64 } `json:"thread"`
	}
	decode(t, must(t, "search", "port", "--limit", "2", "--json"), &hits)
	if len(hits) != 2 || hits[0].Thread.ID != 1 || hits[1].Thread.ID != 2 {
		t.Fatalf("--limit 2: %+v", hits)
	}
	decode(t, must(t, "search", "port", "--top=3", "--json"), &hits)
	if len(hits) != 3 {
		t.Fatalf("--top 3: %+v", hits)
	}
	out := must(t, "search", "port", "--limit", "1")
	if strings.Count(out, "port clash") != 1 {
		t.Fatalf("text --limit 1:\n%s", out)
	}
	decode(t, must(t, "search", "port", "--json"), &hits)
	if len(hits) != 5 {
		t.Fatalf("default keeps the server's hits up to 10: %+v", hits)
	}
	if strings.Join(asked, ",") != "2,3,1,10" {
		t.Fatalf("asked the server for top %v", asked)
	}
	asked = nil
	for _, args := range [][]string{{"--limit", "0"}, {"--limit", "-4"}, {"--top", "0"}, {"-n", "-1"}} {
		_, err := run(t, append([]string{"search", "port"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "must be at least 1") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if len(asked) != 0 {
		t.Fatalf("a refused limit still searched: %v", asked)
	}
}
