// Command adapter replays one sanitized public history through Starter search.
// It deliberately has no config loader, hosted client, or dataset-label fields.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/hev/kit/internal/filearchive"
	"github.com/hev/kit/internal/grep"
	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/trace"
)

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type session struct {
	Date     string    `json:"date"`
	Messages []message `json:"messages"`
}
type request struct {
	Question string    `json:"question"`
	Sessions []session `json:"sessions"`
}
type result struct {
	Sessions       []int    `json:"sessions"`
	Phrasings      []string `json:"phrasings"`
	Chunks         int      `json:"chunks"`
	MatchingChunks int      `json:"matching_chunks"`
	ReplayMS       float64  `json:"replay_ms"`
	SearchMS       float64  `json:"search_ms"`
	Engine         string   `json:"engine"`
}

// First eight normalized question terms, each an OR phrasing. No history,
// question category, date, labels or scoring feedback informs this policy.
func phrasings(question string) []string {
	terms := grep.Terms(question)
	if len(terms) > layer.MaxPhrasings {
		terms = terms[:layer.MaxPhrasings]
	}
	return terms
}

func replay(req request, root string) (result, error) {
	out := result{Sessions: []int{}, Phrasings: phrasings(req.Question)}
	if req.Question == "" || len(req.Sessions) == 0 {
		return out, fmt.Errorf("question and history required")
	}
	store, err := filearchive.Open(root, "public-benchmark")
	if err != nil {
		return out, err
	}
	started := time.Now()
	ids := map[string]int{}
	var rows []layer.Row
	for i, s := range req.Sessions {
		if _, err := time.Parse(time.RFC3339, s.Date); err != nil {
			return out, fmt.Errorf("session %d date: %w", i, err)
		}
		id := fmt.Sprintf("session-%06d", i)
		ids[id] = i
		for j, m := range s.Messages {
			if m.Role != "user" && m.Role != "assistant" {
				return out, fmt.Errorf("invalid role %q", m.Role)
			}
			turn := trace.Turn{SessionID: id, TurnUUID: fmt.Sprintf("turn-%06d", j), Seq: int64(j), TS: s.Date, Role: m.Role, Harness: "longmemeval", Blocks: []trace.Block{{Type: "text", Text: m.Content}}}
			for _, c := range trace.Chunks(turn) {
				rows = append(rows, layer.RowOf(c))
			}
		}
	}
	if _, err := store.Write(rows); err != nil {
		return out, err
	}
	out.Chunks = len(rows)
	out.ReplayMS = float64(time.Since(started).Microseconds()) / 1000
	started = time.Now()
	// Fetch all possible chunks so repeated passages cannot crowd out another
	// session. Preserve Starter's score/recency/id order; do not rerank.
	hits, err := store.SearchPhrasings(out.Phrasings, len(rows)+1, nil)
	if err != nil {
		return out, err
	}
	seen := map[int]bool{}
	for _, h := range hits {
		idx, ok := ids[h.SessionID]
		if !ok {
			return out, fmt.Errorf("foreign session in result")
		}
		if !seen[idx] && len(out.Sessions) < 10 {
			out.Sessions = append(out.Sessions, idx)
			seen[idx] = true
		}
	}
	out.MatchingChunks = len(hits)
	out.SearchMS = float64(time.Since(started).Microseconds()) / 1000
	out.Engine = store.SearchCaps().Engine
	return out, nil
}

func run(in io.Reader, out io.Writer) error {
	var req request
	dec := json.NewDecoder(io.LimitReader(in, 32<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("trailing input")
	}
	root, err := os.MkdirTemp("", "kit-longmemeval-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	// Any capture config/salt path remains inside this process's own store.
	if err := os.Setenv("HEV_CONFIG", filepath.Join(root, "config.toml")); err != nil {
		return err
	}
	res, err := replay(req, root)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(res)
}
func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
