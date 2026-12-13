package kitdocs

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hev/ask/pkg/ask"
)

func TestOnlyReviewedDigestIsShipped(t *testing.T) {
	d, err := load()
	if err != nil {
		t.Fatal(err)
	}
	var source strings.Builder
	fmt.Fprintf(&source, "install\x00%s\x00", d.Overview)
	for _, n := range d.Nodes {
		fmt.Fprintf(&source, "%s\x00%s\x00", n.ID, n.Summary)
		if n.Hash != ask.SHA256Hex(n.Summary) || n.URL != "/docs/"+n.ID {
			t.Fatal("topic drift")
		}
		out, err := Read("cat", n.ID)
		if err != nil || !strings.Contains(out, n.Summary) || len(out) > 4096 {
			t.Fatal("topic unavailable or too large")
		}
	}
	if d.ContentHash != ask.SHA256Hex(source.String()) || d.ContentHash != "3918cfb08b87b0d85fbb51f8d9a98382f3b353c9af2d173d5c1d7b5885e304a8" {
		t.Fatal("public excerpt drift: review and refresh the digest")
	}
	for _, f := range ask.DigestTreeFiles(d) {
		data, err := files.ReadFile("digest/" + f.Path)
		if err != nil || strings.ReplaceAll(string(data), "\r\n", "\n") != f.Body {
			t.Fatalf("noncanonical digest file %s", f.Path)
		}
	}
}

func TestReadRejectsNonliteralTopicsAndMalformedRequests(t *testing.T) {
	for _, args := range [][]string{{""}, {"tree", "extra"}, {"cat"}, {"cat", ""}, {"cat", " dispatch"}, {"cat", "%64ispatch"}, {"cat", "../dispatch"}, {"cat", "/dispatch"}, {"cat", "_meta"}, {"cat", "dispatch.md"}, {"cat", "unknown"}, {"grep"}, {"grep", " "}, {"grep", strings.Repeat("x", 257)}, {"grep", "a", "b"}, {"build"}} {
		if out, err := Read(args...); err == nil || out != "" {
			t.Errorf("accepted %q", args)
		}
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "hev peers read SESSION"}, {[]string{"tree"}, "dispatch"}, {[]string{"grep", "--match"}, "dispatch"}, {[]string{"grep", "unfindableword"}, "No matching topics"}, {[]string{"cat", "dispatch"}, "hev dispatch show NAME --host HOST"},
	} {
		out, err := Read(tc.args...)
		if err != nil || !strings.Contains(out, tc.want) || len(out) > 2048 {
			t.Errorf("bad response for %q: %v", tc.args, err)
		}
	}
}
