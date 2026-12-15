package foh

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/kitdocs"
)

func TestGuidePrecedesWorkspaceAndLoadsOnlyOnRequest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("workspace marker"), 0600); err != nil {
		t.Fatal(err)
	}
	prompt, err := (PromptComposer{Cwd: dir, UserPath: filepath.Join(dir, "missing")}).Compose()
	if err != nil || strings.Count(prompt, "hev ask") != 1 || strings.Index(prompt, "hev ask") > strings.Index(prompt, "workspace marker") || strings.Contains(prompt, "hev ask tree") {
		t.Fatal("expected one discovery hint before workspace instructions")
	}
	ts := NewToolset(dir, nil)
	ts.DocsURL = "://invalid"
	guide, err := kitdocs.Read()
	if err != nil {
		t.Fatal(err)
	}
	run := func(args string) ToolResult {
		return ts.Run(context.Background(), ToolCall{ID: "guide", Function: FunctionCall{Name: "hev_docs", Arguments: args}})
	}
	if r := run(`{"action":"guide"}`); r.IsError || r.Content != guide || r.Card == nil || !r.Card.OK {
		t.Fatal("offline guide unavailable")
	}
	for _, args := range []string{`{"action":"guide","site":"layer"}`, `{"action":"guide","page":"../other"}`} {
		if !run(args).IsError {
			t.Error("accepted an unrelated guide source")
		}
	}
}
