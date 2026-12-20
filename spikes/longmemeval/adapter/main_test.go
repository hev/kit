package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReplayRealStarterAndIsolation(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HEV_CONFIG", filepath.Join(root, "config.toml"))
	t.Setenv("HEV_GREP", "go")
	req := request{Question: "uniqueneedle", Sessions: []session{
		{Date: "2023-01-01T00:00:00Z", Messages: []message{{Role: "user", Content: "uniqueneedle first"}}},
		{Date: "2023-02-01T00:00:00Z", Messages: []message{{Role: "assistant", Content: "uniqueneedle second"}}},
	}}
	got, err := replay(req, filepath.Join(root, "one"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Sessions, []int{1, 0}) {
		t.Fatalf("ranked sessions: %+v", got)
	}
	// Inspect written rows: native chunking keeps roles and original date.
	files, err := filepath.Glob(filepath.Join(root, "one", "public-benchmark", "chunks", "*", "*.jsonl"))
	if err != nil || len(files) != 2 {
		t.Fatalf("files %v: %v", files, err)
	}
	joined := ""
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		joined += string(b)
	}
	for _, s := range []string{`"role":"user"`, `"role":"assistant"`, `2023-02-01T00:00:00Z`} {
		if !strings.Contains(joined, s) {
			t.Fatalf("missing preserved %s", s)
		}
	}
	req.Sessions = req.Sessions[:1]
	req.Sessions[0].Messages[0].Content = "unrelated"
	got, err = replay(req, filepath.Join(root, "two"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Sessions) != 0 {
		t.Fatalf("history crossed store boundary: %+v", got)
	}
}

func TestStrictLeakageBoundary(t *testing.T) {
	for _, input := range []string{
		`{"question":"x","sessions":[],"answer":"SECRET"}`,
		`{"question":"x","sessions":[{"date":"2023-01-01T00:00:00Z","messages":[{"role":"user","content":"x","has_answer":true}]}]}`,
		`{"question":"x","sessions":[],"answer_session_ids":["gold"]}`,
		`{"question":"x","sessions":[]} {}`,
	} {
		var out bytes.Buffer
		if err := run(strings.NewReader(input), &out); err == nil {
			t.Fatalf("accepted labels/trailing input: %s", input)
		}
	}
}

func TestPolicyAndRun(t *testing.T) {
	if got := phrasings("Where did I buy apples oranges bananas grapes mangoes pears peaches lemons limes?"); !reflect.DeepEqual(got, []string{"buy", "apple", "orange", "banana", "grape", "mangoe", "pear", "peache"}) {
		t.Fatalf("policy changed: %v", got)
	}
	req := request{Question: "needle", Sessions: []session{{Date: "2023-01-01T00:00:00Z", Messages: []message{{Role: "user", Content: strings.Repeat("needle ", 600)}}}}}
	b, _ := json.Marshal(req)
	var out bytes.Buffer
	if err := run(bytes.NewReader(b), &out); err != nil {
		t.Fatal(err)
	}
	var got result
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Chunks < 2 || len(got.Sessions) != 1 {
		t.Fatalf("chunking/dedup failed: %+v", got)
	}
	req.Sessions[0].Date = "invalid"
	if _, err := replay(req, t.TempDir()); err == nil {
		t.Fatal("accepted invalid date")
	}
	req.Sessions[0].Date = "2023-01-01T00:00:00Z"
	req.Sessions[0].Messages[0].Role = "system"
	if _, err := replay(req, t.TempDir()); err == nil {
		t.Fatal("accepted role")
	}
}
