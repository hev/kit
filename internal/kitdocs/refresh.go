//go:build ignore

// From internal/kitdocs run go run refresh.go /absolute/path/to/public/docs
// with an explicit export of the public MDX sources for hevkit.com/docs.
// Review each selected range before changing the SHA-256 pin and snapshot
// date. Only the listed excerpts enter the tree, never MDX imports or prompts.
// Compare with git diff --exit-code -- digest to check source parity.
package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/hev/ask/pkg/ask"
)

const pin = "21aa6d6e320fd6389e02b2d160936d90cdf5f1ae45b9d05ae941e82606aa9bf3"

// Inclusive line pairs in the public page sources, in reading order.
var pages = []struct {
	slug, title string
	lines       []int
}{
	{"install", "Agent task guide", []int{14, 35}},
	{"board", "Search shared findings", []int{63, 66, 70, 74, 97, 97, 101, 103}},
	{"dispatch", "Watch a run", []int{158, 162, 166, 173, 186, 200, 202, 203, 581, 583}},
	{"evidence", "Verify evidence packages", []int{119, 125, 128, 129, 175, 178}},
	{"peers", "Coordinate with live agents", []int{44, 44, 48, 51, 72, 72, 76, 78, 256, 269}},
	{"skills-shelf", "Search installed skills", []int{150, 164}},
	{"traces", "Find prior work", []int{217, 217, 221, 223, 236, 246, 266, 269, 280, 295}},
	{"updating", "Check for updates", []int{43, 50}},
}

func main() {
	if len(os.Args) != 2 || !filepath.IsAbs(os.Args[1]) {
		log.Fatal("provide an absolute public docs directory")
	}
	d := ask.Digest{Version: 2, Suggestions: []string{}, GeneratedAt: "2026-12-13T00:00:00.000Z", Context: "Selected public guides from https://hevkit.com/docs"}
	var source strings.Builder
	for _, p := range pages {
		raw, err := os.ReadFile(filepath.Join(os.Args[1], p.slug+".mdx"))
		if err != nil {
			log.Fatal("missing public page: ", p.slug)
		}
		lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		var parts []string
		for i := 0; i < len(p.lines); i += 2 {
			a, b := p.lines[i], p.lines[i+1]
			if b > len(lines) {
				log.Fatal("short public page: ", p.slug)
			}
			parts = append(parts, strings.Join(lines[a-1:b], "\n"))
		}
		body := strings.Join(parts, "\n\n")
		fmt.Fprintf(&source, "%s\x00%s\x00", p.slug, body)
		if p.slug == "install" {
			d.Overview = body
			continue
		}
		d.Nodes = append(d.Nodes, ask.DigestNode{
			ID: p.slug, Title: p.title, URL: "/docs/" + p.slug,
			Summary: body, Hash: ask.SHA256Hex(body), Mode: "agent-primary",
			Terms: []string{}, Facts: []ask.Fact{},
			Sources: []ask.SourceRef{{ChunkID: p.slug, URL: "/docs/" + p.slug}},
		})
	}
	d.ContentHash = ask.SHA256Hex(source.String())
	if d.ContentHash != pin {
		log.Fatal("review public excerpts before updating pin: ", d.ContentHash)
	}
	for _, f := range ask.DigestTreeFiles(d) {
		if err := os.WriteFile(filepath.Join("digest", f.Path), []byte(f.Body), 0644); err != nil {
			log.Fatal("cannot write digest")
		}
	}
}
