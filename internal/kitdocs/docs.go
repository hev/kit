// Package kitdocs reads only the public documentation shipped with hev.
package kitdocs

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"

	"github.com/hev/ask/pkg/ask"
)

// Explicit files keep unreviewed pages out of the executable.
//
//go:embed digest/_meta.md digest/board.md digest/dispatch.md digest/evidence.md digest/peers.md digest/skills-shelf.md digest/traces.md digest/updating.md
var files embed.FS

var load = sync.OnceValues(func() (ask.Digest, error) {
	root, err := fs.Sub(files, "digest")
	if err != nil {
		return ask.Digest{}, err
	}
	d, err := ask.LoadDigestFS(root)
	if err != nil {
		return ask.Digest{}, err
	}
	// The tree reader uses only the first paragraph as its summary.
	// Search and display the full reviewed excerpt, including code blocks.
	for i, n := range d.Nodes {
		data, err := fs.ReadFile(root, ask.NodePath(n)+".md")
		if err != nil {
			return ask.Digest{}, err
		}
		d.Nodes[i].Summary = strings.TrimSpace(ask.ParseFrontmatter(string(data)).Body)
	}
	return d, nil
})

// Read implements the offline command grammar, including the no-argument guide.
func Read(args ...string) (string, error) {
	d, err := load()
	if err != nil {
		return "", errors.New("bundled Kit docs unavailable")
	}
	switch {
	case len(args) == 0:
		return ask.GetOverview(d).Overview, nil
	case len(args) == 1 && args[0] == "tree":
		var lines []string
		for _, topic := range ask.ListSectionSummaries(d, "") {
			lines = append(lines, topic.ID+"  "+topic.Title)
		}
		return strings.Join(lines, "\n"), nil
	case len(args) == 2 && args[0] == "cat":
		// Require the literal topic, even when the reader accepts encoded IDs.
		if n, ok := ask.GetSection(d, args[1]); ok && n.ID == args[1] {
			return n.Summary + "\n\nhttps://hevkit.com" + n.URL, nil
		}
		return "", errors.New("unknown topic (see hev ask tree)")
	case len(args) == 2 && args[0] == "grep":
		q := strings.TrimSpace(args[1])
		if q == "" || len(q) > 256 {
			return "", errors.New("provide a keyword query of 1–256 bytes")
		}
		var lines []string
		for _, hit := range ask.SearchDigest(d, q, ask.SearchOptions{MaxResults: 5}).Results {
			lines = append(lines, fmt.Sprintf("%s  %s", strings.TrimPrefix(hit.URL, "/docs/"), hit.Snippet))
		}
		if len(lines) == 0 {
			return "No matching topics. See hev ask tree.", nil
		}
		return strings.Join(lines, "\n"), nil
	default:
		return "", errors.New("usage: hev ask [tree | grep QUERY | cat TOPIC]")
	}
}
