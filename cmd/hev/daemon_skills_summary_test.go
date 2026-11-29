package main

import (
	"bytes"
	"strings"
	"testing"
)

// Rule: a fresh machine gets one skills line, an intact one gets one line,
// a partly broken one lists only what is wrong, and verbose lists all.
func TestWriteSkillsSummary(t *testing.T) {
	mk := func(states ...string) []skillState {
		var out []skillState
		for i, s := range states {
			out = append(out, skillState{Harness: "claude", Name: "hev-" + string(rune('a'+i)), State: s})
		}
		return out
	}
	render := func(st []skillState, verbose bool) string {
		var b bytes.Buffer
		writeSkillsSummary(&b, st, verbose)
		return b.String()
	}
	fresh := render(mk("missing", "missing", "missing"), false)
	if fresh != "skills: 0/3 installed (run hev up or hev skills sync)\n" {
		t.Fatalf("fresh: %q", fresh)
	}
	if got := render(mk("current", "current"), false); got != "skills: 2/2 current\n" {
		t.Fatalf("installed: %q", got)
	}
	part := render(mk("current", "missing", "stale"), false)
	if !strings.Contains(part, "skills: 1/3 current") || !strings.Contains(part, "claude/hev-b: missing") ||
		!strings.Contains(part, "claude/hev-c: stale") || strings.Contains(part, "hev-a") {
		t.Fatalf("partial: %q", part)
	}
	if v := render(mk("missing", "missing"), true); strings.Count(v, ": missing") != 2 {
		t.Fatalf("verbose fresh: %q", v)
	}
	if v := render(mk("current", "current"), true); !strings.Contains(v, "claude/hev-a: current") {
		t.Fatalf("verbose installed: %q", v)
	}
	if got := render(nil, false); got != "" {
		t.Fatalf("empty: %q", got)
	}
}
