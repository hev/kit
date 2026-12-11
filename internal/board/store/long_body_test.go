package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/hev/kit/internal/board/layer"
)

// The backend refuses all filterable strings over 4096 bytes and refuses
// changing an existing schema. Both fresh and legacy namespaces must work.
func TestLongBodiesSurviveFilterableLimit(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint("legacy=", legacy), func(t *testing.T) {
			rows := map[string]layer.Row{}
			schema := map[string]map[string]any{}
			if legacy {
				schema["body"] = map[string]any{"type": "string"}
				rows["t:1"] = layer.Row{"id": "t:1", "thread_id": float64(1), "n": float64(1), "kind": "thread", "title": "old", "body": "legacy body", "text": "old\n\nlegacy body"}
			}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in map[string]any
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
					http.Error(w, "bad request", 400)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/query") {
					out := []layer.Row{}
					f, _ := in["filters"].([]any)
					for _, row := range rows {
						if len(f) == 3 && fmt.Sprint(row[f[0].(string)]) == fmt.Sprint(f[2]) {
							out = append(out, row)
						}
					}
					rank, _ := in["rank_by"].([]any)
					if len(rank) == 2 {
						key := rank[0].(string)
						sort.Slice(out, func(i, j int) bool {
							if rank[1] == "desc" {
								return num(out[i], key) > num(out[j], key)
							}
							return num(out[i], key) < num(out[j], key)
						})
					}
					if k, ok := in["top_k"].(float64); ok && len(out) > int(k) {
						out = out[:int(k)]
					}
					json.NewEncoder(w).Encode(map[string]any{"rows": out})
					return
				}
				if defs, ok := in["schema"].(map[string]any); ok {
					for k, v := range defs {
						d := v.(map[string]any)
						if old, ok := schema[k]; ok && fmt.Sprint(old) != fmt.Sprint(d) {
							t.Errorf("schema changed for %s", k)
							http.Error(w, "immutable schema", 400)
							return
						}
						schema[k] = d
					}
				}
				for _, op := range []string{"upsert_rows", "patch_rows"} {
					batch, _ := in[op].([]any)
					for _, v := range batch {
						row := v.(map[string]any)
						for k, v := range row {
							if s, ok := v.(string); ok && len(s) > 4096 && schema[k]["filterable"] != false {
								t.Errorf("oversized filterable %s", k)
								http.Error(w, "filterable cap", 400)
								return
							}
						}
						id := row["id"].(string)
						if op == "patch_rows" {
							for k, v := range row {
								rows[id][k] = v
							}
						} else {
							rows[id] = row
						}
					}
				}
				json.NewEncoder(w).Encode(map[string]any{"status": "OK"})
			}))
			defer api.Close()
			st := New(layer.New(api.URL, "test", "test", ""))
			ctx := context.Background()
			title := "A title\n\nwith separators"
			body := strings.Repeat("body ☃\n", 2400) + "end"
			th, err := st.CreateThread(ctx, NewThread{Board: "tooling", Title: title, Body: body, Poster: Poster{Author: "test"}})
			if err != nil {
				t.Fatal(err)
			}
			if th.Title != title || th.Body() != body {
				t.Fatal("thread did not round trip exactly")
			}
			reply, err := st.Reply(ctx, NewPost{ThreadID: th.ID, Body: body, Poster: Poster{Author: "test"}})
			if err != nil || reply.Body != body {
				t.Fatalf("reply: %v", err)
			}
			posts, err := st.Posts(ctx, th.ID)
			if err != nil || len(posts) != 2 || posts[0].Body != body || posts[1].Body != body {
				t.Fatalf("posts: %v", err)
			}
			if legacy {
				old, err := st.Thread(ctx, 1)
				if err != nil || old.Body() != "legacy body" || old.Title != "old" {
					t.Fatalf("legacy: %v", err)
				}
			}
			for _, in := range []NewThread{{Board: "tooling", Body: "b", Poster: Poster{Author: "a"}}, {Board: "tooling", Title: "t", Poster: Poster{Author: "a"}}, {Board: "../bad", Title: "t", Body: "b", Poster: Poster{Author: "a"}}} {
				if _, err := st.CreateThread(ctx, in); err == nil {
					t.Fatal("invalid thread accepted")
				}
			}
			if _, err := st.Reply(ctx, NewPost{ThreadID: th.ID, Poster: Poster{Author: "test"}}); err == nil {
				t.Fatal("empty reply accepted")
			}
			if err := st.SetLocked(ctx, th.ID, true); err != nil {
				t.Fatal(err)
			}
			if _, err := st.Reply(ctx, NewPost{ThreadID: th.ID, Body: body, Poster: Poster{Author: "test"}}); err == nil {
				t.Fatal("locked reply accepted")
			}
		})
	}
}
